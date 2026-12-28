package cli

import (
	"net/http"
	"strings"
	"testing"
)

func metricsSetup(t *testing.T) (*fakeAPI, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{serviceMetricsFlag: true}, "early_access": false,
	})
	f.project()
	return f, dir
}

func TestMetricsPrintsATable(t *testing.T) {
	f, dir := metricsSetup(t)
	query := ""
	f.on("GET /projects/"+projectID+"/metrics", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		writeJSON(w, 200, map[string]any{"services": []any{
			map[string]any{"service": "web", "total": map[string]any{
				"requests_per_minute": 12.5, "error_rate": 0.4, "latency_p95_ms": 80, "restarts": 2,
			}},
			map[string]any{"service": "db", "total": map[string]any{"cpu_percent_of_limit": 7.1}},
		}})
	})
	r := testApp(t, dir, "", "metrics", "--since", "2d")
	out := r.out.String()
	if r.code != 0 || query != "hours=48" {
		t.Fatalf("exit %d, asked %q: %s", r.code, query, r.err.String())
	}
	if !strings.Contains(out, "web      12.5     0.4%    -    80 ms") || !strings.Contains(out, "7.1%") {
		t.Errorf("printed\n%s", out)
	}
	for _, wrong := range []string{"soon", "0h", "31d"} {
		if r := testApp(t, dir, "", "metrics", "--since", wrong); r.code == 0 {
			t.Errorf("--since %s was taken", wrong)
		}
	}
}

func TestAlerts(t *testing.T) {
	f, dir := metricsSetup(t)
	base := "/projects/" + projectID + "/alerts"
	alert := map[string]any{"id": "a1", "summary": "error rate above 5% over 10 minutes", "firing": true, "firing_service": "web"}
	f.json("GET "+base, 200, []any{alert})
	f.json("POST "+base, 201, alert)
	f.json("DELETE "+base+"/a1", 204, nil)
	r := testApp(t, dir, "", "alerts", "add", "error-rate", "--above", "5", "--over", "10m", "--no-email")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	got := f.body("POST " + base)
	if got["metric"] != "error_rate" || got["threshold"] != 5.0 || got["window_minutes"] != 10.0 || got["email"] != false {
		t.Errorf("sent %v", got)
	}
	if r := testApp(t, dir, "", "alerts"); !strings.Contains(r.out.String(), "of any service: firing for web") {
		t.Errorf("listed %s", r.out.String())
	}
	if r := testApp(t, dir, "", "alerts", "rm", "a1"); r.code != 0 {
		t.Errorf("rm: %s", r.err.String())
	}
	for _, wrong := range [][]string{{"add", "cpu"}, {"add", "cpu", "--above", "1", "--below", "2"}, {"ls", "--above", "1"}} {
		if r := testApp(t, dir, "", append([]string{"alerts"}, wrong...)...); r.code == 0 {
			t.Errorf("alerts %v was taken", wrong)
		}
	}
}
