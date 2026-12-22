package cli

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/compose"
)

// `cargoforge dev PROJECT` runs a project that's on CargoForge: it takes a
// backup, downloads it, and unpacks it into ./<project>, a folder Docker
// Compose can start (backend app/services/backup_project.py): the compose
// file, an override that restores each volume's files into an empty
// volume on the first start, .env with the env var names, and volumes/.

// How long `dev PROJECT` waits for the backup.
const backupWaitLimit = 30 * time.Minute

// pulledMarker records that a folder came from a backup.
const pulledMarker = ".cargoforge/pulled.json"

type backup struct {
	ID          string  `json:"id"`
	Status      string  `json:"status"`
	SizeBytes   *int64  `json:"size_bytes"`
	Error       *string `json:"error"`
	DownloadURL *string `json:"download_url"`
}

type pulledInfo struct {
	ProjectID string    `json:"project_id"`
	Name      string    `json:"name"`
	BackupID  string    `json:"backup_id"`
	PulledAt  time.Time `json:"pulled_at"`
}

var unsafeRoot = regexp.MustCompile(`[^a-z0-9_.-]+`)

// pullFolderName is the folder a project's backup unpacks into, the same
// rule as the server's archive_root.
func pullFolderName(project string) string {
	root := strings.Trim(unsafeRoot.ReplaceAllString(strings.ToLower(project), "-"), "-.")
	if root == "" {
		return "cargoforge-project"
	}
	return root
}

// pullProject makes sure ./<project> holds a copy of the project and
// returns the folder. An earlier copy is reused unless fresh is set: its
// volumes may hold data the person made locally.
func (a *App) pullProject(ctx context.Context, name, into string, fresh bool) (string, error) {
	client, err := a.client()
	if err != nil {
		return "", err
	}
	project, err := findProject(ctx, client, name)
	if err != nil {
		return "", err
	}
	if project == nil {
		return "", fmt.Errorf("no project %q (see `cargoforge projects`)", name)
	}
	dir := into
	if dir == "" {
		dir = filepath.Join(a.Dir, pullFolderName(project.Name))
	} else if !filepath.IsAbs(dir) {
		dir = filepath.Join(a.Dir, dir)
	}
	if !fresh {
		if info, err := readPulled(dir); err == nil {
			if info.ProjectID != project.ID {
				return "", fmt.Errorf("%s holds a copy of another project (%s); pass --dir", dir, info.Name)
			}
			a.printf("Using the copy of %s in %s (from %s). `--fresh` takes a new backup.\n",
				project.Name, relTo(a.Dir, dir), info.PulledAt.Local().Format("Jan 2 15:04"))
			return dir, nil
		}
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 && !fileExists(filepath.Join(dir, filepath.FromSlash(pulledMarker))) {
		return "", fmt.Errorf("%s already exists and isn't a copy of a project; pass --dir", dir)
	}

	b, err := a.takeBackup(ctx, client, project)
	if err != nil {
		return "", err
	}
	if b.DownloadURL == nil || *b.DownloadURL == "" {
		return "", errors.New("the backup has no download link; try again")
	}
	if u, err := url.Parse(*b.DownloadURL); err == nil && strings.HasSuffix(u.Path, ".cfenc") {
		return "", errors.New("this project's volumes are encrypted, so its backup can only be opened with your key: " +
			"download it from the dashboard and decrypt it with cargoforge-decrypt.py (docs: https://docs.cargoforge.dev/run/encryption/)")
	}
	size := ""
	if b.SizeBytes != nil {
		size = " (" + humanBytes(*b.SizeBytes) + ")"
	}
	a.printf("Downloading it%s...\n", size)
	if err := a.downloadAndUnpack(ctx, *b.DownloadURL, dir); err != nil {
		return "", err
	}
	info := pulledInfo{ProjectID: project.ID, Name: project.Name, BackupID: b.ID, PulledAt: time.Now().UTC()}
	data, _ := json.MarshalIndent(info, "", "  ")
	if err := os.MkdirAll(filepath.Join(dir, ".cargoforge"), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(pulledMarker)), append(data, '\n'), 0o644); err != nil {
		return "", err
	}
	if err := writeLink(dir, projectLink{ProjectID: project.ID, Name: project.Name}); err != nil {
		return "", err
	}
	a.printf("Unpacked into %s.\n", relTo(a.Dir, dir))
	return dir, nil
}

// takeBackup asks for a backup (or joins the one being made) and waits.
func (a *App) takeBackup(ctx context.Context, client *api.Client, project *api.Project) (*backup, error) {
	base := "/projects/" + api.Escape(project.ID) + "/backups"
	var b backup
	if err := client.Post(ctx, base, map[string]any{}, &b); err != nil {
		return nil, err
	}
	a.printf("Backing up %s on CargoForge...\n", project.Name)
	defer a.waiting("Backing up " + project.Name)()
	deadline := time.Now().Add(backupWaitLimit)
	for b.Status != "succeeded" {
		if b.Status == "failed" {
			reason := "no reason given"
			if b.Error != nil && *b.Error != "" {
				reason = *b.Error
			}
			return nil, fmt.Errorf("the backup failed: %s", reason)
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("the backup isn't done after %s; try again later", backupWaitLimit)
		}
		if err := a.Sleep(ctx, a.PollInterval); err != nil {
			return nil, err
		}
		if err := client.Get(ctx, base+"/"+api.Escape(b.ID), &b); err != nil {
			return nil, err
		}
	}
	return &b, nil
}

// downloadAndUnpack fetches the backup (a plain tar with one top folder)
// and unpacks that folder's contents into dir.
func (a *App) downloadAndUnpack(ctx context.Context, link, dir string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, link, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't download the backup: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("couldn't download the backup: %s", resp.Status)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	body := &countedReader{r: resp.Body}
	defer a.waitingFor(func() string { return body.label("Downloading", resp.ContentLength) })()
	tr := tar.NewReader(body)
	files := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("the backup is unreadable: %w", err)
		}
		// Drop the archive's top folder: <root>/docker-compose.yml.
		name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		if i := strings.Index(name, "/"); i >= 0 {
			name = name[i+1:]
		} else if h.Typeflag == tar.TypeDir {
			continue
		}
		if name == "" {
			continue
		}
		target, err := safeJoin(dir, name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			mode := os.FileMode(0o644)
			if name == ".env" {
				mode = 0o600
			}
			if err := writeFileFrom(target, tr, mode); err != nil {
				return err
			}
			files++
		}
	}
	if files == 0 {
		return errors.New("the backup is empty")
	}
	return nil
}

func readPulled(dir string) (*pulledInfo, error) {
	data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(pulledMarker)))
	if err != nil {
		return nil, err
	}
	var info pulledInfo
	if err := json.Unmarshal(data, &info); err != nil || info.ProjectID == "" {
		return nil, errors.New("unreadable " + pulledMarker)
	}
	return &info, nil
}

// checkBuildSources: a project built from a repo needs its source, which
// a backup doesn't hold (the images were built on CargoForge, so there's
// nothing to pull either).
func checkBuildSources(dir string, parsed *compose.File) error {
	var missing []string
	for _, b := range parsed.Builds {
		if !fileExists(filepath.Join(dir, filepath.FromSlash(b.Context))) {
			missing = append(missing, b.Service)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("%s build from source, which a backup doesn't include. "+
		"README.md in %s says how to run it from a checkout of your repository", strings.Join(missing, ", "), dir)
}

func relTo(base, p string) string {
	if rel, err := filepath.Rel(base, p); err == nil && !strings.HasPrefix(rel, "..") {
		return "./" + filepath.ToSlash(rel)
	}
	return p
}
