package cli

import (
	"context"
	"fmt"
	"net/http"

	"github.com/cargoforge/cli/internal/api"
)

// `cargoforge fork NAME` makes a new project that's a copy of this one, its
// volumes included (docs/data-loads.md, backend
// app/services/project_fork.py). The original keeps running. Behind the
// project_forks feature flag.

const forkFlag = "project_forks"

func (a *App) fork(ctx context.Context, args []string) error {
	fs := a.flags("fork NEW_NAME [--project NAME] [--ttl 1h] [--detach] [--json]", "fork")
	projectName := projectFlag(fs, "the project to copy (default: the one this folder is linked to)")
	ttlFlag := fs.String("ttl", "", "make a sandbox that deletes itself this long from now, like 30m (up to 1h)")
	detach := fs.Bool("detach", false, "don't wait for it to finish")
	a.jsonFlag(fs, "print the copy, its deployment and its addresses as JSON (progress goes to stderr)")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "ttl": true})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usagef("name the copy: cargoforge fork NEW_NAME")
	}
	body := map[string]any{"name": fs.Arg(0)}
	if *ttlFlag != "" {
		ttl, err := parseTTL(*ttlFlag)
		if err != nil {
			return fmt.Errorf("--ttl: %w", err)
		}
		body["ttl_seconds"] = ttl
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, forkFlag, "`cargoforge fork`"); err != nil {
		return err
	}
	source, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var fork api.Project
	if err := client.Do(ctx, http.MethodPost, "/projects/"+api.Escape(source.ID)+"/fork", body, &fork,
		map[string]string{"Idempotency-Key": newKey("cli-fork-")}); err != nil {
		return err
	}
	d, err := currentDeployment(ctx, client, &fork)
	if err != nil {
		return err
	}
	a.printf("Forking %s into %s. %s keeps running; its cron jobs are paused in the copy.\n", source.Name, fork.Name, source.Name)
	if a.json {
		return a.deployJSON(ctx, client, &fork, *d, *detach, &deployResult{ForkedFrom: source})
	}
	if *detach {
		a.printf("Follow it with `cargoforge status --project %q`.\n", fork.Name)
		return nil
	}
	if err := a.waitAndReport(ctx, client, &fork, d.ID); err != nil {
		return err
	}
	a.printf("This folder is still linked to its own project. Use --project %q for the copy.\n", fork.Name)
	return nil
}
