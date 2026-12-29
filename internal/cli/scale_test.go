package cli

import (
	"strings"
	"testing"
)

func TestScale(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{scalingFlag: true}, "early_access": false,
	})
	f.project()
	base := "/projects/" + projectID + "/scaling"
	answer := map[string]any{"services": []any{
		map[string]any{
			"service_name": "web", "enabled": true, "min_replicas": 2, "max_replicas": 6, "replicas": 3,
			"target_cpu_percent": 70, "target_requests_per_second": 12.5, "status": "Watching.",
		},
		map[string]any{"service_name": "db", "replicas": 1, "blocked": "it has a volume"},
	}}
	f.json("GET "+base, 200, answer)
	f.json("PUT "+base+"/web", 200, answer)

	out := testApp(t, dir, "", "scale").out.String()
	for _, want := range []string{"2 to 6", "CPU 70%, 12.5 req/s", "one copy only: it has a volume"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in\n%s", want, out)
		}
	}
	r := testApp(t, dir, "", "scale", "web", "--min", "2", "--max", "6")
	got := f.body("PUT " + base + "/web")
	if r.code != 0 || got["min_replicas"] != 2.0 || got["max_replicas"] != 6.0 || got["target_cpu_percent"] != 70.0 {
		t.Errorf("exit %d, sent %v: %s", r.code, got, r.err.String())
	}
	if strings.Contains(r.out.String(), "db") {
		t.Errorf("the other service is shown:\n%s", r.out.String())
	}
	testApp(t, dir, "", "scale", "web", "--max", "4", "--requests", "20")
	if got := f.body("PUT " + base + "/web"); got["target_cpu_percent"] != nil || got["target_requests_per_second"] != 20.0 {
		t.Errorf("sent %v", got)
	}
	testApp(t, dir, "", "scale", "web", "--off")
	if got := f.body("PUT " + base + "/web"); got["enabled"] != false {
		t.Errorf("--off sent %v", got)
	}
	for _, wrong := range [][]string{{"--max", "3"}, {"web", "--min", "2"}, {"web", "--off", "--max", "2"}, {"web", "db"}} {
		if r := testApp(t, dir, "", append([]string{"scale"}, wrong...)...); r.code == 0 {
			t.Errorf("%v was taken", wrong)
		}
	}
}
