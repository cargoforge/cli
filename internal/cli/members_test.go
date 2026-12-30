package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

func membersSetup(t *testing.T) (*fakeAPI, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{projectRolesFlag: true}, "early_access": false,
	})
	f.project()
	return f, dir
}

func TestMembers(t *testing.T) {
	f, dir := membersSetup(t)
	base := "/projects/" + projectID + "/members"
	people := []any{
		map[string]any{"user_id": "u1", "email": "me@example.com", "role": "owner"},
		map[string]any{"user_id": "u2", "email": "ann@example.com", "role": "viewer"},
	}
	f.json("GET "+base, 200, people)
	f.json("PUT "+base, 200, people)
	f.json("DELETE "+base+"/u2", 204, nil)
	if r := testApp(t, dir, "", "members"); !strings.Contains(r.out.String(), "viewer    ann@example.com") {
		t.Errorf("listed %s%s", r.out.String(), r.err.String())
	}
	if r := testApp(t, dir, "", "members", "set", "ann@example.com", "deployer"); r.code != 0 {
		t.Fatalf("set: %s", r.err.String())
	}
	if got := f.body("PUT " + base); got["email"] != "ann@example.com" || got["role"] != "deployer" {
		t.Errorf("sent %v", got)
	}
	if r := testApp(t, dir, "", "members", "rm", "Ann@example.com"); r.code != 0 {
		t.Errorf("rm: %s", r.err.String())
	}
	for _, wrong := range [][]string{{"rm", "bob@example.com"}, {"set", "ann@example.com"}, {"add", "x"}} {
		if r := testApp(t, dir, "", append([]string{"members"}, wrong...)...); r.code == 0 {
			t.Errorf("members %v was taken", wrong)
		}
	}
}

func TestEvents(t *testing.T) {
	f, dir := membersSetup(t)
	f.json("GET /projects", 200, []any{map[string]any{"id": projectID, "name": "shop", "status": "active"}})
	query := ""
	f.on("GET /activity/export", func(w http.ResponseWriter, r *http.Request) {
		query = r.URL.RawQuery
		if r.Header.Get("Authorization") != "Bearer tok.secret" {
			writeJSON(w, 401, map[string]any{"detail": "Could not validate credentials."})
			return
		}
		w.Header().Set("X-More-Before", "2026-12-01T00:00:00+00:00")
		if r.URL.Query().Get("format") == "csv" {
			_, _ = io.WriteString(w, "occurred_at,label\r\n")
			return
		}
		writeJSON(w, 200, []any{map[string]any{
			"occurred_at": "2026-12-20T10:00:00+00:00", "label": "Deploy", "status": "failed",
			"project_name": "shop", "actor_email": "ann@example.com",
		}})
	})
	r := testApp(t, dir, "", "events")
	if r.code != 0 || !strings.Contains(r.out.String(), "ann@example.com  Deploy (shop): failed") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if strings.Contains(query, "project_id") || !strings.Contains(query, "since=") {
		t.Errorf("asked %s", query)
	}
	if !strings.Contains(r.err.String(), "--until 2026-12-01T00:00:00+00:00") {
		t.Errorf("didn't say there's more: %s", r.err.String())
	}
	if r := testApp(t, dir, "", "events", "--csv", "--project", projectID); r.out.String() != "occurred_at,label\r\n" || !strings.Contains(query, "project_id="+projectID) {
		t.Errorf("csv: %q, asked %s", r.out.String(), query)
	}
	// One document: the server's, with nothing after it (platform QA,
	// Dec 30: "Extra data" after the list).
	if r := testApp(t, dir, "", "events", "--json"); r.code != 0 || !json.Valid(r.out.Bytes()) {
		t.Errorf("--json: exit %d: %q", r.code, r.out.String())
	}
	if r := testApp(t, dir, "", "events", "--csv", "--json"); r.code == 0 {
		t.Error("--csv --json was taken")
	}
}
