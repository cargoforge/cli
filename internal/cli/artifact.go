package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// Files a run kept (docs/run-artifacts.md, flag run_artifacts): a pipeline
// step's outputs, and what a one-off run or a cron job names as artifacts.
// Each is one .tar.gz.
const artifactsFlag = "run_artifacts"

type runArtifact struct {
	Bytes     int64     `json:"bytes"`
	SHA256    string    `json:"sha256"`
	ExpiresAt time.Time `json:"expires_at"`
}

// pathList is a flag that may be given more than once.
type pathList []string

func (p *pathList) String() string { return fmt.Sprint([]string(*p)) }

func (p *pathList) Set(value string) error {
	*p = append(*p, value)
	return nil
}

const artifactUsage = "a file or folder in /workspace to keep for download, repeatable"

// downloadArtifact asks for the link at path and saves the archive to out
// (a file, or a folder; the archive's own name here when it's empty). It's
// checked against its SHA-256 before it gets its name.
func (a *App) downloadArtifact(ctx context.Context, client *api.Client, path, out string) error {
	var link struct {
		runArtifact
		Filename string `json:"filename"`
		URL      string `json:"url"`
	}
	if err := client.Get(ctx, path, &link); err != nil {
		return err
	}
	name := filepath.Base(filepath.Clean("/" + link.Filename))
	switch {
	case out == "":
		out = filepath.Join(a.Dir, name)
	case !filepath.IsAbs(out):
		out = filepath.Join(a.Dir, out)
	}
	if info, err := os.Stat(out); err == nil && info.IsDir() {
		out = filepath.Join(out, name)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link.URL, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Minute, Transport: api.Transport}).Do(req)
	if err != nil {
		return fmt.Errorf("the download failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the download failed: %s", resp.Status)
	}
	partial, err := os.CreateTemp(filepath.Dir(out), ".cargoforge-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(partial.Name())
	digest := sha256.New()
	done := a.waiting("Downloading " + name)
	_, err = io.Copy(io.MultiWriter(partial, digest), resp.Body)
	done()
	if closeErr := partial.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("the download failed: %w", err)
	}
	if hex.EncodeToString(digest.Sum(nil)) != link.SHA256 {
		return fmt.Errorf("the download doesn't match its checksum; try again")
	}
	if err := os.Chmod(partial.Name(), 0o644); err != nil {
		return err
	}
	if err := os.Rename(partial.Name(), out); err != nil {
		return err
	}
	shown := relTo(a.Dir, out)
	a.printf("Saved %s (%s).\n", shown, humanBytes(link.Bytes))
	if a.json {
		return a.printJSON(map[string]any{"path": shown, "bytes": link.Bytes, "sha256": link.SHA256})
	}
	return nil
}
