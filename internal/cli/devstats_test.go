package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const runningPS = `{"Service":"web","Name":"shop-web-1","State":"running","Publishers":[{"PublishedPort":8080,"Protocol":"tcp"}]}
{"Service":"db","Name":"shop-db-1","State":"running","Publishers":[]}
{"Service":"migrate","Name":"shop-migrate-1","State":"exited","ExitCode":0}
`

func TestDevAttachFollowsARunningAppWithoutStartingIt(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.answers["docker compose ps --format json"] = runningPS
	r := devApp(t, dir, f, "attach")
	if r.code != 0 {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if !f.didRun("docker compose up --watch") || !strings.Contains(r.out.String(), "http://localhost:8080") {
		t.Errorf("ran %q; out %s", f.ran, r.out.String())
	}
	for _, k := range f.ran {
		if strings.Contains(k, "--build") || strings.Contains(k, " stop") {
			t.Errorf("attach ran %q", k)
		}
	}
}

func TestDevAttachWithNothingRunning(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.answers["docker compose ps --format json"] = ""
	r := devApp(t, dir, f, "attach")
	if r.code == 0 || !strings.Contains(r.err.String(), "`cargoforge dev` starts it") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if f.didRun("docker compose up --watch") {
		t.Errorf("ran %q", f.ran)
	}
}

func TestDevStats(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"stats"}, "docker stats shop-web-1 shop-db-1"},
		{[]string{"stats", "--no-stream"}, "docker stats --no-stream shop-web-1 shop-db-1"},
		{[]string{"stats", "web", "--no-stream"}, "docker stats --no-stream shop-web-1"},
	} {
		f := newFakeDocker()
		f.answers["docker compose ps --format json"] = runningPS
		r := devApp(t, dir, f, tc.args...)
		if r.code != 0 || !f.didRun(tc.want) {
			t.Errorf("%v: exit %d, ran %q: %s", tc.args, r.code, f.ran, r.err.String())
		}
	}
	f := newFakeDocker()
	f.answers["docker compose ps --format json"] = runningPS
	if r := devApp(t, dir, f, "stats", "nightly"); r.code == 0 || !strings.Contains(r.err.String(), "isn't running") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDevStatsInTheBuiltinRuntime(t *testing.T) {
	project, cfHome := builtinSetup(t)
	f := builtinEngine(cfHome, "Running")
	f.answers[f.limactl+" shell --workdir PROJECT cargoforge docker compose ps --format json"] = runningPS
	r := builtinApp(t, project, f, "stats", "--engine", "builtin", "--no-stream")
	if want := f.limactl + " shell --workdir PROJECT cargoforge docker stats --no-stream shop-web-1 shop-db-1"; r.code != 0 || !f.didRun(want) {
		t.Errorf("exit %d, ran %q: %s", r.code, f.ran, r.err.String())
	}
}

// builtinApp runs `cargoforge dev ARGS` with the built-in runtime that
// builtinSetup made.
func builtinApp(t *testing.T, dir string, f *fakeEngine, args ...string) *run {
	t.Helper()
	t.Setenv("CARGOFORGE_HOME", "")
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_ENGINE", "")
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir,
		Sleep: func(context.Context, time.Duration) error { return nil }, Exec: f.exec, LookPath: f.lookPath}
	r.code = app.Run(context.Background(), append([]string{"dev"}, args...))
	return r
}

func TestDefaultVMSize(t *testing.T) {
	const gib = 1 << 30
	for _, tc := range []struct {
		mem   uint64
		cores int
		cpus  int
		gib   float64
	}{
		{8 * gib, 8, 4, 2},
		{16 * gib, 4, 2, 2},
		{24 * gib, 12, 4, 3},
		{31513 * 1024 * 1024, 8, 4, 3.5},
		{64 * gib, 2, 1, 4},
		{0, 1, 1, 4},
	} {
		cpus, mem := defaultVMSize(tc.mem, tc.cores)
		if cpus != tc.cpus || mem != tc.gib {
			t.Errorf("defaultVMSize(%d, %d) = %d, %v; want %d, %v", tc.mem, tc.cores, cpus, mem, tc.cpus, tc.gib)
		}
	}
}

func TestParseVMMemory(t *testing.T) {
	for in, want := range map[string]float64{"3": 3, "2.5": 2.5, "3G": 3, "3GiB": 3, "3gb": 3, "3072M": 3, "2048MiB": 2} {
		if got, err := parseVMMemory(in); err != nil || got != want {
			t.Errorf("parseVMMemory(%q) = %v, %v", in, got, err)
		}
	}
	for _, in := range []string{"", "lots", "0.5", "512M", "-2"} {
		if _, err := parseVMMemory(in); err == nil {
			t.Errorf("parseVMMemory(%q) took it", in)
		}
	}
	if got := parseMemTotal("MemTotal:       32269312 kB\nMemFree: 1 kB\n"); got != 32269312*1024 {
		t.Errorf("parseMemTotal = %d", got)
	}
}

func TestDevBuiltinVMSizeFromEnv(t *testing.T) {
	project, cfHome := builtinSetup(t)
	f := builtinEngine(cfHome, "", "Running")
	t.Setenv("CARGOFORGE_VM_MEMORY", "2.5G")
	t.Setenv("CARGOFORGE_VM_CPUS", "1")
	t.Setenv("CARGOFORGE_HOME", "")
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project,
		Sleep: func(context.Context, time.Duration) error { return nil }, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	template, _ := os.ReadFile(filepath.Join(cfHome, "cargoforge.yaml"))
	if !strings.Contains(string(template), "cpus: 1\n") || !strings.Contains(string(template), `memory: "2.5GiB"`) {
		t.Errorf("template: %s", template)
	}
	if !strings.Contains(r.out.String(), "1 CPUs, up to 2.5 GiB") {
		t.Errorf("out: %s", r.out.String())
	}
}

func TestDevRuntimeResize(t *testing.T) {
	_, cfHome := builtinSetup(t)
	f := builtinEngine(cfHome, "Running")
	writeFile(t, filepath.Dir(f.limactl), "limactl", "#!/bin/sh\n")
	r := builtinApp(t, t.TempDir(), f, "runtime", "resize", "--memory", "3", "--cpus", "1")
	if r.code != 0 {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	want := []string{
		f.limactl + " stop cargoforge",
		f.limactl + " --tty=false edit --cpus=1 --memory=3 cargoforge",
		f.limactl + " --tty=false start cargoforge",
	}
	var got []string
	for _, k := range f.ran {
		if !strings.HasSuffix(k, "list --json") {
			got = append(got, k)
		}
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("ran %q", got)
	}
	if r := builtinApp(t, t.TempDir(), f, "runtime", "status", "--memory", "3"); r.code == 0 {
		t.Errorf("--memory without resize was taken")
	}
}

func TestLinkPointsAtDevAttachInADevFolder(t *testing.T) {
	api := newFakeAPI(t)
	signedIn(t, api)
	api.json("GET /projects", 200, []map[string]any{})
	dir := filepath.Join(t.TempDir(), "chron")
	writeFile(t, dir, "docker-compose.yml", devCompose)
	writeFile(t, dir, ".cargoforge/dev/compose.yml", "services: {}\n")
	r := testApp(t, dir, "y\n", "link")
	if r.code == 0 || !strings.Contains(r.out.String(), "cargoforge dev attach") || strings.Contains(r.out.String(), "Create it?") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if api.called("POST /projects") || fileExists(filepath.Join(dir, ".cargoforge", "project.json")) {
		t.Errorf("link created or linked a project")
	}
}
