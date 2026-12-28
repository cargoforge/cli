package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"strings"
	"testing"
)

func severalFiles(t *testing.T, on bool, service string) (*fakeAPI, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"compose_file_overrides": on}})
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yml", "services:\n  web:\n"+service)
	writeFile(t, dir, "prod.yml", "services:\n  web:\n    environment: {MODE: prod}\n")
	f.project()
	f.deployment("running")
	f.json("GET /projects/"+projectID+"/endpoints", 200, []any{})
	return f, dir
}

func TestUpSendsSeveralComposeFilesAsOne(t *testing.T) {
	f, dir := severalFiles(t, true, "    image: nginx\n")
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{"valid": true, "errors": []string{}, "notices": []string{}})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})

	r := testApp(t, dir, "", "up", "-f", "compose.yml", "-f", "prod.yml")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	sent := f.body("POST /projects/" + projectID + "/deployments")
	files, _ := sent["files"].(map[string]any)
	if text, _ := sent["compose_yaml"].(string); !strings.Contains(text, "- compose.yml\n        - prod.yml") {
		t.Errorf("compose = %s", text)
	}
	if files["compose.yml"] == nil || files["prod.yml"] == nil {
		t.Errorf("files = %v", files)
	}
}

func TestABuildCarriesTheMadeUpFile(t *testing.T) {
	f, dir := severalFiles(t, true, "    build: .\n")
	writeFile(t, dir, "Dockerfile", "FROM scratch\n")
	var uploaded []byte
	f.json("POST /projects/"+projectID+"/deployments/uploads", 201, map[string]any{
		"upload_id": "up-1", "upload_url": f.srv.URL + "/bucket/up-1", "max_bytes": 10 << 20,
	})
	f.on("PUT /bucket/up-1", func(w http.ResponseWriter, r *http.Request) {
		uploaded, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
	})
	f.json("POST /projects/"+projectID+"/deployments/uploads/up-1/build", 202, map[string]any{"id": deploymentID, "version": 4})

	r := testApp(t, dir, "", "up", "-f", "compose.yml", "-f", "prod.yml")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	path, _ := f.body("POST /projects/" + projectID + "/deployments/uploads/up-1/build")["compose_path"].(string)
	gz, err := gzip.NewReader(bytes.NewReader(uploaded))
	if err != nil {
		t.Fatal(err)
	}
	packed := map[string]string{}
	for tr := tar.NewReader(gz); ; {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		text, _ := io.ReadAll(tr)
		packed[header.Name] = string(text)
	}
	if !strings.Contains(packed[path], "- prod.yml") || packed["compose.yml"] == "" || packed["prod.yml"] == "" {
		t.Errorf("compose_path = %q, packed = %v", path, packed)
	}
	if fileExists(dir + "/" + path) {
		t.Error("the made up file was left in the folder")
	}
}

func TestASecondFileWaitsForItsFlag(t *testing.T) {
	f, dir := severalFiles(t, false, "    image: nginx\n")

	r := testApp(t, dir, "", "up", "-f", "compose.yml", "-f", "prod.yml")

	if r.code == 0 || !strings.Contains(r.err.String(), "still rolling out") {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
	if f.called("POST /projects/" + projectID + "/deployments") {
		t.Error("deployed anyway")
	}
}
