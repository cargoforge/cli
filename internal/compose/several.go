package compose

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Several files, `-f compose.yml -f prod.yml`: each one goes on top of the
// ones before it, and relative paths are relative to the first one's folder,
// as in Docker Compose. That's what one include: with several paths means,
// so a file with only that is what's deployed, and the server (or the
// worker, for a build) does the merging.

// severalName is what that file is called. It's never written to disk.
const severalName = ".cargoforge.compose.yml"

// Files is the -f flag: it may be given more than once.
type Files []string

func (f *Files) String() string { return strings.Join(*f, ", ") }

// Set adds one file.
func (f *Files) Set(value string) error {
	if value == "" {
		return errors.New("needs a file")
	}
	*f = append(*f, value)
	return nil
}

// FindAll is Find for each of names, or the folder's own compose file when
// there are none.
func FindAll(dir string, names []string) ([]string, error) {
	if len(names) == 0 {
		names = []string{""}
	}
	paths := make([]string, 0, len(names))
	for _, name := range names {
		p, err := Find(dir, name)
		if err != nil {
			return nil, err
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// ParseAll reads the compose files at paths, merged in that order.
func ParseAll(paths []string) (*File, error) {
	if len(paths) == 1 {
		return Parse(paths[0])
	}
	abs := make([]string, len(paths))
	for i, p := range paths {
		var err error
		if abs[i], err = filepath.Abs(p); err != nil {
			return nil, err
		}
		// Said here by name: the walk below leaves a file it can't read for later.
		if _, err := Parse(p); err != nil && !errors.Is(err, errNoServices) {
			return nil, err
		}
	}
	root := filepath.Dir(abs[0])
	for _, p := range abs[1:] {
		for !under(root, p) {
			parent := filepath.Dir(root)
			if parent == root {
				return nil, fmt.Errorf("%s and %s aren't on the same drive", paths[0], p)
			}
			root = parent
		}
	}
	var entry struct {
		Path             []string `yaml:"path"`
		ProjectDirectory string   `yaml:"project_directory"`
	}
	names := make([]string, len(abs))
	for i, p := range abs {
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return nil, err
		}
		entry.Path = append(entry.Path, filepath.ToSlash(rel))
		names[i] = filepath.Base(p)
	}
	dir, err := filepath.Rel(root, filepath.Dir(abs[0]))
	if err != nil {
		return nil, err
	}
	entry.ProjectDirectory = filepath.ToSlash(dir)
	text, err := yaml.Marshal(map[string]any{"include": []any{entry}})
	if err != nil {
		return nil, err
	}
	f, err := parse(filepath.Join(root, severalName), text)
	if err != nil {
		return nil, err
	}
	f.Generated = true
	f.name = strings.Join(names, " + ")
	return f, nil
}

func under(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
