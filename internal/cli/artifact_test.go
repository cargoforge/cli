package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func artifactAPI(t *testing.T, on bool) (*fakeAPI, string) {
	f, dir := oneOffAPI(t, true)
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{
		"one_off_runs": true, "pipelines": true, "run_artifacts": on,
	}})
	return f, dir
}

// servesArchive answers path with a link to an archive holding body.
func servesArchive(t *testing.T, f *fakeAPI, path, body, sum string) {
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("the API key went to the file store")
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(files.Close)
	if sum == "" {
		got := sha256.Sum256([]byte(body))
		sum = hex.EncodeToString(got[:])
	}
	f.json("GET "+path, 200, map[string]any{
		"url": files.URL, "filename": "../web-r1.tar.gz", "bytes": len(body), "sha256": sum,
		"expires_at": "2027-01-01T00:00:00Z",
	})
}

func TestRunKeepsAndDownloadsArtifacts(t *testing.T) {
	f, dir := artifactAPI(t, true)
	base := "/projects/" + projectID + "/runs"
	f.json("POST "+base, 202, map[string]any{"id": "r1", "service": "web", "status": "queued"})
	f.json("GET "+base+"/r1", 200, map[string]any{
		"id": "r1", "service": "web", "status": "failed", "exit_code": 2, "logs": "x\n",
		"artifact": map[string]any{"bytes": 4, "sha256": "x", "expires_at": "2027-01-01T00:00:00Z"},
	})
	servesArchive(t, f, base+"/r1/artifact", "data", "")

	r := testApp(t, dir, "", "run", "--artifact", "out", "--artifact", "b.txt", "-o", "got.tar.gz", "web", "make")
	if r.code != 2 {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
	sent, _ := f.body("POST " + base)["artifacts"].([]any)
	if len(sent) != 2 || sent[0] != "out" {
		t.Errorf("artifacts = %v", sent)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "got.tar.gz")); err != nil || string(got) != "data" {
		t.Errorf("got %q, %v", got, err)
	}

	r = testApp(t, dir, "", "run", "--artifact", "out", "web", "make")
	if !strings.Contains(r.err.String(), "runs download r1") {
		t.Errorf("err %q", r.err.String())
	}
	if r = testApp(t, dir, "", "run", "-o", "x", "web"); r.code != exitUsage {
		t.Errorf("-o alone: exit %d", r.code)
	}
}

func TestDownloadsStayInTheFolderAndAreChecked(t *testing.T) {
	f, dir := artifactAPI(t, true)
	servesArchive(t, f, "/projects/"+projectID+"/runs/r1/artifact", "data", "")
	if r := testApp(t, dir, "", "runs", "download", "r1"); r.code != 0 || !strings.Contains(r.out.String(), "web-r1.tar.gz (4 bytes)") {
		t.Errorf("exit %d, out %q, err %q", r.code, r.out.String(), r.err.String())
	}
	if _, err := os.Stat(filepath.Join(dir, "web-r1.tar.gz")); err != nil {
		t.Error(err)
	}

	servesArchive(t, f, "/projects/"+projectID+"/pipelines/p1/steps/build/outputs", "data", strings.Repeat("0", 64))
	r := testApp(t, dir, "", "pipeline", "download", "p1", "build", "-o", "bad.tar.gz")
	if r.code != 1 || !strings.Contains(r.err.String(), "checksum") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
	left, _ := filepath.Glob(filepath.Join(dir, "*bad*"))
	parts, _ := filepath.Glob(filepath.Join(dir, ".cargoforge-*.part"))
	if len(left)+len(parts) != 0 {
		t.Errorf("left behind %v %v", left, parts)
	}
}

func TestCronDownloadTakesTheLastRun(t *testing.T) {
	f, dir := artifactAPI(t, true)
	f.json("GET /cron-jobs", 200, []map[string]any{
		{"id": "c1", "name": "nightly", "last_run": map[string]any{"id": "r7", "status": "succeeded"}},
	})
	servesArchive(t, f, "/cron-jobs/c1/runs/r7/artifact", "data", "")
	if r := testApp(t, dir, "", "cron", "download", "nightly"); r.code != 0 {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}

func TestRunArtifactWithTheFlagOff(t *testing.T) {
	f, dir := artifactAPI(t, false)
	r := testApp(t, dir, "", "run", "--artifact", "out", "web", "make")
	if r.code != 1 || !strings.Contains(r.err.String(), "still rolling out") || f.called("POST /projects/"+projectID+"/runs") {
		t.Errorf("exit %d, err %q", r.code, r.err.String())
	}
}
