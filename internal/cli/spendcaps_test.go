package cli

import (
	"strings"
	"testing"
)

func spendCapsFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{spendCapsFlag: on}, "early_access": false,
	})
}

func capsReply(extra map[string]any) map[string]any {
	reply := map[string]any{
		"project_id": projectID, "kind": "standard", "spend_cap_cents": 500,
		"preview_spend_cap_cents": 100, "branch_spend_cap_cents": nil, "run_spend_cap_cents": 5,
		"parent_preview_spend_cap_cents": nil, "parent_branch_spend_cap_cents": nil,
		"spent_cents": 120, "reached": nil,
	}
	for k, v := range extra {
		reply[k] = v
	}
	return reply
}

func TestSpendCapsWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	spendCapsFlagOn(f, false)

	r := testApp(t, dir, "", "spend-caps", "set", "--cap", "5")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("PUT /projects/" + projectID + "/spend-caps") {
		t.Fatal("changed the caps while the flag is off")
	}
}

func TestSpendCapsShowsEachCap(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	spendCapsFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/spend-caps", 200, capsReply(map[string]any{
		"reached": map[string]any{"kind": "project", "spent_cents": 500, "cap_cents": 500, "branch": nil},
	}))

	r := testApp(t, dir, "", "spend-caps")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"shop: $1.20 spent this billing period",
		"project cap:  $5.00",
		"per preview:  $1.00",
		"per branch:   none",
		"per run:      $0.05",
		"At its cap: $5.00 of $5.00",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestSpendCapsSetSendsOnlyWhatsGiven(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	spendCapsFlagOn(f, true)
	f.project()
	path := "PUT /projects/" + projectID + "/spend-caps"
	f.json(path, 200, capsReply(nil))

	r := testApp(t, dir, "", "spend-caps", "set", "--cap", "$5", "--run", "off", "--json")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	sent := f.body(path)
	if len(sent) != 2 || sent["spend_cap_cents"] != float64(500) || sent["run_spend_cap_cents"] != nil {
		t.Fatalf("sent %v", sent)
	}
	if _, ok := sent["run_spend_cap_cents"]; !ok {
		t.Fatalf("off wasn't sent as null: %v", sent)
	}
}

func TestParseDollars(t *testing.T) {
	for in, want := range map[string]int64{"5": 500, "5.5": 550, "$0.05": 5, ".25": 25, "12.00": 1200} {
		got, err := parseDollars(in)
		if err != nil || got == nil || *got != want {
			t.Errorf("%q: got %v %v, want %d", in, got, err, want)
		}
	}
	if got, err := parseDollars("off"); err != nil || got != nil {
		t.Errorf("off: got %v %v", got, err)
	}
	for _, bad := range []string{"-1", "1.234", "five", "1."} {
		if _, err := parseDollars(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}
