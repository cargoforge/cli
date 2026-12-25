package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpShowsHowManyBuildStepsCameFromTheCache(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "shop")
	writeFile(t, dir, "compose.yaml", "services:\n  cache:\n    image: redis:7\n")
	f.json("GET /projects", 200, []any{})
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true, "errors": []string{}, "notices": []string{}})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})
	f.json("GET /projects/"+projectID+"/deployments/"+deploymentID, 200, map[string]any{
		"id": deploymentID, "version": 3, "status": "running", "desired_state": "running", "actual_state": "running",
		"build_cache": map[string]any{
			"steps": 5, "cached_steps": 3,
			"services": map[string]any{
				"web":    map[string]any{"cache": "used", "steps": []any{}, "notes": []string{"cache_to isn't used: builds here are never pushed to a registry"}},
				"worker": map[string]any{"cache": "busy", "steps": []any{}, "notes": []string{"another build of this project was using the cache"}},
			},
		},
	})
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "up", "--yes")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"Build cache: 3 of 5 steps reused.",
		"  web: cache_to isn't used",
		"  worker built without the cache: another build of this project was using the cache.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
	if strings.Count(out, "another build of this project") != 1 {
		t.Errorf("the reason is said twice:\n%s", out)
	}
}

func TestUpSaysNothingOfTheCacheWhenItsOff(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "shop")
	writeFile(t, dir, "compose.yaml", "services:\n  cache:\n    image: redis:7\n")
	f.json("GET /projects", 200, []any{})
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true, "errors": []string{}, "notices": []string{}})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})
	f.json("GET /projects/"+projectID+"/deployments/"+deploymentID, 200, map[string]any{
		"id": deploymentID, "version": 3, "status": "running", "desired_state": "running", "actual_state": "running",
	})
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "up", "--yes")

	if r.code != 0 || strings.Contains(r.out.String(), "Build cache") {
		t.Fatalf("exit %d:\n%s", r.code, r.out.String())
	}
}
