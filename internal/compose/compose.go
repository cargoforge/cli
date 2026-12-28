// Package compose reads what the CLI needs from a docker-compose.yml: which
// services build from a local folder, and which files it references
// (env_file, secrets' and configs' `file:`, and the compose files it extends
// or includes, see multi.go), which the server can't read from the user's
// disk itself.
package compose

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultNames are the file names `docker compose` looks for, in its order.
var DefaultNames = []string{"compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// Limits the server applies to referenced files (its compose/files.py).
const (
	MaxFileBytes  = 64 * 1024
	MaxFilesBytes = 512 * 1024
)

// Find returns the compose file in dir: `name` if given, else the first of
// DefaultNames that exists.
func Find(dir, name string) (string, error) {
	if name != "" {
		p := name
		if !filepath.IsAbs(p) {
			p = filepath.Join(dir, p)
		}
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("no compose file at %s", name)
		}
		return p, nil
	}
	for _, candidate := range DefaultNames {
		p := filepath.Join(dir, candidate)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no compose file here (compose.yaml or docker-compose.yml); pass one with -f")
}

// Build is one service's `build:`.
type Build struct {
	Service string
	// Context is relative to the compose file's folder, as written ("." by default).
	Context string
	// Dockerfile is relative to the context ("Dockerfile" by default).
	Dockerfile string
}

// File is the parsed compose file.
type File struct {
	Path     string
	Text     string
	Services []string
	Builds   []Build
	// Referenced files, relative to the compose file's folder as written.
	Referenced []Reference
	// Generated: there's no file at Path, Text is made up from several
	// (several.go).
	Generated bool
	name      string
}

// Name is the file's name for people: both, when it's several.
func (f *File) Name() string {
	if f.name != "" {
		return f.name
	}
	return filepath.Base(f.Path)
}

var errNoServices = errors.New("no services")

// Reference is a file the compose file names.
type Reference struct {
	Path     string
	Required bool
}

type rawFile struct {
	Include  yaml.Node             `yaml:"include"`
	Services map[string]rawService `yaml:"services"`
	Secrets  map[string]rawFileRef `yaml:"secrets"`
	Configs  map[string]rawFileRef `yaml:"configs"`
}

type rawService struct {
	Extends yaml.Node `yaml:"extends"`
	Build   yaml.Node `yaml:"build"`
	EnvFile yaml.Node `yaml:"env_file"`
}

type rawFileRef struct {
	File string `yaml:"file"`
}

// Parse reads the compose file at p.
func Parse(p string) (*File, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	return parse(p, data)
}

func parse(p string, data []byte) (*File, error) {
	var raw rawFile
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s isn't valid YAML: %w", filepath.Base(p), err)
	}
	if len(raw.Services) == 0 && raw.Include.Kind == 0 {
		return nil, fmt.Errorf("%s has %w", filepath.Base(p), errNoServices)
	}
	f := &File{Path: p, Text: string(data)}
	w := &walker{dir: filepath.Dir(p), loaded: map[string]*rawFile{filepath.ToSlash(filepath.Base(p)): &raw}}
	services, err := w.file(&raw, filepath.ToSlash(filepath.Base(p)), ".", 0)
	if err != nil {
		return nil, err
	}
	for name := range services {
		f.Services = append(f.Services, name)
	}
	sort.Strings(f.Services)
	seen := map[string]bool{}
	addRef := func(ref Reference) {
		if ref.Path != "" && !seen[ref.Path] {
			seen[ref.Path] = true
			f.Referenced = append(f.Referenced, ref)
		}
	}
	for _, name := range f.Services {
		svc := services[name]
		if svc.build != nil {
			build, err := checkBuild(svc.build.finish(name))
			if err != nil {
				return nil, err
			}
			f.Builds = append(f.Builds, *build)
		}
		for _, ref := range svc.refs {
			addRef(ref)
		}
	}
	for _, ref := range w.refs {
		addRef(ref)
	}
	return f, nil
}

// deref follows YAML aliases (`build: *desk-build`) to the node they name.
func deref(node *yaml.Node) *yaml.Node {
	for node != nil && node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	return node
}

// parseBuild reads a `build:` as written; nil when there is none. What it
// leaves out stays empty, for a service it's merged into (multi.go).
func parseBuild(service string, node *yaml.Node) (*rawBuild, error) {
	node = deref(node)
	switch node.Kind {
	case 0:
		return nil, nil
	case yaml.ScalarNode:
		return &rawBuild{Context: node.Value}, nil
	case yaml.MappingNode:
		var b rawBuild
		if err := node.Decode(&b); err != nil {
			return nil, fmt.Errorf("service %q: can't read build: %w", service, err)
		}
		return &b, nil
	}
	return nil, fmt.Errorf("service %q: build must be a path or a mapping", service)
}

func checkBuild(b *Build) (*Build, error) {
	if strings.Contains(b.Context, "://") || strings.HasPrefix(b.Context, "git@") {
		return nil, fmt.Errorf(
			"service %q builds from %s: only local folders can be built; build and push "+
				"the image elsewhere and use image: instead", b.Service, b.Context)
	}
	return b, nil
}

func parseEnvFile(node *yaml.Node) []Reference {
	var refs []Reference
	add := func(n *yaml.Node) {
		n = deref(n)
		switch n.Kind {
		case yaml.ScalarNode:
			refs = append(refs, Reference{Path: n.Value, Required: true})
		case yaml.MappingNode:
			var entry struct {
				Path     string `yaml:"path"`
				Required *bool  `yaml:"required"`
			}
			if n.Decode(&entry) == nil && entry.Path != "" {
				refs = append(refs, Reference{Path: entry.Path, Required: entry.Required == nil || *entry.Required})
			}
		}
	}
	node = deref(node)
	switch node.Kind {
	case yaml.ScalarNode, yaml.MappingNode:
		add(node)
	case yaml.SequenceNode:
		for _, item := range node.Content {
			add(item)
		}
	}
	return refs
}

// Dir is the folder the compose file is in.
func (f *File) Dir() string { return filepath.Dir(f.Path) }

// ReadReferenced reads the referenced files: {path relative to the compose
// file's folder, with forward slashes: text}. A missing optional file is
// left out; a missing required one is an error, as is one outside the
// compose file's folder or over the server's size limits.
func (f *File) ReadReferenced() (map[string]string, error) {
	files := map[string]string{}
	total := 0
	for _, ref := range f.Referenced {
		rel, err := Within(f.Dir(), ref.Path)
		if err != nil {
			return nil, err
		}
		data, err := os.ReadFile(filepath.Join(f.Dir(), filepath.FromSlash(rel)))
		if errors.Is(err, os.ErrNotExist) {
			if ref.Required {
				return nil, fmt.Errorf("%s names %s, which doesn't exist", f.Name(), ref.Path)
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		total += len(data)
		if len(data) > MaxFileBytes || total > MaxFilesBytes {
			return nil, fmt.Errorf("%s is too large: env files, secrets and configs are limited to 64 KB each, 512 KB in all", ref.Path)
		}
		files[rel] = string(data)
	}
	return files, nil
}

// Within cleans p (relative to base) and refuses one that leaves base.
func Within(base, p string) (string, error) {
	if filepath.IsAbs(p) || strings.HasPrefix(p, "/") {
		return "", fmt.Errorf("%s: use a path relative to the compose file", p)
	}
	rel := path.Clean(filepath.ToSlash(p))
	if rel == ".." || strings.HasPrefix(rel, "../") {
		return "", fmt.Errorf("%s is outside the compose file's folder", p)
	}
	return rel, nil
}
