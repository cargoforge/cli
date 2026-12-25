package cli

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func parityOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"cli_mcp_parity": on}, "early_access": false,
	})
}

func TestBackupsAndNewCronCommandsWaitForTheirFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	parityOn(f, false)
	f.json("GET /cron-jobs", 200, []any{})

	for _, args := range [][]string{
		{"backups"}, {"backups", "create"},
		{"cron", "show", "nightly"}, {"cron", "pause", "nightly"},
		{"cron", "create", "nightly", "--image", "alpine", "--schedule", "0 3 * * *"},
	} {
		r := testApp(t, dir, "", args...)
		if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
			t.Errorf("%v: exit %d: %s", args, r.code, r.err.String())
		}
	}
	// The commands that were already there don't need it.
	if r := testApp(t, dir, "", "cron", "ls"); r.code != 0 {
		t.Errorf("cron ls: exit %d: %s", r.code, r.err.String())
	}
}

func TestBackupsCreateWaitsAndDownloads(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	parityOn(f, true)
	shopProject(f, nil)
	base := "/projects/" + projectID + "/backups"
	link := f.srv.URL + "/download/b1"
	pending := map[string]any{"id": "b1234567890", "status": "running", "created_at": time.Now(), "expires_at": time.Now().Add(48 * time.Hour)}
	done := map[string]any{
		"id": "b1234567890", "status": "succeeded", "size_bytes": 2048, "has_volume_data": true,
		"created_at": time.Now(), "expires_at": time.Now().Add(48 * time.Hour), "download_url": link,
	}
	f.json("POST "+base, 202, pending)
	var polls atomic.Int32
	f.on("GET "+base+"/b1234567890", func(w http.ResponseWriter, r *http.Request) {
		got := pending
		if polls.Add(1) > 2 {
			got = done
		}
		_ = json.NewEncoder(w).Encode(got)
	})
	f.json("GET "+base, 200, []any{done})
	f.on("GET /download/b1", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("tar bytes")) })

	r := testApp(t, dir, "", "backups", "create")
	if r.code != 0 || !strings.Contains(r.out.String(), "succeeded") || !strings.Contains(r.out.String(), link) {
		t.Fatalf("exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	if polls.Load() < 3 {
		t.Errorf("didn't wait: %d polls", polls.Load())
	}

	r = testApp(t, dir, "", "backups")
	if r.code != 0 || !strings.Contains(r.out.String(), "b1234567") || !strings.Contains(r.out.String(), "2.0 KB") {
		t.Fatalf("ls: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	out := filepath.Join(dir, "shop.tar")
	r = testApp(t, dir, "", "backups", "download", "b123", "-o", out)
	if r.code != 0 {
		t.Fatalf("download: exit %d: %s", r.code, r.err.String())
	}
	if got, _ := os.ReadFile(out); string(got) != "tar bytes" {
		t.Errorf("wrote %q", got)
	}
	// Never over a file that's there.
	if r = testApp(t, dir, "", "backups", "download", "b123", "-o", out); r.code == 0 {
		t.Errorf("overwrote %s", out)
	}
}

func cronJob(enabled bool) map[string]any {
	return map[string]any{
		"id": "c1", "name": "nightly", "source": "dashboard", "image": "alpine:3",
		"command": []string{"sh", "-c", "echo hi"}, "schedule": "0 3 * * *", "timezone": "UTC",
		"cpu_limit": 0.5, "memory_limit_mb": 512, "timeout_seconds": 1800, "enabled": enabled,
		"environment_keys": []string{"TOKEN"}, "created_at": time.Now(),
	}
}

func TestCronCreateShowPauseResumeAndSet(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	parityOn(f, true)
	shopProject(f, nil)
	f.json("GET /cron-jobs", 200, []any{cronJob(true)})
	f.json("POST /cron-jobs", 201, cronJob(true))
	f.json("GET /cron-jobs/c1", 200, cronJob(true))
	f.json("GET /cron-jobs/c1/runs", 200, []any{map[string]any{
		"id": "r1", "trigger": "schedule", "status": "succeeded", "exit_code": 0, "created_at": time.Now(), "scheduled_for": time.Now(),
	}})
	f.json("PATCH /cron-jobs/c1", 200, cronJob(false))

	r := testApp(t, dir, "", "cron", "create", "nightly", "--image", "alpine:3", "--schedule", "0 3 * * *",
		"--command", "echo hi", "--env", "TOKEN=x", "--in-project", "--timeout", "10m")
	if r.code != 0 || !strings.Contains(r.out.String(), "Created nightly") {
		t.Fatalf("create: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	sent := f.body("POST /cron-jobs")
	if sent["name"] != "nightly" || sent["schedule"] != "0 3 * * *" || sent["command"] != "echo hi" ||
		sent["project_id"] != projectID || sent["timeout_seconds"] != float64(600) {
		t.Errorf("sent %v", sent)
	}
	if env, _ := sent["environment"].(map[string]any); env["TOKEN"] != "x" {
		t.Errorf("environment %v", sent["environment"])
	}

	r = testApp(t, dir, "", "cron", "show", "nightly")
	if r.code != 0 || !strings.Contains(r.out.String(), "image alpine:3, sh -c echo hi") || !strings.Contains(r.out.String(), "schedule") {
		t.Fatalf("show: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "cron", "pause", "nightly")
	if r.code != 0 || f.body("PATCH /cron-jobs/c1")["enabled"] != false {
		t.Fatalf("pause: exit %d: %s %v", r.code, r.err.String(), f.body("PATCH /cron-jobs/c1"))
	}
	r = testApp(t, dir, "", "cron", "resume", "nightly")
	if r.code != 0 || f.body("PATCH /cron-jobs/c1")["enabled"] != true {
		t.Fatalf("resume: exit %d: %s", r.code, r.err.String())
	}

	r = testApp(t, dir, "", "cron", "set", "nightly", "--schedule", "*/15 * * * *")
	if got := f.body("PATCH /cron-jobs/c1"); r.code != 0 || len(got) != 1 || got["schedule"] != "*/15 * * * *" {
		t.Fatalf("set: exit %d: %s %v", r.code, r.err.String(), got)
	}
	if r = testApp(t, dir, "", "cron", "set", "nightly"); r.code == 0 || !strings.Contains(r.err.String(), "nothing to change") {
		t.Errorf("set with nothing: exit %d: %s", r.code, r.err.String())
	}
	if r = testApp(t, dir, "", "cron", "create", "x", "--image", "a", "--schedule", "* * * * *", "-p", "shop"); r.code == 0 {
		t.Errorf("--project without --in-project was accepted")
	}
}
