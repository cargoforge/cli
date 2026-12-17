package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpStatelessCreatesAStatelessProject(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "api")
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n    ports: [\"80\"]\n")
	f.json("GET /projects", 200, []any{})
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "api", "status": "active", "stateless": true})
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true, "errors": []string{}})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 1})
	f.deployment("unknown", "running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []any{})

	r := testApp(t, dir, "", "up", "--yes", "--stateless")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if got := f.body("POST /projects")["stateless"]; got != true {
		t.Errorf("project created with stateless %v", got)
	}
}

func TestUpStatelessRefusesAnExistingNormalProject(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "api")
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n")
	f.json("GET /projects", 200, []any{map[string]any{"id": projectID, "name": "api", "status": "active"}})

	r := testApp(t, dir, "", "up", "--yes", "--stateless")

	if r.code == 0 || !strings.Contains(r.err.String(), "isn't stateless") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}
