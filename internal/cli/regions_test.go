package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func regionFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"cli_mcp_regions": on}, "early_access": false,
	})
}

func regionChoicesFor(f *fakeAPI, upgradeRequired []string) {
	f.json("GET /projects/suggested-region", 200, map[string]any{
		"suggested_region":         "eu_mena",
		"unavailable_regions":      append([]string{"us_na_premium"}, upgradeRequired...),
		"coming_soon_regions":      []string{"us_na_premium"},
		"paused_regions":           []string{},
		"upgrade_required_regions": upgradeRequired,
		"regions": []map[string]any{
			{"id": "eu_mena", "label": "EU / MENA", "description": "", "premium": false},
			{"id": "eu_mena_premium", "label": "EU / MENA Premium", "description": "", "premium": true},
			{"id": "us_na_premium", "label": "US / North America Premium", "description": "", "premium": true},
		},
	})
}

func TestRegionsWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	regionFlagOn(f, false)

	r := testApp(t, t.TempDir(), "", "regions")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestRegionsListsPremiumAndStatus(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	regionFlagOn(f, true)
	regionChoicesFor(f, nil)

	r := testApp(t, t.TempDir(), "", "regions")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"eu_mena            EU / MENA, available (closest to you)",
		"eu_mena_premium    EU / MENA Premium (premium hardware), available",
		"us_na_premium      US / North America Premium (premium hardware), coming soon",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestUpCreatesTheProjectInTheChosenRegion(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	regionFlagOn(f, true)
	regionChoicesFor(f, nil)
	dir := filepath.Join(t.TempDir(), "shop")
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n")
	f.json("GET /projects", 200, []any{})
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true, "errors": []string{}})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 1})
	f.deployment("unknown", "running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []any{})

	r := testApp(t, dir, "", "up", "--yes", "--region", "eu_mena_premium")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	if got := f.body("POST /projects")["preferred_region"]; got != "eu_mena_premium" {
		t.Errorf("project created with region %v", got)
	}
}

func TestUpRegionExplainsPremiumNeedsCargo(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	regionFlagOn(f, true)
	regionChoicesFor(f, []string{"eu_mena_premium"})
	dir := filepath.Join(t.TempDir(), "shop")
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n")

	r := testApp(t, dir, "", "up", "--yes", "--region", "eu_mena_premium")

	if r.code == 0 || !strings.Contains(r.err.String(), "needs the Cargo plan") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /projects") {
		t.Error("a project was created")
	}
}

func TestUpRegionRefusesAnExistingProjectElsewhere(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	regionFlagOn(f, true)
	regionChoicesFor(f, nil)
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n")
	linked(t, dir)
	f.json("GET /projects/"+projectID, 200, map[string]any{
		"id": projectID, "name": "shop", "status": "active", "preferred_region": "eu_mena",
	})

	r := testApp(t, dir, "", "up", "--region", "eu_mena_premium")

	if r.code == 0 || !strings.Contains(r.err.String(), "only applies when a project is created") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestLinkCreateInARegion(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	regionFlagOn(f, true)
	regionChoicesFor(f, nil)
	f.json("GET /projects", 200, []any{})
	f.json("POST /projects", 201, map[string]any{"id": projectID, "name": "shop", "status": "active"})

	r := testApp(t, t.TempDir(), "", "link", "shop", "--create", "--region", "eu_mena")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if got := f.body("POST /projects")["preferred_region"]; got != "eu_mena" {
		t.Errorf("project created with region %v", got)
	}
}
