package cli

import (
	"strings"
	"testing"
)

func TestTelemetry(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{telemetryFlag: true}, "early_access": false,
	})
	f.project()
	base := "/projects/" + projectID
	settings := map[string]any{"enabled": true, "endpoint": "https://api.example.com/otlp", "days_kept": 7, "max_stored_bytes": 100 << 20}
	f.json("GET "+base+"/otel", 200, settings)
	f.json("PUT "+base+"/otel", 200, settings)
	place := map[string]any{"id": "e1", "url": "https://api.honeycomb.io", "signals": []string{"traces"}, "failing": true, "last_error": "it answered 401"}
	f.json("GET "+base+"/otel-exports", 200, []any{place})
	f.json("POST "+base+"/otel-exports", 201, place)
	f.json("POST "+base+"/otel-exports/e1/test", 200, map[string]any{"ok": false, "error": "it answered 401"})
	f.json("GET "+base+"/app-metrics", 200, []any{map[string]any{"name": "orders", "service": "web", "kind": "counter", "series": 2}})
	f.json("GET "+base+"/app-metrics/points", 200, []any{map[string]any{
		"service": "web", "series": "plan=paid", "points": []any{[]any{"2026-12-29T10:00:00Z", 2}, []any{"2026-12-29T10:05:00Z", 4}},
	}})
	run := func(in string, args ...string) string {
		t.Helper()
		r := testApp(t, dir, in, args...)
		if r.code != 0 {
			t.Fatalf("%v: exit %d: %s", args, r.code, r.err.String())
		}
		return r.out.String()
	}
	if out := run("", "telemetry", "on"); !strings.Contains(out, "next deploy") || f.body("PUT " + base + "/otel")["enabled"] != true {
		t.Errorf("on: %s", out)
	}
	if out := run("", "telemetry"); !strings.Contains(out, "failing: it answered 401") || !strings.Contains(out, "Kept for 7 days") || !strings.Contains(out, "log-settings") {
		t.Errorf("status: %s", out)
	}
	run("x-honeycomb-team: k:1\n", "telemetry", "send", "https://api.honeycomb.io", "--header", "-", "--header", "x-other: 2", "--only", "traces, logs")
	got := f.body("POST " + base + "/otel-exports")
	headers, _ := got["headers"].(map[string]any)
	if headers["x-honeycomb-team"] != "k:1" || headers["x-other"] != "2" || len(got["signals"].([]any)) != 2 {
		t.Errorf("sent %v", got)
	}
	if r := testApp(t, dir, "", "telemetry", "test", "https://api.honeycomb.io"); r.code == 0 || !strings.Contains(r.err.String(), "401") {
		t.Error("a failed test passed")
	}
	if out := run("", "telemetry", "metrics"); !strings.Contains(out, "orders") {
		t.Errorf("metrics: %s", out)
	}
	if out := run("", "telemetry", "metrics", "orders"); !strings.Contains(out, "plan=paid  4     2       3        4") {
		t.Errorf("a metric: %s", out)
	}
	if r := testApp(t, dir, "", "telemetry", "send"); r.code == 0 {
		t.Error("send without a URL worked")
	}
}

func TestTraces(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{telemetryFlag: true}, "early_access": false,
	})
	f.project()
	base := "/projects/" + projectID
	id := strings.Repeat("ab", 16)
	trace := map[string]any{"trace_id": id, "started_at": "2026-12-29T10:00:00Z", "duration_ms": 1200, "root_name": "GET /cart", "services": []string{"db", "web"}, "spans": 3, "errors": 1}
	f.json("GET "+base+"/traces", 200, []any{trace})
	r := testApp(t, dir, "", "traces", "--slower", "1s", "--errors")
	if out := r.out.String(); r.code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "1.20s") || !strings.Contains(out, "1 failed") {
		t.Fatalf("exit %d: %s%s", r.code, out, r.err.String())
	}
	start := int64(1798000000000000)
	trace["span_list"] = []any{
		map[string]any{"id": "1", "parent": nil, "service": "web", "name": "GET /cart", "start": start, "duration": 1200000},
		map[string]any{"id": "2", "parent": "1", "service": "db", "name": "SELECT carts", "start": start + 5000, "duration": 1000000, "error": true, "message": "timed out"},
		map[string]any{"id": "3", "parent": "4", "service": "db", "name": "loop", "start": start, "duration": 1},
		map[string]any{"id": "4", "parent": "3", "service": "db", "name": "loop", "start": start, "duration": 1},
	}
	f.json("GET "+base+"/traces/"+id, 200, trace)
	r = testApp(t, dir, "", "traces", strings.ToUpper(id))
	out := r.out.String()
	if r.code != 0 || !strings.Contains(out, "  SELECT carts") || !strings.Contains(out, "failed: timed out") || strings.Count(out, "loop") != 2 {
		t.Fatalf("exit %d: %s%s", r.code, out, r.err.String())
	}
	if r := testApp(t, dir, "", "traces", "--slower", "fast"); r.code == 0 {
		t.Error("--slower fast worked")
	}
}
