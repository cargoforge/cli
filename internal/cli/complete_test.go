package cli

import (
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// completeLines runs `__complete args...` and returns its candidates (values
// only) and the last line.
func completeLines(t *testing.T, dir string, args ...string) ([]string, string) {
	t.Helper()
	r := testApp(t, dir, "", append([]string{"__complete"}, args...)...)
	if r.code != 0 || r.err.Len() > 0 {
		t.Fatalf("exit %d, stderr %q", r.code, r.err.String())
	}
	lines := strings.Split(strings.TrimSuffix(r.out.String(), "\n"), "\n")
	var values []string
	for _, l := range lines[:len(lines)-1] {
		values = append(values, strings.SplitN(l, "\t", 2)[0])
	}
	return values, lines[len(lines)-1]
}

func completionAPI(t *testing.T, flagOn bool) *fakeAPI {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_CACHE_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_COMPLETE_TIMEOUT", "")
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"cli_api_completion": flagOn}, "early_access": false})
	f.json("GET /projects", 200, []map[string]any{
		{"id": projectID, "name": "shop", "status": "active"},
		{"id": "33333333-3333-3333-3333-333333333333", "name": "blog", "status": "active"},
		{"id": "44444444-4444-4444-4444-444444444444", "name": "try-it", "status": "active", "expires_at": time.Now().Add(time.Hour)},
	})
	return f
}

func same(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestCompletesCommandsAndSubcommandsWithoutTheAPI(t *testing.T) {
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir()) // signed out
	t.Setenv("CARGOFORGE_TOKEN", "")
	got, last := completeLines(t, t.TempDir(), "rollb")
	same(t, got, "rollback")
	if last != ":none" {
		t.Errorf("last = %q", last)
	}
	got, _ = completeLines(t, t.TempDir(), "env", "")
	same(t, got, "ls", "set", "unset", "inherit")
	got, _ = completeLines(t, t.TempDir(), "deployments", "-")
	same(t, got, "--json", "-n", "--no-progress", "-p", "--project")
	got, _ = completeLines(t, t.TempDir(), "dev", "runtime", "")
	same(t, got, "status", "stop", "delete", "resize")
	// Signed out: no names, no error.
	got, _ = completeLines(t, t.TempDir(), "projects", "")
	same(t, got)
}

func TestCompletesProjectNamesForArgumentsAndFlags(t *testing.T) {
	f := completionAPI(t, true)
	dir := t.TempDir()
	got, _ := completeLines(t, dir, "projects", "")
	same(t, got, "shop", "blog", "try-it")
	got, _ = completeLines(t, dir, "deployments", "-p", "s")
	same(t, got, "shop")
	got, _ = completeLines(t, dir, "logs", "--project", "B") // any case, when nothing matches exactly
	same(t, got, "blog")
	got, _ = completeLines(t, dir, "status", "--project=b")
	same(t, got, "--project=blog")
	got, _ = completeLines(t, dir, "extend", "-p", "")
	same(t, got, "try-it") // sandboxes only
	got, _ = completeLines(t, dir, "dev", "")
	if len(got) < 3 || got[len(got)-1] != "try-it" || got[0] != "up" {
		t.Errorf("dev: %q", got)
	}
	// The second Tab within a minute is answered from the cache.
	calls := len(f.calls)
	completeLines(t, dir, "link", "")
	if len(f.calls) != calls {
		t.Errorf("asked the API again: %q", f.calls[calls:])
	}
}

func TestCompletesTheLinkedProjectsValues(t *testing.T) {
	f := completionAPI(t, true)
	dir := t.TempDir()
	linked(t, dir)
	base := "/projects/" + projectID
	f.json("GET "+base+"/deployments", 200, []map[string]any{
		{"id": deploymentID, "version": 3, "status": "running", "desired_state": "running", "actual_state": "running", "can_roll_back": true},
		{"id": "d2", "version": 2, "status": "running", "desired_state": "stopped", "actual_state": "stopped", "can_roll_back": true},
		{"id": "d1", "version": 1, "status": "failed", "desired_state": "stopped", "actual_state": "stopped", "can_roll_back": false},
	})
	f.json("GET "+base+"/deployments/"+deploymentID+"/compose", 200, map[string]any{
		"processed_spec": map[string]any{"services": []map[string]any{{"name": "web"}, {"name": "worker"}, {"name": "db"}}},
	})
	f.json("GET "+base+"/endpoints", 200, []map[string]any{{"service_name": "web", "hostname": "web.x"}, {"service_name": "web", "hostname": "web2.x"}})
	f.json("GET "+base+"/env-vars", 200, []map[string]any{{"key": "DATABASE_URL"}, {"key": "SECRET_KEY"}})
	f.json("GET "+base+"/egress", 200, map[string]any{"policy": "allowlist", "allowed_hosts": []string{"api.stripe.com"}})
	f.json("GET /cron-jobs", 200, []map[string]any{{"id": "c1", "name": "nightly-backup", "schedule": "0 3 * * *"}})

	got, _ := completeLines(t, dir, "logs", "w")
	same(t, got, "web", "worker")
	got, _ = completeLines(t, dir, "open", "")
	same(t, got, "web")
	got, _ = completeLines(t, dir, "rollback", "")
	same(t, got, "2") // not the current one, nor one that can't come back
	got, _ = completeLines(t, dir, "env", "unset", "")
	same(t, got, "DATABASE_URL", "SECRET_KEY")
	got, _ = completeLines(t, dir, "egress", "disallow", "")
	same(t, got, "api.stripe.com")
	got, _ = completeLines(t, dir, "cron", "run", "")
	same(t, got, "nightly-backup")
}

func TestCompletionStaysOffUntilTheFlagIsOn(t *testing.T) {
	f := completionAPI(t, false)
	got, _ := completeLines(t, t.TempDir(), "projects", "")
	same(t, got)
	if f.called("GET /projects") {
		t.Error("listed projects with the flag off")
	}
}

func TestASlowOrFailingAPIOnlyMeansFewerCandidates(t *testing.T) {
	f := completionAPI(t, true)
	dir := t.TempDir()
	// A first answer, cached.
	got, _ := completeLines(t, dir, "projects", "")
	same(t, got, "shop", "blog", "try-it")
	// It's over a minute old, and the API now hangs: the old answer is used,
	// within the deadline.
	cache := filepath.Join(os.Getenv("CARGOFORGE_CACHE_DIR"), "completion")
	entries, _ := os.ReadDir(cache)
	old := time.Now().Add(-5 * time.Minute)
	for _, e := range entries {
		_ = os.Chtimes(filepath.Join(cache, e.Name()), old, old)
	}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.on("GET /projects", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Setenv("CARGOFORGE_COMPLETE_TIMEOUT", "200ms")
	start := time.Now()
	got, _ = completeLines(t, dir, "projects", "")
	same(t, got, "shop", "blog", "try-it")
	if time.Since(start) > 2*time.Second {
		t.Errorf("took %s", time.Since(start))
	}
	// With no cache and an API that errors: nothing, and no error.
	t.Setenv("CARGOFORGE_CACHE_DIR", t.TempDir())
	f.json("GET /projects", 500, map[string]any{"detail": "boom"})
	got, _ = completeLines(t, dir, "projects", "")
	same(t, got)
}

func TestProjectsWithANameShowsThatProject(t *testing.T) {
	f := completionAPI(t, true)
	f.json("GET /projects/"+projectID+"/deployments", 200, []map[string]any{})
	r := testApp(t, t.TempDir(), "", "projects", "shop")
	if !strings.Contains(r.out.String(), "shop (active)") {
		t.Errorf("out %q err %q", r.out.String(), r.err.String())
	}
}

func TestPIsShortForProject(t *testing.T) {
	f := completionAPI(t, true)
	f.json("GET /projects/33333333-3333-3333-3333-333333333333/deployments", 200, []map[string]any{})
	r := testApp(t, t.TempDir(), "", "deployments", "-p", "blog")
	if r.code != 0 || !strings.Contains(r.out.String(), "blog has nothing deployed yet") {
		t.Errorf("exit %d out %q err %q", r.code, r.out.String(), r.err.String())
	}
}

// The bash script, run in bash, against the real binary's protocol.
func TestBashScriptFillsCOMPREPLY(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("no bash")
	}
	r := testApp(t, t.TempDir(), "", "completion", "bash")
	dir := t.TempDir()
	script := filepath.Join(dir, "c.bash")
	_ = os.WriteFile(script, r.out.Bytes(), 0o644)
	// A stand-in for the binary: prints what __complete would.
	fake := filepath.Join(dir, "cargoforge")
	_ = os.WriteFile(fake, []byte("#!/bin/sh\nprintf -- '--project=blog\\tactive\\n--project=bob\\n:none\\n'\n"), 0o755)
	test := `source "$1"
COMP_LINE="cargoforge status --project=b"; COMP_POINT=${#COMP_LINE}
COMP_WORDS=(cargoforge status --project = b); COMP_CWORD=4
_cargoforge "$2"
printf '%s|' "${COMPREPLY[@]}"`
	out, err := exec.Command(bash, "-c", test, "x", script, fake).CombinedOutput()
	if err != nil || string(out) != "blog|bob|" {
		t.Errorf("%v: %q", err, out)
	}
}
