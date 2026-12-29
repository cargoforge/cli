package compose

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func testdata(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// The servers make the same (worker/tests/test_build_wasm.py).
func TestWasmDockerfileIsTheServers(t *testing.T) {
	for component, c := range map[string][2]string{
		"dist/app.wasm": {"", "wasm-folder.Dockerfile"},
		"/app.wasm":     {testdata(t, "wasm.own"), "wasm-image.Dockerfile"},
	} {
		got, err := WasmDockerfile(component, c[0])
		if err != nil || got != testdata(t, c[1]) {
			t.Errorf("%s: %v\n%s", component, err, got)
		}
	}
	for _, bad := range []string{"", "../x", "a b", "x\nRUN y", "/app.wasm"} {
		if _, err := WasmDockerfile(bad, ""); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

func TestDevRunsAComponentWithWasmtime(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "docker-compose.yml")
	write := func(service string) {
		if err := os.WriteFile(p, []byte("services:\n  api:\n"+service), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("    build: ./api\n    ports: ['8080:80']\n    volumes: ['data:/data', {type: volume, target: /more}]\n    x-cargoforge: {wasm: app.wasm}\n")
	plan, err := Dev(p, DevOptions{WasmFolder: filepath.Join(dir, "wasm")})
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Services map[string]struct {
			Build    map[string]string
			Command  []string
			MemLimit string `yaml:"mem_limit"`
		}
	}
	if err := yaml.Unmarshal(plan.Override, &got); err != nil {
		t.Fatal(err)
	}
	api := got.Services["api"]
	if api.Build["dockerfile"] != filepath.Join(dir, "wasm", "api.Dockerfile") || api.Build["context"] != filepath.Join(dir, "api") {
		t.Errorf("build %v", api.Build)
	}
	if !slices.Equal(api.Command, WasmCommand(80, []string{"/data", "/more"})) || api.MemLimit != "128M" {
		t.Errorf("runs %v with %s", api.Command, api.MemLimit)
	}

	for service, says := range map[string]string{
		"    image: x\n    x-cargoforge: {wasm: app.wasm}\n":                 "needs a build",
		"    build: .\n    command: x\n    x-cargoforge: {wasm: app.wasm}\n": "command",
		"    build: .\n    x-cargoforge: {wasm: /app.wasm}\n":                "no Dockerfile",
	} {
		write(service)
		if _, err := Dev(p, DevOptions{WasmFolder: filepath.Join(dir, "wasm")}); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v", service, err)
		}
	}
}
