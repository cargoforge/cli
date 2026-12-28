package cli

import (
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{projectAsCodeFlag: true}, "early_access": false,
	})
	f.project()
	path := "GET /projects/" + projectID + "/settings-file"
	f.json(path, 200, map[string]any{
		"version": 3, "block": "x-cargoforge:\n  always_on: true\n",
		"failed": []any{map[string]any{"setting": "domains.www.example.com", "message": "is in use by another project."}},
		"drift":  []any{map[string]any{"setting": "always_on", "now": "false", "file": "true"}},
	})
	out := testApp(t, dir, "", "settings").out.String()
	if !strings.Contains(out, "Not set: domains.www.example.com") || !strings.Contains(out, "always_on is false, the file says true") {
		t.Errorf("printed %s", out)
	}
	if r := testApp(t, dir, "", "settings", "export"); r.out.String() != "x-cargoforge:\n  always_on: true\n" {
		t.Errorf("exported %q", r.out.String())
	}
	if r := testApp(t, dir, "", "settings", "apply"); r.code == 0 {
		t.Error("settings apply was taken")
	}
	f.json(path, 200, map[string]any{"version": nil, "block": "", "failed": []any{}, "drift": []any{}})
	if r := testApp(t, dir, "", "settings"); !strings.Contains(r.out.String(), "sets nothing") {
		t.Errorf("printed %s", r.out.String())
	}
}
