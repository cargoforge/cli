package cli

import (
	"strings"
	"testing"
	"time"
)

func flagsOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"cli_domains_and_restore": on}, "early_access": false,
	})
}

func shopProject(f *fakeAPI, extra map[string]any) {
	p := map[string]any{"id": projectID, "name": "shop", "status": "active"}
	for k, v := range extra {
		p[k] = v
	}
	f.json("GET /projects/"+projectID, 200, p)
}

func domain(edge any) map[string]any {
	return map[string]any{
		"id": "d1", "service_name": "web", "hostname": "shop.example.com",
		"target_hostname": "web-shop.cargoforge.app", "verified_at": time.Now(),
		"cert_expires_at": time.Now().Add(80 * 24 * time.Hour), "edge_status": edge,
		"edge_target_hostname": "edge.cargoforge.app",
	}
}

func TestDomainsWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	flagsOn(f, false)

	r := testApp(t, dir, "", "domains")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDomainsListAddAndRemove(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	flagsOn(f, true)
	shopProject(f, nil)
	base := "/projects/" + projectID + "/custom-domains"
	f.json("GET "+base, 200, []any{domain(nil)})
	f.json("POST "+base, 201, map[string]any{
		"id": "d2", "service_name": "web", "hostname": "www.example.com",
		"target_hostname": "web-shop.cargoforge.app",
	})
	f.json("DELETE "+base+"/d1", 204, nil)

	r := testApp(t, dir, "", "domains")
	if r.code != 0 || !strings.Contains(r.out.String(), "shop.example.com -> web (live)") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "domains", "add", "www.example.com", "--service", "web")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if got := f.body("POST " + base); got["hostname"] != "www.example.com" || got["service_name"] != "web" {
		t.Errorf("sent %v", got)
	}
	if !strings.Contains(r.out.String(), "CNAME www.example.com -> web-shop.cargoforge.app") {
		t.Errorf("output:\n%s", r.out.String())
	}

	r = testApp(t, dir, "", "domains", "rm", "shop.example.com")
	if r.code != 0 || !f.called("DELETE "+base+"/d1") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestDomainsEdgeOnAsksFirstAndShowsTheNewCNAME(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	flagsOn(f, true)
	shopProject(f, nil)
	base := "/projects/" + projectID + "/custom-domains"
	f.json("GET "+base, 200, []any{domain(nil)})
	f.json("PUT "+base+"/d1/edge", 200, domain("pending"))

	r := testApp(t, dir, "", "domains", "edge", "shop.example.com", "on")
	if r.code == 0 || f.called("PUT "+base+"/d1/edge") {
		t.Fatalf("turned on without asking: exit %d", r.code)
	}

	r = testApp(t, dir, "y\n", "domains", "edge", "shop.example.com", "on")
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if got := f.body("PUT " + base + "/d1/edge"); got["enabled"] != true {
		t.Errorf("sent %v", got)
	}
	for _, want := range []string{"$1 a month", "Edge: pending", "Change the CNAME to edge.cargoforge.app"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("output lacks %q:\n%s", want, r.out.String())
		}
	}
}

func TestStatusShowsAPendingArchiveAndKeepCancelsIt(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	flagsOn(f, true)
	shopProject(f, map[string]any{"idle_archive_at": time.Now().Add(14 * 24 * time.Hour)})
	f.json("GET /projects/"+projectID+"/deployments", 200, []any{})
	f.json("POST /projects/"+projectID+"/keep", 200, map[string]any{"id": projectID, "name": "shop", "status": "active"})

	r := testApp(t, dir, "", "status")
	if !strings.Contains(r.out.String(), "will be archived on") || !strings.Contains(r.out.String(), "cargoforge keep") {
		t.Fatalf("output:\n%s%s", r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "keep")
	if r.code != 0 || !strings.Contains(r.out.String(), "Kept shop") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
}

func TestRestoreUnparksAnArchivedProject(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	flagsOn(f, true)
	shopProject(f, map[string]any{"status": "parked", "parked_by": "system"})
	f.json("POST /projects/"+projectID+"/unpark", 200, map[string]any{"id": projectID, "name": "shop", "status": "active"})

	r := testApp(t, dir, "", "restore")

	if r.code != 0 || !f.called("POST /projects/"+projectID+"/unpark") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if !strings.Contains(r.out.String(), "Restoring shop") {
		t.Errorf("output:\n%s", r.out.String())
	}
}
