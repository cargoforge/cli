package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func scanGateOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{scanGateFlag: on}, "early_access": false,
	})
}

func TestScanGateSetsAndShowsTheSeverity(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	scanGateOn(f, true)
	f.project()
	path := "/projects/" + projectID + "/scan-gate"
	f.json("PUT "+path, 200, map[string]any{"project_id": projectID, "block": "high", "from_parent": false})
	f.json("GET "+path, 200, map[string]any{"project_id": projectID, "block": nil, "from_parent": false})

	r := testApp(t, dir, "", "scan-gate", "set", "high")
	if r.code != 0 || !strings.Contains(r.out.String(), "at high or above") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if got := f.body("PUT " + path)["block"]; got != "high" {
		t.Errorf("sent block %v", got)
	}
	if r := testApp(t, dir, "", "scan-gate", "set", "off"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if got, sent := f.body("PUT " + path)["block"]; got != nil || !sent {
		t.Errorf("off sent block %v (sent: %v)", got, sent)
	}
	if r := testApp(t, dir, "", "scan-gate"); r.code != 0 || !strings.Contains(r.out.String(), "whatever") {
		t.Fatalf("exit %d: %s", r.code, r.out.String())
	}
	for _, bad := range [][]string{{"set"}, {"set", "low"}, {"nonsense"}} {
		if r := testApp(t, dir, "", append([]string{"scan-gate"}, bad...)...); r.code == 0 {
			t.Errorf("scan-gate %v was accepted", bad)
		}
	}
}

func TestScanGateWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n")
	scanGateOn(f, false)
	for _, args := range [][]string{{"scan-gate"}, {"validate", "--scan"}} {
		r := testApp(t, dir, "", args...)
		if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
			t.Errorf("%v: exit %d: %s", args, r.code, r.err.String())
		}
	}
}

func TestValidateScanWaitsForTheResult(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n")
	scanGateOn(f, true)
	f.project()
	scan := func(state string, more map[string]any) map[string]any {
		s := map[string]any{"service": "web", "image": "nginx:1.27", "scope": "image", "state": state,
			"counts": map[string]int{}, "vulnerabilities": []any{}}
		for k, v := range more {
			s[k] = v
		}
		return map[string]any{"valid": true, "errors": []string{}, "notices": []string{}, "image_scans": []any{s}}
	}
	replies := []map[string]any{
		scan("pending", nil),
		scan("scanned", map[string]any{
			"counts": map[string]int{"critical": 1, "medium": 2, "unfixed": 4},
			"vulnerabilities": []map[string]any{{"id": "CVE-2026-1000", "severity": "critical",
				"package": "libssl3", "installed": "3.1.4", "fixed": "3.1.8"}},
		}),
	}
	calls := 0
	f.on("POST /projects/"+projectID+"/deployments/validate", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(replies[min(calls, 1)])
		calls++
	})

	r := testApp(t, dir, "", "validate", "--scan")

	if r.code != 0 || calls != 2 {
		t.Fatalf("exit %d after %d calls: %s", r.code, calls, r.err.String())
	}
	for _, want := range []string{"1 critical, 2 medium with a fix (4 more without one)", "CVE-2026-1000 in libssl3 3.1.4, fixed in 3.1.8", "and 2 more"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("no %q in:\n%s", want, r.out.String())
		}
	}
}
