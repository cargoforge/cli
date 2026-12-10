package cli

import (
	"strings"
	"testing"
	"time"
)

func deadManStatus(interval any, deadline any) map[string]any {
	return map[string]any{
		"encrypted": true, "is_locked": false, "encryption_locked_reason": nil,
		"dead_man_interval_hours": interval, "dead_man_deadline": deadline,
	}
}

func TestDeadManOnSendsTheIntervalAndWarnsAboutTheKey(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /projects/"+projectID, 200, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.json("PUT /projects/"+projectID+"/encryption/settings", 200,
		deadManStatus(168, time.Now().Add(168*time.Hour)))

	r := testApp(t, dir, "", "dead-man", "on", "7d")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if got := f.body("PUT /projects/" + projectID + "/encryption/settings"); got["dead_man_interval_hours"] != float64(168) {
		t.Errorf("sent %v", got)
	}
	for _, want := range []string{"every 7 days", "Locks in", "recovery key"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, r.out.String())
		}
	}
}

func TestDeadManCheckIn(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /projects/"+projectID, 200, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.json("POST /projects/"+projectID+"/encryption/check-in", 200,
		deadManStatus(24, time.Now().Add(24*time.Hour)))

	r := testApp(t, dir, "", "dead-man", "check-in")

	if r.code != 0 || !f.called("POST /projects/"+projectID+"/encryption/check-in") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if !strings.Contains(r.out.String(), "every 1 day") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestDeadManOffSendsNull(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /projects/"+projectID, 200, map[string]any{"id": projectID, "name": "shop", "status": "active"})
	f.json("PUT /projects/"+projectID+"/encryption/settings", 200, deadManStatus(nil, nil))

	r := testApp(t, dir, "", "dead-man", "off")

	got := f.body("PUT /projects/" + projectID + "/encryption/settings")
	if v, ok := got["dead_man_interval_hours"]; r.code != 0 || !ok || v != nil {
		t.Fatalf("exit %d, sent %v", r.code, got)
	}
	if !strings.Contains(r.out.String(), "switch off") {
		t.Errorf("output:\n%s", r.out.String())
	}
}

func TestParseInterval(t *testing.T) {
	for in, want := range map[string]int{"7d": 168, "24h": 24, "36h": 36, "90d": 2160, "1.5d": 36} {
		if got, err := parseInterval(in); err != nil || got != want {
			t.Errorf("parseInterval(%q) = %d, %v", in, got, err)
		}
	}
	for _, in := range []string{"23h", "91d", "1h30m25h", "soon", "24.5h"} {
		if _, err := parseInterval(in); err == nil {
			t.Errorf("parseInterval(%q) accepted", in)
		}
	}
}
