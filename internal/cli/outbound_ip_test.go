package cli

import (
	"strings"
	"testing"
)

func TestEgressIP(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	path := "/projects/" + projectID + "/outbound-ip"
	none := map[string]any{"address": nil, "state": "none", "since": nil}
	f.json("GET "+path, 200, none)
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{outboundIPsFlag: false}})
	if r := testApp(t, dir, "", "egress", "ip"); r.code == 0 {
		t.Fatalf("worked with the flag off: %s", r.out.String())
	}
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{outboundIPsFlag: true}})
	if r := testApp(t, dir, "", "egress", "ip"); r.code != 0 || !strings.Contains(r.out.String(), "No static outbound IP") {
		t.Fatalf("none: %s %s", r.out.String(), r.err.String())
	}

	active := map[string]any{"address": "51.1.2.3", "state": "active", "since": "2026-12-28T10:00:00Z"}
	f.json("PUT "+path, 200, active)
	f.json("GET "+path, 200, active)
	r := testApp(t, dir, "", "egress", "ip", "on")
	if r.code != 0 || !strings.Contains(r.out.String(), "Outbound IP: 51.1.2.3") || !strings.Contains(r.out.String(), "Active") {
		t.Fatalf("on: %s %s", r.out.String(), r.err.String())
	}

	// Giving it up can't be undone, so a script has to say it means it.
	if r := testApp(t, dir, "", "egress", "ip", "off"); r.code == 0 || !strings.Contains(r.err.String(), "--yes") {
		t.Fatalf("off without --yes: %s %s", r.out.String(), r.err.String())
	}
	f.json("DELETE "+path, 200, none)
	if r := testApp(t, dir, "", "egress", "ip", "off", "--yes"); r.code != 0 {
		t.Fatalf("off: %s", r.err.String())
	}
	if r := testApp(t, dir, "", "egress", "ip", "maybe"); r.code == 0 {
		t.Fatal("took a word it doesn't know")
	}
}
