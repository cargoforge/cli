package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

const environmentID = "55555555-5555-5555-5555-555555555555"

func (f *fakeAPI) environmentsOn(on bool) {
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{environmentsFlag: on}})
}

func fakeEnvironment(extra map[string]any) map[string]any {
	env := map[string]any{
		"id": environmentID, "name": "fix", "state": "open", "repo": "example/app",
		"branch": "cargoforge/fix", "base_branch": "main", "head_sha": strings.Repeat("b", 40),
		"branch_url": "https://github.com/example/app/tree/cargoforge/fix",
		"sandbox":    map[string]any{"id": "s1", "name": "shop-fix-abc", "status": "active"},
		"steps": []map[string]any{
			{"kind": "command", "command": []string{"/bin/sh", "-c", "pytest"}, "exit_code": 1},
			{"kind": "commit", "sha": strings.Repeat("b", 40), "message": "Fix it\nmore"},
		},
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func TestEnvironmentIsRefusedWhileTheFlagIsOff(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.environmentsOn(false)
	dir := t.TempDir()
	linked(t, dir)

	r := testApp(t, dir, "", "environment", "start")

	if r.code == 0 || !strings.Contains(r.err.String(), "cargoforge environment") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /projects/" + projectID + "/environments") {
		t.Error("started one anyway")
	}
}

func TestEnvironmentStartSendsTheNameAndTTL(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.environmentsOn(true)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	base := "/projects/" + projectID + "/environments"
	f.json("POST "+base, 201, fakeEnvironment(nil))

	r := testApp(t, dir, "", "environment", "start", "--name", "fix", "--ttl", "30m")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	sent := f.body("POST " + base)
	if sent["name"] != "fix" || sent["ttl_seconds"] != float64(1800) {
		t.Errorf("sent %v", sent)
	}
	for _, want := range []string{
		"Made the branch cargoforge/fix of example/app.", "Sandbox: shop-fix-abc (active)",
		"ran /bin/sh -c pytest: exit 1", "commit bbbbbbbbbbbb Fix it",
	} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, r.out.String())
		}
	}
}

func TestEnvironmentCommitSendsTheFilesAtTheirRepoPaths(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.environmentsOn(true)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "app/login.py", "ok = True\n")
	f.project()
	path := "/projects/" + projectID + "/environments/" + environmentID + "/commits"
	f.json("POST "+path, 201, fakeEnvironment(nil))

	r := testApp(t, dir, "", "environment", "commit", environmentID, "-m", "Fix login",
		filepath.Join("app", "login.py"), "--rm", "old.txt", "--no-redeploy")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	sent := f.body("POST " + path)
	files, _ := sent["files"].(map[string]any)
	if sent["message"] != "Fix login" || sent["redeploy"] != false {
		t.Errorf("sent %v", sent)
	}
	if v, ok := files["old.txt"]; !ok || v != nil {
		t.Errorf("old.txt not deleted: %v", files)
	}
	if files["app/login.py"] != "ok = True\n" || len(files) != 2 {
		t.Errorf("files %v", files)
	}
	if !strings.Contains(r.out.String(), "Committed bbbbbbbbbbbb to cargoforge/fix.") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestEnvironmentCommitRefusesFilesOutsideTheFolderAndBinaries(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.environmentsOn(true)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "logo.png", "\xff\xfe\x00")
	f.project()

	for args, want := range map[string]string{
		"../elsewhere.txt": "outside this folder",
		"logo.png":         "isn't text",
	} {
		r := testApp(t, dir, "", "environment", "commit", environmentID, "-m", "x", args)
		if r.code == 0 || !strings.Contains(r.err.String(), want) {
			t.Errorf("%s: exit %d: %s", args, r.code, r.err.String())
		}
	}
	r := testApp(t, dir, "", "environment", "commit", environmentID)
	if r.code == 0 || !strings.Contains(r.err.String(), "-m MESSAGE") {
		t.Errorf("no message: exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /projects/" + projectID + "/environments/" + environmentID + "/commits") {
		t.Error("committed anyway")
	}
}

func TestEnvironmentPROpensADraftUnlessReady(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.environmentsOn(true)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	path := "/projects/" + projectID + "/environments/" + environmentID + "/pull-request"
	f.json("POST "+path, 201, fakeEnvironment(map[string]any{
		"pull_request_number": 7, "pull_request_url": "https://github.com/example/app/pull/7",
	}))

	r := testApp(t, dir, "", "environment", "pr", environmentID, "--title", "Fix login")
	if r.code != 0 || !strings.Contains(r.out.String(), "Pull request: https://github.com/example/app/pull/7") {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if sent := f.body("POST " + path); sent["draft"] != true || sent["title"] != "Fix login" {
		t.Errorf("sent %v", sent)
	}

	r = testApp(t, dir, "", "environment", "pr", environmentID, "--ready")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if sent := f.body("POST " + path); sent["draft"] != false {
		t.Errorf("sent %v", sent)
	}
}

func TestEnvironmentEndAndMerge(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.environmentsOn(true)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	base := "/projects/" + projectID + "/environments/" + environmentID
	f.json("POST "+base+"/merge", 200, fakeEnvironment(map[string]any{"state": "merged"}))
	f.json("POST "+base+"/end", 200, fakeEnvironment(map[string]any{"sandbox": nil}))

	r := testApp(t, dir, "", "environment", "merge", environmentID, "--method", "rebase")
	if r.code != 0 || !strings.Contains(r.out.String(), "Merged cargoforge/fix into main.") {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if sent := f.body("POST " + base + "/merge"); sent["method"] != "rebase" {
		t.Errorf("sent %v", sent)
	}
	r = testApp(t, dir, "", "environment", "end", environmentID, "--delete-branch")
	if r.code != 0 || !strings.Contains(r.out.String(), "its sandbox and branch are deleted") {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if sent := f.body("POST " + base + "/end"); sent["delete_branch"] != true {
		t.Errorf("sent %v", sent)
	}
}
