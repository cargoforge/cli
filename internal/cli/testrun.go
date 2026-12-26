package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/compose"
)

// `cargoforge test` (docs/test-runs.md, flag test_runs): a copy of the
// linked project, made in a sandbox for one test command and deleted after.
// It waits for the result and exits with the command's exit code, so a CI
// step can be just `cargoforge test -- npm test`.

const testDefaultTimeout = 10 * time.Minute

type testRun struct {
	ID               string           `json:"id"`
	SandboxProjectID *string          `json:"sandbox_project_id"`
	SandboxName      string           `json:"sandbox_name"`
	State            string           `json:"state"`
	Finished         bool             `json:"finished"`
	Passed           *bool            `json:"passed"`
	ExitCode         *int             `json:"exit_code"`
	Error            *string          `json:"error"`
	Output           string           `json:"output"`
	OutputTruncated  bool             `json:"output_truncated"`
	JUnit            *testRunJUnit    `json:"junit"`
	Endpoints        []map[string]any `json:"endpoints"`
}

type testRunJUnit struct {
	Tests      int    `json:"tests"`
	Failures   int    `json:"failures"`
	Errors     int    `json:"errors"`
	Skipped    int    `json:"skipped"`
	Unreadable string `json:"unreadable"`
	Failed     []struct {
		Suite     string `json:"suite"`
		Name      string `json:"name"`
		Classname string `json:"classname"`
		Message   string `json:"message"`
	} `json:"failed"`
}

var testStateText = map[string]string{
	"deploying":  "Starting a copy of the app",
	"testing":    "Running the tests",
	"collecting": "Reading the test report",
}

func (a *App) testRun(ctx context.Context, args []string) error {
	fs := a.flags("test [-f compose.yml | --repo [--ref BRANCH|SHA]] [--project NAME] [--service S] [--junit PATH] [--timeout 10m] [--keep 0s] [--json] -- COMMAND...", "test")
	file := fs.String("f", "", "the compose file (default: compose.yaml or docker-compose.yml here)")
	repo := fs.Bool("repo", false, "test the project's connected GitHub repo instead of this folder's compose file")
	ref := fs.String("ref", "", "with --repo: a branch or commit SHA (default: the connected branch)")
	projectName := projectFlag(fs, "the project to copy (default: the folder's linked project)")
	service := fs.String("service", "", "the service to run the command in (needed when there's more than one)")
	junit := fs.String("junit", "", "where the command writes a JUnit XML report, inside that container")
	timeout := fs.Duration("timeout", testDefaultTimeout, "stop the command after this long (30m at most)")
	keep := fs.Duration("keep", 0, "keep the copy this long after the run, to look around in (1h at most)")
	asJSON := a.jsonFlag(fs, "print the finished run as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	command := fs.Args()
	if len(command) > 0 && command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		return errors.New("usage: cargoforge test [flags] -- COMMAND...")
	}
	if *ref != "" && !*repo {
		return errors.New("--ref goes with --repo")
	}
	if *repo && *file != "" {
		return errors.New("use -f or --repo, not both")
	}

	body := map[string]any{
		"command":         command,
		"timeout_seconds": int(timeout.Seconds()),
		"keep_seconds":    int(keep.Seconds()),
	}
	if *repo {
		body["from_repo"] = true
		if *ref != "" {
			body["ref"] = *ref
		}
	} else {
		path, err := compose.Find(a.Dir, *file)
		if err != nil {
			return err
		}
		parsed, err := compose.Parse(path)
		if err != nil {
			return err
		}
		if len(parsed.Builds) > 0 {
			return errors.New("the compose file builds images (build:): test the connected repo with --repo, or push the images and refer to them by name")
		}
		files, err := parsed.ReadReferenced()
		if err != nil {
			return err
		}
		body["compose_yaml"] = parsed.Text
		if len(files) > 0 {
			body["files"] = files
		}
	}
	if *service != "" {
		body["service"] = *service
	}
	if *junit != "" {
		body["junit_path"] = *junit
	}

	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, "test_runs", "`cargoforge test`"); err != nil {
		return err
	}
	var project *api.Project
	if *projectName != "" {
		project, err = a.resolveProject(ctx, client, *projectName)
	} else {
		// Never the folder's sandbox: a test run copies the project itself.
		project, err = a.resolveProject(ctx, client, "")
		if err == nil && project.ExpiresAt != nil {
			project, err = a.linkedProject(ctx, client)
		}
	}
	if err != nil {
		return err
	}

	base := "/projects/" + api.Escape(project.ID) + "/test-runs"
	var run testRun
	if err := client.Post(ctx, base, body, &run); err != nil {
		return err
	}
	if !*asJSON {
		a.printf("Testing a copy of %s (%s); it's deleted afterwards.\n", project.Name, run.SandboxName)
	}
	last := ""
	for !run.Finished {
		if text := testStateText[run.State]; text != "" && run.State != last && !*asJSON {
			a.printf("%s...\n", text)
			last = run.State
		}
		next := testRun{}
		if err := client.Get(ctx, base+"/"+api.Escape(run.ID)+"?wait=20", &next); err != nil {
			return err
		}
		run = next
	}
	err = nil
	switch {
	case run.State == "passed":
	case run.ExitCode != nil && *run.ExitCode != 0:
		err = &exitCodeError{code: *run.ExitCode, kind: "command_failed"}
	default:
		msg := "the test run ended: " + run.State
		if run.Error != nil && *run.Error != "" {
			msg = *run.Error
		}
		err = &exitCodeError{code: 1, msg: msg}
	}
	if *asJSON {
		if err != nil {
			if exit, ok := err.(*exitCodeError); ok && exit.msg == "" {
				exit.msg = fmt.Sprintf("the test command exited with code %d", exit.code)
			}
		}
		out := struct {
			testRun
			Error *jsonError `json:"cli_error,omitempty"`
		}{testRun: run}
		return a.printResult(&out, err, func(e *jsonError) { out.Error = e })
	}
	a.printTestRun(run)
	return err
}

func (a *App) printTestRun(run testRun) {
	if run.OutputTruncated {
		fmt.Fprintln(a.Out, "[the start of the output was cut]")
	}
	if run.Output != "" {
		fmt.Fprint(a.Out, run.Output)
		if !strings.HasSuffix(run.Output, "\n") {
			fmt.Fprintln(a.Out)
		}
	}
	if j := run.JUnit; j != nil {
		if j.Unreadable != "" {
			a.printf("JUnit report: %s\n", j.Unreadable)
		} else {
			a.printf("JUnit: %d tests, %d failed, %d errors, %d skipped\n", j.Tests, j.Failures, j.Errors, j.Skipped)
			for _, c := range j.Failed {
				name := c.Name
				if c.Classname != "" {
					name = c.Classname + "." + c.Name
				}
				line := "  FAIL " + name
				if c.Message != "" {
					line += ": " + strings.SplitN(c.Message, "\n", 2)[0]
				}
				a.printf("%s\n", line)
			}
		}
	}
	switch run.State {
	case "passed":
		a.printf("Passed.\n")
	case "failed":
		if run.ExitCode != nil {
			a.printf("Failed (exit code %d).\n", *run.ExitCode)
		} else {
			a.printf("Failed.\n")
		}
	}
	if run.SandboxProjectID != nil && run.State != "cancelled" {
		a.printf("The copy %s is kept for a while: `cargoforge exec --project %s SERVICE COMMAND...` to look around.\n", run.SandboxName, run.SandboxName)
	}
}
