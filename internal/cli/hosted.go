package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/compose"
)

// exitCodeError ends the CLI with a given exit code (a remote command's),
// after printing msg if there is one.
type exitCodeError struct {
	code int
	msg  string
}

func (e *exitCodeError) Error() string { return e.msg }

// printJSON writes v as indented JSON, for --json.
func (a *App) printJSON(v any) error {
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// validate --------------------------------------------------------------------

func (a *App) validate(ctx context.Context, args []string) error {
	fs := a.flags("validate [-f compose.yml] [--project NAME] [--json]", "validate")
	file := fs.String("f", "", "the compose file (default: compose.yaml or docker-compose.yml here)")
	projectName := fs.String("project", "", "project name or id (default: the one this folder is linked to)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	path, err := compose.Find(a.Dir, *file)
	if err != nil {
		return err
	}
	parsed, err := compose.Parse(path)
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
	var check api.Validation
	if err := client.Post(ctx, "/projects/"+api.Escape(project.ID)+"/deployments/validate", body, &check); err != nil {
		return err
	}
	if *asJSON {
		if err := a.printJSON(check); err != nil {
			return err
		}
		if !check.Valid {
			return &exitCodeError{code: 1}
		}
		return nil
	}
	for _, e := range check.Errors {
		a.printf("Error: %s\n", e)
	}
	for _, n := range check.Notices {
		a.printf("Note: %s\n", n)
	}
	if c := check.Changes; c != nil {
		if len(c.ServicesAdded) > 0 {
			a.printf("Adds: %s\n", strings.Join(c.ServicesAdded, ", "))
		}
		if len(c.ServicesRemoved) > 0 {
			a.printf("Removes: %s\n", strings.Join(c.ServicesRemoved, ", "))
		}
		for _, w := range c.VolumeWarnings {
			a.printf("Warning: %s\n", w)
		}
	}
	if !check.Valid {
		return &exitCodeError{code: 1, msg: fmt.Sprintf("%s wouldn't deploy to %s", parsed.Path[len(parsed.Dir())+1:], project.Name)}
	}
	if len(parsed.Builds) > 0 {
		a.printf("Valid. (Builds aren't checked until `cargoforge up` builds them.)\n")
	} else {
		a.printf("Valid: `cargoforge up` would deploy it to %s.\n", project.Name)
	}
	return nil
}

// deployments and rollback ----------------------------------------------------

func (a *App) deployments(ctx context.Context, args []string) error {
	fs := a.flags("deployments [--project NAME] [--json] [-n N]", "deployments")
	projectName := fs.String("project", "", "project name or id")
	asJSON := fs.Bool("json", false, "print them as JSON")
	limit := fs.Int("n", 10, "how many to show, newest first (0 for all)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	list, err := listDeployments(ctx, client, project)
	if err != nil {
		return err
	}
	if *limit > 0 && len(list) > *limit {
		list = list[:*limit]
	}
	if *asJSON {
		return a.printJSON(list)
	}
	if len(list) == 0 {
		a.printf("%s has nothing deployed yet: run `cargoforge up`.\n", project.Name)
		return nil
	}
	current := ""
	if d, err := currentDeployment(ctx, client, project); err == nil {
		current = d.ID
	}
	for _, d := range list {
		mark := "  "
		if d.ID == current {
			mark = "* "
		}
		note := ""
		if d.RollbackOf != nil {
			note = fmt.Sprintf(" (rollback to v%d)", *d.RollbackOf)
		}
		when := "-"
		if !d.CreatedAt.IsZero() {
			when = d.CreatedAt.Local().Format("2 Jan 15:04")
		}
		a.printf("%sv%-4d %-13s %-10s%s\n", mark, d.Version, when, describe(d), note)
	}
	a.printf("(* is the current version. `cargoforge rollback VERSION` deploys an earlier one again.)\n")
	return nil
}

func listDeployments(ctx context.Context, client *api.Client, project *api.Project) ([]api.Deployment, error) {
	var list []api.Deployment
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/deployments", &list); err != nil {
		return nil, err
	}
	var out []api.Deployment
	for _, d := range list {
		if d.DesiredState != "deleted" {
			out = append(out, d)
		}
	}
	return out, nil
}

func (a *App) rollback(ctx context.Context, args []string) error {
	fs := a.flags("rollback [VERSION] [--project NAME] [--detach]", "rollback")
	projectName := fs.String("project", "", "project name or id")
	detach := fs.Bool("detach", false, "don't wait for it to finish")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: cargoforge rollback [VERSION]")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	list, err := listDeployments(ctx, client, project)
	if err != nil {
		return err
	}
	current, err := currentDeployment(ctx, client, project)
	if err != nil {
		return err
	}
	var target *api.Deployment
	if fs.NArg() == 1 {
		v, err := strconv.Atoi(strings.TrimPrefix(fs.Arg(0), "v"))
		if err != nil {
			return fmt.Errorf("%q isn't a version number (see `cargoforge deployments`)", fs.Arg(0))
		}
		for i := range list {
			if list[i].Version == v {
				target = &list[i]
			}
		}
		if target == nil {
			return fmt.Errorf("%s has no version %d (see `cargoforge deployments`)", project.Name, v)
		}
	} else {
		// The newest version before the current one that can come back.
		for i := range list {
			if list[i].Version < current.Version && list[i].CanRollBack {
				target = &list[i]
				break
			}
		}
		if target == nil {
			return errors.New("no earlier version to roll back to (see `cargoforge deployments`)")
		}
	}
	if target.ID == current.ID {
		return fmt.Errorf("v%d is the current version already", target.Version)
	}
	var d api.Deployment
	path := fmt.Sprintf("/projects/%s/deployments/%s/rollback", api.Escape(project.ID), api.Escape(target.ID))
	if err := client.Do(ctx, http.MethodPost, path, nil, &d, map[string]string{"Idempotency-Key": newKey("cli-rollback-")}); err != nil {
		return err
	}
	a.printf("Rolling %s back to v%d, as version %d.\n", project.Name, target.Version, d.Version)
	if *detach {
		a.printf("Follow it with `cargoforge status`.\n")
		return nil
	}
	return a.waitAndReport(ctx, client, project, d.ID)
}

// exec -----------------------------------------------------------------------

// How long `exec` waits for its command by default (the server's ceiling
// applies too).
const execDefaultTimeout = 5 * time.Minute

func (a *App) execRemote(ctx context.Context, args []string) error {
	fs := a.flags("exec [--project NAME] [--timeout 5m] SERVICE COMMAND...", "exec")
	projectName := fs.String("project", "", "project name or id")
	timeout := fs.Duration("timeout", execDefaultTimeout, "stop the command after this long")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if len(rest) < 2 {
		return errors.New("usage: cargoforge exec SERVICE COMMAND...")
	}
	service, command := rest[0], rest[1:]
	if command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		return errors.New("usage: cargoforge exec SERVICE COMMAND...")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/exec"
	body := map[string]any{"command": command, "service": service, "timeout_seconds": int(timeout.Seconds())}
	var run api.ExecRun
	if err := client.Post(ctx, base, body, &run); err != nil {
		var apiErr *api.Error
		if errors.As(err, &apiErr) && apiErr.Code == "not_a_sandbox" {
			return fmt.Errorf("`exec` runs in sandboxes only (projects created with a time limit). "+
				"For %s, open a shell instead: `cargoforge shell %s`", project.Name, service)
		}
		return err
	}
	for {
		if run.Output != "" {
			fmt.Fprint(a.Out, run.Output)
		}
		if run.Finished {
			break
		}
		path := fmt.Sprintf("%s/%s?after=%d&wait=20", base, api.Escape(run.ID), run.NextOffset)
		next := api.ExecRun{}
		if err := client.Get(ctx, path, &next); err != nil {
			return err
		}
		run = next
	}
	if run.Truncated {
		fmt.Fprintln(a.Err, "[output truncated]")
	}
	if run.ExitCode != nil && *run.ExitCode != 0 {
		return &exitCodeError{code: *run.ExitCode}
	}
	if run.Status != "succeeded" {
		msg := "the command didn't finish: " + strings.ReplaceAll(run.Status, "_", " ")
		if run.Error != nil && *run.Error != "" {
			msg = *run.Error
		}
		return &exitCodeError{code: 1, msg: msg}
	}
	return nil
}
