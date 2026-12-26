package cli

import (
	"context"
	"net/http"

	"github.com/cargoforge/cli/internal/api"
)

// keep and restore -------------------------------------------------------------
//
// Idle archiving (docs/idle-archiving.md) parks Freight projects nobody has
// used for a while, after a warning. `keep` cancels a pending archive (the
// dashboard's "Keep it"); `restore` brings back a parked or archived project
// (unpark). Behind the cli_domains_and_restore feature flag.

func (a *App) keep(ctx context.Context, args []string) error {
	return a.projectAction(ctx, args, "keep", "keep", func(p *api.Project) {
		if a.json {
			_ = a.printJSON(map[string]any{"action": "keep", "project": p})
			return
		}
		a.printf("Kept %s: it won't be archived.\n", p.Name)
	})
}

func (a *App) restore(ctx context.Context, args []string) error {
	return a.projectAction(ctx, args, "restore", "unpark", func(p *api.Project) {
		if a.json {
			_ = a.printJSON(map[string]any{"action": "restore", "project": p})
			return
		}
		a.printf("Restoring %s from its backup. It's back in a few minutes; see `cargoforge status`.\n", p.Name)
	})
}

// projectAction runs `cargoforge <name>`: a POST to the project's <action>.
func (a *App) projectAction(ctx context.Context, args []string, name, action string, done func(*api.Project)) error {
	fs := a.flags(name+" [--project NAME] [--json]", name)
	projectName := projectFlag(fs, "project name or id")
	a.jsonFlag(fs, "print the project as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, domainsFlag, "`cargoforge "+name+"`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var updated api.Project
	if err := client.Do(ctx, http.MethodPost, "/projects/"+api.Escape(project.ID)+"/"+action, nil, &updated, nil); err != nil {
		return err
	}
	done(&updated)
	return nil
}
