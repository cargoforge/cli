package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const parityCompose = `services:
  web: {build: ., ports: ["8080:80"]}
  db: {image: "postgres:16"}
  net: {image: x, network_mode: host}
`

func parityApp(t *testing.T, dir string, f *fakeEngine, args ...string) *run {
	t.Helper()
	t.Setenv("CARGOFORGE_ENGINE", "")
	t.Setenv("CARGOFORGE_HOME", t.TempDir())
	r := &run{}
	app := &App{
		Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir,
		Sleep: func(context.Context, time.Duration) error { return nil },
		Exec:  f.exec, LookPath: f.lookPath,
	}
	r.code = app.Run(context.Background(), args)
	return r
}

func parityAPI(t *testing.T, answer map[string]any) (*fakeAPI, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", parityCompose)
	f.project()
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{devParityFlag: true}})
	f.json("GET /projects/"+projectID+"/env-vars", 200, []any{})
	full := map[string]any{
		"valid": true, "errors": []string{}, "live_version": 3, "env_names": []string{}, "egress_hosts": nil,
		"kernel": "6.18.67-211", "architecture": "x86_64", "images": map[string]any{},
	}
	for k, v := range answer {
		full[k] = v
	}
	f.json("POST /projects/"+projectID+"/dev-parity", 200, full)
	return f, dir
}

func overrideIn(t *testing.T, dir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, ".cargoforge/dev/compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestDevHoldsTheProjectsOutboundRules(t *testing.T) {
	f, dir := parityAPI(t, map[string]any{
		"egress_hosts": []string{"api.stripe.com", "1.2.3.4"}, "valid": false, "errors": []string{"db: no such setting"},
	})
	e := newFakeDocker()
	r := parityApp(t, dir, e, "dev", "--detach")
	if r.code != 0 {
		t.Fatal(r.err.String())
	}
	for _, want := range []string{"only api.stripe.com, 1.2.3.4", "wouldn't deploy to", "db: no such setting", "net: outbound rules don't apply"} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("no %q in:\n%s", want, r.out.String())
		}
	}
	made := overrideIn(t, dir)
	for _, want := range []string{"web-outbound:", "network_mode: service:web", "ALLOWED: api.stripe.com 1.2.3.4", "db-outbound:"} {
		if !strings.Contains(made, want) {
			t.Errorf("no %q in:\n%s", want, made)
		}
	}
	if strings.Contains(made, "net-outbound") {
		t.Error("a helper for host networking")
	}
	if !fileExists(filepath.Join(dir, ".cargoforge/dev/outbound/outbound.sh")) {
		t.Error("no script")
	}

	// The other commands work with the same files, without asking again.
	r = parityApp(t, dir, e, "dev", "build", "web")
	if r.code != 0 || !e.didRun("docker compose up --detach --build --no-deps web web-outbound") {
		t.Errorf("%s%v", r.err.String(), e.ran)
	}

	r = parityApp(t, dir, e, "dev", "--detach", "--open-outbound")
	if r.code != 0 || strings.Contains(overrideIn(t, dir), "outbound") {
		t.Error("still limited")
	}

	// Limited, then without the network: the last rules hold.
	_ = parityApp(t, dir, e, "dev", "--detach")
	f.srv.Close()
	r = parityApp(t, dir, e, "dev", "--detach")
	if r.code != 0 || !strings.Contains(overrideIn(t, dir), "web-outbound") || !strings.Contains(r.out.String(), "from last time") {
		t.Errorf("%s%s", r.out.String(), r.err.String())
	}
}

func TestDevIsAsBeforeWithoutTheFeature(t *testing.T) {
	f, dir := parityAPI(t, nil)
	e := newFakeDocker()
	r := parityApp(t, dir, e, "dev", "--detach") // an open project
	if r.code != 0 || strings.Contains(overrideIn(t, dir), "outbound") || strings.Contains(r.out.String(), "utbound") {
		t.Error(r.out.String())
	}
	f.json("POST /projects/"+projectID+"/dev-parity", 403, map[string]any{"detail": map[string]any{"code": "feature_disabled", "message": "no"}})
	r = parityApp(t, dir, e, "dev", "--detach")
	if r.code != 0 || r.err.Len() > 0 {
		t.Error(r.err.String())
	}
}

func TestDiffLocal(t *testing.T) {
	_, dir := parityAPI(t, map[string]any{
		"egress_hosts": []string{"a.b"}, "env_names": []string{"KEY", "OTHER"},
		"images": map[string]any{
			"db":  map[string]any{"image": "postgres:16", "digest": "sha256:aaaaaaaaaaaaaaaa"},
			"web": map[string]any{"image": "built/x", "digest": nil},
		},
		"plan": map[string]any{"version": 0, "against_version": 3, "services_added": []string{"db"}},
	})
	writeFile(t, dir, ".cargoforge/dev/env", "KEY=1\nLOCAL=2\n")
	writeFile(t, dir, ".cargoforge/dev/compose.yml", "services: {}\n")
	e := newFakeDocker()
	e.answers["docker info --format {{.KernelVersion}} {{.Architecture}}"] = "6.10.14-linuxkit aarch64\n"
	e.answers["docker image inspect --format {{json .RepoDigests}} postgres:16"] = `["postgres@sha256:bbbbbbbbbbbbbbbb"]`
	r := parityApp(t, dir, e, "diff", "--local")
	if r.code != 0 {
		t.Fatal(r.err.String())
	}
	for _, want := range []string{
		"(live: v3)", "+ db (new service)", "not set here: OTHER", "only set here: LOCAL", "CargoForge allows a.b; here, anything",
		"db runs another build of postgres:16 there (aaaaaaaaaaaa) than here (bbbbbbbbbbbb)",
		"Kernel: 6.18.67-211 (x86_64) on CargoForge, 6.10.14-linuxkit (aarch64) with Docker Desktop",
	} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("no %q in:\n%s", want, r.out.String())
		}
	}
	r = parityApp(t, dir, e, "diff", "--local", "--json")
	var got localDiff
	if err := json.Unmarshal(r.out.Bytes(), &got); err != nil || got.Same || len(got.Images) != 1 || got.Outbound.Here != nil {
		t.Errorf("%v %s", err, r.out.String())
	}
}

func TestDiffLocalWhenNothingDiffers(t *testing.T) {
	_, dir := parityAPI(t, nil)
	e := newFakeDocker()
	e.answers["docker info --format {{.KernelVersion}} {{.Architecture}}"] = "6.18.67 amd64\n"
	r := parityApp(t, dir, e, "diff", "--local")
	if r.code != 0 || !strings.Contains(r.out.String(), "Nothing differs") {
		t.Errorf("%s%s", r.out.String(), r.err.String())
	}
	for args, want := range map[string]string{"diff 3 --local": "leave out VERSION", "diff -f compose.yaml": "goes with --local"} {
		if r := parityApp(t, dir, e, strings.Fields(args)...); !strings.Contains(r.err.String(), want) {
			t.Errorf("%s: %s", args, r.err.String())
		}
	}
}
