package cli

import (
	"fmt"
	"strings"
	"testing"
)

func TestRollout(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{rolloutsFlag: true}, "early_access": false,
	})
	f.project()
	base := "/projects/" + projectID + "/rollouts"
	answer := map[string]any{
		"settings": map[string]any{
			"enabled": true, "steps": []int{10, 50}, "step_minutes": 10, "max_error_rate": 5,
			"max_slowdown": 40, "available": true, "last_note": nil,
		},
		"rollouts": []any{map[string]any{
			"status": "running", "version": 7, "stable_version": 6, "share": 10, "steps": []int{10, 50}, "step": 0,
			"traffic": []any{map[string]any{
				"service": "web", "canary": true, "requests": 40, "error_rate": 2.5, "latency_p95_ms": 81.4,
			}},
		}},
	}
	f.json("GET "+base, 200, answer)
	f.json("PUT "+base+"/settings", 200, answer)
	f.json("POST "+base+"/promote", 200, answer)

	out := testApp(t, dir, "", "rollout").out.String()
	for _, want := range []string{"10%, 50% of the traffic", "40% slower", "Version 7 gets 10% (step 1 of 2), version 6 the rest", "2.5%", "81 ms"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	r := testApp(t, dir, "", "rollout", "on", "--steps", "5%,25", "--max-slowdown", "0")
	got := f.body("PUT " + base + "/settings")
	if r.code != 0 || fmt.Sprint(got["steps"]) != "[5 25]" || got["max_slowdown"] != nil || got["step_minutes"] != 10.0 {
		t.Errorf("exit %d, sent %v: %s", r.code, got, r.err.String())
	}
	testApp(t, dir, "", "rollout", "off")
	if got := f.body("PUT " + base + "/settings"); got["enabled"] != false || fmt.Sprint(got["steps"]) != "[10 50]" {
		t.Errorf("off sent %v", got)
	}
	if r := testApp(t, dir, "", "rollout", "promote"); r.code != 0 {
		t.Error(r.err.String())
	}
	for _, wrong := range [][]string{{"now"}, {"off", "--steps", "10"}, {"on", "--steps", "ten"}, {"on", "off"}} {
		if r := testApp(t, dir, "", append([]string{"rollout"}, wrong...)...); r.code == 0 {
			t.Errorf("%v was taken", wrong)
		}
	}
}
