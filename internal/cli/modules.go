package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/cargoforge/cli/internal/compose"
	"gopkg.in/yaml.v3"
)

// Modules: ready-made services with inputs (docs-site compose/modules.md).

const modulesFlag = "modules"

type module struct {
	Reference   string  `json:"reference"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	Source      string  `json:"source"`
	Version     int     `json:"version"`
	Versions    []int   `json:"versions"`
	Withdrawn   []int   `json:"withdrawn"`
	SharedAs    *string `json:"shared_as"`
}

type moduleInput struct {
	Name        string `json:"name"`
	Type        string `json:"type"`
	Description string `json:"description"`
	Default     any    `json:"default"`
	Required    bool   `json:"required"`
	Options     []any  `json:"options"`
}

type moduleDetail struct {
	module
	Inputs     []moduleInput `json:"inputs"`
	Outputs    []string      `json:"outputs"`
	Definition string        `json:"definition"`
	Example    string        `json:"example"`
}

type expandedModules struct {
	ComposeYAML string   `json:"compose_yaml"`
	Variables   []string `json:"variables"`
}

func (a *App) modules(ctx context.Context, args []string) error {
	usage := "modules [ls | show MODULE | publish FILE | share NAME | unshare NAME | withdraw NAME@VERSION | expand [FILE]]"
	sub, rest := "ls", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "modules")
	source := fs.Bool("definition", false, "with show: print the module's own file")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(rest, map[string]bool{})); err != nil {
		return err
	}
	if !slices.Contains([]string{"ls", "show", "publish", "share", "unshare", "withdraw", "expand"}, sub) ||
		fs.NArg() > 1 || (sub == "ls") != (fs.NArg() == 0) && sub != "expand" {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, modulesFlag, "`modules`"); err != nil {
		return err
	}
	one := fs.Arg(0)
	var got moduleDetail
	switch sub {
	case "ls":
		var all []module
		if err := client.Get(ctx, "/modules", &all); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(orEmpty(all))
		}
		for _, m := range all {
			a.printf("%-28s %s\n", fmt.Sprintf("%s@%d", m.Reference, m.Version), m.Description)
		}
		a.printf("\n`cargoforge modules show MODULE` prints its inputs and what to put in your compose file.\n")
		return nil
	case "expand":
		var names []string
		if one != "" {
			names = []string{one}
		}
		files, err := compose.FindAll(a.Dir, names)
		if err != nil {
			return err
		}
		text, err := os.ReadFile(files[0])
		if err != nil {
			return err
		}
		var out expandedModules
		if err := client.Post(ctx, "/modules/expand", map[string]string{"compose_yaml": string(text)}, &out); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(out)
		}
		a.printf("%s", out.ComposeYAML)
		return nil
	case "show":
		err = client.Get(ctx, "/modules/show?reference="+url.QueryEscape(one), &got)
	case "publish":
		if !filepath.IsAbs(one) {
			one = filepath.Join(a.Dir, one)
		}
		text, readErr := os.ReadFile(one)
		if readErr != nil {
			return readErr
		}
		err = client.Post(ctx, "/modules", map[string]string{"definition": string(text)}, &got)
	case "share", "unshare":
		err = client.Do(ctx, "PUT", "/modules/"+url.PathEscape(one)+"/sharing", map[string]bool{"shared": sub == "share"}, &got, nil)
	case "withdraw":
		name, version, _ := strings.Cut(one, "@")
		n, convErr := strconv.Atoi(version)
		if convErr != nil {
			return errors.New("say which version, like `cargoforge modules withdraw postgres@2`")
		}
		err = client.Post(ctx, fmt.Sprintf("/modules/%s/versions/%d/withdraw", url.PathEscape(name), n), nil, &got)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(got)
	}
	switch sub {
	case "publish":
		a.printf("Published %s@%d. To use it:\n\n%s", got.Reference, got.Version, got.Example)
	case "share":
		if got.SharedAs != nil {
			a.printf("Anyone on CargoForge who has this name can use it:\n%s@%d\n", *got.SharedAs, got.Version)
		}
	case "unshare":
		a.printf("%s isn't shared any more. Projects that run it already go on working.\n", got.Name)
	case "withdraw":
		a.printf("Withdrawn. Projects that run it already go on working.\n")
	case "show":
		if *source {
			a.printf("%s", got.Definition)
			return nil
		}
		a.printModule(got)
	}
	return nil
}

func (a *App) printModule(m moduleDetail) {
	a.printf("%s@%d  %s\n\nInputs:\n", m.Reference, m.Version, m.Description)
	for _, i := range m.Inputs {
		about := i.Type
		switch {
		case i.Default != nil:
			about += fmt.Sprintf(", %v unless set", i.Default)
		case i.Required:
			about += ", needed"
		}
		if len(i.Options) > 0 {
			choices := make([]string, len(i.Options))
			for n, o := range i.Options {
				choices[n] = fmt.Sprint(o)
			}
			about += ", one of " + strings.Join(choices, " ")
		}
		a.printf("  %-16s %s\n", i.Name, about)
		if i.Description != "" {
			a.printf("  %-16s %s\n", "", i.Description)
		}
	}
	if len(m.Outputs) > 0 {
		a.printf("Outputs: %s\n", strings.Join(m.Outputs, ", "))
	}
	a.printf("\nIn your compose file:\n\n%s", m.Example)
}

// expandForDev gives `cargoforge dev` a copy of the compose file at p with
// its modules as plain services, written into dir; p itself when it has
// none. CargoForge puts them in, so it needs a sign-in.
func (a *App) expandForDev(ctx context.Context, p, dir, envPath string) (string, error) {
	text, err := os.ReadFile(p)
	if err != nil {
		return "", err
	}
	var file struct {
		Block struct {
			Modules map[string]any `yaml:"modules"`
		} `yaml:"x-cargoforge"`
	}
	if yaml.Unmarshal(text, &file) != nil || len(file.Block.Modules) == 0 {
		return p, nil // what's wrong with it is said later
	}
	client, err := a.client()
	if err != nil {
		return "", fmt.Errorf("this compose file uses modules, which CargoForge puts in: %w", err)
	}
	var out expandedModules
	if err := client.Post(ctx, "/modules/expand", map[string]string{"compose_yaml": string(text)}, &out); err != nil {
		return "", err
	}
	values, err := localSecrets(filepath.Join(dir, "module-secrets"), envPath, out.Variables)
	if err != nil {
		return "", err
	}
	expanded := out.ComposeYAML
	for name, value := range values {
		expanded = strings.ReplaceAll(expanded, "${"+name+"}", strings.ReplaceAll(value, "$", "$$"))
	}
	target := filepath.Join(dir, "app.yml")
	return target, os.WriteFile(target, []byte(expanded), 0o600)
}

// localSecrets gives each variable the value in dev's env file, or a random
// one that's kept in store: the local database keeps its password.
func localSecrets(store, envPath string, names []string) (map[string]string, error) {
	kept, set := envValues(store), envValues(envPath)
	values := map[string]string{}
	added := false
	for _, name := range names {
		if set[name] != "" {
			values[name] = set[name]
			continue
		}
		if kept[name] == "" {
			random := make([]byte, 16)
			if _, err := rand.Read(random); err != nil {
				return nil, err
			}
			kept[name] = hex.EncodeToString(random)
			added = true
		}
		values[name] = kept[name]
	}
	if !added {
		return values, nil
	}
	var b strings.Builder
	for _, name := range sortedKeys(kept) {
		fmt.Fprintf(&b, "%s=%s\n", name, kept[name])
	}
	return values, os.WriteFile(store, []byte(b.String()), 0o600)
}

func envValues(p string) map[string]string {
	found := map[string]string{}
	data, err := os.ReadFile(p)
	if err != nil {
		return found
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimPrefix(strings.TrimSpace(sc.Text()), "export ")
		if k, v, ok := strings.Cut(line, "="); ok && !strings.HasPrefix(line, "#") {
			found[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return found
}
