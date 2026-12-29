package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func runnersOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"self_hosted_runners": on}, "early_access": false,
	})
}

func TestRunnerWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	runnersOn(f, false)

	r := testApp(t, t.TempDir(), "", "runner")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestRunnerAddListAndRemove(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	runnersOn(f, true)
	box := map[string]any{
		"id": "r1", "name": "box", "labels": []string{"gpu"}, "online": true, "running": []string{"test"},
		"last_seen_at": "2026-12-29T01:00:00Z", "platform": "linux/arm64", "created_at": "2026-12-29T00:00:00Z",
	}
	f.json("GET /runners", 200, []any{box})
	f.json("POST /runners", 201, map[string]any{
		"id": "r1", "name": "box", "labels": []string{"gpu"}, "token": "cfr_made-up", "created_at": "2026-12-29T00:00:00Z",
	})
	f.json("DELETE /runners/r1", 204, nil)

	added := testApp(t, t.TempDir(), "", "runner", "add", "box", "--label", "gpu")
	if added.code != 0 || !strings.Contains(added.out.String(), "cfr_made-up") {
		t.Fatalf("exit %d: %s%s", added.code, added.out.String(), added.err.String())
	}
	if body := f.body("POST /runners"); body["name"] != "box" || len(body["labels"].([]any)) != 1 {
		t.Fatalf("sent %v", body)
	}
	listed := testApp(t, t.TempDir(), "", "runner")
	if !strings.Contains(listed.out.String(), "running test") || !strings.Contains(listed.out.String(), "linux/arm64") {
		t.Fatalf("listed: %s", listed.out.String())
	}
	if gone := testApp(t, t.TempDir(), "", "runner", "rm", "box"); gone.code != 0 || !f.called("DELETE /runners/r1") {
		t.Fatalf("exit %d: %s", gone.code, gone.err.String())
	}
	if none := testApp(t, t.TempDir(), "", "runner", "rm", "other"); none.code == 0 {
		t.Fatal("removed a runner that isn't there")
	}
}

// fakeDocker answers a step's docker commands, and keeps them.
type fakeDocker struct {
	mu     sync.Mutex
	calls  [][]string
	env    []string
	copied []string
	exit   string
	hang   chan struct{}
}

func (d *fakeDocker) run(_ context.Context, r ExecRequest) error {
	args := r.Args
	if args[0] == "--config" {
		args = args[2:]
	}
	d.mu.Lock()
	d.calls = append(d.calls, r.Args)
	d.mu.Unlock()
	switch args[0] {
	case "create":
		d.env = r.Env
	case "cp":
		if args[1] == "-" {
			tr := tar.NewReader(r.Stdin)
			for {
				h, err := tr.Next()
				if err != nil {
					break
				}
				d.copied = append(d.copied, h.Name)
			}
			_, _ = io.Copy(io.Discard, r.Stdin)
			return nil
		}
		if strings.HasSuffix(args[1], "missing") {
			_, _ = io.WriteString(r.Stderr, "Could not find the file /workspace/missing")
			return errors.New("exit status 1")
		}
		tw := tar.NewWriter(r.Stdout)
		_ = tw.WriteHeader(&tar.Header{Name: "dist/", Typeflag: tar.TypeDir, Mode: 0o755})
		_ = tw.WriteHeader(&tar.Header{Name: "dist/app", Typeflag: tar.TypeReg, Mode: 0o755, Size: 2})
		_, _ = tw.Write([]byte("ok"))
		return tw.Close()
	case "stop":
		close(d.hang)
	case "wait":
		if d.hang != nil {
			<-d.hang
		}
		_, _ = io.WriteString(r.Stdout, d.exit+"\n")
	case "logs":
		_, _ = io.WriteString(r.Stdout, "the output")
	}
	return nil
}

func (d *fakeDocker) called(verb string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, call := range d.calls {
		if slices.Contains(call, verb) {
			return call
		}
	}
	return nil
}

func packed(t *testing.T, names ...string) []byte {
	t.Helper()
	var out bytes.Buffer
	gz := gzip.NewWriter(&out)
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: 1}); err != nil {
			t.Fatal(err)
		}
		_, _ = tw.Write([]byte("x"))
	}
	_ = tw.Close()
	_ = gz.Close()
	return out.Bytes()
}

// oneStep starts a runner that is handed one step, and returns what it
// reported at the end.
func oneStep(t *testing.T, d *fakeDocker, files []byte, change func(spec map[string]any), args ...string) (map[string]any, *fakeAPI) {
	t.Helper()
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_RUNNER_TOKEN", "cfr_made-up")
	sum := sha256.Sum256(files)
	spec := map[string]any{
		"timeout_seconds": 60,
		"registry_auth":   map[string]any{"ghcr.io/me/ci:1": map[string]any{"username": "me", "password": "pw"}},
		"service": map[string]any{
			"name": "test", "image": "ghcr.io/me/ci:1", "entrypoint": []string{"/bin/sh", "-c"}, "command": []string{"make"},
			"environment": map[string]string{"SECRET": "s3cret", "PATH": "/bin"},
			"resources":   map[string]any{"cpu_limit": 1.5, "memory_limit_mb": 512},
		},
		"workspace": map[string]any{
			"inputs":  []any{map[string]any{"url": f.srv.URL + "/in", "sha256": hex.EncodeToString(sum[:]), "label": "files"}},
			"outputs": []string{"build/dist"}, "upload_url": f.srv.URL + "/up",
		},
	}
	if change != nil {
		change(spec)
	}
	handed := false
	f.on("POST /runners/me/poll", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer cfr_made-up" {
			t.Errorf("polled as %q", r.Header.Get("Authorization"))
		}
		var body struct{ Free bool }
		_ = json.NewDecoder(r.Body).Decode(&body)
		out := map[string]any{"name": "box", "run": nil, "over": []string{}}
		if body.Free && !handed {
			handed = true
			out["run"] = map[string]any{"id": "run1", "spec": spec}
		}
		_ = json.NewEncoder(w).Encode(out)
	})
	f.on("GET /in", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(files) })
	f.on("PUT /up", func(http.ResponseWriter, *http.Request) {})
	f.json("POST /runners/me/runs/run1/status", 204, nil)
	var out, problems bytes.Buffer
	app := &App{
		Out: &out, Err: &problems, In: strings.NewReader(""), Dir: t.TempDir(),
		Sleep:        func(context.Context, time.Duration) error { return nil },
		PollInterval: time.Millisecond, Exec: d.run,
		LookPath: func(string) (string, error) { return "docker", nil },
	}
	if code := app.Run(context.Background(), append([]string{"runner", "start", "--once"}, args...)); code != 0 {
		t.Fatalf("exit %d: %s%s", code, out.String(), problems.String())
	}
	if strings.Contains(out.String()+problems.String(), "s3cret") {
		t.Fatal("it printed a variable's value")
	}
	return f.body("POST /runners/me/runs/run1/status"), f
}

func TestRunnerRunsAStepWithItsFilesAndSavesItsOutputs(t *testing.T) {
	d := &fakeDocker{exit: "0"}

	said, f := oneStep(t, d, packed(t, "src/a.txt"), nil)

	if said["status"] != "succeeded" || said["logs"] != "the output" || said["exit_code"] != 0.0 {
		t.Fatalf("reported %v", said)
	}
	create := strings.Join(d.called("create"), " ")
	for _, want := range []string{"--cpus 1.5", "--memory 512m", "--env SECRET", "--env PATH=/bin", "--entrypoint /bin/sh ghcr.io/me/ci:1 -c make"} {
		if !strings.Contains(create, want) {
			t.Errorf("no %q in: %s", want, create)
		}
	}
	if strings.Contains(create, "s3cret") || !slices.Equal(d.env, []string{"SECRET=s3cret"}) {
		t.Errorf("the variable went elsewhere: %s, %v", create, d.env)
	}
	if d.called("pull")[0] != "--config" {
		t.Errorf("pulled without the login: %v", d.called("pull"))
	}
	if !slices.Equal(d.copied, []string{"workspace/", "workspace/src/a.txt"}) {
		t.Errorf("copied in %v", d.copied)
	}
	gz, err := gzip.NewReader(bytes.NewReader(f.bodies["PUT /up"]))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if !slices.Equal(names, []string{"build/dist/", "build/dist/app"}) {
		t.Errorf("saved %v", names)
	}
	sum := sha256.Sum256(f.bodies["PUT /up"])
	if artifact := said["artifact"].(map[string]any); artifact["sha256"] != hex.EncodeToString(sum[:]) {
		t.Errorf("artifact %v", artifact)
	}
	if d.called("rm") == nil {
		t.Error("its container was left")
	}
}

func TestRunnerSaysWhyAStepFailed(t *testing.T) {
	workspace := func(key string, value any) func(map[string]any) {
		return func(spec map[string]any) { spec["workspace"].(map[string]any)[key] = value }
	}
	for name, c := range map[string]struct {
		docker *fakeDocker
		files  []byte
		change func(map[string]any)
		status string
		says   string
	}{
		"exit code":  {&fakeDocker{exit: "3"}, nil, nil, "failed", ""},
		"no output":  {&fakeDocker{exit: "0"}, nil, workspace("outputs", []string{"missing"}), "failed", "wasn't in /workspace"},
		"checksum":   {&fakeDocker{exit: "0"}, nil, workspace("inputs", []any{map[string]any{"url": "", "sha256": "00"}}), "failed", "/workspace"},
		"unsafe tar": {&fakeDocker{exit: "0"}, packed(t, "../../etc/x"), nil, "failed", ""},
		"timeout": {&fakeDocker{exit: "137", hang: make(chan struct{})}, nil,
			func(spec map[string]any) { spec["timeout_seconds"] = 1 }, "timed_out", "timeout"},
		"a build": {&fakeDocker{exit: "0"}, nil,
			func(spec map[string]any) { spec["service"].(map[string]any)["cap_add"] = []string{"SYS_ADMIN"} }, "failed", "--allow-builds"},
	} {
		t.Run(name, func(t *testing.T) {
			files := c.files
			if files == nil {
				files = packed(t, "a")
			}
			said, _ := oneStep(t, c.docker, files, c.change)
			problem, _ := said["error"].(string)
			if name == "unsafe tar" {
				for _, copied := range c.docker.copied {
					if strings.Contains(copied, "..") {
						t.Fatalf("copied %v", c.docker.copied)
					}
				}
				return
			}
			if said["status"] != c.status || !strings.Contains(problem, c.says) {
				t.Fatalf("reported %v", said)
			}
		})
	}
}

func TestRunnerBuildsWhenAllowed(t *testing.T) {
	d := &fakeDocker{exit: "0"}
	said, _ := oneStep(t, d, packed(t, "a"), func(spec map[string]any) {
		spec["service"].(map[string]any)["cap_add"] = []string{"SYS_ADMIN"}
	}, "--allow-builds")
	if said["status"] != "succeeded" || !strings.Contains(strings.Join(d.called("create"), " "), "--cap-add SYS_ADMIN") {
		t.Fatalf("%v: %v", said, d.called("create"))
	}
}

func TestRunnerStopsWhenItsTokenIsRevoked(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_RUNNER_TOKEN", "cfr_made-up")
	f.json("POST /runners/me/poll", 401, map[string]any{"detail": "This runner's token isn't valid."})
	r := &run{}
	app := &App{
		Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: t.TempDir(),
		Sleep: func(context.Context, time.Duration) error { return nil }, Exec: (&fakeDocker{}).run,
		LookPath: func(string) (string, error) { return "docker", nil },
	}
	if code := app.Run(context.Background(), []string{"runner", "start"}); code == 0 || !strings.Contains(r.err.String(), "isn't valid") {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
}

func TestRunnerNeedsAToken(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_RUNNER_TOKEN", "")
	if r := testApp(t, t.TempDir(), "", "runner", "start"); r.code == 0 || !strings.Contains(r.err.String(), "CARGOFORGE_RUNNER_TOKEN") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestRegistryKeyIsDockersOwn(t *testing.T) {
	for image, want := range map[string]string{
		"alpine:3.20": "https://index.docker.io/v1/", "me/app": "https://index.docker.io/v1/",
		"docker.io/me/app": "https://index.docker.io/v1/", "ghcr.io/me/app:1": "ghcr.io", "localhost:5000/x": "localhost:5000",
	} {
		if got := registryKey(image); got != want {
			t.Errorf("%s: %s", image, got)
		}
	}
}
