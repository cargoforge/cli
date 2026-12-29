package compose

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func watch(t *testing.T, text string, files ...string) ([]WatchRule, string, error) {
	t.Helper()
	dir := t.TempDir()
	for _, name := range files {
		name, body, _ := strings.Cut(name, "=")
		p := filepath.Join(dir, name)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := Parse(p)
	if err != nil {
		t.Fatal(err)
	}
	rules, err := f.Watch()
	return rules, dir, err
}

func TestWatchReadsTheDevelopSection(t *testing.T) {
	rules, dir, err := watch(t, `
services:
  web:
    build: ./web
    develop:
      watch:
        - {action: sync, path: ./web/src, target: /app/src, ignore: [tmp/], initial_sync: true}
        - {action: sync+restart, path: ./web/app.conf, target: /etc/app.conf}
        - {action: sync+exec, path: ./web/css, target: /css/, exec: {command: make css}}
        - {action: rebuild, path: ./web/package.json}
  api:
    build: {context: ., dockerfile: api/Dockerfile}
  db: {image: "postgres:16"}
`, "web/Dockerfile", "api/Dockerfile", ".dockerignore=secret\n", "web/.dockerignore=*.log\n")
	if err != nil {
		t.Fatal(err)
	}
	if len(rules) != 5 {
		t.Fatalf("%d rules: %+v", len(rules), rules)
	}
	src := rules[0]
	at := func(p string) string { return filepath.Join(dir, filepath.FromSlash(p)) }
	if !src.Syncs() || !src.Initial || src.InContainer(at("web/src/a/b.js")) != "/app/src/a/b.js" {
		t.Errorf("%+v", src)
	}
	for p, want := range map[string]bool{
		"web/src/tmp/x": true, "web/src/x.js": false, "web/src/.x.js.swp": true, "web/src/x.js~": true, "web/src/.git": true,
	} {
		if src.Ignores(at(p)) != want {
			t.Errorf("ignores %s: %v", p, !want)
		}
	}
	if got := rules[1].InContainer(at("web/app.conf")); got != "/etc/app.conf" {
		t.Error(got)
	}
	if strings.Join(rules[2].Exec, "|") != "/bin/sh|-c|make css" {
		t.Error(rules[2].Exec)
	}
	api := rules[4]
	if api.Service != "api" || api.Action != "rebuild" || api.Path != dir {
		t.Errorf("%+v", api)
	}
	for p, want := range map[string]bool{"secret": true, "web/node_modules": true, ".cargoforge": true, "api/main.go": false} {
		if api.Ignores(at(p)) != want {
			t.Errorf("api ignores %s: %v", p, !want)
		}
	}
}

func TestWatchSaysWhatIsWrong(t *testing.T) {
	for rule, want := range map[string]string{
		"{action: copy, path: .}":                    "isn't an action",
		"{action: sync, path: .}":                    "needs a target",
		"{action: sync, path: ., target: app}":       "needs a target",
		"{action: sync, path: ., target: /}":         "needs a target",
		"{action: sync, target: /app}":               "path is missing",
		"{action: rebuild, path: .}":                 "needs a build",
		"{action: sync+exec, path: ., target: /app}": "needs exec",
	} {
		_, _, err := watch(t, "services: {web: {image: x, develop: {watch: ["+rule+"]}}}")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", rule, err)
		}
	}
}
