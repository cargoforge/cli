package cli

import (
	"net/http"
	"strings"
	"testing"
)

func oidcFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{oidcFlag: on}, "early_access": false,
	})
}

// inCI: signed out, as a CI job with no stored key or CARGOFORGE_TOKEN.
func inCI(t *testing.T, f *fakeAPI) {
	t.Helper()
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")
	t.Setenv("CARGOFORGE_API_URL", f.srv.URL)
	t.Setenv("CARGOFORGE_PROJECT", "")
	t.Setenv("CARGOFORGE_ID_TOKEN", "")
	t.Setenv("CARGOFORGE_OIDC_AUDIENCE", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", "")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "")
}

func (f *fakeAPI) ciKey() {
	f.json("POST /ci/token", 200, map[string]any{
		"token": "ci.key", "token_id": "k1", "expires_at": "2099-01-01T00:00:00Z",
		"project_id": projectID, "project_name": "shop", "repository": "acme/web", "ref": "refs/heads/main",
	})
}

func TestCiTrustWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	oidcFlagOn(f, false)

	r := testApp(t, dir, "", "ci", "trust", "add", "--github", "acme/web")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /projects/" + projectID + "/ci-trusts") {
		t.Fatal("added a trust while the flag is off")
	}
}

func TestCiTrustAddSendsTheRepositoryAndRef(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	oidcFlagOn(f, true)
	f.project()
	path := "POST /projects/" + projectID + "/ci-trusts"
	f.json(path, 201, map[string]any{
		"id": "t1", "provider": "github", "repository": "acme/web", "ref": "refs/heads/main",
		"environment": "production",
	})

	r := testApp(t, dir, "", "ci", "trust", "add", "--github", "acme/web", "--ref", "main", "--environment", "production")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	sent := f.body(path)
	if sent["provider"] != "github" || sent["repository"] != "acme/web" || sent["ref"] != "main" || sent["environment"] != "production" {
		t.Fatalf("sent %v", sent)
	}
	if !strings.Contains(r.out.String(), "github acme/web main, environment production may now deploy shop") {
		t.Fatalf("output: %s", r.out.String())
	}
}

func TestCiTrustAddNeedsOneRepository(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	oidcFlagOn(f, true)
	f.project()

	for _, args := range [][]string{
		{"ci", "trust", "add"},
		{"ci", "trust", "add", "--github", "a/b", "--gitlab", "c/d"},
	} {
		r := testApp(t, dir, "", args...)
		if r.code == 0 {
			t.Fatalf("%v: exit 0", args)
		}
	}
}

func TestCiTrustListsAndRemoves(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	oidcFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/ci-trusts", 200, map[string]any{
		"audience": "https://api.example",
		"trusts": []map[string]any{
			{"id": "t1", "provider": "github", "repository": "acme/web", "ref": nil, "environment": nil},
		},
	})
	f.on("DELETE /projects/"+projectID+"/ci-trusts/t1", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	r := testApp(t, dir, "", "ci", "trust", "ls")
	if r.code != 0 || !strings.Contains(r.out.String(), "t1  github acme/web (any branch or tag)") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	r = testApp(t, dir, "", "ci", "trust", "rm", "t1")
	if r.code != 0 || !f.called("DELETE /projects/"+projectID+"/ci-trusts/t1") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestInGithubActionsTheJobsTokenIsTradedForAKey(t *testing.T) {
	f := newFakeAPI(t)
	inCI(t, f)
	dir := t.TempDir()
	linked(t, dir)
	var audience, auth string
	f.on("GET /gh-token", func(w http.ResponseWriter, r *http.Request) {
		audience, auth = r.URL.Query().Get("audience"), r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"value":"github.identity"}`))
	})
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_URL", f.srv.URL+"/gh-token?api-version=2.0")
	t.Setenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN", "runner-secret")
	f.ciKey()
	var used string
	f.on("GET /projects/"+projectID, func(w http.ResponseWriter, r *http.Request) {
		used = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"` + projectID + `","name":"shop","status":"active"}`))
	})
	f.json("GET /projects/"+projectID+"/deployments", 200, []map[string]any{})
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "status")

	if audience != f.srv.URL || auth != "Bearer runner-secret" {
		t.Fatalf("asked GitHub for audience %q with %q", audience, auth)
	}
	if got := f.body("POST /ci/token")["token"]; got != "github.identity" {
		t.Fatalf("traded %v", got)
	}
	if used != "Bearer ci.key" {
		t.Fatalf("called the API with %q (exit %d: %s)", used, r.code, r.err.String())
	}
}

func TestAnIdTokenFromAnyCiIsTraded(t *testing.T) {
	f := newFakeAPI(t)
	inCI(t, f)
	t.Setenv("CARGOFORGE_ID_TOKEN", "gitlab.identity")
	t.Setenv("CARGOFORGE_PROJECT", "shop")
	f.ciKey()
	f.json("GET /projects", 200, []map[string]any{{"id": projectID, "name": "shop", "status": "active"}})
	f.json("GET /projects/"+projectID+"/deployments", 200, []map[string]any{})
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})
	f.project()

	testApp(t, t.TempDir(), "", "status")

	sent := f.body("POST /ci/token")
	if sent["token"] != "gitlab.identity" || sent["project"] != "shop" || sent["project_id"] != nil {
		t.Fatalf("sent %v", sent)
	}
}

func TestOutsideCiNothingIsTraded(t *testing.T) {
	f := newFakeAPI(t)
	inCI(t, f)

	r := testApp(t, t.TempDir(), "", "status")

	if r.code == 0 || !strings.Contains(r.err.String(), "not signed in") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /ci/token") {
		t.Fatal("traded with no identity token")
	}
}

func TestARefusedTradeSaysWhy(t *testing.T) {
	f := newFakeAPI(t)
	inCI(t, f)
	t.Setenv("CARGOFORGE_ID_TOKEN", "x")
	f.json("POST /ci/token", 403, map[string]any{"detail": map[string]any{
		"message": "No project trusts github jobs of acme/web", "code": "no_trust",
	}})

	r := testApp(t, t.TempDir(), "", "status")

	if r.code == 0 || !strings.Contains(r.err.String(), "No project trusts github jobs of acme/web") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestLooksLikeID(t *testing.T) {
	if !looksLikeID(projectID) && len(projectID) == 36 {
		t.Fatal("a project id isn't an id")
	}
	if looksLikeID("shop") || looksLikeID("123e4567-e89b-12d3-a456-42661417400g") {
		t.Fatal("a name is an id")
	}
}
