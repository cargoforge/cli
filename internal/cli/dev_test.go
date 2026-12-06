package cli

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeEngine stands in for the programs `dev` runs. Each answer is keyed by
// the command line with the -f files left out ("docker compose up --watch").
type fakeEngine struct {
	installed map[string]bool
	answers   map[string]string
	failing   map[string]bool
	ran       []string
	// The built-in runtime: limactl's path, the VM status each
	// `limactl list` reports in turn ("" for no VM), and the env it got.
	limactl  string
	statuses []string
	envs     []string
}

func newFakeDocker() *fakeEngine {
	return &fakeEngine{
		installed: map[string]bool{"docker": true},
		answers: map[string]string{
			"docker info --format {{.OperatingSystem}}": "Docker Desktop\n",
			"docker context show":                       "desktop-linux\n",
			"docker compose version":                    "Docker Compose version v2.30.0\n",
			"docker compose up --help":                  "  -w, --watch   Watch source code and rebuild/refresh containers\n",
			"docker compose ps --format json":           `{"Service":"web","Publishers":[{"URL":"0.0.0.0","TargetPort":80,"PublishedPort":8080,"Protocol":"tcp"},{"URL":"::","TargetPort":80,"PublishedPort":8080,"Protocol":"tcp"}]}` + "\n" + `{"Service":"db","Publishers":[]}` + "\n",
		},
		failing: map[string]bool{},
	}
}

func (f *fakeEngine) key(r ExecRequest) string {
	parts := []string{r.Name}
	for i := 0; i < len(r.Args); i++ {
		if r.Args[i] == "-f" {
			i++
			continue
		}
		parts = append(parts, r.Args[i])
		if r.Args[i] == "--workdir" && i+1 < len(r.Args) {
			parts = append(parts, "PROJECT")
			i++
		}
	}
	return strings.Join(parts, " ")
}

func (f *fakeEngine) exec(_ context.Context, r ExecRequest) error {
	k := f.key(r)
	f.ran = append(f.ran, k)
	f.envs = append(f.envs, r.Env...)
	if f.limactl != "" && k == f.limactl+" list --json" && r.Stdout != nil {
		status := ""
		if len(f.statuses) > 0 {
			status, f.statuses = f.statuses[0], f.statuses[1:]
			if len(f.statuses) == 0 {
				f.statuses = []string{status}
			}
		}
		if status != "" {
			_, _ = io.WriteString(r.Stdout, `{"name":"other","status":"Running"}`+"\n"+`{"name":"cargoforge","status":"`+status+`"}`+"\n")
		}
		return nil
	}
	if f.failing[k] {
		return errors.New("exit status 1")
	}
	if out, ok := f.answers[k]; ok && r.Stdout != nil {
		_, _ = io.WriteString(r.Stdout, out)
	}
	return nil
}

func (f *fakeEngine) lookPath(name string) (string, error) {
	if f.installed[name] {
		return "/usr/bin/" + name, nil
	}
	return "", exec.ErrNotFound
}

func (f *fakeEngine) didRun(k string) bool {
	for _, r := range f.ran {
		if r == k {
			return true
		}
	}
	return false
}

func devApp(t *testing.T, dir string, f *fakeEngine, args ...string) *run {
	t.Helper()
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_ENGINE", "")
	t.Setenv("CARGOFORGE_HOME", t.TempDir())
	r := &run{}
	app := &App{
		Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir,
		Sleep:    func(context.Context, time.Duration) error { return nil },
		Exec:     f.exec,
		LookPath: f.lookPath,
	}
	r.code = app.Run(context.Background(), append([]string{"dev"}, args...))
	return r
}

const devCompose = `
services:
  web:
    build: .
    ports: ["8080:80"]
  db:
    image: postgres
  nightly:
    image: backup
    x-cargoforge:
      schedule: "0 3 * * *"
`

func TestDevStartsWatchesAndPrintsAddresses(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	r := devApp(t, dir, f)
	if r.code != 0 {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	want := []string{
		"docker compose up --detach --build --remove-orphans",
		"docker compose ps --format json",
		"docker compose up --watch",
	}
	for _, k := range want {
		if !f.didRun(k) {
			t.Errorf("didn't run %q; ran %q", k, f.ran)
		}
	}
	out := r.out.String()
	for _, s := range []string{
		"Running docker-compose.yml with Docker Desktop.",
		"Scheduled (not started): nightly.",
		"web              http://localhost:8080\n",
		"Watching web: saving a file rebuilds it.",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if strings.Count(out, "http://localhost:8080") != 1 {
		t.Errorf("IPv4 and IPv6 publishers should print once:\n%s", out)
	}
	override, err := os.ReadFile(filepath.Join(dir, ".cargoforge", "dev", "compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(override), "cargoforge-cron") {
		t.Errorf("override:\n%s", override)
	}
	if gi, _ := os.ReadFile(filepath.Join(dir, ".cargoforge", "dev", ".gitignore")); !strings.Contains(string(gi), "*") {
		t.Errorf(".cargoforge/dev isn't git-ignored: %q", gi)
	}
}

func TestDevPassesTheComposeFilesInOrder(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", devCompose)
	writeFile(t, dir, "compose.override.yaml", "services: {}\n")
	var args []string
	f := newFakeDocker()
	app := &App{Out: io.Discard, Err: io.Discard, In: strings.NewReader(""), Dir: dir, LookPath: f.lookPath}
	app.Exec = func(ctx context.Context, r ExecRequest) error {
		if f.key(r) == "docker compose up --detach --build --remove-orphans" {
			args = r.Args
		}
		return f.exec(ctx, r)
	}
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")
	if code := app.Run(context.Background(), []string{"dev", "--detach"}); code != 0 {
		t.Fatalf("exit %d", code)
	}
	var files []string
	for i, a := range args {
		if a == "-f" {
			files = append(files, filepath.Base(args[i+1]))
		}
	}
	// -f turns off Compose's own override discovery, so dev passes the
	// user's override itself, before the generated one.
	if strings.Join(files, ",") != "compose.yaml,compose.override.yaml,compose.yml" {
		t.Errorf("files = %v", files)
	}
}

func TestDevDetachDoesntFollow(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	r := devApp(t, dir, f, "--detach")
	if r.code != 0 || !strings.Contains(r.out.String(), "`cargoforge dev down` stops it") {
		t.Fatalf("exit %d: %s", r.code, r.out.String())
	}
	if f.didRun("docker compose up --watch") || f.didRun("docker compose logs --follow") {
		t.Errorf("--detach followed: %q", f.ran)
	}
}

func TestDevWithoutWatchFollowsLogsThenStops(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	r := devApp(t, dir, f, "--no-watch")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if !f.didRun("docker compose logs --follow") || !f.didRun("docker compose stop") || f.didRun("docker compose up --watch") {
		t.Errorf("ran %q", f.ran)
	}
}

func TestDevSaysWhenComposeCantWatch(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.answers["docker compose up --help"] = "  -d, --detach\n"
	r := devApp(t, dir, f)
	if !strings.Contains(r.out.String(), "can't watch files") || !f.didRun("docker compose logs --follow") {
		t.Errorf("out %q, ran %q", r.out.String(), f.ran)
	}
}

func TestDevFindsPodmanWhenDockerIsStopped(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.installed["podman"] = true
	f.failing["docker info --format {{.OperatingSystem}}"] = true
	f.answers["podman compose up --help"] = "--watch"
	r := devApp(t, dir, f, "--detach")
	if r.code != 0 || !strings.Contains(r.out.String(), "with Podman.") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if !f.didRun("podman compose up --detach --build --remove-orphans") {
		t.Errorf("ran %q", f.ran)
	}
}

func TestDevExplainsAStoppedEngine(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.failing["docker info --format {{.OperatingSystem}}"] = true
	r := devApp(t, dir, f)
	if r.code == 0 || !strings.Contains(r.err.String(), "Docker is installed but not running") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDevExplainsNoEngine(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.installed = map[string]bool{}
	r := devApp(t, dir, f)
	if r.code == 0 || !strings.Contains(r.err.String(), "No container engine found") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDevFallsBackToStandaloneCompose(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.installed["docker-compose"] = true
	f.failing["docker compose version"] = true
	r := devApp(t, dir, f, "--detach")
	if r.code != 0 || !f.didRun("docker-compose up --detach --build --remove-orphans") {
		t.Errorf("exit %d, ran %q", r.code, f.ran)
	}
}

func TestDevDownAndCron(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	if r := devApp(t, dir, f, "down", "--volumes"); r.code != 0 {
		t.Fatalf("down: %s", r.err.String())
	}
	if r := devApp(t, dir, f, "cron", "nightly"); r.code != 0 {
		t.Fatalf("cron: %s", r.err.String())
	}
	for _, k := range []string{
		"docker compose down --remove-orphans --volumes",
		"docker compose --profile cargoforge-cron run --rm nightly",
	} {
		if !f.didRun(k) {
			t.Errorf("didn't run %q; ran %q", k, f.ran)
		}
	}
	r := devApp(t, dir, f, "cron", "web")
	if r.code == 0 || !strings.Contains(r.err.String(), "these are: nightly") {
		t.Errorf("cron web: exit %d %s", r.code, r.err.String())
	}
}

func TestDevConfigPrintsTheOverrideWithoutAnEngine(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	f := newFakeDocker()
	f.installed = map[string]bool{}
	r := devApp(t, dir, f, "config")
	if r.code != 0 || !strings.Contains(r.out.String(), "action: rebuild") || len(f.ran) != 0 {
		t.Errorf("exit %d, ran %q:\n%s", r.code, f.ran, r.out.String())
	}
}

func TestDevWritesAnEnvTemplateForTheLinkedProject(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	linked(t, dir)
	api := newFakeAPI(t)
	signedIn(t, api)
	api.json("GET /projects/"+projectID+"/env-vars", 200, []map[string]any{{"key": "DATABASE_URL"}, {"key": "STRIPE_KEY"}})
	f := newFakeDocker()

	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir, Exec: f.exec, LookPath: f.lookPath}
	t.Setenv("CARGOFORGE_ENGINE", "")
	if code := app.Run(context.Background(), []string{"dev", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	envPath := filepath.Join(dir, ".cargoforge", "dev", "env")
	env, err := os.ReadFile(envPath)
	if err != nil || !strings.Contains(string(env), "# DATABASE_URL=\n# STRIPE_KEY=\n") {
		t.Fatalf("env template: %q %v", env, err)
	}
	if !strings.Contains(r.out.String(), "Fill in their values in .cargoforge/dev/env") {
		t.Errorf("out: %s", r.out.String())
	}
	override, _ := os.ReadFile(filepath.Join(dir, ".cargoforge", "dev", "compose.yml"))
	if bytes.Contains(override, []byte("env_file")) {
		t.Errorf("an env file with nothing filled in shouldn't be used:\n%s", override)
	}

	// Filled in partly: it's used, and dev says what's missing.
	writeFile(t, dir, ".cargoforge/dev/env", "DATABASE_URL=postgres://localhost/shop\n# STRIPE_KEY=\n")
	r.out.Reset()
	if code := app.Run(context.Background(), []string{"dev", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	if !strings.Contains(r.out.String(), "Not set in .cargoforge/dev/env: STRIPE_KEY.") {
		t.Errorf("out: %s", r.out.String())
	}
	override, _ = os.ReadFile(filepath.Join(dir, ".cargoforge", "dev", "compose.yml"))
	if !bytes.Contains(override, []byte(envPath)) {
		t.Errorf("override lacks the env file:\n%s", override)
	}
}

func TestParsePSReadsAJSONArray(t *testing.T) {
	got := parsePS(`[{"Service":"api","Publishers":[{"PublishedPort":3000,"Protocol":"tcp"},{"PublishedPort":5353,"Protocol":"udp"},{"PublishedPort":0,"Protocol":"tcp"}]}]`)
	if len(got) != 1 || got[0] != [2]string{"api", "http://localhost:3000"} {
		t.Errorf("got %v", got)
	}
}

const initCompose = `
services:
  data-init:
    build: .
    restart: "no"
  migrate:
    image: app
    depends_on:
      data-init:
        condition: service_completed_successfully
  web-api:
    image: app
  api:
    image: app
`

func TestDevLogs(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", initCompose)
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"logs"}, "docker compose logs"},
		{[]string{"logs", "migrate"}, "docker compose logs migrate"},
		{[]string{"logs", "migrate", "-f"}, "docker compose logs --follow migrate"},
		{[]string{"logs", "-f", "--tail", "50", "migrate", "api"}, "docker compose logs --follow --tail 50 migrate api"},
		{[]string{"logs", "chron-migrate-1", "--tail=5"}, "docker compose logs --tail 5 migrate"},
		{[]string{"logs", "chron-web-api-1"}, "docker compose logs web-api"},
		{[]string{"logs", "chron_data-init_1"}, "docker compose logs data-init"},
		{[]string{"ps"}, "docker compose ps --all"},
	} {
		f := newFakeDocker()
		r := devApp(t, dir, f, c.args...)
		if r.code != 0 || !f.didRun(c.want) {
			t.Errorf("dev %v: exit %d %s; ran %q, want %q", c.args, r.code, r.err.String(), f.ran, c.want)
		}
	}
	r := devApp(t, dir, newFakeDocker(), "logs", "nope")
	if r.code == 0 || !strings.Contains(r.err.String(), `no service "nope"`) {
		t.Errorf("unknown service: exit %d %s", r.code, r.err.String())
	}
}

func TestDevUpShowsTheFailedServicesLogs(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", initCompose)
	f := newFakeDocker()
	f.failing["docker compose up --detach --build --remove-orphans"] = true
	f.answers["docker compose ps --all --format json"] = `{"Service":"data-init","Name":"chron-data-init-1","State":"exited","ExitCode":1}` + "\n" +
		`{"Service":"migrate","Name":"chron-migrate-1","State":"created","ExitCode":0}` + "\n"
	f.answers["docker compose logs --no-color --no-log-prefix --tail 300 data-init"] = "Traceback (most recent call last):\nPermissionError: [Errno 13] /data\n"
	r := devApp(t, dir, f)
	if r.code == 0 {
		t.Fatal("up failed, so dev should fail")
	}
	out := r.out.String()
	for _, s := range []string{
		"data-init exited with code 1. Its last lines:\n",
		"  PermissionError: [Errno 13] /data\n",
		"`cargoforge dev logs data-init`",
	} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}
	if strings.Contains(out, "migrate exited") {
		t.Errorf("migrate never started; nothing to show:\n%s", out)
	}
}

func TestInterspersed(t *testing.T) {
	got := interspersed([]string{"web", "--tail", "5", "-x", "api", "--", "-odd"}, map[string]bool{"tail": true})
	if strings.Join(got, " ") != "--tail 5 -x web api -odd" {
		t.Errorf("got %q", got)
	}
}

func TestDevShellExecRestartBuild(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", initCompose)
	running := `{"Service":"api","State":"running","ExitCode":0}` + "\n" + `{"Service":"migrate","State":"exited","ExitCode":0}` + "\n"
	sh := "sh -c if command -v bash >/dev/null 2>&1; then exec bash; else exec sh; fi"
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"shell", "api"}, "docker compose exec -T api " + sh},
		{[]string{"shell", "api", "--root"}, "docker compose exec -T --user root api " + sh},
		{[]string{"shell", "chron-api-1"}, "docker compose exec -T api " + sh},
		{[]string{"exec", "api", "alembic", "upgrade", "head"}, "docker compose exec -T api alembic upgrade head"},
		{[]string{"exec", "api", "--", "ls", "-la"}, "docker compose exec -T api ls -la"},
		{[]string{"exec", "--new", "api", "true"}, "docker compose run --rm --no-deps -T api true"},
		{[]string{"exec", "migrate", "alembic", "current"}, "docker compose run --rm --no-deps -T migrate alembic current"},
		{[]string{"restart"}, "docker compose restart"},
		{[]string{"restart", "api", "migrate"}, "docker compose restart api migrate"},
		{[]string{"build"}, "docker compose up --detach --build"},
		{[]string{"build", "data-init"}, "docker compose up --detach --build --no-deps data-init"},
	} {
		f := newFakeDocker()
		f.answers["docker compose ps --all --format json"] = running
		r := devApp(t, dir, f, c.args...)
		if r.code != 0 || !f.didRun(c.want) {
			t.Errorf("dev %v: exit %d %s; ran %q, want %q", c.args, r.code, r.err.String(), f.ran, c.want)
		}
	}
	for _, args := range [][]string{{"shell"}, {"exec", "api"}, {"exec", "nope", "ls"}, {"env"}, {"env", "push"}} {
		if r := devApp(t, dir, newFakeDocker(), args...); r.code == 0 {
			t.Errorf("dev %v should fail", args)
		}
	}
}

func TestDevEnvPull(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", devCompose)
	linked(t, dir)
	api := newFakeAPI(t)
	signedIn(t, api)
	api.json("GET /projects/"+projectID+"/env-vars", 200, []map[string]any{{"key": "DATABASE_URL"}, {"key": "STRIPE_KEY"}, {"key": "NEW_ONE"}})
	writeFile(t, dir, ".cargoforge/dev/env", "DATABASE_URL=postgres://x\n# STRIPE_KEY=\n")
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir}
	if code := app.Run(context.Background(), []string{"dev", "env", "pull"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
	got, _ := os.ReadFile(filepath.Join(dir, ".cargoforge", "dev", "env"))
	if string(got) != "DATABASE_URL=postgres://x\n# STRIPE_KEY=\n# NEW_ONE=\n" {
		t.Errorf("env = %q", got)
	}
	out := r.out.String()
	if !strings.Contains(out, "Added NEW_ONE to ./.cargoforge/dev/env.") || !strings.Contains(out, "Still without a value: STRIPE_KEY, NEW_ONE.") {
		t.Errorf("out: %s", out)
	}
	r.out.Reset()
	_ = app.Run(context.Background(), []string{"dev", "env", "pull"})
	if !strings.Contains(r.out.String(), "already names all 3") {
		t.Errorf("second pull: %s", r.out.String())
	}
}

func TestTailWithError(t *testing.T) {
	var b strings.Builder
	b.WriteString("INFO starting\nTraceback (most recent call last):\n  File \"x.py\"\n")
	b.WriteString("sqlalchemy.exc.OperationalError: (sqlite3.OperationalError) database is locked\n[SQL: \n")
	for i := 0; i < 40; i++ {
		b.WriteString("    col TEXT,\n")
	}
	b.WriteString(")]\n(Background on this error at: https://sqlalche.me/e/21/e3q8)\n")
	lines, earlier := tailWithError(b.String(), 30)
	if len(lines) != 30 || earlier != "sqlalchemy.exc.OperationalError: (sqlite3.OperationalError) database is locked" {
		t.Errorf("earlier %q, %d lines", earlier, len(lines))
	}
	// The error is in the tail already: nothing added.
	if _, earlier := tailWithError("a\nb\nPermissionError: [Errno 13] /data\n", 2); earlier != "" {
		t.Errorf("earlier %q", earlier)
	}
	// Short logs come back whole.
	if lines, _ := tailWithError("a\nb\n", 30); len(lines) != 2 {
		t.Errorf("lines %q", lines)
	}
}
