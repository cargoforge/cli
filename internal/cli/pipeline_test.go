package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"sort"
	"strings"
	"testing"
)

const pipelineID = "55555555-5555-5555-5555-555555555555"

const testPipeline = "steps:\n  build:\n    image: golang:1.23\n    command: go build ./...\n    outputs: [bin]\n  test:\n    image: golang:1.23\n    command: go test ./...\n    needs: [build]\n"

func (f *fakeAPI) pipelinesOn(on bool) {
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{"pipelines": on}})
}

func tarNames(t *testing.T, data []byte) []string {
	t.Helper()
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	sort.Strings(names)
	return names
}

func TestPipelineRunUploadsTheFolderWaitsAndExitsOneWhenAStepFailed(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.pipelinesOn(true)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "cargoforge-pipeline.yml", testPipeline)
	writeFile(t, dir, "main.go", "package main")
	writeFile(t, dir, ".dockerignore", "*.log\n")
	writeFile(t, dir, "debug.log", "junk")
	writeFile(t, dir, ".git/HEAD", "ref: refs/heads/main\n")
	f.project()
	base := "/projects/" + projectID + "/pipelines"
	var uploaded []byte
	f.json("POST "+base+"/uploads", 201, map[string]any{
		"upload_id": "up-9", "url": f.srv.URL + "/bucket/up-9", "max_bytes": 10 << 20,
	})
	f.on("PUT /bucket/up-9", func(w http.ResponseWriter, r *http.Request) {
		uploaded, _ = io.ReadAll(r.Body)
		w.WriteHeader(200)
	})
	f.json("POST "+base, 202, map[string]any{
		"id": pipelineID, "state": "running", "created_at": "2026-12-25T10:00:00Z",
		"steps": []map[string]any{{"name": "build", "state": "queued"}, {"name": "test", "state": "waiting"}},
	})
	reads := 0
	f.on("GET "+base+"/"+pipelineID, func(w http.ResponseWriter, r *http.Request) {
		reads++
		if r.URL.Query().Get("wait_seconds") != "20" {
			t.Errorf("read without waiting: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		if reads == 1 {
			_, _ = w.Write([]byte(`{"finished":false,"pipeline":{"id":"` + pipelineID + `","state":"running","created_at":"2026-12-25T10:00:00Z",
				"steps":[{"name":"build","state":"passed"},{"name":"test","state":"running"}]}}`))
			return
		}
		_, _ = w.Write([]byte(`{"finished":true,"pipeline":{"id":"` + pipelineID + `","state":"failed","cost_micros":1200,
			"error":"Step 'test' failed: It exited with code 1.","created_at":"2026-12-25T10:00:00Z","finished_at":"2026-12-25T10:03:00Z",
			"steps":[{"name":"build","state":"passed"},{"name":"test","state":"failed","exit_code":1,"error":"It exited with code 1."}]}}`))
	})

	r := testApp(t, dir, "", "pipeline", "run")

	if r.code != 1 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	sent := f.body("POST " + base)
	sum := sha256.Sum256(uploaded)
	if sent["definition"] != testPipeline || sent["upload_id"] != "up-9" || sent["context_sha256"] != hex.EncodeToString(sum[:]) {
		t.Errorf("sent %v", sent)
	}
	if got := strings.Join(tarNames(t, uploaded), ","); got != ".dockerignore,cargoforge-pipeline.yml,main.go" {
		t.Errorf("uploaded %s", got)
	}
	for _, want := range []string{
		"Uploading 3 files", "Started pipeline " + pipelineID, "build: passed", "test: running",
		"test: failed (exit 1): It exited with code 1.", "Pipeline " + pipelineID + " failed (less than $0.01)",
		"cargoforge pipeline logs " + pipelineID + " test",
	} {
		if !strings.Contains(r.out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, r.out.String())
		}
	}
}

func TestPipelineRunWithNoFilesSendsOnlyTheDefinitionAndExitsZeroOnPass(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.pipelinesOn(true)
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "ci/lint.yml", "steps:\n  lint:\n    image: alpine\n    command: echo ok\n")
	f.project()
	base := "/projects/" + projectID + "/pipelines"
	f.json("POST "+base, 202, map[string]any{
		"id": pipelineID, "state": "passed", "created_at": "2026-12-25T10:00:00Z", "finished_at": "2026-12-25T10:00:30Z",
		"steps": []map[string]any{{"name": "lint", "state": "passed"}},
	})

	r := testApp(t, dir, "", "pipeline", "run", "-f", "ci/lint.yml", "--no-files")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	sent := f.body("POST " + base)
	if _, ok := sent["upload_id"]; ok || !strings.Contains(sent["definition"].(string), "lint:") {
		t.Errorf("sent %v", sent)
	}
	if f.called("POST " + base + "/uploads") {
		t.Error("--no-files uploaded the folder")
	}
}

func TestPipelineRunNeedsAPipelineFile(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.pipelinesOn(true)
	dir := t.TempDir()
	linked(t, dir)
	f.project()

	r := testApp(t, dir, "", "pipeline", "run")

	if r.code == 0 || !strings.Contains(r.err.String(), "no pipeline file here") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestPipelineShowLogsAndCancel(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.pipelinesOn(true)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	base := "/projects/" + projectID + "/pipelines/" + pipelineID
	f.json("GET "+base, 200, map[string]any{"finished": false, "pipeline": map[string]any{
		"id": pipelineID, "state": "running", "cost_micros": 2_500_000, "created_at": "2026-12-25T10:00:00Z",
		"steps": []map[string]any{
			{"name": "build", "state": "queued", "waiting_reason": "Waiting for a server with room", "needs": []string{}},
			{"name": "test", "state": "waiting", "needs": []string{"build"}},
		},
	}})
	f.json("GET "+base+"/steps/build/logs", 200, map[string]any{"name": "build", "state": "passed", "logs": "compiled\n"})
	f.json("POST "+base+"/cancel", 200, map[string]any{
		"id": pipelineID, "state": "cancelled", "created_at": "2026-12-25T10:00:00Z",
		"steps": []map[string]any{{"name": "build", "state": "cancelled"}},
	})

	show := testApp(t, dir, "", "pipeline", "show", pipelineID)
	logs := testApp(t, dir, "", "pipeline", "logs", pipelineID, "build")
	cancel := testApp(t, dir, "", "pipeline", "cancel", pipelineID)

	for _, r := range []*run{show, logs, cancel} {
		if r.code != 0 {
			t.Fatalf("exit %d: %s", r.code, r.err.String())
		}
	}
	for _, want := range []string{"running ($2.50)", "build: queued (Waiting for a server with room)", "test: waiting  [needs build]"} {
		if !strings.Contains(show.out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, show.out.String())
		}
	}
	if logs.out.String() != "compiled\n" {
		t.Errorf("logs = %q", logs.out.String())
	}
	if !strings.Contains(cancel.out.String(), "cancelled") {
		t.Errorf("cancel = %s", cancel.out.String())
	}
}

func TestPipelineSaysSoWhileTheFlagIsOff(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.pipelinesOn(false)
	dir := t.TempDir()
	linked(t, dir)

	r := testApp(t, dir, "", "pipeline", "ls")

	if r.code == 0 || !strings.Contains(r.err.String(), "cargoforge pipeline") {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestPipelineShowSaysWhichStepsCameFromTheCache(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.pipelinesOn(true)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	base := "/projects/" + projectID + "/pipelines/" + pipelineID
	f.json("GET "+base, 200, map[string]any{"finished": true, "pipeline": map[string]any{
		"id": pipelineID, "state": "passed", "cost_micros": 300_000, "saved_micros": 1_200_000,
		"created_at": "2026-12-25T10:00:00Z",
		"steps": []map[string]any{
			{
				"name": "deps", "state": "passed", "needs": []string{}, "cache": true,
				"cached_from":  map[string]any{"pipeline_id": "44444444-4444-4444-4444-444444444444", "step": "deps"},
				"saved_micros": 1_200_000, "cost_micros": 300_000,
				"started_at": "2026-12-25T10:00:00Z", "finished_at": "2026-12-25T10:00:00Z",
			},
			{"name": "test", "state": "passed", "needs": []string{"deps"}},
		},
	}})

	show := testApp(t, dir, "", "pipeline", "show", pipelineID)
	if show.code != 0 {
		t.Fatalf("exit %d: %s", show.code, show.err.String())
	}
	for _, want := range []string{
		"passed ($0.30, $1.20 saved by the cache)",
		"deps: passed (cached from deps in 44444444, saved $1.20)",
		"test: passed  [needs deps]",
	} {
		if !strings.Contains(show.out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, show.out.String())
		}
	}
}
