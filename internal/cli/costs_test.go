package cli

import (
	"encoding/json"
	"strings"
	"testing"
)

func costsFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{costsFlag: on}, "early_access": false,
	})
}

func costsReply() map[string]any {
	totals := func(c, p, s int) map[string]any {
		return map[string]any{"cost_cents": c, "period_cost_cents": p, "seconds": s}
	}
	pr := 7
	branch := "feature/login"
	return map[string]any{
		"project_id": projectID, "kind": "standard", "expires_at": nil,
		"period_started_at": "2026-12-01T00:00:00Z",
		"total":             totals(1234, 456, 3600), "services": totals(1200, 440, 3500),
		"runs": totals(34, 16, 100),
		"versions": []map[string]any{{
			"version": 3, "created_at": "2026-12-20T10:00:00Z", "cost_cents": 900,
			"period_cost_cents": 400, "seconds": 3000,
		}},
		"cron_jobs": []map[string]any{{"name": "nightly-report", "cost_cents": 34, "runs": 4}},
		"previews": []map[string]any{{
			"pr_number": pr, "branch": branch, "open": true, "cost_cents": 250,
		}},
		"branches": []map[string]any{
			{"branch": "main", "cost_cents": 1234, "previews": 0},
			{"branch": branch, "cost_cents": 250, "previews": 1},
		},
	}
}

func TestCostsWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	costsFlagOn(f, false)

	r := testApp(t, dir, "", "costs")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("GET /projects/" + projectID + "/costs") {
		t.Fatal("asked for the costs while the flag is off")
	}
}

func TestCostsPrintsEachPart(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	costsFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/costs", 200, costsReply())

	r := testApp(t, dir, "", "costs")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"shop: $12.34 in total, $4.56 this billing period",
		"services $12.00, runs $0.34",
		"v3",
		"$9.00",
		"nightly-report",
		"4 run(s)",
		"#7",
		"feature/login",
		"open",
		"$2.50",
		"Branches:",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestCostsJSONIsTheAPIShape(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	costsFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/costs", 200, costsReply())

	r := testApp(t, dir, "", "costs", "--json")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	var got projectCosts
	if err := json.Unmarshal(r.out.Bytes(), &got); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, r.out.String())
	}
	if got.Total.CostCents != 1234 || len(got.Previews) != 1 || len(got.Branches) != 2 {
		t.Fatalf("got %+v", got)
	}
}

func TestDollarsFromCents(t *testing.T) {
	for cents, want := range map[int64]string{0: "$0.00", 5: "$0.05", 1234: "$12.34"} {
		if got := dollarsFromCents(cents); got != want {
			t.Errorf("%d: got %q, want %q", cents, got, want)
		}
	}
}
