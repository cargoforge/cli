package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseFindsBuildsAndReferencedFiles(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "compose.yaml", `
services:
  web:
    build: ./web
    env_file: .env
  worker:
    build:
      context: .
      dockerfile: worker.Dockerfile
    env_file:
      - common.env
      - path: local.env
        required: false
  db:
    image: postgres:16
secrets:
  token:
    file: ./secrets/token.txt
`)
	f, err := Parse(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(f.Services, ",") != "db,web,worker" {
		t.Errorf("services = %v", f.Services)
	}
	if len(f.Builds) != 2 || f.Builds[0] != (Build{"web", "./web", "Dockerfile"}) ||
		f.Builds[1] != (Build{"worker", ".", "worker.Dockerfile"}) {
		t.Errorf("builds = %+v", f.Builds)
	}
	var refs []string
	for _, r := range f.Referenced {
		refs = append(refs, r.Path)
	}
	if strings.Join(refs, ",") != ".env,common.env,local.env,./secrets/token.txt" {
		t.Errorf("referenced = %v", refs)
	}

	write(t, dir, ".env", "A=1\n")
	write(t, dir, "common.env", "B=2\n")
	write(t, dir, "secrets/token.txt", "s3cret")
	files, err := f.ReadReferenced()
	if err != nil {
		t.Fatal(err)
	}
	// local.env is optional and missing: left out.
	if len(files) != 3 || files["secrets/token.txt"] != "s3cret" || files[".env"] != "A=1\n" {
		t.Errorf("files = %v", files)
	}
}

func TestAMissingRequiredFileOrOneOutsideIsAnError(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx\n    env_file: .env\n")
	f, _ := Parse(p)
	if _, err := f.ReadReferenced(); err == nil || !strings.Contains(err.Error(), "doesn't exist") {
		t.Errorf("err = %v", err)
	}
	p = write(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx\n    env_file: ../outside.env\n")
	f, _ = Parse(p)
	if _, err := f.ReadReferenced(); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("err = %v", err)
	}
}

func TestRemoteBuildContextsAreRefused(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "compose.yaml", "services:\n  web:\n    build: https://github.com/a/b.git\n")
	if _, err := Parse(p); err == nil || !strings.Contains(err.Error(), "only local folders") {
		t.Errorf("err = %v", err)
	}
}

func TestFindPrefersComposeYaml(t *testing.T) {
	dir := t.TempDir()
	write(t, dir, "docker-compose.yml", "services: {}\n")
	write(t, dir, "compose.yaml", "services: {}\n")
	got, err := Find(dir, "")
	if err != nil || filepath.Base(got) != "compose.yaml" {
		t.Errorf("Find = %q, %v", got, err)
	}
	if _, err := Find(t.TempDir(), ""); err == nil {
		t.Error("expected an error in an empty folder")
	}
}

func TestParseFollowsAliases(t *testing.T) {
	dir := t.TempDir()
	p := write(t, dir, "compose.yaml", `
x-build: &build
  context: .
  dockerfile: backend/Dockerfile
  target: runtime
x-env-files: &envs
  - .env
services:
  curator:
    build: *build
    env_file: *envs
  tests:
    build:
      <<: *build
      target: test
`)
	f, err := Parse(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Builds) != 2 || f.Builds[0].Dockerfile != "backend/Dockerfile" || f.Builds[1].Dockerfile != "backend/Dockerfile" {
		t.Errorf("builds %+v", f.Builds)
	}
	if len(f.Referenced) != 1 || f.Referenced[0].Path != ".env" {
		t.Errorf("referenced %+v", f.Referenced)
	}
}
