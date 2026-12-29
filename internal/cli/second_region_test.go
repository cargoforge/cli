package cli

import (
	"strings"
	"testing"
)

func TestSecondRegion(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{secondRegionFlag: true}, "early_access": false,
	})
	f.project()
	path := "/projects/" + projectID + "/second-region"
	us := map[string]any{"id": "us_na", "label": "US / North America"}
	eu := map[string]any{"id": "eu_mena", "label": "EU / MENA"}
	f.json("GET "+path, 200, map[string]any{"available": true, "home": eu, "choices": []any{us}})
	if out := testApp(t, dir, "", "second-region").out.String(); !strings.Contains(out, "set REGION`: us_na") {
		t.Errorf("show: %s", out)
	}
	f.json("PUT "+path, 200, map[string]any{"available": true, "home": eu, "region": us, "backup_every_hours": 4})
	r := testApp(t, dir, "", "second-region", "set", "us_na")
	if r.code != 0 || f.body("PUT " + path)["region"] != "us_na" || !strings.Contains(r.out.String(), "every 4 hours. What's") {
		t.Errorf("set: exit %d %s%s", r.code, r.out.String(), r.err.String())
	}
	testApp(t, dir, "", "second-region", "off")
	if got, there := f.body("PUT " + path)["region"]; got != nil || !there {
		t.Errorf("off sent %v", f.body("PUT "+path))
	}
	f.json("POST "+path+"/go-home", 202, map[string]any{"available": true, "home": eu, "region": us, "away": true, "moving": true})
	if out := testApp(t, dir, "", "second-region", "return").out.String(); !strings.Contains(out, "moving back to EU") {
		t.Errorf("return: %s", out)
	}
	for _, wrong := range [][]string{{"set"}, {"off", "now"}, {"home"}} {
		if r := testApp(t, dir, "", append([]string{"second-region"}, wrong...)...); r.code == 0 {
			t.Errorf("%v was taken", wrong)
		}
	}
}
