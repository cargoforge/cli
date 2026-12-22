package compose

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeAll(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestParseFollowsExtendsAndInclude(t *testing.T) {
	dir := writeAll(t, map[string]string{
		"compose.yml": `
include:
  - db/compose.yml
  - path: [cache/compose.yml, cache/changes.yml]
services:
  web:
    extends: {file: shared/base.yml, service: app}
    build: {dockerfile: Dockerfile.web}
  worker:
    extends: web
`,
		"shared/base.yml":   "services:\n  app:\n    build: ./src\n    env_file: app.env\n    ports: !reset []\n",
		"shared/app.env":    "A=1\n",
		"db/compose.yml":    "services:\n  db:\n    image: postgres:17\n    env_file: db.env\nsecrets:\n  pw: {file: pw.txt}\n",
		"db/db.env":         "B=1\n",
		"db/pw.txt":         "x",
		"cache/compose.yml": "services:\n  cache:\n    build: .\n",
		"cache/changes.yml": "services:\n  cache:\n    build: {dockerfile: D2}\n",
	})
	f, err := Parse(filepath.Join(dir, "compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"cache", "db", "web", "worker"}; !reflect.DeepEqual(f.Services, want) {
		t.Errorf("services %v, want %v", f.Services, want)
	}
	wantBuilds := []Build{
		{Service: "cache", Context: "cache", Dockerfile: "D2"},
		{Service: "web", Context: "shared/src", Dockerfile: "Dockerfile.web"},
		{Service: "worker", Context: "shared/src", Dockerfile: "Dockerfile.web"},
	}
	if !reflect.DeepEqual(f.Builds, wantBuilds) {
		t.Errorf("builds %+v, want %+v", f.Builds, wantBuilds)
	}
	files, err := f.ReadReferenced()
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"shared/base.yml", "shared/app.env", "db/compose.yml", "db/db.env", "db/pw.txt", "cache/compose.yml", "cache/changes.yml"} {
		if _, ok := files[want]; !ok {
			t.Errorf("%s wasn't sent; got %v", want, sortedKeys(files))
		}
	}
}

func TestMissingIncludeIsSaidWhenSending(t *testing.T) {
	dir := writeAll(t, map[string]string{"compose.yml": "include: [gone.yml]\n"})
	f, err := Parse(filepath.Join(dir, "compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.ReadReferenced(); err == nil {
		t.Error("a missing included file was not reported")
	}
}

func TestCirclesEnd(t *testing.T) {
	for _, text := range []string{
		"include: [compose.yml]\n",
		"services:\n  a: {extends: b}\n  b: {extends: a}\n",
	} {
		dir := writeAll(t, map[string]string{"compose.yml": text})
		if _, err := Parse(filepath.Join(dir, "compose.yml")); err == nil {
			t.Errorf("no error for %q", text)
		}
	}
}
