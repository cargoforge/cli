package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cargoforge/cli/internal/config"
)

// fakeAPI is CargoForge's API, as far as the CLI sees it.
type fakeAPI struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	handlers map[string]http.HandlerFunc
	calls    []string
	bodies   map[string][]byte
}

func newFakeAPI(t *testing.T) *fakeAPI {
	f := &fakeAPI{t: t, handlers: map[string]http.HandlerFunc{}, bodies: map[string][]byte{}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		key := r.Method + " " + r.URL.Path
		f.mu.Lock()
		f.calls = append(f.calls, key)
		f.bodies[key] = body
		h := f.handlers[key]
		f.mu.Unlock()
		if h == nil {
			t.Errorf("unexpected request %s", key)
			http.Error(w, `{"detail":"not faked"}`, http.StatusNotFound)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		h(w, r)
	}))
	t.Cleanup(f.srv.Close)
	// Every start of `dev` in a linked folder asks (dev_parity.go).
	f.json("POST /projects/"+projectID+"/dev-parity", 403, map[string]any{"detail": map[string]any{"message": "rolling out", "code": "feature_disabled"}})
	return f
}

func (f *fakeAPI) on(key string, h http.HandlerFunc) { f.handlers[key] = h }

func (f *fakeAPI) json(key string, status int, v any) {
	f.on(key, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(v)
	})
}

func (f *fakeAPI) body(key string) map[string]any {
	var out map[string]any
	_ = json.Unmarshal(f.bodies[key], &out)
	return out
}

func (f *fakeAPI) called(key string) bool {
	for _, c := range f.calls {
		if c == key {
			return true
		}
	}
	return false
}

type run struct {
	out, err bytes.Buffer
	code     int
}

// testApp runs the CLI in dir against the fake API, signed in unless the
// config says otherwise.
func testApp(t *testing.T, dir string, input string, args ...string) *run {
	t.Helper()
	return testAppContext(t, context.Background(), dir, input, args...)
}

func testAppContext(t *testing.T, ctx context.Context, dir string, input string, args ...string) *run {
	t.Helper()
	r := &run{}
	app := &App{
		Out: &r.out, Err: &r.err, In: strings.NewReader(input),
		Interactive: input != "", Dir: dir,
		OpenBrowser:  func(string) error { return nil },
		Sleep:        func(context.Context, time.Duration) error { return nil },
		PollInterval: time.Millisecond,
	}
	r.code = app.Run(ctx, args)
	return r
}

func signedIn(t *testing.T, f *fakeAPI) {
	t.Helper()
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_API_URL", "")
	t.Setenv("CARGOFORGE_PROJECT", "")
	if err := config.Save(config.Credentials{APIURL: f.srv.URL, Token: "tok.secret"}); err != nil {
		t.Fatal(err)
	}
}

func writeFile(t *testing.T, dir, name, text string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

const projectID = "11111111-1111-1111-1111-111111111111"
const deploymentID = "22222222-2222-2222-2222-222222222222"

func linked(t *testing.T, dir string) {
	t.Helper()
	if err := writeLink(dir, projectLink{ProjectID: projectID, Name: "shop"}); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeAPI) project() {
	f.json("GET /projects/"+projectID, 200, map[string]any{"id": projectID, "name": "shop", "status": "active"})
}

func (f *fakeAPI) deployment(states ...string) {
	i := 0
	f.on("GET /projects/"+projectID+"/deployments/"+deploymentID, func(w http.ResponseWriter, r *http.Request) {
		// The last state repeats once the list runs out. (Not the builtin
		// min, which needs Go 1.21.)
		state := states[len(states)-1]
		if i < len(states) {
			state = states[i]
		}
		i++
		d := map[string]any{"id": deploymentID, "version": 3, "status": "running", "desired_state": "running", "actual_state": state}
		if state == "failed" {
			d["status"] = "failed"
			d["last_error"] = "web: exited with code 1"
		}
		_ = json.NewEncoder(w).Encode(d)
	})
}

// --- login / logout ---------------------------------------------------------

func TestLoginWaitsForApprovalAndStoresTheToken(t *testing.T) {
	f := newFakeAPI(t)
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")
	f.json("POST /cli/login", 200, map[string]any{
		"device_code": "dev-code", "user_code": "BKQW-TXPM", "verification_url": "https://crane/cli/login?code=BKQW-TXPM",
		"expires_at": time.Now().Add(10 * time.Minute), "interval": 1,
	})
	polls := 0
	f.on("POST /cli/login/token", func(w http.ResponseWriter, r *http.Request) {
		polls++
		if polls < 3 {
			_ = json.NewEncoder(w).Encode(map[string]any{"status": "pending"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "approved", "token": "kid.secret", "token_id": "kid", "scope": "full", "email": "ada@example.com",
		})
	})

	r := testApp(t, t.TempDir(), "", "login", "--api-url", f.srv.URL)

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if !strings.Contains(r.out.String(), "BKQW-TXPM") || !strings.Contains(r.out.String(), "Signed in as ada@example.com") {
		t.Errorf("output = %q", r.out.String())
	}
	if f.body("POST /cli/login/token")["device_code"] != "dev-code" {
		t.Error("polled with the wrong device code")
	}
	creds, _ := config.Load()
	if creds.Token != "kid.secret" || creds.APIURL != f.srv.URL || creds.Email != "ada@example.com" {
		t.Errorf("stored = %+v", creds)
	}
	info, _ := os.Stat(filepath.Join(os.Getenv("CARGOFORGE_CONFIG_DIR"), "credentials.json"))
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("credentials mode = %v", info.Mode().Perm())
	}
}

func TestADeniedLoginStoresNothing(t *testing.T) {
	f := newFakeAPI(t)
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	f.json("POST /cli/login", 200, map[string]any{"device_code": "d", "user_code": "X", "verification_url": "u", "interval": 1})
	f.json("POST /cli/login/token", 200, map[string]any{"status": "denied"})

	r := testApp(t, t.TempDir(), "", "login", "--api-url", f.srv.URL)

	if r.code != 1 || !strings.Contains(r.err.String(), "denied") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
	if creds, _ := config.Load(); creds.Token != "" {
		t.Error("a denied login stored a token")
	}
}

func TestLogoutRevokesTheTokenAndForgetsIt(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.on("POST /cli/logout", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok.secret" {
			t.Errorf("auth = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(204)
	})

	r := testApp(t, t.TempDir(), "", "logout")

	if r.code != 0 || !f.called("POST /cli/logout") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if creds, _ := config.Load(); creds.Token != "" {
		t.Error("still signed in")
	}
}

func TestSignedOutCommandsSaySo(t *testing.T) {
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")
	notInCI(t)
	r := testApp(t, t.TempDir(), "", "status")
	if r.code != exitAuth || !strings.Contains(r.err.String(), "cargoforge login") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

// --- up -----------------------------------------------------------------------

func TestUpCreatesTheProjectDeploysWithEnvFilesAndShowsTheAddress(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "shop")
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n    env_file: .env\n    ports: ['80:80']\n")
	writeFile(t, dir, ".env", "GREETING=hi\n")
	f.json("GET /projects", 200, []any{})
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": true, "errors": []string{}, "notices": []string{"web: something worth knowing"},
	})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})
	f.deployment("unknown", "provisioning", "running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{
		{"service_name": "web", "hostname": "web-1a2b.fastlayer.com", "container_port": 80, "protocol": "tcp", "ready": true},
	})

	r := testApp(t, dir, "", "up", "--yes")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	out := r.out.String()
	for _, want := range []string{"Created project shop", "Note: web: something worth knowing", "provisioning", "Deployed.", "https://web-1a2b.fastlayer.com"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	sent := f.body("POST /projects/" + projectID + "/deployments")
	if files, _ := sent["files"].(map[string]any); files[".env"] != "GREETING=hi\n" {
		t.Errorf("files sent = %v", sent["files"])
	}
	if f.body("POST /projects")["name"] != "shop" {
		t.Errorf("project created as %v", f.body("POST /projects"))
	}
	if link, _ := readLink(dir); link == nil || link.ProjectID != projectID {
		t.Error("the folder wasn't linked")
	}
}

func TestUpShowsImagePathsThatArentKept(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "shop")
	writeFile(t, dir, "compose.yaml", "services:\n  cache:\n    image: redis:7\n")
	f.json("GET /projects", 200, []any{})
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true, "errors": []string{}, "notices": []string{}})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})
	f.json("GET /projects/"+projectID+"/deployments/"+deploymentID, 200, map[string]any{
		"id": deploymentID, "version": 3, "status": "running", "desired_state": "running", "actual_state": "running",
		"image_path_notices": []string{"cache's image keeps data in /data, but no volume covers it."},
	})
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "up", "--yes")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if out := r.out.String(); !strings.Contains(out, "Deployed.\nNote: cache's image keeps data in /data") {
		t.Errorf("output lacks the image path notice:\n%s", out)
	}
}

func TestUpWithoutAProjectAndNoOneToAskStops(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx\n")
	f.json("GET /projects", 200, []any{})

	r := testApp(t, dir, "", "up")

	if r.code != 1 || !strings.Contains(r.err.String(), "--yes") || f.called("POST /projects") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestUpStopsOnAnInvalidComposeFile(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx\n    privileged: true\n")
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": false, "errors": []string{"privileged containers aren't allowed"}, "notices": []string{},
	})

	r := testApp(t, dir, "", "up")

	if r.code != 1 || !strings.Contains(r.err.String(), "privileged") || f.called("POST /projects/"+projectID+"/deployments") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestUpReportsAFailedDeployment(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx\n")
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})
	f.deployment("provisioning", "failed")

	r := testApp(t, dir, "", "up")

	if r.code != exitFailed || !strings.Contains(r.err.String(), "exited with code 1") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestUpWithBuildUploadsTheFolderAndBuildsIt(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "deploy/compose.yaml", "services:\n  web:\n    build: ../web\n    env_file: .env\n")
	writeFile(t, dir, "deploy/.env", "A=1\n")
	writeFile(t, dir, "web/Dockerfile", "FROM scratch\n")
	writeFile(t, dir, "web/main.go", "package main")
	writeFile(t, dir, "web/.dockerignore", "*.tmp\n")
	writeFile(t, dir, "web/scratch.tmp", "junk")
	f.project()
	var uploaded []byte
	f.json("POST /projects/"+projectID+"/deployments/uploads", 201, map[string]any{
		"upload_id": "up-1", "upload_url": f.srv.URL + "/bucket/up-1", "max_bytes": 10 << 20,
	})
	f.on("PUT /bucket/up-1", func(w http.ResponseWriter, r *http.Request) {
		uploaded, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
	})
	f.json("POST /projects/"+projectID+"/deployments/uploads/up-1/build", 202, map[string]any{"id": deploymentID, "version": 4})
	f.deployment("running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []any{})

	r := testApp(t, filepath.Join(dir, "deploy"), "", "up")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	build := f.body("POST /projects/" + projectID + "/deployments/uploads/up-1/build")
	sum := sha256.Sum256(uploaded)
	if build["compose_path"] != "deploy/compose.yaml" || build["context_sha256"] != hex.EncodeToString(sum[:]) {
		t.Errorf("build request = %v", build)
	}
	if f.called("POST /projects/" + projectID + "/deployments/validate") {
		t.Error("a build is validated by the server after it builds, not before")
	}
	if !strings.Contains(r.out.String(), "Uploading 5 files") {
		t.Errorf("output = %s", r.out.String())
	}
}

func TestUpWithBuildRefusesAnOversizedContext(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    build: .\n")
	writeFile(t, dir, "Dockerfile", "FROM scratch\n")
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/uploads", 201, map[string]any{
		"upload_id": "up-1", "upload_url": f.srv.URL + "/bucket/up-1", "max_bytes": 10,
	})

	r := testApp(t, dir, "", "up")

	if r.code != 1 || !strings.Contains(r.err.String(), ".dockerignore") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestUpShowsTheCargoOnlyMessageForBuildsOnFreight(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    build: .\n")
	writeFile(t, dir, "Dockerfile", "FROM scratch\n")
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/uploads", 403, map[string]any{
		"detail": map[string]any{"message": "Building from a local folder is part of the Cargo plan.", "code": "local_build_requires_paid_plan"},
	})

	r := testApp(t, dir, "", "up")

	if r.code != 1 || !strings.Contains(r.err.String(), "part of the Cargo plan") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

// --- env, logs, cron ----------------------------------------------------------

func TestEnvSetListAndUnset(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("PUT /projects/"+projectID+"/env-vars/DATABASE_URL", 200, map[string]any{"key": "DATABASE_URL"})
	f.json("GET /projects/"+projectID+"/env-vars", 200, []map[string]any{{"key": "DATABASE_URL"}})
	f.on("DELETE /projects/"+projectID+"/env-vars/DATABASE_URL", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })

	if r := testApp(t, dir, "", "env", "set", "DATABASE_URL=postgres://u:p@db/x?a=b"); r.code != 0 {
		t.Fatalf("set: %s", r.err.String())
	}
	if got := f.body("PUT /projects/" + projectID + "/env-vars/DATABASE_URL")["value"]; got != "postgres://u:p@db/x?a=b" {
		t.Errorf("value = %v", got)
	}
	if r := testApp(t, dir, "", "env"); r.code != 0 || !strings.Contains(r.out.String(), "DATABASE_URL") {
		t.Errorf("ls: %s %s", r.out.String(), r.err.String())
	}
	if r := testApp(t, dir, "", "env", "unset", "DATABASE_URL"); r.code != 0 {
		t.Errorf("unset: %s", r.err.String())
	}
}

func (f *fakeAPI) currentDeployment() {
	f.json("GET /projects/"+projectID+"/deployments", 200, []map[string]any{
		{"id": deploymentID, "version": 3, "desired_state": "running", "actual_state": "running"},
	})
}

func TestLogsFetchesAndPrintsEachService(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.currentDeployment()
	base := "/projects/" + projectID + "/deployments/" + deploymentID + "/logs"
	f.json("POST "+base, 202, map[string]any{"job_id": "j1", "status": "queued"})
	f.json("GET "+base+"/j1", 200, map[string]any{
		"job_id": "j1", "status": "succeeded", "logs": map[string]string{"web": "listening\n", "db": "ready\n"},
	})

	r := testApp(t, dir, "", "logs", "web")

	if r.code != 0 || r.out.String() != "listening\n" {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}

func TestLogsFollowStreamsUntilTheEnd(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.currentDeployment()
	f.json("GET /projects/"+projectID+"/deployments/"+deploymentID+"/compose", 200, map[string]any{
		"processed_spec": map[string]any{"services": []map[string]string{{"name": "web"}}},
	})
	f.json("POST /projects/"+projectID+"/deployments/"+deploymentID+"/log-streams", 201, map[string]any{"id": "s1", "token": "t1", "service": "web"})
	f.on("GET /log-streams/s1/events", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "t1" {
			t.Errorf("token = %q", r.URL.Query().Get("token"))
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "retry: 3000\n\nevent: logs\nid: 1\ndata: {\"text\":\"hello\\n\"}\n\nevent: end\ndata: {\"reason\":\"The service stopped.\"}\n\n")
	})
	f.on("DELETE /log-streams/s1", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })

	r := testApp(t, dir, "", "logs", "-f")

	if r.code != 0 || r.out.String() != "hello\n" || !strings.Contains(r.err.String(), "The service stopped.") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if !f.called("DELETE /log-streams/s1") {
		t.Error("the stream wasn't closed")
	}
}

func TestCronRunWaitsAndPrintsTheOutput(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	exit := 0
	f.json("GET /cron-jobs", 200, []map[string]any{{"id": "c1", "name": "nightly-backup", "schedule": "0 3 * * *", "enabled": true}})
	f.json("POST /cron-jobs/c1/run", 201, map[string]any{"id": "r1", "status": "queued"})
	polls := 0
	f.on("GET /cron-jobs/c1/runs/r1", func(w http.ResponseWriter, r *http.Request) {
		polls++
		run := map[string]any{"id": "r1", "status": "running"}
		if polls > 1 {
			run = map[string]any{"id": "r1", "status": "succeeded", "exit_code": exit, "logs": "dumped 3 tables\n"}
		}
		_ = json.NewEncoder(w).Encode(run)
	})

	r := testApp(t, t.TempDir(), "", "cron", "run", "nightly-backup")

	if r.code != 0 || !strings.Contains(r.out.String(), "dumped 3 tables") || !strings.Contains(r.out.String(), "succeeded (exit code 0)") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}

func TestAnUnknownCommandSuggestsHelp(t *testing.T) {
	r := testApp(t, t.TempDir(), "", "deploy")
	if r.code != 2 || !strings.Contains(r.err.String(), "cargoforge help") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestUpWarnsWhenTheNewFileLeavesDataBehind(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  db:\n    image: postgres:16\n")
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": true, "errors": []string{}, "notices": []string{},
		"changes": map[string]any{
			"against_version": 2, "services_added": []string{}, "services_removed": []string{},
			"volume_warnings": []string{"Volume 'pg' of service 'db' looks renamed to 'pgdata'."},
		},
	})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})
	f.deployment("running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "up")

	if !strings.Contains(r.out.String(), "Warning: Volume 'pg' of service 'db' looks renamed to 'pgdata'.") {
		t.Errorf("output lacks the warning:\n%s\n%s", r.out.String(), r.err.String())
	}
}

func TestEgressOnOffAllowAndDisallow(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	base := "/projects/" + projectID + "/egress"
	state := map[string]any{
		"policy": "allowlist", "can_turn_off": true, "declared_hosts": []string{"api.stripe.com"},
		"allowed_hosts": []string{"smtp.resend.com"}, "default_deny": true,
		"blocked": []map[string]any{{"address": "5.6.7.8", "port": 3333, "attempts": 4, "hostname": nil}},
	}
	f.json("GET "+base, 200, state)
	f.json("PUT "+base, 200, map[string]any{"policy": "open", "can_turn_off": true})
	f.json("POST "+base+"/hosts", 200, state)
	f.json("DELETE "+base+"/hosts/smtp.resend.com", 200, state)

	r := testApp(t, dir, "", "egress")
	if r.code != 0 || !strings.Contains(r.out.String(), "api.stripe.com  (compose file)") ||
		!strings.Contains(r.out.String(), "5.6.7.8 port 3333, 4 attempts") {
		t.Fatalf("status: %s %s", r.out.String(), r.err.String())
	}
	if r := testApp(t, dir, "", "egress", "off"); r.code != 0 || !strings.Contains(r.out.String(), "Egress: open") {
		t.Fatalf("off: %s %s", r.out.String(), r.err.String())
	}
	if got := f.body("PUT " + base)["policy"]; got != "open" {
		t.Errorf("policy = %v", got)
	}
	if r := testApp(t, dir, "", "egress", "on"); r.code != 0 {
		t.Fatalf("on: %s", r.err.String())
	}
	if got := f.body("PUT " + base)["policy"]; got != "allowlist" {
		t.Errorf("policy = %v", got)
	}
	if r := testApp(t, dir, "", "egress", "allow", "smtp.resend.com"); r.code != 0 {
		t.Fatalf("allow: %s", r.err.String())
	}
	if got := f.body("POST " + base + "/hosts")["host"]; got != "smtp.resend.com" {
		t.Errorf("host = %v", got)
	}
	if r := testApp(t, dir, "", "egress", "disallow", "smtp.resend.com"); r.code != 0 {
		t.Fatalf("disallow: %s", r.err.String())
	}
}

func TestEgressShowsWhatABundleStandsFor(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	base := "/projects/" + projectID + "/egress"
	pypi := map[string]any{
		"name": "pypi", "description": "Python packages",
		"hosts": []string{"pypi.org", "files.pythonhosted.org"},
	}
	npm := map[string]any{"name": "npm", "description": "JavaScript packages", "hosts": []string{"registry.npmjs.org"}}
	state := map[string]any{
		"policy": "allowlist", "can_turn_off": false, "declared_hosts": []string{"pypi"},
		"allowed_hosts": []string{"api.stripe.com", "npm"}, "default_deny": true,
		"blocked": []map[string]any{}, "bundles": []map[string]any{pypi, npm},
	}
	f.json("GET "+base, 200, state)
	f.json("POST "+base+"/hosts", 200, state)

	r := testApp(t, dir, "", "egress")
	out := r.out.String()
	for _, want := range []string{
		"pypi  (compose file) = pypi.org, files.pythonhosted.org",
		"  api.stripe.com\n",
		"  npm = registry.npmjs.org",
		"Bundles you can allow by name: pypi, npm.",
	} {
		if r.code != 0 || !strings.Contains(out, want) {
			t.Fatalf("status lacks %q:\n%s %s", want, out, r.err.String())
		}
	}
	if r := testApp(t, dir, "", "egress", "allow", "github"); r.code != 0 {
		t.Fatalf("allow: %s", r.err.String())
	}
	if got := f.body("POST " + base + "/hosts")["host"]; got != "github" {
		t.Errorf("host = %v", got)
	}
}
