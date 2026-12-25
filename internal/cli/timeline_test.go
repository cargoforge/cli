package cli

import (
	"net/http"
	"strings"
	"testing"
)

func timelineFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"run_timeline": on}, "early_access": false,
	})
}

func sampleTimeline() map[string]any {
	return map[string]any{
		"job_id": "j1", "job_type": "deploy", "status": "failed", "deployment_version": 7,
		"attempt": 2, "attempts": []int{1, 2}, "total_ms": 12000, "recorded": true,
		"cache_hits": 1, "cache_checks": 2, "layers_cached": 3, "layers_total": 4,
		"steps": []map[string]any{
			{"kind": "queue", "name": "wait for a server", "offset_ms": 0, "duration_ms": 300, "status": "ok", "source": "control_plane"},
			{"kind": "pull", "name": "pull web", "service": "web", "offset_ms": 300, "duration_ms": 200, "status": "ok",
				"source": "worker", "cache_hit": true},
			{"kind": "build", "name": "build api", "service": "api", "offset_ms": 500, "duration_ms": 6000, "status": "ok",
				"source": "worker", "slowest": true, "layers": []map[string]any{
					{"step": "RUN npm ci", "cached": true}, {"step": "COPY . .", "cached": false}}},
			{"kind": "test_gate", "name": "web waits for tests", "service": "tests", "offset_ms": 6500, "duration_ms": 5500,
				"status": "failed", "source": "worker", "failing": true, "detail": "exit code 1"},
		},
	}
}

func TestTimelineWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	timelineFlagOn(f, false)

	r := testApp(t, dir, "", "timeline")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestTimelineDrawsTheLatestRunAsAWaterfall(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	timelineFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/timeline", 200, sampleTimeline())

	r := testApp(t, dir, "", "timeline", "--layers")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"deploy of v7: failed, 12.0s (attempt 2 of 2)",
		"x web waits for tests",
		"failed: exit code 1",
		"* build api",
		"1 of 2 steps cached",
		"cached RUN npm ci",
		"built  COPY . .",
		"Cache: 1 of 2 images were already on the server; 3 of 4 build steps came from the cache.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	lines := strings.Split(out, "\n")
	if !strings.Contains(lines[1], "[=") {
		t.Errorf("the first step should start at the left edge: %q", lines[1])
	}
}

func TestTimelineOfAGivenJobAndAttempt(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	timelineFlagOn(f, true)
	f.project()
	var query string
	f.on("GET /projects/"+projectID+"/timeline", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"job_id":"j1","job_type":"build","status":"succeeded","deployment_version":3,` +
			`"attempt":1,"attempts":[1],"total_ms":900,"recorded":false,"steps":[]}`))
	})

	r := testApp(t, dir, "", "timeline", "j1", "--attempt", "1")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if query != "attempt=1&job_id=j1" {
		t.Errorf("query %q", query)
	}
	if !strings.Contains(r.out.String(), "didn't send its steps") {
		t.Errorf("no note about the missing steps:\n%s", r.out.String())
	}
}

func TestTimelineRunsListsTheLatestBuildsAndDeploys(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	timelineFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/timeline/runs", 200, []map[string]any{
		{"job_id": "j2", "job_type": "deploy", "status": "failed", "deployment_version": 8, "total_ms": 61000,
			"failing_step": "start web"},
		{"job_id": "j1", "job_type": "build", "status": "succeeded", "deployment_version": 8, "total_ms": 4200},
	})

	r := testApp(t, dir, "", "timeline", "--runs")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	if !strings.Contains(out, "1m01s  failed at: start web") || !strings.Contains(out, "j1  build") {
		t.Errorf("unexpected list:\n%s", out)
	}
}

func TestBarStaysInsideItsWidth(t *testing.T) {
	for _, c := range [][3]int64{{0, 0, 10}, {9, 1, 10}, {10, 5, 10}, {0, 100, 10}, {5, 0, 0}} {
		if got := bar(c[0], c[1], c[2]); len(got) != timelineBarWidth || !strings.Contains(got, "=") {
			t.Errorf("bar%v = %q", c, got)
		}
	}
}
