package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeServer answers the scripts `move` sends over ssh.
type fakeServer struct {
	scripts  []string
	sshArgs  []string
	failSend bool
}

func (s *fakeServer) exec(_ context.Context, r ExecRequest) error {
	if r.Stdin == nil {
		return nil // closing the connection
	}
	data, _ := io.ReadAll(r.Stdin)
	script := string(data)
	s.scripts = append(s.scripts, script)
	s.sshArgs = r.Args
	reply := func(text string) error { _, err := io.WriteString(r.Stdout, text); return err }
	switch {
	case strings.Contains(script, "compose ls"):
		return reply(`[{"Name":"shop","Status":"running(1)"}]`)
	case strings.Contains(script, "$D inspect $ids"):
		return reply(`[{"Id":"c1","State":{"Running":true},"Config":{"Image":"postgres:16","Env":["POSTGRES_PASSWORD=pw"],
			"Labels":{"com.docker.compose.service":"db","com.docker.compose.project.working_dir":"/srv/shop","com.docker.compose.project.config_files":"/srv/shop/compose.yml"}},
			"Mounts":[{"Type":"volume","Name":"shop_pg","Destination":"/data","RW":true}]}]`)
	case strings.Contains(script, "'config' '--format' 'json'"):
		return reply(`{"services":{"db":{"image":"postgres:16","environment":{"POSTGRES_PASSWORD":"pw"}}},"volumes":{"pg":{"name":"shop_pg"}}}`)
	case strings.Contains(script, "volume create"):
		return reply("free 9999999\n0 dir 1024 yes\n")
	case strings.Contains(script, "$D pause"):
		return reply("pg 0 10240\n")
	case strings.Contains(script, "curl -sS") && s.failSend:
		_, _ = io.WriteString(r.Stderr, "curl: (22) https://bucket/imports?sig=abc 403")
		return errors.New("exit status 22")
	}
	return nil
}

func (s *fakeServer) sent(text string) bool {
	return strings.Contains(strings.Join(s.scripts, "\n"), text)
}

func runMove(t *testing.T, f *fakeAPI, s *fakeServer, dir string, args ...string) *run {
	t.Helper()
	r := &run{}
	app := &App{
		Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir,
		Sleep:        func(context.Context, time.Duration) error { return nil },
		PollInterval: time.Millisecond,
		Exec:         s.exec, LookPath: func(name string) (string, error) { return name, nil },
	}
	r.code = app.Run(context.Background(), append([]string{"move"}, args...))
	return r
}

func moveAPI(t *testing.T) *fakeAPI {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"data_uploads": true}})
	f.json("GET /projects", 200, []any{})
	base := "/projects/" + projectID
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.json("PUT "+base+"/env-vars/POSTGRES_PASSWORD", 200, map[string]any{})
	f.json("POST "+base+"/deployments/validate", 200, map[string]any{"valid": true})
	f.json("POST "+base+"/deployments/data-uploads", 201, map[string]any{"upload_id": "u1", "upload_url": "https://bucket/imports?sig=abc", "max_bytes": 1 << 30})
	f.json("POST "+base+"/deployments", 201, map[string]any{"id": deploymentID, "version": 1})
	f.json("GET "+base+"/endpoints", 200, []any{})
	f.on("DELETE "+base, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	f.deployment("running")
	return f
}

func TestMoveBringsTheAppAndItsData(t *testing.T) {
	f, s, dir := moveAPI(t), &fakeServer{}, t.TempDir()

	r := runMove(t, f, s, dir, "root@vps", "--yes")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if got := f.body("PUT /projects/" + projectID + "/env-vars/POSTGRES_PASSWORD")["value"]; got != "pw" {
		t.Errorf("the password sent is %v", got)
	}
	body := f.body("POST /projects/" + projectID + "/deployments")
	text, _ := body["compose_yaml"].(string)
	if body["data_upload_id"] != "u1" || !strings.Contains(text, "postgres:16") || strings.Contains(text, "pw\n") {
		t.Errorf("deployed %v", body)
	}
	written, err := os.ReadFile(filepath.Join(dir, "shop", "compose.yaml"))
	if err != nil || string(written) != text {
		t.Errorf("the local file isn't what was deployed: %v", err)
	}
	if link, _ := readLink(filepath.Join(dir, "shop")); link == nil || link.ProjectID != projectID {
		t.Error("the folder isn't linked")
	}
	if last := s.scripts[len(s.scripts)-1]; !strings.Contains(last, "volume rm") {
		t.Errorf("the copy was left on the server: %s", last)
	}
	if strings.Join(s.sshArgs[len(s.sshArgs)-3:], " ") != "-- root@vps sh -s" {
		t.Errorf("ssh %v", s.sshArgs)
	}
	if f.called("DELETE /projects/" + projectID) {
		t.Error("the project was deleted")
	}
}

func TestAPlanChangesNothing(t *testing.T) {
	f, s, dir := moveAPI(t), &fakeServer{}, t.TempDir()

	r := runMove(t, f, s, dir, "root@vps", "--plan")

	if r.code != 0 || !strings.Contains(r.out.String(), "pg (1.0 MB)") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if f.called("POST /projects") || s.sent("$D pause") {
		t.Error("--plan did something")
	}
}

func TestAMoveThatFailsLeavesNothingAndStartsTheAppAgain(t *testing.T) {
	f, s, dir := moveAPI(t), &fakeServer{failSend: true}, t.TempDir()

	r := runMove(t, f, s, dir, "root@vps", "--yes", "--stop")

	if r.code == 0 || strings.Contains(r.err.String(), "sig=abc") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if !f.called("DELETE /projects/" + projectID) {
		t.Error("the empty project was left")
	}
	if _, err := os.Stat(filepath.Join(dir, "shop")); err == nil {
		t.Error("the folder was left")
	}
	if last := s.scripts[len(s.scripts)-1]; !strings.Contains(last, "$D start 'c1'") {
		t.Errorf("the app stays stopped: %s", last)
	}
}

func TestMoveRefusesAServerThatIsAnOption(t *testing.T) {
	f, s := moveAPI(t), &fakeServer{}

	r := runMove(t, f, s, t.TempDir(), "--yes", "--", "-oProxyCommand=evil")

	if r.code == 0 || len(s.scripts) != 0 {
		t.Fatalf("exit %d, ran %v", r.code, s.scripts)
	}
}

func TestUnpackStaysInItsFolder(t *testing.T) {
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	_ = w.WriteHeader(&tar.Header{Name: "./ok", Size: 2, Mode: 0o644, Typeflag: tar.TypeReg})
	_, _ = w.Write([]byte("hi"))
	_ = w.WriteHeader(&tar.Header{Name: "out", Linkname: "../..", Typeflag: tar.TypeSymlink})
	_ = w.WriteHeader(&tar.Header{Name: "../evil", Size: 0, Mode: 0o644, Typeflag: tar.TypeReg})
	_ = w.Close()
	parent := t.TempDir()
	dir := filepath.Join(parent, "in")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := unpack(&buf, dir); err == nil {
		t.Error("a path outside the folder was accepted")
	}
	if _, err := os.Stat(filepath.Join(parent, "evil")); err == nil {
		t.Error("it was written outside")
	}
	if _, err := os.Lstat(filepath.Join(dir, "out")); err == nil {
		t.Error("a link out of the folder was kept")
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "ok")); string(data) != "hi" {
		t.Error("the good file is missing")
	}
}
