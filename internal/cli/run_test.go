package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func oneOffAPI(t *testing.T, on bool) (*fakeAPI, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"one_off_runs": on}})
	return f, dir
}

func TestRunWaitsPrintsTheOutputAndExitsWithItsCode(t *testing.T) {
	f, dir := oneOffAPI(t, true)
	f.json("POST /projects/"+projectID+"/runs", 202, map[string]any{"id": "r1", "service": "web", "status": "queued"})
	polls := 0
	f.on("GET /projects/"+projectID+"/runs/r1", func(w http.ResponseWriter, _ *http.Request) {
		polls++
		run := map[string]any{"id": "r1", "service": "web", "status": "running"}
		if polls > 1 {
			run = map[string]any{"id": "r1", "service": "web", "status": "failed", "exit_code": 2, "logs": "rake aborted!"}
		}
		_ = json.NewEncoder(w).Encode(run)
	})

	r := testApp(t, dir, "", "run", "--timeout", "2m", "web", "rake", "db:migrate", "--trace")

	if r.code != 2 || r.out.String() != "rake aborted!\n" {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	body := f.body("POST /projects/" + projectID + "/runs")
	command, _ := body["command"].([]any)
	if body["service"] != "web" || body["timeout_seconds"] != float64(120) || len(command) != 3 || command[2] != "--trace" {
		t.Errorf("body = %v", body)
	}
}

func TestRunWithoutACommandRunsTheServicesOwn(t *testing.T) {
	f, dir := oneOffAPI(t, true)
	f.json("POST /projects/"+projectID+"/runs", 202, map[string]any{"id": "r1", "service": "worker", "status": "queued"})
	f.json("GET /projects/"+projectID+"/runs/r1", 200, map[string]any{"id": "r1", "service": "worker", "status": "succeeded", "exit_code": 0, "logs": "done\n"})

	r := testApp(t, dir, "", "run", "worker")

	if r.code != 0 || r.out.String() != "done\n" {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if _, ok := f.body("POST /projects/" + projectID + "/runs")["command"]; ok {
		t.Error("sent a command")
	}
}

func TestRunDetachAndTheFlagOff(t *testing.T) {
	f, dir := oneOffAPI(t, true)
	f.json("POST /projects/"+projectID+"/runs", 202, map[string]any{"id": "r9", "service": "web", "status": "queued"})
	r := testApp(t, dir, "", "run", "-d", "web", "true")
	if r.code != 0 || !strings.Contains(r.out.String(), "runs show r9") || f.called("GET /projects/"+projectID+"/runs/r9") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}

	f, dir = oneOffAPI(t, false)
	r = testApp(t, dir, "", "run", "web", "true")
	if r.code != 1 || !strings.Contains(r.err.String(), "still rolling out") || f.called("POST /projects/"+projectID+"/runs") {
		t.Errorf("flag off: exit %d, err %q", r.code, r.err.String())
	}
	if r = testApp(t, dir, "", "run", "--timeout", "2s", "web", "true"); r.code != exitUsage || !strings.Contains(r.err.String(), "10s to 1h") {
		t.Errorf("short timeout: exit %d, err %q", r.code, r.err.String())
	}
}

func TestRunsListsAndShows(t *testing.T) {
	f, dir := oneOffAPI(t, true)
	f.json("GET /projects/"+projectID+"/runs", 200, []map[string]any{
		{"id": "r1", "service": "web", "command": []string{"rake", "db:migrate"}, "status": "succeeded", "exit_code": 0, "created_at": "2026-12-25T10:00:00Z"},
	})
	f.json("GET /projects/"+projectID+"/runs/r1", 200, map[string]any{"id": "r1", "service": "web", "status": "succeeded", "exit_code": 0, "logs": "migrated"})

	r := testApp(t, dir, "", "runs")
	if r.code != 0 || !strings.Contains(r.out.String(), "rake db:migrate") || !strings.Contains(r.out.String(), "succeeded (exit 0)") {
		t.Errorf("ls: exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	r = testApp(t, dir, "", "runs", "show", "r1")
	if r.code != 0 || r.out.String() != "migrated\n" {
		t.Errorf("show: exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}
