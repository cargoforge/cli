package cli

import (
	"strings"
	"testing"
)

func webhooksFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"webhooks": on}, "early_access": false,
	})
}

func TestWebhooksWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	webhooksFlagOn(f, false)

	r := testApp(t, dir, "", "webhooks")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestWebhooksAddListTestAndRemove(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	webhooksFlagOn(f, true)
	shopProject(f, nil)
	base := "/projects/" + projectID + "/webhooks"
	hook := map[string]any{
		"id": "w1", "url": "https://hooks.example.com/x", "events": []string{"deploy.failed"},
		"description": nil, "created_at": "2026-12-25T10:00:00Z",
	}
	f.json("GET "+base, 200, map[string]any{
		"webhooks": []any{hook}, "events": []string{"deploy.started", "deploy.failed"},
	})
	created := map[string]any{}
	for k, v := range hook {
		created[k] = v
	}
	created["secret"] = "whsec_made-up"
	f.json("POST "+base, 201, created)
	f.json("POST "+base+"/w1/test", 202, map[string]any{
		"id": "d1", "event": "webhook.test", "status": "queued", "attempts": 0,
		"created_at": "2026-12-25T10:01:00Z",
	})
	f.json("GET "+base+"/w1/deliveries", 200, []any{map[string]any{
		"id": "d1", "event": "webhook.test", "status": "queued", "attempts": 2,
		"last_status_code": 500, "last_error": "the receiver answered 500",
		"created_at": "2026-12-25T10:01:00Z", "next_attempt_at": "2026-12-25T10:03:00Z",
	}})
	f.json("DELETE "+base+"/w1", 204, nil)

	r := testApp(t, dir, "", "webhooks")
	if r.code != 0 || !strings.Contains(r.out.String(), "w1  https://hooks.example.com/x") ||
		!strings.Contains(r.out.String(), "Events: deploy.started, deploy.failed") {
		t.Fatalf("ls: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "webhooks", "add", "https://hooks.example.com/x", "--events", "deploy.failed, deploy.started")
	if r.code != 0 || !strings.Contains(r.out.String(), "whsec_made-up") {
		t.Fatalf("add: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}
	got := f.body("POST " + base)
	if events, _ := got["events"].([]any); got["url"] != "https://hooks.example.com/x" || len(events) != 2 || events[1] != "deploy.started" {
		t.Errorf("sent %v", got)
	}

	r = testApp(t, dir, "", "webhooks", "test", "https://hooks.example.com/x")
	if r.code != 0 || !f.called("POST "+base+"/w1/test") {
		t.Fatalf("test: exit %d: %s", r.code, r.err.String())
	}

	r = testApp(t, dir, "", "webhooks", "deliveries", "w1")
	if r.code != 0 || !strings.Contains(r.out.String(), "webhook.test") || !strings.Contains(r.out.String(), "after 2 tries: the receiver answered 500") {
		t.Fatalf("deliveries: exit %d: %s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "webhooks", "rm", "w1")
	if r.code != 0 || !f.called("DELETE "+base+"/w1") {
		t.Fatalf("rm: exit %d: %s", r.code, r.err.String())
	}

	r = testApp(t, dir, "", "webhooks", "rm", "nope")
	if r.code == 0 || !strings.Contains(r.err.String(), "isn't a webhook of shop") {
		t.Errorf("rm unknown: exit %d: %s", r.code, r.err.String())
	}
}
