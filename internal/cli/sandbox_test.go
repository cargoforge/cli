package cli

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sandboxID = "33333333-3333-3333-3333-333333333333"

func sandboxJSON(name string, left time.Duration) map[string]any {
	return map[string]any{"id": sandboxID, "name": name, "status": "active", "expires_at": time.Now().Add(left)}
}

// fakeSandboxDeploy fakes what `up` needs to deploy an image-only compose
// file to the sandbox.
func (f *fakeAPI) sandboxDeploy() {
	base := "/projects/" + sandboxID
	f.json("POST "+base+"/deployments/validate", 200, map[string]any{"valid": true, "errors": []string{}, "notices": []string{}})
	f.json("POST "+base+"/deployments", 201, map[string]any{"id": deploymentID, "version": 1})
	f.json("GET "+base+"/deployments/"+deploymentID, 200, map[string]any{
		"id": deploymentID, "version": 1, "status": "running", "desired_state": "running", "actual_state": "running",
	})
	f.json("GET "+base+"/endpoints", 200, []any{})
}

func TestUpWithTTLCreatesASandboxAndRemembersIt(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "shop")
	linked(t, dir) // a linked project must not get the deploy
	writeFile(t, dir, "compose.yaml", webCompose)
	f.json("POST /projects", 201, sandboxJSON("shop-sbx-abcd", 30*time.Minute))
	f.sandboxDeploy()

	r := testApp(t, dir, "", "up", "--ttl", "30m")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	sent := f.body("POST /projects")
	if sent["ttl_seconds"] != float64(1800) || !strings.HasPrefix(sent["name"].(string), "shop-sbx-") {
		t.Errorf("created with %v", sent)
	}
	for _, want := range []string{"Created sandbox shop-sbx-abcd", "deleted in 30m", "Deployed.", "cargoforge end"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, r.out.String())
		}
	}
	if link, _ := sandboxLink(dir); link == nil || link.ProjectID != sandboxID {
		t.Error("the sandbox wasn't remembered")
	}
	if link, _ := readLink(dir); link == nil || link.ProjectID != projectID {
		t.Error("project.json changed")
	}
	if gi, _ := os.ReadFile(filepath.Join(dir, ".cargoforge", ".gitignore")); string(gi) != "sandbox.json\n" {
		t.Errorf(".gitignore = %q", gi)
	}
}

func TestUpWithTTLAgainExtendsAndRedeploysTheSameSandbox(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", webCompose)
	if err := writeSandboxLink(dir, projectLink{ProjectID: sandboxID, Name: "shop-sbx-abcd"}); err != nil {
		t.Fatal(err)
	}
	f.json("GET /projects/"+sandboxID, 200, sandboxJSON("shop-sbx-abcd", 5*time.Minute))
	f.json("POST /projects/"+sandboxID+"/extend", 200, sandboxJSON("shop-sbx-abcd", time.Hour))
	f.sandboxDeploy()

	r := testApp(t, dir, "", "up", "--ttl", "1h")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if f.called("POST /projects") {
		t.Error("made a second sandbox")
	}
	if f.body("POST /projects/" + sandboxID + "/extend")["ttl_seconds"] != float64(3600) {
		t.Errorf("extended with %v", f.body("POST /projects/"+sandboxID+"/extend"))
	}
	if !strings.Contains(r.out.String(), "Deploying to sandbox shop-sbx-abcd, deleted in 1h") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestUpWithTTLMakesANewSandboxWhenTheOldOneIsGone(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", webCompose)
	_ = writeSandboxLink(dir, projectLink{ProjectID: "gone", Name: "old"})
	f.json("GET /projects/gone", 404, map[string]any{"detail": "Project not found"})
	f.json("POST /projects", 201, sandboxJSON("new", 10*time.Minute))
	f.sandboxDeploy()

	r := testApp(t, dir, "", "up", "--ttl", "10m", "--detach")

	if r.code != 0 || !f.called("POST /projects") {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if link, _ := sandboxLink(dir); link == nil || link.ProjectID != sandboxID {
		t.Errorf("remembered %v", link)
	}
}

func TestUpWithTTLRefusesARegularProject(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", webCompose)
	f.json("GET /projects", 200, []map[string]any{{"id": projectID, "name": "shop", "status": "active"}})

	r := testApp(t, dir, "", "up", "--ttl", "30m", "--project", "shop")

	if r.code != 1 || !strings.Contains(r.err.String(), "isn't a sandbox") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestUpWithABadTTL(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", webCompose)

	r := testApp(t, dir, "", "up", "--ttl", "soon")
	if r.code != 1 || !strings.Contains(r.err.String(), "--ttl") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}

	f.json("POST /projects", 422, map[string]any{"detail": map[string]any{
		"message": "ttl_seconds must be between 60 and 3600.", "code": "invalid_ttl",
	}})
	r = testApp(t, dir, "", "up", "--ttl", "2h")
	if r.code != 1 || !strings.Contains(r.err.String(), "between 1m and 1h") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestPlainUpIgnoresTheSandbox(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", webCompose)
	_ = writeSandboxLink(dir, projectLink{ProjectID: sandboxID, Name: "sbx"})
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})

	r := testApp(t, dir, "", "up", "--detach")

	if r.code != 0 || f.called("GET /projects/"+sandboxID) {
		t.Errorf("exit %d, calls %v, err %q", r.code, f.calls, r.err.String())
	}
}

func TestCommandsUseTheFoldersSandboxWhileItLives(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	_ = writeSandboxLink(dir, projectLink{ProjectID: sandboxID, Name: "sbx"})
	f.json("GET /projects/"+sandboxID, 200, sandboxJSON("sbx", 20*time.Minute))
	f.json("GET /projects/"+sandboxID+"/deployments", 200, []any{})

	r := testApp(t, dir, "", "status")

	if r.code != 0 || !strings.Contains(r.out.String(), "sbx (active)\n  sandbox, deleted in 20m") {
		t.Errorf("exit %d:\n%s%s", r.code, r.out.String(), r.err.String())
	}

	// Gone: forgotten, and the linked project is back.
	f.json("GET /projects/"+sandboxID, 404, map[string]any{"detail": "Project not found"})
	f.project()
	f.json("GET /projects/"+projectID+"/deployments", 200, []any{})
	r = testApp(t, dir, "", "status")
	if r.code != 0 || !strings.HasPrefix(r.out.String(), "shop (active)") {
		t.Errorf("exit %d:\n%s%s", r.code, r.out.String(), r.err.String())
	}
	if link, _ := sandboxLink(dir); link != nil {
		t.Error("the gone sandbox is still remembered")
	}
}

func TestExtend(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	_ = writeSandboxLink(dir, projectLink{ProjectID: sandboxID, Name: "sbx"})
	f.json("GET /projects/"+sandboxID, 200, sandboxJSON("sbx", 2*time.Minute))
	f.json("POST /projects/"+sandboxID+"/extend", 200, sandboxJSON("sbx", 45*time.Minute))

	r := testApp(t, dir, "", "extend", "45m")

	if r.code != 0 || !strings.Contains(r.out.String(), "sbx is deleted in 45m") {
		t.Errorf("exit %d:\n%s%s", r.code, r.out.String(), r.err.String())
	}
	if f.body("POST /projects/" + sandboxID + "/extend")["ttl_seconds"] != float64(2700) {
		t.Errorf("sent %v", f.body("POST /projects/"+sandboxID+"/extend"))
	}

	f.json("POST /projects/"+sandboxID+"/extend", 409, map[string]any{"detail": map[string]any{
		"message": "A sandbox can't live longer than 6 hours after it was created.", "code": "sandbox_lifetime_reached",
	}})
	r = testApp(t, dir, "", "extend", "45m")
	if r.code != 1 || !strings.Contains(r.err.String(), "6 hours") || !strings.Contains(r.err.String(), "deleted in 2m") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestExtendAndEndRefuseARegularProject(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()

	for _, args := range [][]string{{"extend", "30m"}, {"end", "--yes"}} {
		r := testApp(t, dir, "", args...)
		if r.code != 1 || !strings.Contains(r.err.String(), "isn't a sandbox") {
			t.Errorf("%v: exit %d, err %q", args, r.code, r.err.String())
		}
	}
	if f.called("POST /projects/"+projectID+"/end") || f.called("POST /projects/"+projectID+"/extend") {
		t.Error("called the API anyway")
	}
}

func TestEndAsksThenDeletesAndForgets(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	_ = writeSandboxLink(dir, projectLink{ProjectID: sandboxID, Name: "sbx"})
	f.json("GET /projects/"+sandboxID, 200, sandboxJSON("sbx", 20*time.Minute))
	f.on("POST /projects/"+sandboxID+"/end", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	r := testApp(t, dir, "", "end") // no one to ask, no --yes
	if r.code != 1 || !strings.Contains(r.err.String(), "--yes") || f.called("POST /projects/"+sandboxID+"/end") {
		t.Fatalf("exit %d, err %q", r.code, r.err.String())
	}

	r = testApp(t, dir, "y\n", "end")
	if r.code != 0 || !strings.Contains(r.out.String(), "Ended sbx") {
		t.Errorf("exit %d:\n%s%s", r.code, r.out.String(), r.err.String())
	}
	if link, _ := sandboxLink(dir); link != nil {
		t.Error("still remembered after end")
	}
}

func TestProjectsMarksSandboxes(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.json("GET /projects", 200, []map[string]any{
		{"id": projectID, "name": "shop", "status": "active"},
		sandboxJSON("sbx", 90*time.Minute),
	})

	r := testApp(t, t.TempDir(), "", "projects")

	lines := strings.Split(strings.TrimSpace(r.out.String()), "\n")
	if len(lines) != 2 || strings.Contains(lines[0], "sandbox") || !strings.Contains(lines[1], "sandbox, deleted in 1h30m") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestShortDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		45 * time.Second:                "45s",
		29*time.Minute + 40*time.Second: "30m",
		time.Hour:                       "1h",
		65 * time.Minute:                "1h5m",
	} {
		if got := shortDuration(d); got != want {
			t.Errorf("shortDuration(%s) = %q, want %q", d, got, want)
		}
	}
}

func TestSandboxNameFitsAProjectName(t *testing.T) {
	name := sandboxName("/x/" + strings.Repeat("a", 70))
	if len(name) > 63 || !strings.Contains(name, "-sbx-") {
		t.Errorf("sandboxName = %q (%d)", name, len(name))
	}
}
