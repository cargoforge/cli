package cli

import (
	"strings"
	"testing"
)

func TestLinks(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	path := "/projects/" + projectID + "/links"
	link := map[string]any{
		"id": "l1", "direction": "out", "source": map[string]string{"id": projectID, "name": "shop"},
		"target": map[string]string{"id": "p2", "name": "shared"}, "service": "pg", "port": 5432,
		"name": "db", "address": "10.127.0.1", "state": "waiting", "detail": "shared isn't running",
		"needs_deploy": true, "created_at": "2026-12-29T10:00:00Z",
	}
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{projectLinksFlag: false}})
	if r := testApp(t, dir, "", "links", "add", "shared/pg"); r.code == 0 {
		t.Fatalf("worked with the flag off: %s", r.out.String())
	}
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{projectLinksFlag: true}})
	f.json("POST "+path, 201, link)
	r := testApp(t, dir, "", "links", "add", "shared/pg:5432", "--name", "db")
	if r.code != 0 || !strings.Contains(r.out.String(), "at db:5432") || !strings.Contains(r.out.String(), "10.127.0.1:5432") {
		t.Fatalf("add: %s %s", r.out.String(), r.err.String())
	}
	for _, wrong := range []string{"pg", "/pg", "shared/", "shared/pg:x", "shared/pg:5432x"} {
		if r := testApp(t, dir, "", "links", "add", wrong); r.code == 0 {
			t.Fatalf("took %q", wrong)
		}
	}

	f.json("GET "+path, 200, []any{link})
	if r := testApp(t, dir, "", "links"); r.code != 0 || !strings.Contains(r.out.String(), "shared/pg") ||
		!strings.Contains(r.out.String(), "waiting: shared isn't running") {
		t.Fatalf("ls: %s %s", r.out.String(), r.err.String())
	}
	if r := testApp(t, dir, "", "links", "rm", "other"); r.code == 0 {
		t.Fatal("removed one that isn't there")
	}
	f.json("DELETE "+path+"/l1", 204, nil)
	if r := testApp(t, dir, "", "links", "rm", "db"); r.code != 0 || !strings.Contains(r.out.String(), "no longer reaches") {
		t.Fatalf("rm: %s %s", r.out.String(), r.err.String())
	}
}
