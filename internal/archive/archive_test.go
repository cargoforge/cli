package archive

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

func write(t *testing.T, dir, name, text string) string {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func entries(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(tr)
		if h.Typeflag == tar.TypeSymlink {
			out[h.Name] = "-> " + h.Linkname
		} else {
			out[h.Name] = string(data)
		}
	}
}

func TestPackHonorsDockerignoreAndAddsWhatTheBuildNeeds(t *testing.T) {
	root := t.TempDir()
	write(t, root, "compose.yaml", "services: {}\n")
	write(t, root, ".env", "A=1\n")
	write(t, root, "notes.txt", "not part of any build")
	write(t, root, "web/Dockerfile", "FROM scratch\n")
	write(t, root, "web/.dockerignore", "node_modules\n*.log\nDockerfile\n")
	write(t, root, "web/app.js", "console.log(1)")
	write(t, root, "web/debug.log", "noise")
	write(t, root, "web/node_modules/big/index.js", "big")
	if err := os.Symlink("app.js", filepath.Join(root, "web", "link.js")); err != nil {
		t.Skip("symlinks need extra rights here:", err)
	}

	res, err := Pack(root,
		[]Context{{Dir: filepath.Join(root, "web"), Dockerfile: filepath.Join(root, "web", "Dockerfile")}},
		[]string{filepath.Join(root, "compose.yaml"), filepath.Join(root, ".env"), filepath.Join(root, "missing.env")})
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(res.Path)

	got := entries(t, res.Path)
	names := make([]string, 0, len(got))
	for n := range got {
		names = append(names, n)
	}
	sort.Strings(names)
	want := ".env,compose.yaml,web/.dockerignore,web/Dockerfile,web/app.js,web/link.js"
	if strings.Join(names, ",") != want {
		t.Errorf("entries = %v, want %s", names, want)
	}
	if got["web/link.js"] != "-> app.js" {
		t.Errorf("symlink = %q", got["web/link.js"])
	}

	data, _ := os.ReadFile(res.Path)
	sum := sha256.Sum256(data)
	if res.SHA256 != hex.EncodeToString(sum[:]) || res.Size != int64(len(data)) || res.Files != 6 {
		t.Errorf("result = %+v", res)
	}
}

func TestPackRefusesALinkOutOfTheFolder(t *testing.T) {
	root := t.TempDir()
	write(t, root, "web/Dockerfile", "FROM scratch\n")
	if err := os.Symlink("/etc/passwd", filepath.Join(root, "web", "passwd")); err != nil {
		t.Skip("symlinks need extra rights here:", err)
	}
	_, err := Pack(root, []Context{{Dir: filepath.Join(root, "web"), Dockerfile: filepath.Join(root, "web", "Dockerfile")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "links outside") {
		t.Errorf("err = %v", err)
	}
}

func TestPackRefusesAContextOutsideTheRoot(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	write(t, other, "Dockerfile", "FROM scratch\n")
	_, err := Pack(root, []Context{{Dir: other, Dockerfile: filepath.Join(other, "Dockerfile")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("err = %v", err)
	}
}

func TestPackNeedsTheDockerfile(t *testing.T) {
	root := t.TempDir()
	write(t, root, "web/app.js", "x")
	_, err := Pack(root, []Context{{Dir: filepath.Join(root, "web"), Dockerfile: filepath.Join(root, "web", "Dockerfile")}}, nil)
	if err == nil || !strings.Contains(err.Error(), "no Dockerfile") {
		t.Errorf("err = %v", err)
	}
}

// A project under a symlinked folder (macOS's /var is /private/var) packs
// its own symlinks: they resolve to a different spelling of the same place.
func TestPackUnderASymlinkedFolder(t *testing.T) {
	base := t.TempDir()
	write(t, base, "real/proj/Dockerfile", "FROM scratch\n")
	write(t, base, "real/proj/app.js", "console.log(1)")
	if err := os.Symlink(filepath.Join(base, "real"), filepath.Join(base, "alias")); err != nil {
		t.Skip("symlinks need extra rights here:", err)
	}
	root := filepath.Join(base, "alias", "proj")
	if err := os.Symlink("app.js", filepath.Join(root, "link.js")); err != nil {
		t.Skip("symlinks need extra rights here:", err)
	}
	res, err := Pack(root, []Context{{Dir: root, Dockerfile: filepath.Join(root, "Dockerfile")}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer os.Remove(res.Path)
	if got := entries(t, res.Path)["link.js"]; got != "-> app.js" {
		t.Errorf("symlink = %q", got)
	}
}
