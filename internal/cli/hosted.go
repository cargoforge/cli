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
	// kind is the --json error code; empty means the exit code's own.
	kind string
}

func (e *exitCodeError) Error() string { return e.msg }

// printJSON writes v as indented JSON, for --json.
func (a *App) printJSON(v any) error {
	a.printedJSON = true
	enc := json.NewEncoder(a.Out)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// validate --------------------------------------------------------------------

func (a *App) validate(ctx context.Context, args []string) error {
	fs := a.flags("validate [-f compose.yml] [--scan] [--project NAME] [--json]", "validate")
	var file compose.Files
	fs.Var(&file, "f", "the compose `file` (default: compose.yaml or docker-compose.yml here); again for one that goes on top of it")
	projectName := projectFlag(fs, "project name or id (default: the one this folder is linked to)")
	scan := fs.Bool("scan", false, "wait for each image's vulnerability scan and show it")
	asJSON := a.jsonFlag(fs, "print the result as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if *scan {
		if err := requireFlag(ctx, client, scanGateFlag, "`validate --scan`"); err != nil {
			return err
		}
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
	check, err := a.validateFile(ctx, client, project, body, *scan)
	if err != nil {
		return err
	}
	if *asJSON {
		var invalid error
		if !check.Valid {
			invalid = &exitCodeError{code: exitError, kind: "invalid",
				msg: "the compose file wouldn't deploy: " + strings.Join(check.Errors, "; ")}
		}
		out := struct {
			api.Validation
			Error *jsonError `json:"cli_error,omitempty"`
		}{Validation: check}
		return a.printResult(&out, invalid, func(e *jsonError) { out.Error = e })
	}
	if len(check.Problems) > 0 {
		for _, p := range check.Problems {
			if p.Path != nil && *p.Path != "" {
				a.printf("Error at %s (%s): %s\n", *p.Path, p.Code, p.Message)
			} else {
				a.printf("Error (%s): %s\n", p.Code, p.Message)
			}
		}
	} else {
		for _, e := range check.Errors {
			a.printf("Error: %s\n", e)
		}
	}
	for _, n := range check.Notices {
		a.printf("Note: %s\n", n)
	}
	if *scan {
		a.printImageScans(check.ImageScans)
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
	if e := check.Estimate; e != nil {
		a.printf("Costs about $%.2f a month awake all month ($%.4f an hour). %s\n",
			float64(e.PerMonthCents)/100, e.PerHourCents/100, e.Note)
	}
	return nil
}

// deployments and rollback ----------------------------------------------------

func (a *App) deployments(ctx context.Context, args []string) error {
	fs := a.flags("deployments [--project NAME] [--json] [-n N]", "deployments")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print them as JSON")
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
	fs := a.flags("rollback [VERSION] [--project NAME] [--detach] [--json]", "rollback")
	projectName := projectFlag(fs, "project name or id")
	detach := fs.Bool("detach", false, "don't wait for it to finish")
	a.jsonFlag(fs, "print the project, the deployment and its addresses as JSON (progress goes to stderr)")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return usagef("usage: cargoforge rollback [VERSION]")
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
			return usagef("%q isn't a version number (see `cargoforge deployments`)", fs.Arg(0))
		}
		for i := range list {
			if list[i].Version == v {
				target = &list[i]
			}
		}
		if target == nil {
			return notFoundf("%s has no version %d (see `cargoforge deployments`)", project.Name, v)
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
			return notFoundf("no earlier version to roll back to (see `cargoforge deployments`)")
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
	if a.json {
		to := target.Version
		return a.deployJSON(ctx, client, project, d, *detach, &deployResult{RollbackTo: &to})
	}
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
	fs := a.flags("exec [--project NAME] [--timeout 5m] [--json] SERVICE COMMAND...", "exec")
	projectName := projectFlag(fs, "project name or id")
	timeout := fs.Duration("timeout", execDefaultTimeout, "stop the command after this long")
	a.jsonFlag(fs, "print the command's output and exit code as JSON once it ends (flags go before SERVICE)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if len(rest) < 2 {
		return usagef("usage: cargoforge exec SERVICE COMMAND...")
	}
	service, command := rest[0], rest[1:]
	if command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		return usagef("usage: cargoforge exec SERVICE COMMAND...")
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
	var output strings.Builder
	for {
		if run.Output != "" {
			if a.json {
				output.WriteString(run.Output)
			} else {
				fmt.Fprint(a.Out, run.Output)
			}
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
	var failed error
	switch {
	case run.ExitCode != nil && *run.ExitCode != 0:
		failed = &exitCodeError{code: *run.ExitCode, kind: "command_failed",
			msg: jsonOnly(a.json, fmt.Sprintf("the command exited with code %d", *run.ExitCode))}
	case run.Status != "succeeded":
		msg := "the command didn't finish: " + strings.ReplaceAll(run.Status, "_", " ")
		if run.Error != nil && *run.Error != "" {
			msg = *run.Error
		}
		failed = &exitCodeError{code: 1, msg: msg}
	}
	if a.json {
		run.Output = output.String()
		out := struct {
			Project *api.Project `json:"project"`
			Command []string     `json:"command"`
			api.ExecRun
			Error *jsonError `json:"cli_error,omitempty"`
		}{Project: project, Command: command, ExecRun: run}
		return a.printResult(&out, failed, func(e *jsonError) { out.Error = e })
	}
	if run.Truncated {
		fmt.Fprintln(a.Err, "[output truncated]")
	}
	return failed
}
