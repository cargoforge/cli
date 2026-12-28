package compose

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSeveralFilesAreOneIncludeInOrder(t *testing.T) {
	dir := writeAll(t, map[string]string{
		"compose.yml": "services:\n  web:\n    build: ./src\n    env_file: app.env\n",
		"prod.yml":    "services:\n  web:\n    build: {dockerfile: Dockerfile.prod}\n    env_file: prod.env\n  worker:\n    image: redis\n",
		"app.env":     "A=1\n",
		"prod.env":    "A=2\n",
	})
	paths, err := FindAll(dir, []string{"compose.yml", "prod.yml"})
	if err != nil {
		t.Fatal(err)
	}
	f, err := ParseAll(paths)
	if err != nil {
		t.Fatal(err)
	}
	want := "include:\n    - path:\n        - compose.yml\n        - prod.yml\n      project_directory: .\n"
	if f.Text != want || !f.Generated || f.Dir() != dir || f.Name() != "compose.yml + prod.yml" {
		t.Errorf("file = %+v", f)
	}
	if !reflect.DeepEqual(f.Services, []string{"web", "worker"}) {
		t.Errorf("services = %v", f.Services)
	}
	if want := []Build{{Service: "web", Context: "./src", Dockerfile: "Dockerfile.prod"}}; !reflect.DeepEqual(f.Builds, want) {
		t.Errorf("builds = %+v", f.Builds)
	}
	files, err := f.ReadReferenced()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"compose.yml", "prod.yml", "app.env", "prod.env"} {
		if files[name] == "" {
			t.Errorf("%s isn't sent: %v", name, files)
		}
	}
}

func TestPathsAreRelativeToTheFirstFilesFolder(t *testing.T) {
	dir := writeAll(t, map[string]string{
		"deploy/compose.yml": "services:\n  web:\n    image: nginx\n    env_file: app.env\n",
		"deploy/app.env":     "A=1\n",
		"prod/changes.yml":   "services:\n  web:\n    env_file: prod.env\n",
		"deploy/prod.env":    "A=2\n",
	})
	f, err := ParseAll([]string{filepath.Join(dir, "deploy", "compose.yml"), filepath.Join(dir, "prod", "changes.yml")})
	if err != nil {
		t.Fatal(err)
	}
	if f.Dir() != dir || !strings.Contains(f.Text, "project_directory: deploy\n") {
		t.Errorf("dir = %s, text = %s", f.Dir(), f.Text)
	}
	files, err := f.ReadReferenced()
	if err != nil {
		t.Fatal(err)
	}
	if files["deploy/app.env"] == "" || files["deploy/prod.env"] == "" || files["prod/changes.yml"] == "" {
		t.Errorf("sent = %v", files)
	}
}

func TestOneFileIsSentAsItIs(t *testing.T) {
	dir := writeAll(t, map[string]string{"compose.yml": "services:\n  web:\n    image: nginx\n"})
	paths, err := FindAll(dir, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, err := ParseAll(paths)
	if err != nil || f.Generated || !strings.HasPrefix(f.Text, "services:") {
		t.Errorf("file = %+v, err = %v", f, err)
	}
}

func TestABrokenOrMissingFileIsNamed(t *testing.T) {
	dir := writeAll(t, map[string]string{"compose.yml": "services:\n  web:\n    image: nginx\n", "bad.yml": "services: ["})
	if _, err := FindAll(dir, []string{"compose.yml", "nope.yml"}); err == nil || !strings.Contains(err.Error(), "nope.yml") {
		t.Errorf("missing: %v", err)
	}
	_, err := ParseAll([]string{filepath.Join(dir, "compose.yml"), filepath.Join(dir, "bad.yml")})
	if err == nil || !strings.Contains(err.Error(), "bad.yml") {
		t.Errorf("broken: %v", err)
	}
}
