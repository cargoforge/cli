package cli

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/cargoforge/cli/internal/version"
)

// `cargoforge update`: the same release archives, checksums.txt and its
// signature that install.sh uses (cli/.goreleaser.yaml), checked the same
// way (releasesig.go).

const releaseRepo = "cargoforge/cli"

// releaseBase is where releases live; CARGOFORGE_RELEASES_URL replaces it
// (a mirror, or tests). It serves <base>/latest (the GitHub API's
// releases/latest) and <base>/download/<tag>/<file>.
func releaseURLs() (latest, download string) {
	if base := os.Getenv("CARGOFORGE_RELEASES_URL"); base != "" {
		base = strings.TrimSuffix(base, "/")
		return base + "/latest", base + "/download"
	}
	return "https://api.github.com/repos/" + releaseRepo + "/releases/latest",
		"https://github.com/" + releaseRepo + "/releases/download"
}

func (a *App) update(ctx context.Context, args []string) error {
	fs := a.flags("update [--check] [--json]", "update")
	check := fs.Bool("check", false, "only say whether there's a newer version")
	a.jsonFlag(fs, "print the current and newest versions, and whether it updated, as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	latestURL, downloadURL := releaseURLs()
	tag, err := latestTag(ctx, latestURL)
	if err != nil {
		return err
	}
	current := version.Version
	latest := strings.TrimPrefix(tag, "v")
	result := func(updated bool, path string) error {
		out := map[string]any{"current": current, "latest": latest, "update_available": newer(tag, current) && !updated, "updated": updated}
		if path != "" {
			out["path"] = path
		}
		return a.printJSON(out)
	}
	if !newer(tag, current) {
		if a.json {
			return result(false, "")
		}
		a.printf("cargoforge %s is the newest version.\n", current)
		return nil
	}
	if *check {
		if a.json {
			return result(false, "")
		}
		a.printf("cargoforge %s is out (this is %s). Run `cargoforge update`.\n", latest, current)
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if strings.Contains(exe, string(filepath.Separator)+"Cellar"+string(filepath.Separator)) {
		return errors.New("this cargoforge was installed with Homebrew: run `brew upgrade cargoforge`")
	}
	name := fmt.Sprintf("cargoforge_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	if runtime.GOOS == "windows" {
		name = strings.TrimSuffix(name, ".tar.gz") + ".zip"
	}
	a.printf("Downloading cargoforge %s...\n", strings.TrimPrefix(tag, "v"))
	sums, err := fetchBytes(ctx, downloadURL+"/"+tag+"/checksums.txt", 1<<20)
	if err != nil {
		return err
	}
	if signatureCheckSkipped() {
		fmt.Fprintf(a.Err, "Warning: %s=1, so the release's signature is not checked.\n", skipSignatureEnv)
	} else {
		sig, err := fetchBytes(ctx, downloadURL+"/"+tag+"/checksums.txt.sig", 4<<10)
		if err != nil {
			return fmt.Errorf("couldn't download the release's signature: %w", err)
		}
		if err := verifyChecksumsSignature(sums, sig); err != nil {
			return err
		}
	}
	want := checksumFor(sums, name)
	if want == "" {
		return fmt.Errorf("%s isn't in the release's checksums.txt", name)
	}
	done := a.waiting("Downloading")
	archive, err := fetchBytes(ctx, downloadURL+"/"+tag+"/"+name, 200<<20)
	done()
	if err != nil {
		return err
	}
	sum := sha256.Sum256(archive)
	if got := hex.EncodeToString(sum[:]); got != want {
		return fmt.Errorf("the download doesn't match its checksum (got %s); not installing it", got)
	}
	binName := "cargoforge"
	if runtime.GOOS == "windows" {
		binName += ".exe"
	}
	bin, err := extractBinary(archive, name, binName)
	if err != nil {
		return err
	}
	if err := replaceExecutable(exe, bin); err != nil {
		return fmt.Errorf("couldn't replace %s: %w (download it again with the install script instead)", exe, err)
	}
	a.printf("Updated %s from %s to %s.\n", exe, current, latest)
	if a.json {
		return result(true, exe)
	}
	return nil
}

func latestTag(ctx context.Context, url string) (string, error) {
	data, err := fetchBytes(ctx, url, 1<<20)
	if err != nil {
		return "", fmt.Errorf("couldn't check for a new version: %w", err)
	}
	var rel struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(data, &rel); err != nil || rel.TagName == "" {
		return "", errors.New("couldn't check for a new version: the answer had no version in it")
	}
	return rel.TagName, nil
}

func fetchBytes(ctx context.Context, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "cargoforge-cli/"+version.Version)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", url, resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// newer says whether tag (v1.2.3) is a later version than current. A dev
// build is never older: it updates only when asked by a released version.
func newer(tag, current string) bool {
	if current == "dev" || current == "" {
		return false
	}
	a, b := parseVersion(tag), parseVersion(current)
	for i := 0; i < 3; i++ {
		if a[i] != b[i] {
			return a[i] > b[i]
		}
	}
	return false
}

func parseVersion(v string) [3]int {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if i := strings.IndexAny(v, "-+"); i >= 0 {
		v = v[:i]
	}
	var out [3]int
	for i, part := range strings.SplitN(v, ".", 3) {
		out[i], _ = strconv.Atoi(part)
	}
	return out
}

func checksumFor(sums []byte, name string) string {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name {
			return fields[0]
		}
	}
	return ""
}

func extractBinary(archive []byte, archiveName, binName string) ([]byte, error) {
	if strings.HasSuffix(archiveName, ".zip") {
		zr, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return nil, err
		}
		for _, f := range zr.File {
			if filepath.Base(f.Name) == binName {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(io.LimitReader(rc, 200<<20))
			}
		}
		return nil, fmt.Errorf("no %s in %s", binName, archiveName)
	}
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("no %s in %s", binName, archiveName)
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag == tar.TypeReg && filepath.Base(h.Name) == binName {
			return io.ReadAll(io.LimitReader(tr, 200<<20))
		}
	}
}

// replaceExecutable writes the new binary next to the old one and renames
// it into place, so a failure never leaves a half-written program. Windows
// can't overwrite a running .exe but can rename it, so the old one moves
// aside first.
func replaceExecutable(exe string, bin []byte) error {
	dir := filepath.Dir(exe)
	tmp, err := os.CreateTemp(dir, ".cargoforge-update-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(bin); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpName, 0o755); err != nil {
		return err
	}
	if runtime.GOOS == "windows" {
		old := exe + ".old"
		_ = os.Remove(old)
		if err := os.Rename(exe, old); err != nil {
			return err
		}
		if err := os.Rename(tmpName, exe); err != nil {
			_ = os.Rename(old, exe)
			return err
		}
		return nil
	}
	return os.Rename(tmpName, exe)
}
