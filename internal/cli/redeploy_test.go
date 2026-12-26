package cli

import (
	"strings"
	"testing"
)

func imageUpdateFlagOn(f *fakeAPI, on bool) {
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{"image_update_commands": on}, "early_access": false,
	})
}

func (f *fakeAPI) redeployPlan(source string) {
	f.json("GET /projects/"+projectID+"/deployments/redeploy", 200, map[string]any{
		"live_deployment_id": "d5", "live_version": 5, "source": source,
		"images":  map[string]string{"web": "myapp:1.2", "db": "postgres:16"},
		"blocker": nil,
	})
}

func TestRedeployWaitsForItsFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	imageUpdateFlagOn(f, false)

	r := testApp(t, dir, "", "redeploy", "web=myapp:1.3")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestRedeploySwapsAnImageAndPullsMovedTags(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	imageUpdateFlagOn(f, true)
	f.project()
	f.redeployPlan("compose")
	f.json("POST /projects/"+projectID+"/deployments/redeploy", 201, map[string]any{"id": deploymentID, "version": 6})
	f.deployment("starting", "running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{})

	r := testApp(t, dir, "", "redeploy", "web=myapp:1.3")

	if r.code != 0 || !strings.Contains(r.out.String(), "web: myapp:1.2 -> myapp:1.3") || !strings.Contains(r.out.String(), "Deployed.") {
		t.Fatalf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	body := f.body("POST /projects/" + projectID + "/deployments/redeploy")
	if body["refresh_images"] != true {
		t.Errorf("refresh_images = %v", body["refresh_images"])
	}
	if images, _ := body["images"].(map[string]any); images["web"] != "myapp:1.3" || len(images) != 1 {
		t.Errorf("images = %v", body["images"])
	}
}

func TestRedeployWithNoImagesPullsAgain(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	imageUpdateFlagOn(f, true)
	f.project()
	f.redeployPlan("compose")
	f.json("POST /projects/"+projectID+"/deployments/redeploy", 201, map[string]any{"id": deploymentID, "version": 6})

	r := testApp(t, dir, "", "redeploy", "--detach")

	if r.code != 0 || !strings.Contains(r.out.String(), "pulling any image whose tag has moved") {
		t.Fatalf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
}

func TestRedeployRefusesBadArgumentsBeforeDeploying(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	imageUpdateFlagOn(f, true)
	f.project()
	f.redeployPlan("compose")

	if r := testApp(t, dir, "", "redeploy", "web"); r.code != exitUsage || !strings.Contains(r.err.String(), "isn't SERVICE=IMAGE") {
		t.Errorf("bare service: exit %d, err %q", r.code, r.err.String())
	}
	if r := testApp(t, dir, "", "redeploy", "cache=redis:7"); r.code != exitNotFound || !strings.Contains(r.err.String(), `no service named "cache" (it has: db, web)`) {
		t.Errorf("unknown service: exit %d, err %q", r.code, r.err.String())
	}
	if f.called("POST /projects/" + projectID + "/deployments/redeploy") {
		t.Error("deployed anyway")
	}
}

func TestRedeployOfABuiltVersionRebuildsWithoutImages(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	imageUpdateFlagOn(f, true)
	f.project()
	f.redeployPlan("repo")
	f.json("POST /projects/"+projectID+"/deployments/redeploy", 201, map[string]any{"id": deploymentID, "version": 6})

	if r := testApp(t, dir, "", "redeploy", "web=myapp:1.3"); r.code != 1 || !strings.Contains(r.err.String(), "built from source") {
		t.Errorf("images: exit %d, err %q", r.code, r.err.String())
	}
	r := testApp(t, dir, "", "redeploy", "--detach")
	if r.code != 0 || !strings.Contains(r.out.String(), "Rebuilding shop v5 as version 6.") {
		t.Fatalf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if _, sent := f.body("POST /projects/" + projectID + "/deployments/redeploy")["refresh_images"]; sent {
		t.Error("refresh_images sent for a built version")
	}
}
