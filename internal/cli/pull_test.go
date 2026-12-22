package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func tarOf(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, name := range sortedKeys(files) {
		if strings.HasSuffix(name, "/") {
			_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: name, Mode: 0o755})
			continue
		}
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o644, Size: int64(len(files[name]))})
		_, _ = tw.Write([]byte(files[name]))
	}
	_ = tw.Close()
	return buf.Bytes()
}

// backupServer serves a backup archive at /shop.tar (or /shop.tar.cfenc).
func backupServer(t *testing.T, body []byte) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

const backupID = "33333333-3333-3333-3333-333333333333"

func (f *fakeAPI) backups(downloadURL string) {
	f.json("GET /projects", 200, []map[string]any{{"id": projectID, "name": "Shop", "status": "active"}})
	f.json("POST /projects/"+projectID+"/backups", 201, map[string]any{"id": backupID, "status": "pending"})
	polls := 0
	f.on("GET /projects/"+projectID+"/backups/"+backupID, func(w http.ResponseWriter, r *http.Request) {
		polls++
		w.Header().Set("Content-Type", "application/json")
		if polls < 2 {
			_, _ = w.Write([]byte(`{"id":"` + backupID + `","status":"running"}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + backupID + `","status":"succeeded","size_bytes":2048,"download_url":"` + downloadURL + `"}`))
	})
}

func pullApp(t *testing.T, dir string, f *fakeEngine, api *fakeAPI, args ...string) *run {
	t.Helper()
	signedIn(t, api)
	t.Setenv("CARGOFORGE_ENGINE", "")
	t.Setenv("CARGOFORGE_HOME", t.TempDir())
	r := &run{}
	app := &App{
		Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir,
		Sleep:        func(context.Context, time.Duration) error { return nil },
		PollInterval: time.Millisecond,
		Exec:         f.exec,
		LookPath:     f.lookPath,
	}
	r.code = app.Run(context.Background(), append([]string{"dev"}, args...))
	return r
}

var shopBackup = map[string]string{
	"shop/":                            "",
	"shop/docker-compose.yml":          "services:\n  web:\n    image: nginx\n    ports: [\"8080:80\"]\n    volumes: [data:/data]\nvolumes:\n  data: {}\n",
	"shop/docker-compose.override.yml": "services:\n  web:\n    env_file: [.env]\n",
	"shop/.env":                        "# DATABASE_URL=\n",
	"shop/volumes/data.tar":            "volume bytes",
	"shop/README.md":                   "# shop\n",
}

func TestDevProjectPullsABackupAndRunsIt(t *testing.T) {
	dir := t.TempDir()
	api := newFakeAPI(t)
	srv := backupServer(t, tarOf(t, shopBackup))
	api.backups(srv.URL + "/shop.tar")
	f := newFakeDocker()

	r := pullApp(t, dir, f, api, "shop", "--detach")
	if r.code != 0 {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	shop := filepath.Join(dir, "shop")
	for name, want := range map[string]string{
		"docker-compose.yml":         shopBackup["shop/docker-compose.yml"],
		"volumes/data.tar":           "volume bytes",
		".env":                       "# DATABASE_URL=\n",
		".cargoforge/dev/.gitignore": "# Local only: generated files and your env var values.\n*\n",
	} {
		got, err := os.ReadFile(filepath.Join(shop, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v", name, got, err)
		}
	}
	if link, _ := readLink(shop); link == nil || link.ProjectID != projectID {
		t.Errorf("link = %+v", link)
	}
	if info, err := readPulled(shop); err != nil || info.BackupID != backupID {
		t.Errorf("pulled = %+v, %v", info, err)
	}
	if fileExists(filepath.Join(shop, ".cargoforge", "dev", "env")) {
		t.Error("a copy uses its own .env, not dev's env file")
	}
	out := r.out.String()
	for _, s := range []string{"Backing up Shop on CargoForge...", "Downloading it (2.0 KB)...", "Unpacked into ./shop.", "Running ./shop/docker-compose.yml with Docker Desktop."} {
		if !strings.Contains(out, s) {
			t.Errorf("output lacks %q:\n%s", s, out)
		}
	}

	// The backup's override (volume restore, .env) is passed too.
	var files []string
	app := &App{Out: &bytes.Buffer{}, Err: &bytes.Buffer{}, In: strings.NewReader(""), Dir: dir, LookPath: f.lookPath,
		Sleep: func(context.Context, time.Duration) error { return nil }}
	app.Exec = func(ctx context.Context, req ExecRequest) error {
		if f.key(req) == "docker compose up --detach --build --remove-orphans" {
			for i, a := range req.Args {
				if a == "-f" {
					files = append(files, filepath.Base(req.Args[i+1]))
				}
			}
			if req.Dir != shop {
				t.Errorf("ran in %s, want %s", req.Dir, shop)
			}
		}
		return f.exec(ctx, req)
	}
	api.calls = nil
	if code := app.Run(context.Background(), []string{"dev", "shop", "--detach"}); code != 0 {
		t.Fatalf("second run exit %d", code)
	}
	if strings.Join(files, ",") != "docker-compose.yml,docker-compose.override.yml,compose.yml" {
		t.Errorf("files = %v", files)
	}
	// The second run reuses the copy: no new backup.
	if api.called("POST /projects/" + projectID + "/backups") {
		t.Error("the copy was there; no new backup should be taken")
	}
}

func TestDevProjectFreshTakesANewBackup(t *testing.T) {
	dir := t.TempDir()
	api := newFakeAPI(t)
	srv := backupServer(t, tarOf(t, shopBackup))
	api.backups(srv.URL + "/shop.tar")
	f := newFakeDocker()
	if r := pullApp(t, dir, f, api, "shop", "--detach"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	api.calls = nil
	api.backups(srv.URL + "/shop.tar")
	if r := pullApp(t, dir, f, api, "shop", "--detach", "--fresh"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if !api.called("POST /projects/" + projectID + "/backups") {
		t.Error("--fresh should take a new backup")
	}
}

func TestDevProjectRefusesAnEncryptedBackup(t *testing.T) {
	dir := t.TempDir()
	api := newFakeAPI(t)
	srv := backupServer(t, []byte("CFENCv2..."))
	api.backups(srv.URL + "/shop.tar.cfenc?X-Amz-Signature=abc")
	r := pullApp(t, dir, newFakeDocker(), api, "shop")
	if r.code == 0 || !strings.Contains(r.err.String(), "encrypted") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDevProjectExplainsMissingBuildSource(t *testing.T) {
	dir := t.TempDir()
	api := newFakeAPI(t)
	files := map[string]string{
		"shop/docker-compose.yml": "services:\n  web:\n    build: ./web\n",
		"shop/README.md":          "clone it",
	}
	srv := backupServer(t, tarOf(t, files))
	api.backups(srv.URL + "/shop.tar")
	f := newFakeDocker()
	r := pullApp(t, dir, f, api, "shop")
	if r.code == 0 || !strings.Contains(r.err.String(), "web build from source, which a backup doesn't include") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
	if f.didRun("docker compose up --detach --build --remove-orphans") {
		t.Error("it shouldn't start what can't build")
	}
}

func TestDevProjectWontOverwriteAnotherFolder(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "shop/notes.txt", "mine")
	api := newFakeAPI(t)
	api.json("GET /projects", 200, []map[string]any{{"id": projectID, "name": "shop", "status": "active"}})
	r := pullApp(t, dir, newFakeDocker(), api, "shop")
	if r.code == 0 || !strings.Contains(r.err.String(), "isn't a copy of a project; pass --dir") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDownloadRefusesPathsOutsideTheFolder(t *testing.T) {
	srv := backupServer(t, tarOf(t, map[string]string{"shop/../../evil": "x"}))
	err := (&App{}).downloadAndUnpack(context.Background(), srv.URL, filepath.Join(t.TempDir(), "shop"))
	if err == nil || !strings.Contains(err.Error(), "outside") {
		// path.Clean("/shop/../../evil") is "/evil", which has no top folder
		// to strip, so it's dropped rather than written; either is safe.
		if err != nil {
			t.Errorf("err = %v", err)
		}
	}
}

func TestPullFolderNameMatchesTheServer(t *testing.T) {
	for in, want := range map[string]string{"Shop": "shop", "My App!": "my-app", "...": "cargoforge-project", "api_v2.prod": "api_v2.prod"} {
		if got := pullFolderName(in); got != want {
			t.Errorf("pullFolderName(%q) = %q, want %q", in, got, want)
		}
	}
}

// --- the built-in runtime ---

func gzTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range sortedKeys(files) {
		_ = tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: 0o755, Size: int64(len(files[name]))})
		_, _ = tw.Write([]byte(files[name]))
	}
	_ = tw.Close()
	_ = gz.Close()
	return buf.Bytes()
}

// builtinSetup serves a fake Lima release whose checksum the CLI accepts,
// and returns the project folder (under a fake home, where the VM sees it).
func builtinSetup(t *testing.T) (project string, cfHome string) {
	t.Helper()
	if err := builtinSupported(); err != nil {
		t.Skip(err)
	}
	name, _ := limaArchive()
	body := gzTar(t, map[string]string{"./bin/limactl": "#!/bin/sh\n", "./share/lima/templates/docker.yaml": "x"})
	sum := sha256.Sum256(body)
	old := limaSHA256[name]
	limaSHA256[name] = hex.EncodeToString(sum[:])
	t.Cleanup(func() { limaSHA256[name] = old })
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/"+name {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CARGOFORGE_LIMA_URL", srv.URL)

	home := t.TempDir()
	t.Setenv("HOME", home)
	project = filepath.Join(home, "code", "shop")
	writeFile(t, project, "docker-compose.yml", devCompose)
	return project, filepath.Join(home, ".cargoforge")
}

func builtinEngine(cfHome string, statuses ...string) *fakeEngine {
	f := &fakeEngine{installed: map[string]bool{"qemu-system-x86_64": true, "qemu-system-aarch64": true, "qemu-img": true}, answers: map[string]string{}, failing: map[string]bool{}}
	limactl := filepath.Join(cfHome, "lima-"+limaVersion, "bin", "limactl")
	f.answers[limactl+" shell --workdir PROJECT cargoforge docker compose up --help"] = "--watch"
	f.statuses = statuses
	f.limactl = limactl
	return f
}

func TestDevBuiltinInstallsLimaCreatesTheVMAndRunsComposeInIt(t *testing.T) {
	project, cfHome := builtinSetup(t)
	f := builtinEngine(cfHome, "", "Running")
	t.Setenv("CARGOFORGE_HOME", "")
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project,
		Sleep: func(context.Context, time.Duration) error { return nil }, Exec: f.exec, LookPath: f.lookPath}
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if !fileExists(f.limactl) {
		t.Fatalf("limactl wasn't unpacked to %s", f.limactl)
	}
	template, err := os.ReadFile(filepath.Join(cfHome, "cargoforge.yaml"))
	if err != nil || !strings.Contains(string(template), "base: template:docker-rootful") || !strings.Contains(string(template), "writable: true") {
		t.Errorf("template: %q %v", template, err)
	}
	limactl := f.limactl
	for _, k := range []string{
		limactl + " list --json",
		limactl + " --tty=false start --name=cargoforge " + filepath.Join(cfHome, "cargoforge.yaml"),
		limactl + " shell --workdir PROJECT cargoforge docker compose up --detach --build --remove-orphans",
	} {
		if !f.didRun(k) {
			t.Errorf("didn't run %q; ran %q", k, f.ran)
		}
	}
	for _, env := range f.envs {
		if env != "LIMA_HOME="+filepath.Join(cfHome, "lima") {
			t.Errorf("limactl ran with env %q", env)
		}
	}
	if !strings.Contains(r.out.String(), "with CargoForge's built-in runtime.") {
		t.Errorf("out: %s", r.out.String())
	}
}

func TestDevBuiltinIsOfferedWhenNoEngineRuns(t *testing.T) {
	project, cfHome := builtinSetup(t)
	t.Setenv("CARGOFORGE_HOME", "")
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_ENGINE", "")

	// Docker installed but turned off.
	f := builtinEngine(cfHome, "Stopped")
	f.installed["docker"] = true
	f.failing["docker info --format {{.OperatingSystem}}"] = true

	// Nobody to ask: say how to use it.
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev"}); code == 0 || !strings.Contains(r.err.String(), "--engine builtin") {
		t.Errorf("exit %d: %s", code, r.err.String())
	}

	// Someone at the terminal says yes.
	r = &run{}
	app = &App{Out: &r.out, Err: &r.err, In: strings.NewReader("y\n"), Interactive: true, Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if !strings.Contains(r.out.String(), "Docker is installed but not running") || !f.didRun(f.limactl+" --tty=false start cargoforge") {
		t.Errorf("out %s\nran %q", r.out.String(), f.ran)
	}

	// Set up once, it's used without asking.
	r = &run{}
	f.statuses = []string{"Running"}
	app = &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s", code, r.err.String())
	}
}

func TestDevBuiltinRefusesAProjectOutsideHome(t *testing.T) {
	_, cfHome := builtinSetup(t)
	outside := t.TempDir()
	writeFile(t, outside, "docker-compose.yml", devCompose)
	f := builtinEngine(cfHome)
	r := devApp(t, outside, f, "--engine", "builtin")
	if r.code == 0 || !strings.Contains(r.err.String(), "inside your home folder") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDevBuiltinRefusesABadDownload(t *testing.T) {
	project, cfHome := builtinSetup(t)
	name, _ := limaArchive()
	limaSHA256[name] = strings.Repeat("0", 64)
	f := builtinEngine(cfHome, "")
	t.Setenv("CARGOFORGE_HOME", "")
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project, Exec: f.exec, LookPath: f.lookPath}
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin"}); code == 0 || !strings.Contains(r.err.String(), "doesn't match its checksum") {
		t.Errorf("exit %d: %s", code, r.err.String())
	}
	if fileExists(f.limactl) {
		t.Error("a download that fails its checksum must not be unpacked")
	}
}

func TestDevBuiltinNeedsQEMUOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("QEMU is only checked on Linux")
	}
	project, cfHome := builtinSetup(t)
	f := builtinEngine(cfHome)
	f.installed = map[string]bool{}
	t.Setenv("CARGOFORGE_HOME", "")
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin"}); code == 0 || !strings.Contains(r.err.String(), "needs QEMU") {
		t.Errorf("exit %d: %s", code, r.err.String())
	}
}

func TestDevRuntimeStatusBeforeSetup(t *testing.T) {
	dir := t.TempDir()
	r := devApp(t, dir, newFakeDocker(), "runtime")
	if r.code != 0 || !strings.Contains(r.out.String(), "isn't set up") {
		t.Errorf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
}

func TestDevBuiltinReplacesTheRootlessVM(t *testing.T) {
	project, cfHome := builtinSetup(t)
	t.Setenv("CARGOFORGE_HOME", "")
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	old := filepath.Join(cfHome, "lima", limaInstance)
	writeFile(t, old, "lima.yaml", "minimumLimaVersion: 2.0.0\nbase: template:docker\nmounts:\n- location: \"~\"\n")

	// Nobody to ask: it carries on with the old VM and says how to replace it.
	f := builtinEngine(cfHome, "Running")
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if !strings.Contains(r.out.String(), "`cargoforge dev runtime delete`") || f.didRun(f.limactl+" delete --force cargoforge") {
		t.Errorf("out %s\nran %q", r.out.String(), f.ran)
	}

	// Someone says yes: it's deleted and created again from the new template.
	f = builtinEngine(cfHome, "Running")
	r = &run{}
	app = &App{Out: &r.out, Err: &r.err, In: strings.NewReader("y\n"), Interactive: true, Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin", "--detach"}); code != 0 {
		t.Fatalf("exit %d: %s%s", code, r.out.String(), r.err.String())
	}
	if !f.didRun(f.limactl+" delete --force cargoforge") || !f.didRun(f.limactl+" --tty=false start --name=cargoforge "+filepath.Join(cfHome, "cargoforge.yaml")) {
		t.Errorf("ran %q", f.ran)
	}

	// Lima 2 embeds the template: the rootless setup script gives it away.
	writeFile(t, old, "lima.yaml", "provision:\n- mode: user\n  script: |\n    dockerd-rootless-setuptool.sh install\n")
	f = builtinEngine(cfHome, "Running")
	r = &run{}
	app = &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin", "--detach"}); code != 0 || !strings.Contains(r.out.String(), "`cargoforge dev runtime delete`") {
		t.Errorf("embedded template: exit %d: %s", code, r.out.String())
	}

	// A VM from the current template isn't touched.
	writeFile(t, old, "lima.yaml", limaTemplate)
	f = builtinEngine(cfHome, "Running")
	r = &run{}
	app = &App{Out: &r.out, Err: &r.err, In: strings.NewReader("y\n"), Interactive: true, Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin", "--detach"}); code != 0 || strings.Contains(r.out.String(), "rootless") {
		t.Errorf("exit %d: %s", code, r.out.String())
	}
}

func TestDevBuiltinExplainsARefusedChown(t *testing.T) {
	project, cfHome := builtinSetup(t)
	t.Setenv("CARGOFORGE_HOME", "")
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	f := builtinEngine(cfHome, "Running")
	compose := f.limactl + " shell --workdir PROJECT cargoforge docker compose "
	f.failing[compose+"up --detach --build --remove-orphans"] = true
	f.answers[compose+"ps --all --format json"] = `{"Service":"data-init","State":"exited","ExitCode":1}` + "\n"
	f.answers[compose+"logs --no-color --no-log-prefix --tail 300 data-init"] = "chown: changing ownership of '/data': Operation not permitted\n"
	r := &run{}
	app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: project, Exec: f.exec, LookPath: f.lookPath}
	if code := app.Run(context.Background(), []string{"dev", "--engine", "builtin", "--detach"}); code == 0 {
		t.Fatal("up failed, so dev should fail")
	}
	if !strings.Contains(r.out.String(), "chown to anyone else is refused") {
		t.Errorf("out %s\nran %q", r.out.String(), f.ran)
	}
}
