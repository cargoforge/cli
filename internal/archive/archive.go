// Package archive packs what a local build needs into one .tar.gz: each
// build context (minus what its .dockerignore excludes, as `docker build`
// would), each Dockerfile, the compose file and the files it references.
// Nothing else in the folder is sent.
package archive

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/cargoforge/cli/internal/ignore"
)

// Context is one build context to include, as absolute paths.
type Context struct {
	Dir        string
	Dockerfile string
	// SkipLocal leaves out the context's .git and .cargoforge folders.
	SkipLocal bool
}

// Result is the packed archive, in a temporary file the caller removes.
type Result struct {
	Path   string
	SHA256 string
	Size   int64
	Files  int
}

// Made is a file to add that isn't on the disk.
type Made struct {
	Path string // absolute
	Text string
}

// Within reports whether p is root or inside it.
func Within(root, p string) bool {
	rel, err := filepath.Rel(root, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

// PackFolder packs everything in dir (minus what its .dockerignore
// excludes, and its .git and .cargoforge folders): the files a pipeline's steps start with.
func PackFolder(dir string) (*Result, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	return Pack(dir, []Context{{Dir: dir, SkipLocal: true}}, nil)
}

// Pack writes the archive. Every path must be inside root; entries are
// stored relative to it, with forward slashes, in a stable order.
//
// made are files that aren't on the disk; one takes the place of a real file
// at the same path.
func Pack(root string, contexts []Context, extra []string, made ...Made) (*Result, error) {
	root, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	include := map[string]bool{}
	add := func(p string) error {
		if !Within(root, p) {
			return fmt.Errorf("%s is outside %s", p, root)
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		include[filepath.ToSlash(rel)] = true
		return nil
	}
	for _, ctx := range contexts {
		if !Within(root, ctx.Dir) {
			return nil, fmt.Errorf("build context %s is outside %s", ctx.Dir, root)
		}
		info, err := os.Stat(ctx.Dir)
		if err != nil || !info.IsDir() {
			return nil, fmt.Errorf("build context %s isn't a folder", ctx.Dir)
		}
		matcher, err := ignore.Load(ctx.Dir)
		if err != nil {
			return nil, err
		}
		err = filepath.WalkDir(ctx.Dir, func(p string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if p == ctx.Dir {
				return nil
			}
			rel, _ := filepath.Rel(ctx.Dir, p)
			if ctx.SkipLocal && d.IsDir() && (rel == ".git" || rel == ".cargoforge") {
				return filepath.SkipDir
			}
			if matcher.Excluded(filepath.ToSlash(rel)) {
				if d.IsDir() && !matcher.HasNegations {
					return filepath.SkipDir
				}
				return nil
			}
			if d.IsDir() {
				return nil
			}
			return add(p)
		})
		if err != nil {
			return nil, err
		}
		// A folder with no Dockerfile (PackFolder) stops here.
		if ctx.Dockerfile == "" {
			continue
		}
		// `docker build` always sends these, even when .dockerignore'd.
		if _, err := os.Stat(ctx.Dockerfile); err != nil {
			return nil, fmt.Errorf("no Dockerfile at %s", ctx.Dockerfile)
		}
		if err := add(ctx.Dockerfile); err != nil {
			return nil, err
		}
		if _, err := os.Stat(filepath.Join(ctx.Dir, ".dockerignore")); err == nil {
			if err := add(filepath.Join(ctx.Dir, ".dockerignore")); err != nil {
				return nil, err
			}
		}
	}
	for _, p := range extra {
		if _, err := os.Lstat(p); err == nil {
			if err := add(p); err != nil {
				return nil, err
			}
		}
	}
	texts := map[string]string{}
	for _, m := range made {
		if err := add(m.Path); err != nil {
			return nil, err
		}
		rel, _ := filepath.Rel(root, m.Path)
		texts[filepath.ToSlash(rel)] = m.Text
	}

	names := make([]string, 0, len(include))
	for name := range include {
		names = append(names, name)
	}
	sort.Strings(names)

	out, err := os.CreateTemp("", "cargoforge-context-*.tar.gz")
	if err != nil {
		return nil, err
	}
	result := &Result{Path: out.Name()}
	fail := func(err error) (*Result, error) {
		out.Close()
		os.Remove(out.Name())
		return nil, err
	}
	digest := sha256.New()
	counter := &countingWriter{}
	gz := gzip.NewWriter(io.MultiWriter(out, digest, counter))
	tw := tar.NewWriter(gz)
	for _, name := range names {
		if text, ok := texts[name]; ok {
			header := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(text)), Typeflag: tar.TypeReg}
			if err := tw.WriteHeader(header); err != nil {
				return fail(err)
			}
			if _, err := io.WriteString(tw, text); err != nil {
				return fail(err)
			}
			result.Files++
			continue
		}
		written, err := writeEntry(tw, root, name)
		if err != nil {
			return fail(err)
		}
		if written {
			result.Files++
		}
	}
	if err := tw.Close(); err != nil {
		return fail(err)
	}
	if err := gz.Close(); err != nil {
		return fail(err)
	}
	if err := out.Close(); err != nil {
		return fail(err)
	}
	result.SHA256 = hex.EncodeToString(digest.Sum(nil))
	result.Size = counter.n
	return result, nil
}

func writeEntry(tw *tar.Writer, root, name string) (bool, error) {
	full := filepath.Join(root, filepath.FromSlash(name))
	info, err := os.Lstat(full)
	if err != nil {
		return false, err
	}
	switch {
	case info.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return false, err
		}
		resolved, err := filepath.EvalSymlinks(full)
		// Compare against root resolved the same way: a project under a
		// symlinked folder (macOS's /var is /private/var) or a Windows
		// short name (RUNNER~1) resolves to a different spelling of the
		// same place.
		realRoot, rootErr := filepath.EvalSymlinks(root)
		if rootErr != nil {
			realRoot = root
		}
		if err != nil || !Within(realRoot, resolved) {
			return false, fmt.Errorf("%s links outside the folder being uploaded (%s); the build can't follow it", name, target)
		}
		header := &tar.Header{Typeflag: tar.TypeSymlink, Name: name, Linkname: target, Mode: 0o777, ModTime: info.ModTime()}
		return true, tw.WriteHeader(header)
	case info.Mode().IsRegular():
		header := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     name,
			Size:     info.Size(),
			Mode:     int64(info.Mode().Perm()),
			ModTime:  info.ModTime(),
		}
		if err := tw.WriteHeader(header); err != nil {
			return false, err
		}
		f, err := os.Open(full)
		if err != nil {
			return false, err
		}
		defer f.Close()
		_, err = io.Copy(tw, f)
		return true, err
	default:
		return false, nil // sockets, devices, fifos: never part of a build
	}
}

type countingWriter struct{ n int64 }

func (c *countingWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))
	return len(p), nil
}
