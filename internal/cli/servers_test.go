package cli

import (
	"strings"
	"testing"
)

func serversFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"dedicated_servers_view": on}, "early_access": false,
	})
}

func TestServersWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	serversFlagOn(f, false)

	r := testApp(t, t.TempDir(), "", "servers")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestServersListsEachServer(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	serversFlagOn(f, true)
	f.json("GET /servers", 200, map[string]any{
		"servers": []map[string]any{{
			"id": "s1", "name": "Server 1", "label": "Server 1 (Paris)", "region": "eu_mena",
			"region_label": "EU / MENA", "location": "Paris", "status": "up", "cpu_count": 16,
			"total_memory_mb": 65536, "storage_size_mb": 1024000, "storage_free_mb": 512000,
			"now":                map[string]any{"cpu_percent": 12.0, "memory_percent": 40.0, "disk_percent": 20.0},
			"uptime_30d_percent": 99.98, "memory_reserved_mb": 20480, "memory_usable_mb": 58982,
			"failover_bubble": true, "failover_mates": 0, "healthy_failover_mates": 0,
			"projects": []map[string]any{{"id": "p1", "name": "shop"}},
		}},
		"projects_elsewhere": []map[string]any{{"id": "p2", "name": "blog", "region": "eu_mena"}},
	})

	r := testApp(t, t.TempDir(), "", "servers")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	out := r.out.String()
	for _, want := range []string{
		"Server 1 (Paris)  up",
		"16 cores, 64 GB RAM, 500 GB storage free of 1000 GB",
		"uptime: 99.98% over 30 days",
		"memory reserved by projects: 20 GB of 58 GB",
		"no failover (your only server in this region)",
		"projects: shop",
		"On shared servers in a region where you have one: blog.",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}
