package cli

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// diff -----------------------------------------------------------------------
//
// What changed between two versions of a project, from GET
// /projects/{id}/deployments/{id}/diff: images, environment variable names
// (never their values), outbound hosts, published ports and other
// settings. Read-only. Behind the deployment_diff feature flag.

const diffFlag = "deployment_diff"

type serviceDiff struct {
	Name          string   `json:"name"`
	ImageFrom     *string  `json:"image_from"`
	ImageTo       *string  `json:"image_to"`
	EnvAdded      []string `json:"env_added"`
	EnvRemoved    []string `json:"env_removed"`
	EnvChanged    []string `json:"env_changed"`
	EgressAdded   []string `json:"egress_added"`
	EgressRemoved []string `json:"egress_removed"`
	PortsAdded    []string `json:"ports_added"`
	PortsRemoved  []string `json:"ports_removed"`
	Changed       []string `json:"changed"`
}

type deploymentDiff struct {
	Version         int           `json:"version"`
	AgainstVersion  int           `json:"against_version"`
	ServicesAdded   []string      `json:"services_added"`
	ServicesRemoved []string      `json:"services_removed"`
	ServicesChanged []serviceDiff `json:"services_changed"`
	Changed         []string      `json:"changed"`
	VolumeWarnings  []string      `json:"volume_warnings"`
}

func versionArg(s string) (int, error) {
	v, err := strconv.Atoi(strings.TrimPrefix(s, "v"))
	if err != nil || v < 1 {
		return 0, fmt.Errorf("%q isn't a version number (see `cargoforge deployments`)", s)
	}
	return v, nil
}

func (a *App) diff(ctx context.Context, args []string) error {
	fs := a.flags("diff [VERSION] [--against VERSION] [--project NAME] [--json]", "diff")
	projectName := projectFlag(fs, "project name or id")
	against := fs.String("against", "", "the version to compare with (default: the one before)")
	asJSON := fs.Bool("json", false, "print it as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "against": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: cargoforge diff [VERSION] [--against VERSION]")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, diffFlag, "`cargoforge diff`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var target *api.Deployment
	if fs.NArg() == 1 {
		v, err := versionArg(fs.Arg(0))
		if err != nil {
			return err
		}
		list, err := listDeployments(ctx, client, project)
		if err != nil {
			return err
		}
		for i := range list {
			if list[i].Version == v {
				target = &list[i]
			}
		}
		if target == nil {
			return fmt.Errorf("%s has no version %d (see `cargoforge deployments`)", project.Name, v)
		}
	} else if target, err = currentDeployment(ctx, client, project); err != nil {
		return err
	}
	path := fmt.Sprintf("/projects/%s/deployments/%s/diff", api.Escape(project.ID), api.Escape(target.ID))
	if *against != "" {
		v, err := versionArg(*against)
		if err != nil {
			return err
		}
		path += "?against=" + strconv.Itoa(v)
	}
	var d deploymentDiff
	if err := client.Get(ctx, path, &d); err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(d)
	}
	a.printDiff(project.Name, d)
	return nil
}

func (a *App) printDiff(name string, d deploymentDiff) {
	if len(d.ServicesAdded)+len(d.ServicesRemoved)+len(d.ServicesChanged)+len(d.Changed)+len(d.VolumeWarnings) == 0 {
		a.printf("Nothing changed in %s from v%d to v%d.\n", name, d.AgainstVersion, d.Version)
		return
	}
	a.printf("What changed in %s from v%d to v%d:\n", name, d.AgainstVersion, d.Version)
	for _, s := range d.ServicesAdded {
		a.printf("+ %s (new service)\n", s)
	}
	for _, s := range d.ServicesRemoved {
		a.printf("- %s (removed)\n", s)
	}
	list := func(label string, names []string) {
		if len(names) > 0 {
			a.printf("    %s: %s\n", label, strings.Join(names, ", "))
		}
	}
	for _, s := range d.ServicesChanged {
		a.printf("~ %s\n", s.Name)
		if s.ImageFrom != nil || s.ImageTo != nil {
			a.printf("    image: %s -> %s\n", deref(s.ImageFrom), deref(s.ImageTo))
		}
		list("env added", s.EnvAdded)
		list("env removed", s.EnvRemoved)
		if len(s.EnvChanged) > 0 {
			a.printf("    env changed: %s (values aren't shown)\n", strings.Join(s.EnvChanged, ", "))
		}
		list("egress added", s.EgressAdded)
		list("egress removed", s.EgressRemoved)
		list("ports added", s.PortsAdded)
		list("ports removed", s.PortsRemoved)
		list("also changed", s.Changed)
	}
	if len(d.Changed) > 0 {
		a.printf("Project settings changed: %s\n", strings.Join(d.Changed, ", "))
	}
	for _, w := range d.VolumeWarnings {
		a.printf("! %s\n", w)
	}
}

func deref(s *string) string {
	if s == nil {
		return "(none)"
	}
	return *s
}
