package cli

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func logSearchOn(f *fakeAPI) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{logSearchFlag: true}, "early_access": false,
	})
}

func TestLogsSearchReadsEveryPage(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	logSearchOn(f)
	f.project()
	var queries []string
	f.on("GET /projects/"+projectID+"/logs/search", func(w http.ResponseWriter, r *http.Request) {
		queries = append(queries, r.URL.RawQuery)
		line := map[string]any{"time": "2026-12-28T10:00:02.000000000Z", "container": "web", "text": "newer boom"}
		page := map[string]any{"lines": []any{line}, "before": "2026-12-28T10:00:02.000000000Z"}
		if r.URL.Query().Get("before") != "" {
			line["text"] = "older boom"
			page["before"] = nil
		}
		writeJSON(w, 200, page)
	})
	r := testApp(t, dir, "", "logs", "web", "--search", "boom", "--since", "2h")
	out := r.out.String()
	if r.code != 0 || !strings.Contains(out, "web | older boom\n") || strings.Index(out, "older") > strings.Index(out, "newer") {
		t.Fatalf("exit %d: %s%s", r.code, out, r.err.String())
	}
	if len(queries) != 2 || !strings.Contains(queries[0], "q=boom") || !strings.Contains(queries[0], "service=web") || !strings.Contains(queries[0], "since=20") {
		t.Errorf("asked %v", queries)
	}
	if r := testApp(t, dir, "", "logs", "--search", "x", "-f"); r.code == 0 {
		t.Error("--search went with -f")
	}
}

func TestLogDrains(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	logSearchOn(f)
	f.project()
	base := "/projects/" + projectID + "/log-drains"
	drain := map[string]any{"id": "d1", "url": "https://logs.example.com/in", "format": "json", "failing": true, "last_error": "the receiver answered 403"}
	f.json("GET "+base, 200, []any{drain})
	f.json("POST "+base, 201, drain)
	f.json("POST "+base+"/d1/test", 200, map[string]any{"ok": false, "error": "the receiver answered 403"})
	if r := testApp(t, dir, "Authorization: Bearer k:1\n", "log-drains", "add", "https://logs.example.com/in", "--header", "-"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if got := f.body("POST " + base); got["header_name"] != "Authorization" || got["header_value"] != "Bearer k:1" {
		t.Errorf("sent %v", got)
	}
	if r := testApp(t, dir, "", "log-drains"); !strings.Contains(r.out.String(), "failing: the receiver answered 403") {
		t.Errorf("listed %s", r.out.String())
	}
	if r := testApp(t, dir, "", "log-drains", "test", "https://logs.example.com/in"); r.code == 0 {
		t.Error("a failed test passed")
	}
}

func TestPastTime(t *testing.T) {
	now := time.Date(2027, 1, 31, 12, 0, 0, 0, time.UTC)
	for text, want := range map[string]time.Time{
		"2h": now.Add(-2 * time.Hour), "3d": now.AddDate(0, 0, -3), "2027-01-31T09:30:00Z": now.Add(-150 * time.Minute),
	} {
		if got, err := pastTime(text, now); err != nil || !got.Equal(want) {
			t.Errorf("%s is %v (%v)", text, got, err)
		}
	}
	if _, err := pastTime("soon", now); err == nil {
		t.Error("soon is a time")
	}
}
