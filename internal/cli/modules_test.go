package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func moduleBody() map[string]any {
	return map[string]any{
		"reference": "cargoforge/postgres", "name": "postgres", "description": "PostgreSQL.",
		"source": "cargoforge", "version": 1, "versions": []int{1}, "withdrawn": []int{}, "shared_as": nil,
		"inputs": []any{
			map[string]any{"name": "version", "type": "string", "default": "17", "options": []string{"16", "17"}},
			map[string]any{"name": "password", "type": "secret", "description": "Variable that holds it"},
		},
		"outputs": []string{"url"}, "definition": "name: postgres\n", "example": "x-cargoforge:\n",
	}
}

func TestModules(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	f.json("GET /feature-flags", 200, map[string]any{
		"flags": map[string]bool{modulesFlag: true}, "early_access": false,
	})
	body := moduleBody()
	f.json("GET /modules", 200, []any{body})
	f.json("GET /modules/show", 200, body)
	f.json("POST /modules", 201, body)
	f.json("POST /modules/postgres/versions/2/withdraw", 200, body)
	if out := testApp(t, dir, "", "modules").out.String(); !strings.Contains(out, "cargoforge/postgres@1") {
		t.Errorf("listed %s", out)
	}
	out := testApp(t, dir, "", "modules", "show", "cargoforge/postgres").out.String()
	if !strings.Contains(out, "17 unless set, one of 16 17") || !strings.Contains(out, "Outputs: url") {
		t.Errorf("showed %s", out)
	}
	if out := testApp(t, dir, "", "modules", "show", "cargoforge/postgres", "--definition").out.String(); out != "name: postgres\n" {
		t.Errorf("definition %q", out)
	}
	writeFile(t, dir, "db.yml", "name: postgres\n")
	if r := testApp(t, dir, "", "modules", "publish", "db.yml"); r.code != 0 || f.body("POST /modules")["definition"] != "name: postgres\n" {
		t.Errorf("published %q %s", f.body("POST /modules"), r.err.String())
	}
	if r := testApp(t, dir, "", "modules", "withdraw", "postgres@2"); r.code != 0 {
		t.Errorf("withdraw: %s", r.err.String())
	}
	for _, args := range [][]string{{"show"}, {"withdraw", "postgres"}, {"nope"}, {"ls", "x"}} {
		if r := testApp(t, dir, "", append([]string{"modules"}, args...)...); r.code == 0 {
			t.Errorf("%v was taken", args)
		}
	}
}

func TestDevRunsAFileWithModules(t *testing.T) {
	api := newFakeAPI(t)
	signedIn(t, api)
	api.json("POST /modules/expand", 200, map[string]any{
		"compose_yaml": "services:\n  db:\n    image: postgres:17\n    environment:\n      POSTGRES_PASSWORD: ${DB_PASSWORD}\n",
		"variables":    []string{"DB_PASSWORD"},
	})
	dir := t.TempDir()
	writeFile(t, dir, "docker-compose.yml", "x-cargoforge: {modules: {db: cargoforge/postgres@1}}\n")
	f := newFakeDocker()
	start := func() string {
		r := &run{}
		app := &App{Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir, Exec: f.exec, LookPath: f.lookPath}
		t.Setenv("CARGOFORGE_ENGINE", "")
		if code := app.Run(context.Background(), []string{"dev", "--detach"}); code != 0 {
			t.Fatalf("exit %d: %s", code, r.err.String())
		}
		got, err := os.ReadFile(filepath.Join(dir, ".cargoforge", "dev", "app.yml"))
		if err != nil || bytes.Contains(got, []byte("${")) {
			t.Fatalf("expanded: %s %v", got, err)
		}
		return string(got)
	}
	first := start()
	if start() != first {
		t.Error("the local password changed between two runs")
	}
	if !strings.Contains(strings.Join(f.ran, "\n"), "--project-directory "+dir) {
		t.Errorf("ran %q", f.ran)
	}
}
