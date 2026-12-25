package cli

import (
	"strings"
	"testing"
)

func portsFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"every_published_port": on}, "early_access": false,
	})
}

func TestPortsWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	portsFlagOn(f, false)

	r := testApp(t, dir, "", "ports")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestPortsListsWhereEachPortIsReached(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	portsFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/ports", 200, []map[string]any{
		{"service": "web", "port": 80, "protocol": "tcp", "kind": "http", "url": "https://web-1a2b3c4d.example.app"},
		{"service": "web", "port": 8080, "protocol": "tcp", "kind": "http", "url": "https://web-p8080-1a2b3c4d.example.app"},
		{"service": "db", "port": 5432, "protocol": "tcp", "kind": "tcp", "address": "db-1a2b3c4d.direct.example.app:30001"},
		{"service": "dns", "port": 53, "protocol": "udp", "kind": "udp", "note": "Plain TCP and UDP ports aren't available in this region yet."},
	})

	r := testApp(t, dir, "", "ports")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"web  80/tcp    https://web-1a2b3c4d.example.app",
		"web  8080/tcp  https://web-p8080-1a2b3c4d.example.app",
		"db   5432/tcp  db-1a2b3c4d.direct.example.app:30001  (plain tcp)",
		"dns  53/udp    Plain TCP and UDP ports aren't available",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestPortsPrintsJSON(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	portsFlagOn(f, true)
	f.project()
	f.json("GET /projects/"+projectID+"/ports", 200, []map[string]any{
		{"service": "web", "port": 80, "protocol": "tcp", "kind": "http", "url": "https://web.example.app"},
	})

	r := testApp(t, dir, "", "ports", "--json")

	if r.code != 0 || !strings.Contains(r.out.String(), `"url": "https://web.example.app"`) {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
}
