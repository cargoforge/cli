package cli

import (
	"strings"
	"testing"
)

const snapshotID = "55555555-5555-5555-5555-555555555555"

func snapshotsFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"sandbox_snapshots": on}})
}

func madeUpSnapshot(state string, sandboxes []map[string]any) map[string]any {
	return map[string]any{
		"id": snapshotID, "project_id": projectID, "name": "before pg17", "state": state,
		"error": nil, "has_data": true, "size_bytes": 2048, "services": []string{"db", "web"},
		"built": false, "variables": 2, "created_at": "2026-12-25T10:00:00Z",
		"data_frozen_at": "2026-12-25T10:00:01Z",
		"expires_at":     "2027-01-01T10:00:00Z", "sandboxes": sandboxes,
	}
}

func TestSnapshotWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	snapshotsFlagOn(f, false)

	r := testApp(t, dir, "", "snapshot")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestSnapshotCreateForkShowAndRemove(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	snapshotsFlagOn(f, true)
	shopProject(f, nil)
	base := "/projects/" + projectID + "/snapshots"
	f.json("POST "+base, 201, madeUpSnapshot("making", []map[string]any{}))
	f.json("GET "+base, 200, []any{madeUpSnapshot("ready", []map[string]any{
		{"id": "p1", "name": "trial-1", "status": "active", "expires_at": "2026-12-25T11:00:00Z"},
	})})
	f.json("POST "+base+"/"+snapshotID+"/forks", 201, map[string]any{
		"snapshot": madeUpSnapshot("ready", nil),
		"sandboxes": []map[string]any{
			{"id": "p1", "name": "trial-1", "status": "active", "expires_at": "2026-12-25T11:00:00Z"},
			{"id": "p2", "name": "trial-2", "status": "active", "expires_at": "2026-12-25T11:00:00Z"},
		},
	})
	f.json("DELETE "+base+"/"+snapshotID, 204, nil)

	r := testApp(t, dir, "", "snapshot", "create", "--name", "before pg17")
	if r.code != 0 || !strings.Contains(r.out.String(), "Took snapshot 55555555 of shop") ||
		!strings.Contains(r.out.String(), "the sandboxes wait for the copy") ||
		strings.Contains(r.out.String(), "aren't frozen yet") {
		t.Fatalf("create: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if got := f.body("POST " + base); got["name"] != "before pg17" {
		t.Errorf("sent %v", got)
	}

	r = testApp(t, dir, "", "snapshot", "fork", "5555", "--count", "2", "--ttl", "30m", "--prefix", "trial")
	if r.code != 0 || !strings.Contains(r.out.String(), "Forked 2 sandbox(es)") ||
		!strings.Contains(r.out.String(), "trial-2") {
		t.Fatalf("fork: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	got := f.body("POST " + base + "/" + snapshotID + "/forks")
	if got["count"] != float64(2) || got["ttl_seconds"] != float64(1800) || got["name_prefix"] != "trial" {
		t.Errorf("sent %v", got)
	}

	r = testApp(t, dir, "", "snapshot", "show", snapshotID)
	if r.code != 0 || !strings.Contains(r.out.String(), "Services: db, web") ||
		!strings.Contains(r.out.String(), "trial-1  active") ||
		!strings.Contains(r.out.String(), "nothing written after that is in it") {
		t.Fatalf("show: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "snapshot")
	if r.code != 0 || !strings.Contains(r.out.String(), "55555555  ready") {
		t.Fatalf("ls: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "snapshot", "rm", "55555555")
	if r.code != 0 || !f.called("DELETE "+base+"/"+snapshotID) {
		t.Fatalf("rm: exit %d: %s", r.code, r.err.String())
	}

	r = testApp(t, dir, "", "snapshot", "rm", "nope")
	if r.code == 0 || !strings.Contains(r.err.String(), "isn't a snapshot of shop") {
		t.Errorf("rm unknown: exit %d: %s", r.code, r.err.String())
	}
}

// The server was too busy to freeze the volumes before answering: say that
// changes made now may still reach the sandboxes (QA run de9925).
func TestSnapshotCreateSaysWhenItsVolumesArentFrozenYet(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	snapshotsFlagOn(f, true)
	shopProject(f, nil)
	base := "/projects/" + projectID + "/snapshots"
	waiting := madeUpSnapshot("making", []map[string]any{})
	waiting["data_frozen_at"] = nil
	f.json("POST "+base, 201, waiting)
	f.json("GET "+base, 200, []any{waiting})

	r := testApp(t, dir, "", "snapshot", "create")
	if r.code != 0 || !strings.Contains(r.out.String(), "aren't frozen yet") {
		t.Fatalf("create: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	r = testApp(t, dir, "", "snapshot", "show", "5555")
	if r.code != 0 || !strings.Contains(r.out.String(), "Frozen at: not yet") {
		t.Fatalf("show: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
}
