package cli

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// Templates (backend app/services/template_projects.py): `cargoforge
// templates` finds an app, `cargoforge up --template KEY` makes a project or,
// with --ttl, a sandbox from it, with no compose file here. Behind the
// project_from_template feature flag.

const templatesFlag = "project_from_template"

type templateRow struct {
	Key          string `json:"key"`
	Name         string `json:"name"`
	Description  string `json:"description"`
	Category     string `json:"category"`
	FitsFreePlan bool   `json:"fits_free_plan"`
}

func (t templateRow) matches(words []string) bool {
	text := strings.ToLower(t.Key + " " + t.Name + " " + t.Description + " " + t.Category)
	for _, word := range words {
		if !strings.Contains(text, strings.ToLower(word)) {
			return false
		}
	}
	return true
}

func (a *App) templates(ctx context.Context, args []string) error {
	fs := a.flags("templates [SEARCH] [--json]", "templates")
	asJSON := a.jsonFlag(fs, "print the templates as JSON")
	if err := fs.Parse(interspersed(args, nil)); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, templatesFlag, "`cargoforge templates`"); err != nil {
		return err
	}
	var all []templateRow
	if err := client.Get(ctx, "/templates", &all); err != nil {
		return err
	}
	words := strings.Fields(strings.Join(fs.Args(), " "))
	found := []templateRow{}
	for _, t := range all {
		if t.matches(words) {
			found = append(found, t)
		}
	}
	if *asJSON {
		return a.printJSON(found)
	}
	if len(found) == 0 {
		a.printf("No template matches %q.\n", strings.Join(words, " "))
		return nil
	}
	for _, t := range found {
		a.printf("%-28s %s\n", t.Key, t.Description)
	}
	a.printf("\nDeploy one with `cargoforge up --template KEY`, or add `--ttl 30m` for a sandbox.\n")
	return nil
}

type templateUp struct {
	template, name, region string
	ttl                    int
	stateless, detach      bool
}

// upTemplate always makes a new project: a template is a first version, not
// something to deploy over what a project already runs.
func (a *App) upTemplate(ctx context.Context, client *api.Client, up templateUp) error {
	if err := requireFlag(ctx, client, templatesFlag, "`cargoforge up --template`"); err != nil {
		return err
	}
	if up.region != "" {
		if err := checkRegion(ctx, client, up.region); err != nil {
			return err
		}
	}
	name := up.name
	if name == "" {
		name = up.template
		if up.ttl > 0 {
			name = sandboxName(up.template)
		}
	}
	body := map[string]any{"name": name, "template": up.template}
	if up.ttl > 0 {
		body["ttl_seconds"] = up.ttl
	}
	if up.region != "" {
		body["preferred_region"] = up.region
	}
	if up.stateless {
		body["stateless"] = true
	}
	var project api.Project
	if err := client.Do(ctx, http.MethodPost, "/projects", body, &project,
		map[string]string{"Idempotency-Key": newKey("cli-template-")}); err != nil {
		return ttlError(err)
	}
	// The folder isn't linked to it: there's no compose file here that
	// belongs to it. A sandbox is remembered, as `up --ttl` does.
	if up.ttl > 0 {
		if err := writeSandboxLink(a.Dir, projectLink{ProjectID: project.ID, Name: project.Name}); err != nil {
			return err
		}
	}
	var deployments []api.Deployment
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/deployments", &deployments); err != nil {
		return err
	}
	if len(deployments) == 0 {
		return errors.New("the project was made but has no deployment; see `cargoforge status --project " + project.Name + "`")
	}
	a.printf("Created %s from the template %s.\n", project.Name, up.template)
	if project.ExpiresAt != nil {
		a.printf("It's deleted %s, with everything in it.\n", expiryText(*project.ExpiresAt))
	}
	if a.json {
		return a.deployJSON(ctx, client, &project, deployments[0], up.detach, &deployResult{})
	}
	if up.detach {
		a.printf("Follow it with `cargoforge status --project %q`.\n", project.Name)
		a.sandboxHint(&project)
		return nil
	}
	err := a.waitAndReport(ctx, client, &project, deployments[0].ID)
	a.sandboxHint(&project)
	return err
}
