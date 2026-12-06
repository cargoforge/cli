package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// `dev shell`, `dev exec`, `dev restart`, `dev build` and `dev env pull`:
// working inside the local app through whichever engine runs it, so they
// work in the built-in runtime too, where the host's `docker` can't reach.

// shellCommand starts bash where the image has it, else sh.
var shellCommand = []string{"sh", "-c", "if command -v bash >/dev/null 2>&1; then exec bash; else exec sh; fi"}

// serviceState is one service's container state from `compose ps`, or ""
// when it has no container.
func (a *App) serviceState(ctx context.Context, e *engine, run *devRun, service string) string {
	args := append([]string{}, e.Compose[1:]...)
	for _, f := range run.files {
		args = append(args, "-f", f)
	}
	out, err := a.probeEnv(ctx, run.dir, e.Env, e.Compose[0], append(args, "ps", "--all", "--format", "json")...)
	if err != nil {
		return ""
	}
	for _, s := range parsePSStates(out) {
		if s.Service == service {
			return s.State
		}
	}
	return ""
}

// devExec runs command in service: in its running container, or, when the
// service isn't running (a one-shot that exited, or the app is down), in a
// new container that's removed afterwards, without starting what it
// depends on.
func (a *App) devExec(ctx context.Context, e *engine, run *devRun, service string, command []string, root, fresh bool) error {
	state := a.serviceState(ctx, e, run, service)
	var args []string
	if state == "running" && !fresh {
		args = []string{"exec"}
	} else {
		if !fresh {
			a.printf("%s isn't running, so this runs in a new %s container (removed afterwards).\n", service, service)
		}
		args = []string{"run", "--rm", "--no-deps"}
	}
	if !a.Interactive {
		args = append(args, "-T")
	}
	if root {
		args = append(args, "--user", "root")
	}
	args = append(args, service)
	args = append(args, command...)
	return a.compose(ctx, e, run, args...)
}

// devEnvPull adds the linked project's env var names to the local env file
// (.env in a copy from a backup, .cargoforge/dev/env otherwise), commented
// out, leaving everything already there alone.
func (a *App) devEnvPull(ctx context.Context, run *devRun) error {
	client, err := a.client()
	if err != nil {
		return err
	}
	link, err := readLink(run.dir)
	if err != nil {
		return err
	}
	if link == nil {
		return errors.New("this folder isn't linked to a project: run `cargoforge link`")
	}
	var vars []api.EnvVar
	if err := client.Get(ctx, "/projects/"+api.Escape(link.ProjectID)+"/env-vars", &vars); err != nil {
		return err
	}
	target := run.envPath
	if fileExists(filepath.Join(run.dir, pulledMarkerPath())) {
		target = filepath.Join(run.dir, ".env")
	}
	rel := relTo(run.dir, target)
	existing, _ := os.ReadFile(target)
	mentioned := envNamesMentioned(string(existing))
	var added []string
	var b strings.Builder
	b.Write(existing)
	if len(existing) == 0 {
		b.WriteString("# Values for your CargoForge project's environment variables.\n")
		b.WriteString("# CargoForge never gives a value back once it's set, so fill them in here.\n")
	} else if !strings.HasSuffix(string(existing), "\n") {
		b.WriteString("\n")
	}
	for _, v := range vars {
		if !mentioned[v.Key] {
			fmt.Fprintf(&b, "# %s=\n", v.Key)
			added = append(added, v.Key)
		}
	}
	if len(added) == 0 {
		a.printf("%s already names all %d of %s's environment variables.\n", rel, len(vars), link.Name)
	} else {
		if err := os.WriteFile(target, []byte(b.String()), 0o600); err != nil {
			return err
		}
		a.printf("Added %s to %s. Fill in their values there.\n", strings.Join(added, ", "), rel)
	}
	set, _ := readEnvFile(target)
	var unset []string
	for _, v := range vars {
		if !set[v.Key] {
			unset = append(unset, v.Key)
		}
	}
	if len(unset) > 0 && len(added) < len(unset) {
		a.printf("Still without a value: %s.\n", strings.Join(unset, ", "))
	}
	return nil
}

// envNamesMentioned is every name an env file has, set or commented out
// (`# KEY=`).
func envNamesMentioned(text string) map[string]bool {
	names := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		line = strings.TrimPrefix(line, "export ")
		if k, _, ok := strings.Cut(line, "="); ok {
			if k = strings.TrimSpace(k); k != "" && !strings.ContainsAny(k, " \t") {
				names[k] = true
			}
		}
	}
	return names
}

func pulledMarkerPath() string { return filepath.FromSlash(pulledMarker) }
