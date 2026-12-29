package compose

import (
	"fmt"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/cargoforge/cli/internal/ignore"
)

// WatchRule is one entry of a service's develop.watch, which
// `cargoforge dev --remote` follows itself (Compose does for a local `dev`).
type WatchRule struct {
	Service string
	// Action is rebuild, sync, restart, sync+restart or sync+exec.
	Action string
	// Path is absolute.
	Path string
	// Target is where Path is in the container, for the sync actions.
	Target  string
	Initial bool
	Exec    []string

	ignored *ignore.Matcher
	context string // the service's build context, whose .dockerignore applies
	docker  *ignore.Matcher
}

// Syncs says whether the rule copies files.
func (r *WatchRule) Syncs() bool { return strings.HasPrefix(r.Action, "sync") }

// Ignores says whether a file or folder (absolute) is left out. Something in
// an ignored folder may not be: see SkipsFolder.
func (r *WatchRule) Ignores(p string) bool {
	if rel, err := filepath.Rel(r.Path, p); err == nil && rel != "." {
		if r.ignored.Excluded(filepath.ToSlash(rel)) {
			return true
		}
	}
	if r.docker == nil {
		return false
	}
	rel, err := filepath.Rel(r.context, p)
	return err == nil && rel != "." && !strings.HasPrefix(rel, "..") && r.docker.Excluded(filepath.ToSlash(rel))
}

// SkipsFolder says that nothing in an ignored folder can count.
func (r *WatchRule) SkipsFolder(p string) bool {
	return r.Ignores(p) && !r.ignored.HasNegations && (r.docker == nil || !r.docker.HasNegations)
}

// InContainer is where a file of the rule's goes.
func (r *WatchRule) InContainer(p string) string {
	rel, err := filepath.Rel(r.Path, p)
	if err != nil {
		return ""
	}
	if rel == "." {
		if strings.HasSuffix(r.Target, "/") {
			return path.Join(r.Target, filepath.Base(p))
		}
		return path.Clean(r.Target)
	}
	return path.Join(r.Target, filepath.ToSlash(rel))
}

var watchActions = []string{"rebuild", "restart", "sync", "sync+restart", "sync+exec"}

// Watch is what changes to follow: each service's develop.watch, and for a
// service that builds from a folder and has none, that folder.
func (f *File) Watch() ([]WatchRule, error) {
	var raw struct {
		Services map[string]struct {
			Develop struct {
				Watch []struct {
					Action  string    `yaml:"action"`
					Path    string    `yaml:"path"`
					Target  string    `yaml:"target"`
					Ignore  yaml.Node `yaml:"ignore"`
					Initial bool      `yaml:"initial_sync"`
					Exec    struct {
						Command yaml.Node `yaml:"command"`
					} `yaml:"exec"`
				} `yaml:"watch"`
			} `yaml:"develop"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal([]byte(f.Text), &raw); err != nil {
		return nil, fmt.Errorf("%s: develop: %w", f.Name(), err)
	}
	dir, err := filepath.Abs(f.Dir())
	if err != nil {
		return nil, err
	}
	contexts := map[string]string{}
	for _, b := range f.Builds {
		contexts[b.Service] = filepath.Join(dir, filepath.FromSlash(b.Context))
	}
	var rules []WatchRule
	add := func(r WatchRule, ignored []string) error {
		// Never part of an app, and .cargoforge changes with every deploy.
		ignored = append([]string{"**/.git", ".cargoforge", "**/*~", "**/.*.sw?", "**/.DS_Store"}, ignored...)
		if r.ignored, err = ignore.Parse(strings.Join(ignored, "\n")); err != nil {
			return err
		}
		if r.context = contexts[r.Service]; r.context != "" {
			if r.docker, err = ignore.Load(r.context); err != nil {
				return err
			}
		}
		rules = append(rules, r)
		return nil
	}
	for _, name := range sortedKeys(raw.Services) {
		for _, w := range raw.Services[name].Develop.Watch {
			bad := func(format string, args ...any) error {
				return fmt.Errorf("%s: service %s: develop.watch: %s", f.Name(), name, fmt.Sprintf(format, args...))
			}
			if !slices.Contains(watchActions, w.Action) {
				return nil, bad("%q isn't an action (%s)", w.Action, strings.Join(watchActions, ", "))
			}
			if w.Path == "" {
				return nil, bad("path is missing")
			}
			if w.Action == "rebuild" && contexts[name] == "" {
				return nil, bad("rebuild needs a build: section")
			}
			r := WatchRule{Service: name, Action: w.Action, Path: filepath.FromSlash(w.Path), Target: w.Target, Initial: w.Initial}
			if !filepath.IsAbs(r.Path) {
				r.Path = filepath.Join(dir, r.Path)
			}
			if r.Syncs() && (!strings.HasPrefix(w.Target, "/") || path.Clean(w.Target) == "/") {
				return nil, bad("%s needs a target: a folder in the container, like /app", w.Action)
			}
			if w.Action == "sync+exec" {
				var words []string
				if w.Exec.Command.Decode(&words) != nil || len(words) == 0 {
					var line string
					if w.Exec.Command.Decode(&line) != nil || line == "" {
						return nil, bad("sync+exec needs exec: with a command")
					}
					words = []string{"/bin/sh", "-c", line}
				}
				r.Exec = words
			}
			var ignored []string
			if w.Ignore.Kind != 0 && w.Ignore.Decode(&ignored) != nil {
				var one string
				if w.Ignore.Decode(&one) != nil {
					return nil, bad("ignore has to be a list of paths")
				}
				ignored = []string{one}
			}
			if err := add(r, ignored); err != nil {
				return nil, err
			}
		}
	}
	for _, b := range f.Builds {
		if len(raw.Services[b.Service].Develop.Watch) > 0 {
			continue
		}
		if err := add(WatchRule{Service: b.Service, Action: "rebuild", Path: contexts[b.Service]}, []string{"**/node_modules"}); err != nil {
			return nil, err
		}
		dockerfile := filepath.Join(contexts[b.Service], filepath.FromSlash(b.Dockerfile))
		if rel, err := filepath.Rel(contexts[b.Service], dockerfile); err != nil || strings.HasPrefix(rel, "..") {
			if err := add(WatchRule{Service: b.Service, Action: "rebuild", Path: dockerfile}, nil); err != nil {
				return nil, err
			}
		}
	}
	return rules, nil
}
