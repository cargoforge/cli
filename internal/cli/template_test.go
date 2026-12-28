package cli

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func templatesFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{templatesFlag: on}})
}

func TestTemplatesWaitForTheirFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	templatesFlagOn(f, false)

	for _, args := range [][]string{{"templates"}, {"up", "--template", "wordpress"}} {
		r := testApp(t, t.TempDir(), "", args...)
		if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.err.String())
		}
	}
	if f.called("POST /projects") {
		t.Error("made a project")
	}
}

func TestTemplatesSearch(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	templatesFlagOn(f, true)
	f.json("GET /templates", 200, []map[string]any{
		{"key": "wordpress", "name": "WordPress", "description": "Blog and CMS", "category": "cms"},
		{"key": "gitea", "name": "Gitea", "description": "Git hosting", "category": "dev"},
	})

	r := testApp(t, t.TempDir(), "", "templates", "blog")

	if r.code != 0 || !strings.Contains(r.out.String(), "wordpress") || strings.Contains(r.out.String(), "gitea") {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
}

func TestUpFromATemplateMakesASandboxWithoutAComposeFile(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "empty")
	linked(t, dir)
	templatesFlagOn(f, true)
	f.json("POST /projects", 201, sandboxJSON("wordpress-sbx-abcd", 30*time.Minute))
	f.sandboxDeploy()
	f.json("GET /projects/"+sandboxID+"/deployments", 200, []any{map[string]any{"id": deploymentID, "version": 1}})

	r := testApp(t, dir, "", "up", "--template", "wordpress", "--ttl", "30m")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	sent := f.body("POST /projects")
	if sent["template"] != "wordpress" || sent["ttl_seconds"] != float64(1800) ||
		!strings.HasPrefix(sent["name"].(string), "wordpress-sbx-") {
		t.Errorf("created with %v", sent)
	}
	if !strings.Contains(r.out.String(), "Deployed.") {
		t.Errorf("output:\n%s", r.out.String())
	}
	if link, _ := sandboxLink(dir); link == nil || link.ProjectID != sandboxID {
		t.Error("the sandbox wasn't remembered")
	}
	if link, _ := readLink(dir); link == nil || link.ProjectID != projectID {
		t.Error("project.json changed")
	}
}

func TestUpRefusesATemplateAndAFile(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)

	r := testApp(t, t.TempDir(), "", "up", "--template", "wordpress", "-f", "compose.yml")

	if r.code == 0 || !strings.Contains(r.err.String(), "can't be combined") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}
