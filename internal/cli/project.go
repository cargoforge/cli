package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/cargoforge/cli/internal/api"
)

// The folder's link to its project: .cargoforge/project.json, found in the
// folder or any folder above it. Not a secret: fine to commit, so a team
// shares it.
const linkDir = ".cargoforge"

type projectLink struct {
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
}

func readLink(dir string) (*projectLink, error) {
	for d := dir; ; {
		data, err := os.ReadFile(filepath.Join(d, linkDir, "project.json"))
		if err == nil {
			var link projectLink
			if err := json.Unmarshal(data, &link); err != nil || link.ProjectID == "" {
				return nil, fmt.Errorf("%s is unreadable; run `cargoforge link` again", filepath.Join(d, linkDir, "project.json"))
			}
			return &link, nil
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, nil
		}
		d = parent
	}
}

func writeLink(dir string, link projectLink) error {
	if err := os.MkdirAll(filepath.Join(dir, linkDir), 0o755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(link, "", "  ")
	return os.WriteFile(filepath.Join(dir, linkDir, "project.json"), append(data, '\n'), 0o644)
}

// defaultProjectName is the folder's name, made into a valid project name.
func defaultProjectName(dir string) string {
	base := filepath.Base(dir)
	var b strings.Builder
	for _, r := range base {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case r == ' ':
			b.WriteRune('-')
		}
	}
	name := strings.TrimLeft(b.String(), "-_.")
	if name == "" {
		name = "app"
	}
	if len(name) > 63 {
		name = name[:63]
	}
	return name
}

func findProject(ctx context.Context, client *api.Client, nameOrID string) (*api.Project, error) {
	var list []api.Project
	if err := client.Get(ctx, "/projects", &list); err != nil {
		return nil, err
	}
	for _, p := range list {
		if p.ID == nameOrID {
			return &p, nil
		}
	}
	for _, p := range list {
		if strings.EqualFold(p.Name, nameOrID) {
			return &p, nil
		}
	}
	return nil, nil
}

// createProject makes a project; region "" means no preference. stateless
// makes one that keeps no data (docs/stateless.md), chosen only here.
func createProject(ctx context.Context, client *api.Client, name, region string, stateless bool) (*api.Project, error) {
	body := map[string]any{"name": name}
	if region != "" {
		body["preferred_region"] = region
	}
	if stateless {
		body["stateless"] = true
	}
	var project api.Project
	err := client.Do(ctx, http.MethodPost, "/projects", body, &project,
		map[string]string{"Idempotency-Key": newKey("cli-create-")})
	if err != nil {
		return nil, err
	}
	return &project, nil
}

// resolveProject is the project a command acts on: --project, then
// CARGOFORGE_PROJECT, then the folder's sandbox while it lives (from
// `up --ttl`), then the folder's link.
func (a *App) resolveProject(ctx context.Context, client *api.Client, flagValue string) (*api.Project, error) {
	want := flagValue
	if want == "" {
		want = os.Getenv("CARGOFORGE_PROJECT")
	}
	if want != "" {
		project, err := findProject(ctx, client, want)
		if err != nil {
			return nil, err
		}
		if project == nil {
			return nil, fmt.Errorf("no project %q (see `cargoforge projects`)", want)
		}
		return project, nil
	}
	sandbox, err := a.liveSandbox(ctx, client)
	if err != nil {
		return nil, err
	}
	if sandbox != nil {
		return sandbox, nil
	}
	return a.linkedProject(ctx, client)
}

// linkedProject is the project in the folder's .cargoforge/project.json.
func (a *App) linkedProject(ctx context.Context, client *api.Client) (*api.Project, error) {
	link, err := readLink(a.Dir)
	if err != nil {
		return nil, err
	}
	if link == nil {
		return nil, errors.New("this folder isn't linked to a project: run `cargoforge link`, or `cargoforge up` to create one")
	}
	var project api.Project
	if err := client.Get(ctx, "/projects/"+api.Escape(link.ProjectID), &project); err != nil {
		if api.IsStatus(err, http.StatusNotFound) {
			return nil, fmt.Errorf("the linked project %s is gone; run `cargoforge link` again", link.Name)
		}
		return nil, err
	}
	return &project, nil
}

// currentDeployment is the project's newest deployment that isn't deleted.
func currentDeployment(ctx context.Context, client *api.Client, project *api.Project) (*api.Deployment, error) {
	var list []api.Deployment
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/deployments", &list); err != nil {
		return nil, err
	}
	for _, d := range list {
		if d.DesiredState != "deleted" {
			return &d, nil
		}
	}
	return nil, fmt.Errorf("%s has nothing deployed yet: run `cargoforge up`", project.Name)
}

// serviceNames are the services of a deployment, from what it runs.
func serviceNames(ctx context.Context, client *api.Client, project *api.Project, d *api.Deployment) ([]string, error) {
	var compose api.ComposeRead
	path := fmt.Sprintf("/projects/%s/deployments/%s/compose", api.Escape(project.ID), api.Escape(d.ID))
	if err := client.Get(ctx, path, &compose); err != nil {
		return nil, err
	}
	var names []string
	if compose.ProcessedSpec != nil {
		for _, s := range compose.ProcessedSpec.Services {
			names = append(names, s.Name)
		}
	}
	return names, nil
}

// pickService is the service named, or the only one, or an error listing them.
func pickService(names []string, wanted string) (string, error) {
	if wanted != "" {
		for _, n := range names {
			if n == wanted {
				return n, nil
			}
		}
		return "", fmt.Errorf("no service %q; the services are: %s", wanted, strings.Join(names, ", "))
	}
	if len(names) == 1 {
		return names[0], nil
	}
	if len(names) == 0 {
		return "", errors.New("this deployment has no services yet")
	}
	return "", fmt.Errorf("which service? %s", strings.Join(names, ", "))
}

// statelessMatches says when --stateless was asked for but the project
// already exists as a normal one: it's chosen at creation only.
func statelessMatches(project *api.Project, stateless bool) error {
	if stateless && !project.Stateless {
		return fmt.Errorf("project %q already exists and isn't stateless; a project is made stateless only when it's created", project.Name)
	}
	return nil
}
