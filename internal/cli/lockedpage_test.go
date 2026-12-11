package cli

import (
	"strings"
	"testing"
)

func lockedPageFixtures(t *testing.T, flagOn bool) (*fakeAPI, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"locked_page": flagOn}})
	f.json("GET /projects/"+projectID, 200, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	return f, dir
}

func TestLockedPageSetSendsOnlyWhatsGiven(t *testing.T) {
	f, dir := lockedPageFixtures(t, true)
	f.json("PUT /projects/"+projectID+"/encryption/settings", 200, map[string]any{
		"encrypted": true, "is_locked": false, "locked_page_title": "Moving house",
		"locked_page_message": nil, "locked_page_link": nil,
	})

	r := testApp(t, dir, "", "locked-page", "set", "--title", "Moving house")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	got := f.body("PUT /projects/" + projectID + "/encryption/settings")
	if len(got) != 1 || got["locked_page_title"] != "Moving house" {
		t.Errorf("sent %v", got)
	}
	for _, want := range []string{"Moving house", "temporarily unavailable"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, r.out.String())
		}
	}
}

func TestLockedPageClearEmptiesEveryField(t *testing.T) {
	f, dir := lockedPageFixtures(t, true)
	f.json("PUT /projects/"+projectID+"/encryption/settings", 200, map[string]any{"encrypted": true})

	r := testApp(t, dir, "", "locked-page", "clear")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	got := f.body("PUT /projects/" + projectID + "/encryption/settings")
	if got["locked_page_title"] != "" || got["locked_page_message"] != "" || got["locked_page_link"] != "" {
		t.Errorf("sent %v", got)
	}
	if !strings.Contains(r.out.String(), "Temporarily unavailable") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestLockedPageWaitsForItsFlag(t *testing.T) {
	_, dir := lockedPageFixtures(t, false)

	r := testApp(t, dir, "", "locked-page")

	if r.code == 0 || !strings.Contains(r.err.String(), "rolling out") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}
