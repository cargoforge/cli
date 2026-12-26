package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/cargoforge/cli/internal/version"
)

const webCompose = "services:\n  web:\n    image: nginx\n    ports: [\"80\"]\n"

// --- validate -----------------------------------------------------------------

func TestValidatePrintsNoticesAndChanges(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": true, "errors": []string{}, "notices": []string{"web: port 80 gets a public address"},
		"changes": map[string]any{"against_version": 3, "services_added": []string{"web"}, "services_removed": []string{"old"}},
	})

	r := testApp(t, dir, "", "validate")

	out := r.out.String()
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	for _, want := range []string{"Note: web: port 80", "Adds: web", "Removes: old", "Valid: `cargoforge up` would deploy it to shop."} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if got := f.body("POST /projects/" + projectID + "/deployments/validate")["compose_yaml"]; got != webCompose {
		t.Errorf("compose_yaml = %v", got)
	}
}

func TestValidateFailsOnErrors(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": false, "errors": []string{"web: privileged isn't allowed"},
	})

	r := testApp(t, dir, "", "validate")
	if r.code != 1 || !strings.Contains(r.out.String(), "Error: web: privileged") || !strings.Contains(r.err.String(), "wouldn't deploy to shop") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "validate", "--json")
	var got map[string]any
	if r.code != 1 || json.Unmarshal(r.out.Bytes(), &got) != nil || got["valid"] != false || r.err.Len() != 0 {
		t.Errorf("--json: exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}

func TestValidatePrintsEveryProblemWithItsPath(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid":  false,
		"errors": []string{"Service 'web' has an invalid 'ports'.", "Service 'db': image 'postgress:16' can't be pulled"},
		"problems": []map[string]any{
			{"path": "services.web.ports", "code": "invalid_value", "message": "Service 'web' has an invalid 'ports'."},
			{"path": "services.db.image", "code": "image_not_found", "message": "Service 'db': image 'postgress:16' can't be pulled"},
			{"path": nil, "code": "container_quota", "message": "Too many containers."},
		},
	})

	r := testApp(t, dir, "", "validate")
	out := r.out.String()
	for _, want := range []string{
		"Error at services.web.ports (invalid_value): Service 'web' has an invalid 'ports'.",
		"Error at services.db.image (image_not_found):",
		"Error (container_quota): Too many containers.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q", want, out)
		}
	}
	if strings.Count(out, "Error") != 3 || r.code != 1 {
		t.Errorf("exit %d, out %q", r.code, out)
	}

	r = testApp(t, dir, "", "validate", "--json")
	var got struct {
		Problems []map[string]any `json:"problems"`
	}
	if json.Unmarshal(r.out.Bytes(), &got) != nil || len(got.Problems) != 3 || got.Problems[1]["code"] != "image_not_found" {
		t.Errorf("--json kept %q", r.out.String())
	}
}

func TestValidatePrintsTheEstimate(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": true, "errors": []string{}, "notices": []string{}, "problems": []any{},
		"estimate": map[string]any{
			"currency": "USD", "cpu_cores": 0.5, "memory_mb": 512, "storage_gb": 0.125,
			"per_hour_cents": 0.3409, "per_month_cents": 249,
			"per_month_breakdown_cents": map[string]any{"cpu": 100, "memory": 149, "storage": 1},
			"note":                      "At list prices, awake all month.",
		},
	})

	r := testApp(t, dir, "", "validate")
	if want := "Costs about $2.49 a month awake all month ($0.0034 an hour). At list prices"; r.code != 0 || !strings.Contains(r.out.String(), want) {
		t.Errorf("exit %d, out %q", r.code, r.out.String())
	}
}

// --- deployments and rollback -------------------------------------------------

func (f *fakeAPI) history() {
	two := 2
	f.json("GET /projects/"+projectID+"/deployments", 200, []map[string]any{
		{"id": "d5", "version": 5, "desired_state": "running", "actual_state": "running", "can_roll_back": false, "rollback_of_version": two},
		{"id": "d4", "version": 4, "desired_state": "stopped", "actual_state": "stopped", "can_roll_back": false},
		{"id": "d3", "version": 3, "desired_state": "stopped", "actual_state": "stopped", "can_roll_back": true},
		{"id": "d1", "version": 1, "desired_state": "deleted", "actual_state": "stopped", "can_roll_back": true},
	})
}

func TestDeploymentsMarksTheCurrentVersion(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.history()

	r := testApp(t, dir, "", "deployments")
	out := r.out.String()
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	lines := strings.Split(out, "\n")
	if !strings.HasPrefix(lines[0], "* v5") || !strings.Contains(lines[0], "(rollback to v2)") || !strings.HasPrefix(lines[1], "  v4") {
		t.Errorf("out %q", out)
	}
	if strings.Contains(out, "v1 ") {
		t.Errorf("a deleted version is listed: %q", out)
	}

	r = testApp(t, dir, "", "deployments", "--json", "-n", "1")
	var list []map[string]any
	if err := json.Unmarshal(r.out.Bytes(), &list); err != nil || len(list) != 1 || list[0]["version"] != float64(5) {
		t.Errorf("--json: %v %q", err, r.out.String())
	}
}

func TestRollbackPicksTheNewestEarlierVersionThatCanComeBack(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.history()
	var key string
	f.on("POST /projects/"+projectID+"/deployments/d3/rollback", func(w http.ResponseWriter, r *http.Request) {
		key = r.Header.Get("Idempotency-Key")
		_ = json.NewEncoder(w).Encode(map[string]any{"id": deploymentID, "version": 6})
	})
	f.deployment("starting", "running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "rollback")

	if r.code != 0 || !strings.Contains(r.out.String(), "Rolling shop back to v3, as version 6.") || !strings.Contains(r.out.String(), "Deployed.") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if !strings.HasPrefix(key, "cli-rollback-") {
		t.Errorf("Idempotency-Key = %q", key)
	}
}

func TestRollbackToAGivenVersion(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.history()
	f.json("POST /projects/"+projectID+"/deployments/d4/rollback", 200, map[string]any{"id": "d6", "version": 6})

	if r := testApp(t, dir, "", "rollback", "v4", "--detach"); r.code != 0 || !strings.Contains(r.out.String(), "back to v4") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if r := testApp(t, dir, "", "rollback", "5"); r.code != 1 || !strings.Contains(r.err.String(), "current version already") {
		t.Errorf("current: exit %d, err %q", r.code, r.err.String())
	}
	if r := testApp(t, dir, "", "rollback", "9"); r.code != exitNotFound || !strings.Contains(r.err.String(), "no version 9") {
		t.Errorf("missing: exit %d, err %q", r.code, r.err.String())
	}
}

// --- exec ---------------------------------------------------------------------

func TestExecStreamsOutputAndReturnsTheExitCode(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("POST /projects/"+projectID+"/exec", 202, map[string]any{
		"id": "r1", "status": "running", "output": "migrating\n", "next_offset": 10,
	})
	var after string
	f.on("GET /projects/"+projectID+"/exec/r1", func(w http.ResponseWriter, r *http.Request) {
		after = r.URL.Query().Get("after")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "r1", "status": "failed", "finished": true, "exit_code": 3, "output": "boom\n", "next_offset": 15,
		})
	})

	r := testApp(t, dir, "", "exec", "--timeout", "30s", "web", "python", "manage.py", "migrate")

	if r.code != 3 || r.out.String() != "migrating\nboom\n" || r.err.Len() != 0 {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if after != "10" {
		t.Errorf("after = %q", after)
	}
	body := f.body("POST /projects/" + projectID + "/exec")
	if body["service"] != "web" || body["timeout_seconds"] != float64(30) || len(body["command"].([]any)) != 3 {
		t.Errorf("body = %v", body)
	}
}

func TestExecOnARegularProjectPointsAtShell(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("POST /projects/"+projectID+"/exec", 409, map[string]any{
		"detail": map[string]any{"code": "not_a_sandbox", "message": "not a sandbox"},
	})

	r := testApp(t, dir, "", "exec", "web", "--", "ls", "-la")
	if r.code != 1 || !strings.Contains(r.err.String(), "cargoforge shell web") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

// --- --json and logs --tail ---------------------------------------------------

func TestJSONOutputs(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.currentDeployment()
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{{"service_name": "web", "hostname": "web.example", "ready": true}})
	f.json("GET /projects/"+projectID+"/env-vars", 200, []map[string]any{{"key": "A"}})
	f.json("GET /projects", 200, []map[string]any{{"id": projectID, "name": "shop", "status": "active"}})

	var status struct {
		Project    struct{ Name string }
		Deployment struct{ Version int }
		Endpoints  []struct {
			Hostname string `json:"hostname"`
		}
	}
	r := testApp(t, dir, "", "status", "--json")
	if err := json.Unmarshal(r.out.Bytes(), &status); err != nil || status.Project.Name != "shop" || status.Deployment.Version != 3 || status.Endpoints[0].Hostname != "web.example" {
		t.Errorf("status: %v %q %q", err, r.out.String(), r.err.String())
	}
	var vars []map[string]any
	r = testApp(t, dir, "", "env", "ls", "--json")
	if err := json.Unmarshal(r.out.Bytes(), &vars); err != nil || len(vars) != 1 || vars[0]["key"] != "A" {
		t.Errorf("env ls: %v %q %q", err, r.out.String(), r.err.String())
	}
	var projects []map[string]any
	r = testApp(t, dir, "", "projects", "--json")
	if err := json.Unmarshal(r.out.Bytes(), &projects); err != nil || len(projects) != 1 {
		t.Errorf("projects: %v %q %q", err, r.out.String(), r.err.String())
	}
}

func TestLogsTail(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.currentDeployment()
	base := "/projects/" + projectID + "/deployments/" + deploymentID + "/logs"
	f.json("POST "+base, 202, map[string]any{"job_id": "j1", "status": "queued"})
	f.json("GET "+base+"/j1", 200, map[string]any{
		"job_id": "j1", "status": "succeeded", "logs": map[string]string{"web": "1\n2\n3\n4\n"},
	})

	r := testApp(t, dir, "", "logs", "web", "--tail", "2")
	if r.code != 0 || r.out.String() != "3\n4\n" {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}

func TestLastLines(t *testing.T) {
	for _, c := range []struct {
		text string
		n    int
		want string
	}{
		{"a\nb\nc\n", 2, "b\nc\n"},
		{"a\nb\nc", 1, "c\n"},
		{"a\nb\n", 5, "a\nb\n"},
		{"a\nb\n", 0, "a\nb\n"},
	} {
		if got := lastLines(c.text, c.n); got != c.want {
			t.Errorf("lastLines(%q, %d) = %q, want %q", c.text, c.n, got, c.want)
		}
	}
}

// --- update -------------------------------------------------------------------

func TestVersionsCompare(t *testing.T) {
	for _, c := range []struct {
		tag, current string
		want         bool
	}{
		{"v1.2.0", "1.1.9", true},
		{"v1.10.0", "1.9.0", true},
		{"v1.2.0", "1.2.0", false},
		{"v1.2.0", "v1.3.0", false},
		{"v2.0.0", "1.9.9-rc1", true},
		{"v9.0.0", "dev", false},
	} {
		if got := newer(c.tag, c.current); got != c.want {
			t.Errorf("newer(%q, %q) = %v", c.tag, c.current, got)
		}
	}
	sums := []byte("abc  cargoforge_linux_amd64.tar.gz\ndef *cargoforge_windows_amd64.zip\n")
	if checksumFor(sums, "cargoforge_windows_amd64.zip") != "def" || checksumFor(sums, "cargoforge_linux_arm64.tar.gz") != "" {
		t.Error("checksumFor")
	}
}

func releaseServer(t *testing.T, tag string, files map[string][]byte) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/latest" {
			_ = json.NewEncoder(w).Encode(map[string]string{"tag_name": tag})
			return
		}
		data, ok := files[strings.TrimPrefix(r.URL.Path, "/download/"+tag+"/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("CARGOFORGE_RELEASES_URL", srv.URL)
}

func withVersion(t *testing.T, v string) {
	old := version.Version
	version.Version = v
	t.Cleanup(func() { version.Version = old })
}

func TestUpdateCheck(t *testing.T) {
	releaseServer(t, "v1.4.0", nil)

	withVersion(t, "1.3.2")
	if r := testApp(t, t.TempDir(), "", "update", "--check"); r.code != 0 || !strings.Contains(r.out.String(), "cargoforge 1.4.0 is out (this is 1.3.2)") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	withVersion(t, "1.4.0")
	if r := testApp(t, t.TempDir(), "", "update"); r.code != 0 || !strings.Contains(r.out.String(), "newest version") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	withVersion(t, "dev")
	if r := testApp(t, t.TempDir(), "", "update"); r.code != 0 || !strings.Contains(r.out.String(), "newest version") {
		t.Errorf("dev: exit %d, out %q", r.code, r.out.String())
	}
}

func TestUpdateRefusesADownloadThatDoesntMatchItsChecksum(t *testing.T) {
	name := "cargoforge_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	if runtime.GOOS == "windows" {
		name = strings.TrimSuffix(name, ".tar.gz") + ".zip"
	}
	_, sign := useTestSigningKey(t)
	sums := []byte(strings.Repeat("0", 64) + "  " + name + "\n")
	releaseServer(t, "v1.4.0", map[string][]byte{
		"checksums.txt":     sums,
		"checksums.txt.sig": sign(sums),
		name:                []byte("not the archive"),
	})
	withVersion(t, "1.3.2")

	r := testApp(t, t.TempDir(), "", "update")
	if r.code != 1 || !strings.Contains(r.err.String(), "doesn't match its checksum") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}

func TestExtractAndReplaceTheBinary(t *testing.T) {
	var tgz bytes.Buffer
	gz := gzip.NewWriter(&tgz)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{{"README.md", "readme"}, {"cargoforge", "new binary"}} {
		_ = tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(f.body))
	}
	tw.Close()
	gz.Close()
	bin, err := extractBinary(tgz.Bytes(), "x.tar.gz", "cargoforge")
	if err != nil || string(bin) != "new binary" {
		t.Fatalf("tar.gz: %q %v", bin, err)
	}

	var zbuf bytes.Buffer
	zw := zip.NewWriter(&zbuf)
	w, _ := zw.Create("cargoforge.exe")
	_, _ = w.Write([]byte("new exe"))
	zw.Close()
	if bin, err := extractBinary(zbuf.Bytes(), "x.zip", "cargoforge.exe"); err != nil || string(bin) != "new exe" {
		t.Errorf("zip: %q %v", bin, err)
	}
	if _, err := extractBinary(zbuf.Bytes(), "x.zip", "other"); err == nil {
		t.Error("a missing binary didn't fail")
	}

	exe := filepath.Join(t.TempDir(), "cargoforge")
	writeFile(t, filepath.Dir(exe), "cargoforge", "old")
	if err := replaceExecutable(exe, []byte("new")); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(exe)
	entries, _ := os.ReadDir(filepath.Dir(exe))
	if string(data) != "new" || len(entries) > 2 {
		t.Errorf("after replace: %q, %d files", data, len(entries))
	}
}

// --- completion ---------------------------------------------------------------

func TestCompletionScripts(t *testing.T) {
	r := testApp(t, t.TempDir(), "", "completion", "bash")
	if r.code != 0 || !strings.Contains(r.out.String(), "-F _cargoforge cargoforge") || !strings.Contains(r.out.String(), "__complete") {
		t.Fatalf("bash: exit %d, out %q", r.code, r.out.String())
	}
	if bash, err := exec.LookPath("bash"); err == nil {
		script := filepath.Join(t.TempDir(), "c.bash")
		_ = os.WriteFile(script, r.out.Bytes(), 0o644)
		if out, err := exec.Command(bash, "-n", script).CombinedOutput(); err != nil {
			t.Errorf("bash -n: %v %s", err, out)
		}
	}
	for _, shell := range []string{"zsh", "fish"} {
		r := testApp(t, t.TempDir(), "", "completion", shell)
		if r.code != 0 || !strings.Contains(r.out.String(), "__complete") {
			t.Errorf("%s: exit %d, out %q", shell, r.code, r.out.String())
		}
	}
	if r := testApp(t, t.TempDir(), "", "completion", "tcsh"); r.code != 1 {
		t.Errorf("tcsh: exit %d", r.code)
	}
}

// --- diff ---------------------------------------------------------------------

func diffFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"deployment_diff": on}, "early_access": false,
	})
}

func TestDiffWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	diffFlagOn(f, false)

	r := testApp(t, dir, "", "diff")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDiffShowsWhatChangedSinceTheVersionBefore(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	diffFlagOn(f, true)
	f.project()
	f.history()
	f.json("GET /projects/"+projectID+"/deployments/d5/diff", 200, map[string]any{
		"version": 5, "against_version": 4,
		"services_added": []string{"cache"}, "services_removed": []string{},
		"services_changed": []map[string]any{{
			"name": "web", "image_from": "myapp:1.2", "image_to": "myapp:1.3",
			"env_added": []string{"MODE"}, "env_changed": []string{"DATABASE_URL"},
			"ports_added": []string{"9000/tcp"}, "changed": []string{"command"},
		}},
		"changed": []string{}, "volume_warnings": []string{},
	})

	r := testApp(t, dir, "", "diff")

	out := r.out.String()
	for _, want := range []string{
		"from v4 to v5", "+ cache (new service)", "~ web", "image: myapp:1.2 -> myapp:1.3",
		"env added: MODE", "env changed: DATABASE_URL (values aren't shown)",
		"ports added: 9000/tcp", "also changed: command",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q (exit %d, err %q)", want, out, r.code, r.err.String())
		}
	}
}

func TestDiffOfAGivenVersionAgainstAnother(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	diffFlagOn(f, true)
	f.project()
	f.history()
	var query string
	f.on("GET /projects/"+projectID+"/deployments/d4/diff", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{"version": 4, "against_version": 3})
	})

	r := testApp(t, dir, "", "diff", "v4", "--against", "3")

	if r.code != 0 || !strings.Contains(r.out.String(), "Nothing changed in shop from v3 to v4.") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if query != "against=3" {
		t.Errorf("query = %q", query)
	}
	if r := testApp(t, dir, "", "diff", "9"); r.code != 1 || !strings.Contains(r.err.String(), "no version 9") {
		t.Errorf("missing: exit %d, err %q", r.code, r.err.String())
	}
}

// --- plan ---------------------------------------------------------------------

func planFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"deployment_plan": on}, "early_access": false,
	})
}

func TestPlanWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	planFlagOn(f, false)

	r := testApp(t, dir, "", "plan")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestPlanPrintsWhatADeployWouldChange(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	planFlagOn(f, true)
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": true, "errors": []string{}, "notices": []string{},
		"plan": map[string]any{
			"version": nil, "against_version": 3,
			"services_added": []string{}, "services_removed": []string{"old"},
			"services_changed": []map[string]any{{
				"name": "web", "image_from": "nginx:1.27", "image_to": "nginx",
				"env_removed": []string{"MODE"},
			}},
			"changed": []string{}, "volume_warnings": []string{},
		},
	})

	r := testApp(t, dir, "", "plan")

	out := r.out.String()
	for _, want := range []string{
		"What deploying compose.yaml would change in shop (live: v3):",
		"- old (removed)", "~ web", "image: nginx:1.27 -> nginx", "env removed: MODE",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in %q (exit %d, err %q)", want, out, r.code, r.err.String())
		}
	}
	if f.called("POST /projects/" + projectID + "/deployments") {
		t.Error("plan deployed")
	}
}

func TestPlanBeforeTheFirstDeployAndOnErrors(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	planFlagOn(f, true)
	f.project()
	valid := true
	f.on("POST /projects/"+projectID+"/deployments/validate", func(w http.ResponseWriter, r *http.Request) {
		body := map[string]any{"valid": valid, "errors": []string{}, "notices": []string{}, "plan": nil}
		if !valid {
			body["errors"] = []string{"web: privileged isn't allowed"}
		}
		_ = json.NewEncoder(w).Encode(body)
	})

	if r := testApp(t, dir, "", "plan"); r.code != 0 || !strings.Contains(r.out.String(), "Nothing is deployed in shop yet") {
		t.Errorf("first: exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	valid = false
	if r := testApp(t, dir, "", "plan"); r.code != 1 || !strings.Contains(r.out.String(), "Error: web: privileged") || !strings.Contains(r.err.String(), "wouldn't deploy to shop") {
		t.Errorf("invalid: exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}
