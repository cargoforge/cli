package cli

import (
	"strings"
	"testing"
)

func childKeysFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"child_api_keys": on}, "early_access": false,
	})
}

func TestChildKeysWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	childKeysFlagOn(f, false)

	r := testApp(t, t.TempDir(), "", "child-keys")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestChildKeysCreateListAndRevoke(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	childKeysFlagOn(f, true)
	f.json("GET /projects", 200, []any{map[string]any{"id": projectID, "name": "shop", "status": "active"}})
	key := map[string]any{
		"id": "k2", "name": "sub-agent", "scope": "read", "created_at": "2026-12-26T10:00:00Z",
		"expires_at": "2026-12-26T12:00:00Z", "monthly_spend_limit_cents": 250, "max_containers": 2,
		"parent_api_key_id": "k1", "project_ids": []string{projectID},
	}
	created := map[string]any{"token": "k2.made-up-secret"}
	for k, v := range key {
		created[k] = v
	}
	f.json("POST /api-keys/children", 201, created)
	f.json("GET /api-keys/children", 200, []any{key})
	revoked := map[string]any{"revoked_at": "2026-12-26T10:05:00Z"}
	for k, v := range key {
		revoked[k] = v
	}
	f.json("DELETE /api-keys/children/k2", 200, revoked)
	dir := t.TempDir()

	r := testApp(t, dir, "", "child-keys", "create", "sub-agent", "--scope", "read", "--expires", "2h",
		"--spend-limit", "2.50", "--max-containers", "2", "--project", "shop")
	if r.code != 0 || !strings.Contains(r.out.String(), "k2.made-up-secret") {
		t.Fatalf("create: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	got := f.body("POST /api-keys/children")
	projects, _ := got["project_ids"].([]any)
	if got["name"] != "sub-agent" || got["scope"] != "read" || got["expires_in_minutes"] != float64(120) ||
		got["monthly_spend_limit_cents"] != float64(250) || got["max_containers"] != float64(2) ||
		len(projects) != 1 || projects[0] != projectID {
		t.Errorf("sent %v", got)
	}

	r = testApp(t, dir, "", "child-keys")
	if r.code != 0 || !strings.Contains(r.out.String(), "k2  sub-agent (read, expires") ||
		!strings.Contains(r.out.String(), "spend limit $2.50, at most 2 containers, 1 project(s) only") {
		t.Fatalf("ls: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "child-keys", "rm", "k2")
	if r.code != 0 || !f.called("DELETE /api-keys/children/k2") {
		t.Fatalf("rm: exit %d: %s", r.code, r.err.String())
	}
}

func TestChildKeysRefusesFullScope(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	childKeysFlagOn(f, true)

	r := testApp(t, t.TempDir(), "", "child-keys", "create", "x", "--scope", "full")

	if r.code == 0 || !strings.Contains(r.err.String(), "never full") || f.called("POST /api-keys/children") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestParseLifetime(t *testing.T) {
	for in, want := range map[string]int{"30m": 30, "2h": 120, "1h30m": 90, "7d": 10080, "90s": 2} {
		if got, err := parseLifetime(in); err != nil || got != want {
			t.Errorf("%s: got %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "soon", "-1h", "0d"} {
		if _, err := parseLifetime(in); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
}
