package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const forkID = "33333333-3333-3333-3333-333333333333"

func forkFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"project_forks": on}})
}

func TestForkCopiesTheLinkedProjectAndWaits(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	forkFlagOn(f, true)
	f.project()
	f.json("POST /projects/"+projectID+"/fork", 201, map[string]any{"id": forkID, "name": "shop-pg17", "status": "active"})
	f.json("GET /projects/"+forkID+"/deployments", 200, []map[string]any{{"id": deploymentID, "version": 1, "desired_state": "running"}})
	steps := []map[string]any{
		{"actual_state": "unknown", "data_load": "waiting"},
		{"actual_state": "unknown", "data_load": "loading"},
		{"actual_state": "running", "data_load": "done"},
	}
	f.on("GET /projects/"+forkID+"/deployments/"+deploymentID, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(steps[0])
		if len(steps) > 1 {
			steps = steps[1:]
		}
	})
	f.json("GET /projects/"+forkID+"/endpoints", 200, []map[string]any{{"service_name": "web", "hostname": "web-x.cargoforge.app"}})

	r := testApp(t, dir, "", "fork", "shop-pg17", "--ttl", "1h")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	body := f.body("POST /projects/" + projectID + "/fork")
	if body["name"] != "shop-pg17" || body["ttl_seconds"] != float64(3600) {
		t.Fatalf("sent %v", body)
	}
	for _, want := range []string{"copying the data", "loading the data into its volumes", "https://web-x.cargoforge.app"} {
		if !strings.Contains(r.out.String(), want) {
			t.Fatalf("no %q in:\n%s", want, r.out.String())
		}
	}
	link, err := readLink(dir)
	if err != nil || link.ProjectID != projectID {
		t.Fatalf("the folder's link changed: %v %v", link, err)
	}
}

func TestForkNeedsANameAndItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	forkFlagOn(f, false)

	if r := testApp(t, dir, "", "fork"); r.code == 0 || !strings.Contains(r.err.String(), "name the copy") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if r := testApp(t, dir, "", "fork", "copy"); r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}
