package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func previewDataOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{previewDataFlag: on}, "early_access": false,
	})
}

func previewDataBody(state string, extra map[string]any) map[string]any {
	body := map[string]any{
		"project_id": projectID, "copy_data": true,
		"mask": map[string]any{"service": "db", "command": "psql -f /mask.sql"},
		"seed": nil, "max_age_days": 3, "state": state, "error": nil,
		"copied_at": nil, "copy_bytes": nil,
	}
	for k, v := range extra {
		body[k] = v
	}
	return body
}

func TestPreviewDataSetKeepsWhatItIsntGiven(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	previewDataOn(f, true)
	f.project()
	path := "/projects/" + projectID + "/preview-data"
	f.json("GET "+path, 200, previewDataBody("idle", nil))
	f.json("PUT "+path, 200, previewDataBody("queued", nil))

	r := testApp(t, dir, "", "preview-data", "set", "--seed", "web=bin/seed --env=preview")
	if r.code != 0 || !strings.Contains(r.out.String(), "about to start") {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	sent := f.body("PUT " + path)
	seed, _ := sent["seed"].(map[string]any)
	mask, _ := sent["mask"].(map[string]any)
	if seed["service"] != "web" || seed["command"] != "bin/seed --env=preview" ||
		mask["service"] != "db" || sent["copy_data"] != true || sent["max_age_days"] != float64(3) {
		t.Errorf("sent %v", sent)
	}

	// Without a copy there's nothing to mask.
	if r := testApp(t, dir, "", "preview-data", "set", "--copy", "off"); r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if sent := f.body("PUT " + path); sent["copy_data"] != false || sent["mask"] != nil {
		t.Errorf("sent %v", sent)
	}

	for _, bad := range [][]string{
		{"set"}, {"set", "--copy", "maybe"}, {"set", "--mask", "psql"}, {"set", "--max-age", "31"},
		{"nonsense"}, {"show", "--copy", "on"}, {"show", "--wait"},
	} {
		if r := testApp(t, dir, "", append([]string{"preview-data"}, bad...)...); r.code == 0 {
			t.Errorf("preview-data %v was accepted", bad)
		}
	}
}

func TestPreviewDataRefreshWaits(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	previewDataOn(f, true)
	f.project()
	path := "/projects/" + projectID + "/preview-data"
	f.json("POST "+path+"/refresh", 202, previewDataBody("queued", nil))
	asked := 0
	last := previewDataBody("idle", map[string]any{"copied_at": "2026-12-28T10:00:00Z", "copy_bytes": 5})
	f.on("GET "+path, func(w http.ResponseWriter, _ *http.Request) {
		asked++
		if asked == 1 {
			_ = json.NewEncoder(w).Encode(previewDataBody("masking", nil))
			return
		}
		_ = json.NewEncoder(w).Encode(last)
	})
	r := testApp(t, dir, "", "preview-data", "refresh", "--wait")
	if r.code != 0 || asked != 2 || !strings.Contains(r.out.String(), "The copy is from 2026-12-28") {
		t.Fatalf("exit %d after %d: %s%s", r.code, asked, r.out.String(), r.err.String())
	}

	last = previewDataBody("idle", map[string]any{"error": "The mask command exited with code 3."})
	r = testApp(t, dir, "", "preview-data", "refresh", "--wait")
	if r.code == 0 || !strings.Contains(r.out.String(), "exited with code 3") {
		t.Fatalf("exit %d: %s", r.code, r.out.String())
	}
}

func TestPreviewDataWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	previewDataOn(f, false)
	r := testApp(t, dir, "", "preview-data")
	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}
