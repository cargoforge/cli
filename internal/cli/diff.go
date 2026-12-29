package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/compose"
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
	fs := a.flags("diff [VERSION] [--against VERSION] [--project NAME] [--json]\n       cargoforge diff --local [-f compose.yml]   what differs between `cargoforge dev` here and the project", "diff")
	projectName := projectFlag(fs, "project name or id")
	against := fs.String("against", "", "the version to compare with (default: the one before)")
	asJSON := a.jsonFlag(fs, "print it as JSON")
	local := fs.Bool("local", false, "compare what `cargoforge dev` runs here with the live version")
	engineName := fs.String("engine", os.Getenv("CARGOFORGE_ENGINE"), "with --local: docker, podman or nerdctl")
	var file compose.Files
	fs.Var(&file, "f", "with --local: the compose `file`; again for one that goes on top of it")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "against": true, "f": true, "engine": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: cargoforge diff [VERSION] [--against VERSION]")
	}
	if *local && (fs.NArg() > 0 || *against != "") {
		return errors.New("--local compares with the live version: leave out VERSION and --against")
	}
	if !*local && len(file) > 0 {
		return errors.New("-f goes with --local")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if *local {
		project, err := a.resolveProject(ctx, client, *projectName)
		if err != nil {
			return err
		}
		return a.diffLocal(ctx, client, project, file, *engineName, *asJSON)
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

func (d deploymentDiff) empty() bool {
	return len(d.ServicesAdded)+len(d.ServicesRemoved)+len(d.ServicesChanged)+len(d.Changed)+len(d.VolumeWarnings) == 0
}

func (a *App) printDiff(name string, d deploymentDiff) {
	if d.empty() {
		a.printf("Nothing changed in %s from v%d to v%d.\n", name, d.AgainstVersion, d.Version)
		return
	}
	a.printf("What changed in %s from v%d to v%d:\n", name, d.AgainstVersion, d.Version)
	a.printDiffBody(d)
}

func (a *App) printDiffBody(d deploymentDiff) {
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

// plan -----------------------------------------------------------------------
//
// What deploying the compose file here would change in the live version,
// from validate's `plan` (backend: same comparison as diff). Read-only:
// nothing is deployed. Behind the deployment_plan feature flag.

const planFlag = "deployment_plan"

type planResponse struct {
	// What the file's x-cargoforge block would change in the project.
	Settings []settingChange `json:"settings,omitempty"`
	api.Validation
	Plan *deploymentDiff `json:"plan"`
}

func (a *App) plan(ctx context.Context, args []string) error {
	fs := a.flags("plan [-f compose.yml] [--project NAME] [--json]", "plan")
	var file compose.Files
	fs.Var(&file, "f", "the compose `file` (default: compose.yaml or docker-compose.yml here); again for one that goes on top of it")
	projectName := projectFlag(fs, "project name or id (default: the one this folder is linked to)")
	asJSON := a.jsonFlag(fs, "print the plan as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, planFlag, "`cargoforge plan`"); err != nil {
		return err
	}
	parsed, err := a.composeFiles(ctx, client, file)
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	files, err := parsed.ReadReferenced()
	if err != nil {
		return err
	}
	body := map[string]any{"compose_yaml": parsed.Text}
	if len(files) > 0 {
		body["files"] = files
	}
	var check planResponse
	if err := client.Post(ctx, "/projects/"+api.Escape(project.ID)+"/deployments/validate", body, &check); err != nil {
		return err
	}
	name := parsed.Name()
	if *asJSON {
		var invalid error
		if !check.Valid {
			invalid = &exitCodeError{code: exitError, kind: "invalid",
				msg: "the compose file wouldn't deploy: " + strings.Join(check.Errors, "; ")}
		}
		out := struct {
			planResponse
			Error *jsonError `json:"cli_error,omitempty"`
		}{planResponse: check}
		return a.printResult(&out, invalid, func(e *jsonError) { out.Error = e })
	}
	for _, e := range check.Errors {
		a.printf("Error: %s\n", e)
	}
	for _, n := range check.Notices {
		a.printf("Note: %s\n", n)
	}
	if check.Valid {
		a.printSettingChanges(check.Settings)
	}
	switch {
	case !check.Valid:
	case check.Plan == nil:
		a.printf("Nothing is deployed in %s yet, so `cargoforge up` would start %s from scratch.\n", project.Name, name)
	case check.Plan.empty():
		a.printf("Deploying %s would change nothing CargoForge runs in %s (live: v%d).\n", name, project.Name, check.Plan.AgainstVersion)
	default:
		a.printf("What deploying %s would change in %s (live: v%d):\n", name, project.Name, check.Plan.AgainstVersion)
		a.printDiffBody(*check.Plan)
	}
	if !check.Valid {
		return &exitCodeError{code: 1, msg: fmt.Sprintf("%s wouldn't deploy to %s", name, project.Name)}
	}
	if len(parsed.Builds) > 0 {
		a.printf("(Builds aren't checked until `cargoforge up` builds them.)\n")
	}
	return nil
}
