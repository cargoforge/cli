package cli

import (
	"net/http"
	"strings"
	"testing"
)

func setsAPI(t *testing.T, on bool) (*fakeAPI, string, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"variable_sets": on}})
	return f, dir, "/projects/" + projectID + "/variable-sets/preview"
}

func TestEnvForPreviews(t *testing.T) {
	f, dir, base := setsAPI(t, true)
	set := map[string]any{
		"environment": "preview", "inherits": true,
		"variables":       []map[string]any{{"key": "STRIPE_KEY"}},
		"from_production": []string{"LOG_LEVEL"},
	}
	f.json("PUT "+base+"/STRIPE_KEY", 200, set)
	f.json("GET "+base, 200, set)
	f.on("DELETE "+base+"/STRIPE_KEY", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })

	r := testApp(t, dir, "", "env", "set", "--for", "preview", "STRIPE_KEY=sk_test")
	if r.code != 0 || f.body("PUT " + base + "/STRIPE_KEY")["value"] != "sk_test" {
		t.Fatalf("set: exit %d, err %q", r.code, r.err.String())
	}
	if !strings.Contains(r.out.String()+r.err.String(), "made from now on") {
		t.Errorf("set said %q", r.out.String())
	}
	if f.called("PUT /projects/" + projectID + "/env-vars/STRIPE_KEY") {
		t.Error("production's was set too")
	}
	r = testApp(t, dir, "", "env", "ls", "--for", "preview")
	if !strings.Contains(r.out.String(), "STRIPE_KEY\n") || !strings.Contains(r.out.String(), "from production") {
		t.Errorf("ls: %q", r.out.String())
	}
	if r = testApp(t, dir, "", "env", "unset", "STRIPE_KEY", "--for", "preview"); r.code != 0 {
		t.Errorf("unset: %q", r.err.String())
	}
}

func TestEnvInheritOff(t *testing.T) {
	f, dir, base := setsAPI(t, true)
	f.json("PATCH "+base, 200, map[string]any{"environment": "preview", "inherits": false})
	r := testApp(t, dir, "", "env", "inherit", "off", "--for", "preview")
	if r.code != 0 || f.body("PATCH " + base)["inherits"] != false || !strings.Contains(r.out.String(), "none of production's") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	for _, args := range [][]string{{"env", "inherit", "off"}, {"env", "inherit", "maybe", "--for", "preview"}, {"env", "ls", "--for", "staging"}} {
		if r := testApp(t, dir, "", args...); r.code != exitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
}

func TestEnvForWithTheFlagOffNeverTouchesProduction(t *testing.T) {
	f, dir, _ := setsAPI(t, false)
	r := testApp(t, dir, "", "env", "set", "--for", "sandbox", "A=1")
	if r.code != 1 || !strings.Contains(r.err.String(), "still rolling out") || f.called("PUT /projects/"+projectID+"/env-vars/A") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}
