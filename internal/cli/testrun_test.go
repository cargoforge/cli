package cli

import (
	"net/http"
	"strings"
	"testing"
)

const testRunID = "44444444-4444-4444-4444-444444444444"

func (f *fakeAPI) testRunsOn(on bool) {
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"test_runs": on}})
}

func TestTestRunsTheCommandInACopyAndExitsWithItsCode(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.testRunsOn(true)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	f.project()
	base := "/projects/" + projectID + "/test-runs"
	f.json("POST "+base, 202, map[string]any{
		"id": testRunID, "sandbox_name": "shop-test-abc123", "state": "deploying", "finished": false,
	})
	reads := 0
	f.on("GET "+base+"/"+testRunID, func(w http.ResponseWriter, r *http.Request) {
		reads++
		if r.URL.Query().Get("wait") != "20" {
			t.Errorf("read without waiting: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		if reads == 1 {
			_, _ = w.Write([]byte(`{"id":"` + testRunID + `","state":"testing","finished":false}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + testRunID + `","state":"failed","finished":true,"passed":false,
			"exit_code":3,"output":"1 failed\n","sandbox_project_id":null,
			"junit":{"tests":2,"failures":1,"errors":0,"skipped":0,
			"failed":[{"suite":"s","name":"test_bad","classname":"app","message":"1 != 2\ntrace"}]}}`))
	})

	r := testApp(t, dir, "", "test", "--junit", "/app/report.xml", "--", "pytest", "-q")

	if r.code != 3 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	sent := f.body("POST " + base)
	if sent["compose_yaml"] != webCompose || sent["junit_path"] != "/app/report.xml" {
		t.Errorf("sent %v", sent)
	}
	if cmd, _ := sent["command"].([]any); len(cmd) != 2 || cmd[0] != "pytest" || cmd[1] != "-q" {
		t.Errorf("command %v", sent["command"])
	}
	for _, want := range []string{
		"Testing a copy of shop (shop-test-abc123)", "Running the tests...", "1 failed",
		"JUnit: 2 tests, 1 failed", "FAIL app.test_bad: 1 != 2", "Failed (exit code 3).",
	} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, r.out.String())
		}
	}
}

func TestTestWithRepoSendsTheRefAndNoComposeFile(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.testRunsOn(true)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	base := "/projects/" + projectID + "/test-runs"
	f.json("POST "+base, 202, map[string]any{
		"id": testRunID, "sandbox_name": "shop-test-abc123", "state": "passed", "finished": true,
		"passed": true, "exit_code": 0, "output": "ok\n",
	})

	r := testApp(t, dir, "", "test", "--repo", "--ref", "feature/x", "make", "test")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	sent := f.body("POST " + base)
	if sent["from_repo"] != true || sent["ref"] != "feature/x" || sent["compose_yaml"] != nil {
		t.Errorf("sent %v", sent)
	}
	if !strings.Contains(r.out.String(), "Passed.") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestTestRefusesAComposeFileThatBuilds(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    build: .\n")

	r := testApp(t, dir, "", "test", "--", "npm", "test")

	if r.code == 0 || !strings.Contains(r.err.String(), "--repo") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /projects/" + projectID + "/test-runs") {
		t.Error("a run was started")
	}
}

func TestTestNeedsACommand(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	r := testApp(t, t.TempDir(), "", "test")
	if r.code == 0 || !strings.Contains(r.err.String(), "usage: cargoforge test") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestTestSaysWhenItIsStillRollingOut(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.testRunsOn(false)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)

	r := testApp(t, dir, "", "test", "--", "true")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}
