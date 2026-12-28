package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// One-off runs (docs-site run/one-off-runs.md), like `docker compose run`:
// the service's image starts once in the live version with a command, then
// exits. Behind the one_off_runs flag.
const oneOffFlag = "one_off_runs"

type oneOffRun struct {
	ID         string     `json:"id"`
	Service    string     `json:"service"`
	Command    []string   `json:"command"`
	Status     string     `json:"status"`
	WaitingFor *string    `json:"waiting_reason"`
	ExitCode   *int       `json:"exit_code"`
	Error      *string    `json:"error"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	CostMicros *int64     `json:"cost_micros"`
	CreatedAt  time.Time  `json:"created_at"`
	// The files it kept (artifact.go), or why there are none.
	Artifacts     []string     `json:"artifacts,omitempty"`
	Artifact      *runArtifact `json:"artifact,omitempty"`
	ArtifactError *string      `json:"artifact_error,omitempty"`
	Logs          *string      `json:"logs,omitempty"`
}

func (a *App) runOneOff(ctx context.Context, args []string) error {
	usage := "run [--project NAME] [--timeout 10m] [--artifact PATH]... [-o FILE] [--detach] [--json] SERVICE [COMMAND...]"
	fs := a.flags(usage, "run")
	projectName := projectFlag(fs, "project name or id")
	timeout := fs.Duration("timeout", 0, "stop the command after this long (10s to 1h; default 10m)")
	detach := fs.Bool("detach", false, "start it and print its id without waiting")
	fs.BoolVar(detach, "d", false, "same as --detach")
	var artifacts pathList
	fs.Var(&artifacts, "artifact", artifactUsage)
	out := fs.String("o", "", "with --artifact: also download the files to this `file` once it's done")
	a.jsonFlag(fs, "print the run, with its output and exit code, as JSON")
	// Flags go before SERVICE, so the command's own flags (rake -T) are its.
	if err := fs.Parse(args); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	if len(rest) == 0 {
		return usagef("usage: cargoforge %s", usage)
	}
	service, command := rest[0], rest[1:]
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}
	if *timeout != 0 && (*timeout < 10*time.Second || *timeout > time.Hour) {
		return usagef("--timeout must be from 10s to 1h")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, oneOffFlag, "`run`"); err != nil {
		return err
	}
	if *out != "" && (len(artifacts) == 0 || *detach) {
		return usagef("-o goes with --artifact, and not with --detach")
	}
	if len(artifacts) > 0 {
		if err := requireFlag(ctx, client, artifactsFlag, "`--artifact`"); err != nil {
			return err
		}
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	body := map[string]any{"service": service}
	if len(artifacts) > 0 {
		body["artifacts"] = artifacts
	}
	if len(command) > 0 {
		body["command"] = command
	}
	if *timeout != 0 {
		body["timeout_seconds"] = int(timeout.Seconds())
	}
	base := "/projects/" + api.Escape(project.ID) + "/runs"
	var run oneOffRun
	if err := client.Post(ctx, base, body, &run); err != nil {
		return err
	}
	if *detach {
		a.printf("Started %s (run %s). Follow it with `cargoforge runs show %s`.\n", service, run.ID, run.ID)
		if a.json {
			return a.printJSON(&run)
		}
		return nil
	}
	done := a.waiting("Running " + service)
	for !finished(run.Status) {
		if err := a.Sleep(ctx, a.PollInterval); err != nil {
			done()
			return err
		}
		next := oneOffRun{}
		if err := client.Get(ctx, base+"/"+api.Escape(run.ID), &next); err != nil {
			done()
			return err
		}
		run = next
	}
	done()
	outcome := a.showOneOff(&run)
	switch {
	case run.ArtifactError != nil && *run.ArtifactError != "":
		fmt.Fprintf(a.Err, "No files were kept: %s\n", *run.ArtifactError)
	case run.Artifact == nil:
	case *out != "":
		asJSON := a.json
		a.json = false // the run itself was the JSON
		err := a.downloadArtifact(ctx, client, base+"/"+api.Escape(run.ID)+"/artifact", *out)
		a.json = asJSON
		if err != nil && outcome == nil {
			return err
		}
	case !a.json:
		fmt.Fprintf(a.Err, "Kept %s. `cargoforge runs download %s` saves it here.\n", humanBytes(run.Artifact.Bytes), run.ID)
	}
	return outcome
}

// showOneOff prints a finished run's output and ends with its exit code.
func (a *App) showOneOff(run *oneOffRun) error {
	if a.json {
		var failed error
		switch {
		case run.Status == "succeeded":
		case run.ExitCode != nil && *run.ExitCode != 0:
			failed = &exitCodeError{code: *run.ExitCode, kind: "command_failed",
				msg: fmt.Sprintf("the command exited with code %d", *run.ExitCode)}
		default:
			msg := "the run didn't finish: " + strings.ReplaceAll(run.Status, "_", " ")
			if run.Error != nil && *run.Error != "" {
				msg = *run.Error
			}
			failed = &exitCodeError{code: 1, msg: msg}
		}
		out := struct {
			*oneOffRun
			Error *jsonError `json:"cli_error,omitempty"`
		}{oneOffRun: run}
		return a.printResult(&out, failed, func(e *jsonError) { out.Error = e })
	}
	if run.Logs != nil && *run.Logs != "" {
		fmt.Fprint(a.Out, *run.Logs)
		if !strings.HasSuffix(*run.Logs, "\n") {
			fmt.Fprintln(a.Out)
		}
	}
	if run.Status == "succeeded" {
		return nil
	}
	if run.ExitCode != nil && *run.ExitCode != 0 {
		return &exitCodeError{code: *run.ExitCode, kind: "command_failed"}
	}
	msg := "the run didn't finish: " + strings.ReplaceAll(run.Status, "_", " ")
	if run.Error != nil && *run.Error != "" {
		msg = *run.Error
	}
	return &exitCodeError{code: 1, msg: msg}
}

func (a *App) runs(ctx context.Context, args []string) error {
	usage := "runs [ls] [--json] | runs show RUN_ID | runs download RUN_ID [-o FILE]"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "runs")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the runs as JSON")
	out := fs.String("o", "", "with download: the `file` to save to")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{"project": true, "p": true, "o": true})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, oneOffFlag, "`runs`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/runs"
	switch args[0] {
	case "ls":
		var list []oneOffRun
		if err := client.Get(ctx, base, &list); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(list)
		}
		if len(list) == 0 {
			a.printf("No one-off runs in %s yet. Start one with `cargoforge run SERVICE COMMAND...`.\n", project.Name)
			return nil
		}
		for _, run := range list {
			status := strings.ReplaceAll(run.Status, "_", " ")
			if run.ExitCode != nil {
				status += fmt.Sprintf(" (exit %d)", *run.ExitCode)
			}
			command := strings.Join(run.Command, " ")
			if command == "" {
				command = "(its own command)"
			}
			a.printf("%s  %s  %-10s %s  %s\n", run.ID, run.CreatedAt.Local().Format("2006-01-02 15:04"), run.Service, command, status)
		}
		return nil
	case "download":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge runs download RUN_ID [-o FILE]")
		}
		return a.downloadArtifact(ctx, client, base+"/"+api.Escape(fs.Arg(0))+"/artifact", *out)
	case "show":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge runs show RUN_ID")
		}
		var run oneOffRun
		if err := client.Get(ctx, base+"/"+api.Escape(fs.Arg(0)), &run); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(run)
		}
		if !finished(run.Status) {
			a.printf("%s: %s\n", run.Service, strings.ReplaceAll(run.Status, "_", " "))
			return nil
		}
		return a.showOneOff(&run)
	}
	return errors.New("usage: cargoforge " + usage)
}
