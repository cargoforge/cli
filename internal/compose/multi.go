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

// `extends:` and `include:`. The server does the merging (its
// compose/multi_file.py); the CLI only follows them far enough to know which
// files to send and which folders a build needs.

// How deep and how many files the walk goes; the server's limits are the
// ones that say so to the user.
const (
	maxDepth = 40
	maxFiles = 50
)

type rawBuild struct {
	Context    string `yaml:"context"`
	Dockerfile string `yaml:"dockerfile"`
}

func (b *rawBuild) finish(service string) *Build {
	out := &Build{Service: service, Context: b.Context, Dockerfile: b.Dockerfile}
	if out.Context == "" {
		out.Context = "."
	}
	if out.Dockerfile == "" {
		out.Dockerfile = "Dockerfile"
	}
	return out
}

// service is what the CLI needs of one service, with what it extends merged
// in. Paths are relative to the main compose file's folder.
type service struct {
	build *rawBuild
	refs  []Reference
}

// over is s with next on top of it, as Compose merges them.
func (s service) over(next service) service {
	out := service{build: s.build, refs: append(append([]Reference{}, s.refs...), next.refs...)}
	if next.build != nil {
		merged := rawBuild{}
		if s.build != nil {
			merged = *s.build
		}
		if next.build.Context != "" {
			merged.Context = next.build.Context
		}
		if next.build.Dockerfile != "" {
			merged.Dockerfile = next.build.Dockerfile
		}
		out.build = &merged
	}
	return out
}

type walker struct {
	dir    string // the main compose file's folder
	loaded map[string]*rawFile
	refs   []Reference
}

// moved is p (relative to dir) relative to the main compose file's folder.
func moved(dir, p string) string {
	if dir == "." || p == "" || path.IsAbs(p) || filepath.IsAbs(p) || isRemote(p) || strings.HasPrefix(p, "~") || strings.HasPrefix(p, "$") {
		return p
	}
	return path.Join(dir, filepath.ToSlash(p))
}

func isRemote(p string) bool {
	return strings.Contains(p, "://") || strings.HasPrefix(p, "git@") || strings.HasPrefix(p, "oci:")
}

// load reads another compose file. One that can't be read is nil: it's
// still listed as referenced, so ReadReferenced says it's missing, while
// `cargoforge dev`, which leaves these files to Docker Compose, carries on.
func (w *walker) load(rel string) (*rawFile, error) {
	if raw, ok := w.loaded[rel]; ok {
		return raw, nil
	}
	if len(w.loaded) >= maxFiles {
		return nil, fmt.Errorf("the compose file uses more than %d other files", maxFiles)
	}
	w.refs = append(w.refs, Reference{Path: rel, Required: true})
	w.loaded[rel] = nil
	if isRemote(rel) {
		return nil, nil
	}
	name := filepath.FromSlash(rel)
	if !filepath.IsAbs(name) {
		name = filepath.Join(w.dir, name)
	}
	data, err := os.ReadFile(name)
	if err != nil {
		return nil, nil
	}
	var raw rawFile
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s isn't valid YAML: %w", rel, err)
	}
	w.loaded[rel] = &raw
	return &raw, nil
}

// file is every service of a compose file and of those it includes. dir is
// what its relative paths are relative to.
func (w *walker) file(raw *rawFile, rel, dir string, depth int) (map[string]service, error) {
	if depth > maxDepth {
		return nil, errors.New("the compose file's includes are nested too deeply, or go round in a circle")
	}
	services := map[string]service{}
	for _, name := range sortedKeys(raw.Services) {
		svc, err := w.service(raw, rel, dir, name, 0)
		if err != nil {
			return nil, err
		}
		services[name] = svc
	}
	for _, section := range []map[string]rawFileRef{raw.Secrets, raw.Configs} {
		for _, name := range sortedKeys(section) {
			if p := section[name].File; p != "" {
				w.refs = append(w.refs, Reference{Path: moved(dir, p), Required: true})
			}
		}
	}
	for _, inc := range parseInclude(&raw.Include) {
		included := map[string]service{}
		base := ""
		for i, p := range inc.paths {
			p = moved(dir, p)
			if i == 0 {
				base = path.Dir(p)
				if inc.projectDirectory != "" {
					base = moved(dir, inc.projectDirectory)
				}
			}
			next, err := w.load(p)
			if err != nil {
				return nil, err
			}
			if next == nil {
				continue
			}
			found, err := w.file(next, p, base, depth+1)
			if err != nil {
				return nil, err
			}
			// Several paths in one entry: each overrides the ones before it.
			for name, svc := range found {
				included[name] = included[name].over(svc)
			}
		}
		for name, svc := range included {
			services[name] = svc
		}
	}
	return services, nil
}

// service is one service of a file, with what it extends.
func (w *walker) service(raw *rawFile, rel, dir, name string, depth int) (service, error) {
	if depth > maxDepth {
		return service{}, fmt.Errorf("service %q extends itself, or has too many extends in a row", name)
	}
	def := raw.Services[name]
	own := service{}
	build, err := parseBuild(name, &def.Build)
	if err != nil {
		return own, err
	}
	if build != nil {
		build.Context = moved(dir, build.Context)
	}
	own.build = build
	for _, ref := range parseEnvFile(&def.EnvFile) {
		own.refs = append(own.refs, Reference{Path: moved(dir, ref.Path), Required: ref.Required})
	}
	target, file := parseExtends(&def.Extends)
	if target == "" {
		return own, nil
	}
	if file != "" {
		rel = moved(dir, file)
		if raw, err = w.load(rel); err != nil || raw == nil {
			return own, err
		}
		dir = path.Dir(rel)
	}
	if _, ok := raw.Services[target]; !ok {
		return own, nil // the server says so
	}
	base, err := w.service(raw, rel, dir, target, depth+1)
	if err != nil {
		return own, err
	}
	return base.over(own), nil
}

func parseExtends(node *yaml.Node) (name, file string) {
	node = deref(node)
	switch node.Kind {
	case yaml.ScalarNode:
		return node.Value, ""
	case yaml.MappingNode:
		var e struct {
			Service string `yaml:"service"`
			File    string `yaml:"file"`
		}
		if node.Decode(&e) == nil {
			return e.Service, e.File
		}
	}
	return "", ""
}

type include struct {
	paths            []string
	projectDirectory string
}

func parseInclude(node *yaml.Node) []include {
	node = deref(node)
	if node.Kind != yaml.SequenceNode {
		return nil
	}
	var out []include
	for _, item := range node.Content {
		item = deref(item)
		if item.Kind == yaml.ScalarNode {
			out = append(out, include{paths: []string{item.Value}})
			continue
		}
		var e struct {
			Path             yaml.Node `yaml:"path"`
			ProjectDirectory string    `yaml:"project_directory"`
		}
		if item.Decode(&e) != nil {
			continue
		}
		inc := include{projectDirectory: e.ProjectDirectory}
		list := deref(&e.Path)
		if list.Kind == yaml.ScalarNode {
			inc.paths = []string{list.Value}
		} else {
			_ = list.Decode(&inc.paths)
		}
		if len(inc.paths) > 0 {
			out = append(out, inc)
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
