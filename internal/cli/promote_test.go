package cli

import (
	"strings"
	"testing"
)

const stagingID = "33333333-3333-3333-3333-333333333333"

func promoteSetup(t *testing.T, flagOn bool) (*fakeAPI, string) {
	t.Helper()
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{promoteFlag: flagOn}, "early_access": false,
	})
	f.project()
	f.json("GET /projects", 200, []map[string]any{
		{"id": projectID, "name": "shop", "status": "active"},
		{"id": stagingID, "name": "shop-staging", "status": "active"},
	})
	return f, dir
}

func TestPromoteWaitsForItsFlag(t *testing.T) {
	f, dir := promoteSetup(t, false)

	r := testApp(t, dir, "", "promote", "--from", "shop-staging")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /projects/" + projectID + "/deployments/promote") {
		t.Fatal("promoted while the flag is off")
	}
}

func TestPromoteSendsTheSourceAndVersionThenWaits(t *testing.T) {
	f, dir := promoteSetup(t, true)
	f.json("POST /projects/"+projectID+"/deployments/promote", 201, map[string]any{
		"id": deploymentID, "version": 4, "promoted_from": map[string]any{"version": 7},
	})
	f.deployment("starting", "running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "promote", "--from", "shop-staging", "v7")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	if !strings.Contains(out, "Promoting v7 of shop-staging to shop, as version 4") || !strings.Contains(out, "Deployed.") {
		t.Errorf("out %q", out)
	}
	body := f.body("POST /projects/" + projectID + "/deployments/promote")
	if body["from_project_id"] != stagingID || body["version"] != float64(7) {
		t.Errorf("sent %v", body)
	}
}

func TestPromoteWithoutAVersionLeavesItToTheServer(t *testing.T) {
	f, dir := promoteSetup(t, true)
	f.json("POST /projects/"+projectID+"/deployments/promote", 201, map[string]any{
		"id": "d9", "version": 2, "promoted_from": map[string]any{"version": 3},
	})

	r := testApp(t, dir, "", "promote", "--from", stagingID, "--detach")

	if r.code != 0 || !strings.Contains(r.out.String(), "v3 of shop-staging") {
		t.Fatalf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if _, sent := f.body("POST /projects/" + projectID + "/deployments/promote")["version"]; sent {
		t.Error("sent a version nobody asked for")
	}
}

func TestPromoteRefusesTheSameProjectAndAMissingOne(t *testing.T) {
	_, dir := promoteSetup(t, true)

	if r := testApp(t, dir, "", "promote", "--from", "shop"); r.code != 1 || !strings.Contains(r.err.String(), "cargoforge rollback") {
		t.Errorf("same: exit %d, err %q", r.code, r.err.String())
	}
	if r := testApp(t, dir, "", "promote", "--from", "nope"); r.code != exitNotFound || !strings.Contains(r.err.String(), `no project "nope"`) {
		t.Errorf("missing: exit %d, err %q", r.code, r.err.String())
	}
	if r := testApp(t, dir, "", "promote"); r.code == 0 || !strings.Contains(r.err.String(), "usage") {
		t.Errorf("no --from: exit %d, err %q", r.code, r.err.String())
	}
}
