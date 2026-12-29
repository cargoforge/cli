package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/archive"
)

// `cargoforge pipeline` (docs/pipelines.md, flag pipelines): run the steps of
// a pipeline file, each in a VM of its own, with the folder's files in
// /workspace. `run` waits and exits 0 only when every step passed, so a CI
// job can be just `cargoforge pipeline run`.

const pipelinesFlag = "pipelines"

// The pipeline file `run` looks for when -f isn't given.
var pipelineFiles = []string{"cargoforge-pipeline.yml", "cargoforge-pipeline.yaml", "pipeline.yml", "pipeline.yaml"}

type pipelineStep struct {
	Name          string   `json:"name"`
	State         string   `json:"state"`
	Image         string   `json:"image"`
	Command       []string `json:"command"`
	Needs         []string `json:"needs"`
	WaitingReason *string  `json:"waiting_reason"`
	ExitCode      *int     `json:"exit_code"`
	Error         *string  `json:"error"`
	OutputBytes   *int64   `json:"output_bytes"`
	// Until when its outputs can be downloaded.
	OutputExpiresAt *time.Time `json:"output_expires_at"`
	CostMicros      *int64     `json:"cost_micros"`
	// Served from the cache (flag pipeline_step_cache): where from, and
	// what it saved.
	CachedFrom  *pipelineCachedFrom `json:"cached_from"`
	SavedMicros *int64              `json:"saved_micros"`
	// A step that builds an image (flag multi_arch_builds).
	Platforms []string `json:"platforms"`
	Pushes    []string `json:"pushes"`
	// A step for a machine of the customer's (flag self_hosted_runners), and
	// the one that took it.
	RunsOn     *string    `json:"runs_on"`
	Runner     *string    `json:"runner"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
}

type pipelineCachedFrom struct {
	PipelineID string `json:"pipeline_id"`
	Step       string `json:"step"`
}

type pipelineRun struct {
	ID          string         `json:"id"`
	State       string         `json:"state"`
	Error       *string        `json:"error"`
	Steps       []pipelineStep `json:"steps"`
	HasFiles    bool           `json:"has_files"`
	CostMicros  int64          `json:"cost_micros"`
	SavedMicros int64          `json:"saved_micros"`
	CreatedAt   time.Time      `json:"created_at"`
	FinishedAt  *time.Time     `json:"finished_at"`
}

type pipelineWait struct {
	Finished bool        `json:"finished"`
	Pipeline pipelineRun `json:"pipeline"`
}

func (a *App) pipeline(ctx context.Context, args []string) error {
	usage := "pipeline run [-f pipeline.yml] [--no-files] [--detach] [--json] | pipeline ls | pipeline show ID | pipeline logs ID STEP | pipeline download ID STEP [-o FILE] | pipeline cancel ID"
	if asksForHelp(args) {
		args = append([]string{"run"}, args...)
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return errors.New("usage: cargoforge " + usage)
	}
	sub := args[0]
	fs := a.flags(usage, "pipeline")
	projectName := projectFlag(fs, "project name or id")
	file := fs.String("f", "", "the pipeline file (default: cargoforge-pipeline.yml or pipeline.yml here)")
	noFiles := fs.Bool("no-files", false, "start the steps with an empty /workspace instead of this folder's files")
	out := fs.String("o", "", "with download: the `file` to save to")
	detach := fs.Bool("detach", false, "start it and print its id, without waiting")
	asJSON := a.jsonFlag(fs, "print the pipeline as JSON")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{"project": true, "p": true, "f": true, "o": true})); err != nil {
		return err
	}
	switch sub {
	case "run", "ls", "list", "show", "logs", "download", "cancel":
	default:
		return fmt.Errorf("unknown pipeline command %q; usage: cargoforge %s", sub, usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, pipelinesFlag, "`cargoforge pipeline`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/pipelines"

	switch sub {
	case "run":
		return a.pipelineRun(ctx, client, base, *file, *noFiles, *detach, *asJSON)
	case "ls", "list":
		var list []pipelineRun
		if err := client.Get(ctx, base, &list); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(list)
		}
		if len(list) == 0 {
			a.printf("No pipelines in %s yet. Start one with `cargoforge pipeline run`.\n", project.Name)
			return nil
		}
		for _, run := range list {
			a.printf("%s  %s  %-9s %d step(s)  %s\n", run.ID, run.CreatedAt.Local().Format("2006-01-02 15:04"),
				run.State, len(run.Steps), dollarsFromMicros(run.CostMicros))
		}
		return nil
	case "download":
		if fs.NArg() != 2 {
			return errors.New("usage: cargoforge pipeline download ID STEP [-o FILE]")
		}
		path := base + "/" + api.Escape(fs.Arg(0)) + "/steps/" + api.Escape(fs.Arg(1)) + "/outputs"
		return a.downloadArtifact(ctx, client, path, *out)
	case "show", "cancel":
		if fs.NArg() != 1 {
			return fmt.Errorf("usage: cargoforge pipeline %s ID", sub)
		}
		var run pipelineRun
		if sub == "cancel" {
			if err := client.Post(ctx, base+"/"+api.Escape(fs.Arg(0))+"/cancel", nil, &run); err != nil {
				return err
			}
		} else {
			var wait pipelineWait
			if err := client.Get(ctx, base+"/"+api.Escape(fs.Arg(0)), &wait); err != nil {
				return err
			}
			run = wait.Pipeline
		}
		if *asJSON {
			return a.printJSON(run)
		}
		a.printPipeline(run)
		return nil
	default: // logs
		if fs.NArg() != 2 {
			return errors.New("usage: cargoforge pipeline logs ID STEP")
		}
		var logs struct {
			Name  string  `json:"name"`
			State string  `json:"state"`
			Logs  *string `json:"logs"`
		}
		path := base + "/" + api.Escape(fs.Arg(0)) + "/steps/" + api.Escape(fs.Arg(1)) + "/logs"
		if err := client.Get(ctx, path, &logs); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(logs)
		}
		if logs.Logs == nil {
			a.printf("%s is %s; its output shows here once it has finished.\n", logs.Name, logs.State)
			return nil
		}
		fmt.Fprint(a.Out, *logs.Logs)
		if !strings.HasSuffix(*logs.Logs, "\n") {
			fmt.Fprintln(a.Out)
		}
		return nil
	}
}

func (a *App) pipelineRun(ctx context.Context, client *api.Client, base, file string, noFiles, detach, asJSON bool) error {
	path, err := findPipelineFile(a.Dir, file)
	if err != nil {
		return err
	}
	definition, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	body := map[string]any{"definition": string(definition)}
	if !noFiles {
		packed, err := archive.PackFolder(filepath.Dir(path))
		if err != nil {
			return err
		}
		defer os.Remove(packed.Path)
		var upload struct {
			UploadID string `json:"upload_id"`
			URL      string `json:"url"`
			MaxBytes int64  `json:"max_bytes"`
		}
		if err := client.Post(ctx, base+"/uploads", nil, &upload); err != nil {
			return err
		}
		if upload.MaxBytes > 0 && packed.Size > upload.MaxBytes {
			return fmt.Errorf("the folder packs to %s; the limit is %s. Add what the steps don't need to .dockerignore, or use --no-files",
				humanBytes(packed.Size), humanBytes(upload.MaxBytes))
		}
		if !asJSON {
			a.printf("Uploading %d files (%s)...\n", packed.Files, humanBytes(packed.Size))
		}
		if err := a.putFile(ctx, upload.URL, packed.Path, packed.Size); err != nil {
			return err
		}
		body["upload_id"] = upload.UploadID
		body["context_sha256"] = packed.SHA256
	}
	var run pipelineRun
	if err := client.Post(ctx, base, body, &run); err != nil {
		return err
	}
	if detach {
		if asJSON {
			return a.printJSON(run)
		}
		a.printf("Started pipeline %s (%d steps). `cargoforge pipeline show %s` to follow it.\n", run.ID, len(run.Steps), run.ID)
		return nil
	}
	if !asJSON {
		a.printf("Started pipeline %s (%d steps).\n", run.ID, len(run.Steps))
	}
	seen := map[string]string{}
	report := func(r pipelineRun) {
		if asJSON {
			return
		}
		for _, step := range r.Steps {
			if seen[step.Name] == step.State {
				continue
			}
			seen[step.Name] = step.State
			if step.State == "waiting" || step.State == "queued" {
				continue
			}
			a.printf("  %s: %s\n", step.Name, stepStatus(step))
		}
	}
	report(run)
	for run.FinishedAt == nil {
		var wait pipelineWait
		if err := client.Get(ctx, base+"/"+api.Escape(run.ID)+"?wait_seconds=20", &wait); err != nil {
			return err
		}
		run = wait.Pipeline
		report(run)
	}
	var failed error
	if run.State != "passed" {
		msg := "the pipeline " + run.State
		if run.Error != nil && *run.Error != "" {
			msg = *run.Error
		}
		failed = &exitCodeError{code: 1, msg: msg}
	}
	if asJSON {
		out := struct {
			pipelineRun
			Error *jsonError `json:"cli_error,omitempty"`
		}{pipelineRun: run}
		return a.printResult(&out, failed, func(e *jsonError) { out.Error = e })
	}
	a.printf("Pipeline %s %s (%s).\n", run.ID, run.State, pipelineCost(run))
	for _, step := range run.Steps {
		if step.State == "failed" {
			a.printf("`cargoforge pipeline logs %s %s` shows what %s printed.\n", run.ID, step.Name, step.Name)
			break
		}
	}
	return failed
}

func findPipelineFile(dir, file string) (string, error) {
	if file != "" {
		if !filepath.IsAbs(file) {
			file = filepath.Join(dir, file)
		}
		if _, err := os.Stat(file); err != nil {
			return "", fmt.Errorf("no pipeline file at %s", file)
		}
		return file, nil
	}
	for _, name := range pipelineFiles {
		p := filepath.Join(dir, name)
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("no pipeline file here (%s); pass one with -f", strings.Join(pipelineFiles[:2], " or "))
}

func stepStatus(step pipelineStep) string {
	text := step.State
	if step.CachedFrom != nil {
		text += " (cached from " + step.CachedFrom.Step + " in " + shortID(step.CachedFrom.PipelineID)
		if step.SavedMicros != nil && *step.SavedMicros > 0 {
			text += ", saved " + dollarsFromMicros(*step.SavedMicros)
		}
		text += ")"
		return text
	}
	if step.ExitCode != nil && step.State == "failed" {
		text += fmt.Sprintf(" (exit %d)", *step.ExitCode)
	}
	if step.Error != nil && *step.Error != "" && step.State != "passed" {
		text += ": " + *step.Error
	}
	if step.StartedAt != nil && step.FinishedAt != nil {
		text += fmt.Sprintf(", %s", step.FinishedAt.Sub(*step.StartedAt).Round(time.Second))
	}
	if step.Runner != nil {
		text += ", on your runner " + *step.Runner
	}
	if step.State == "passed" && len(step.Pushes) > 0 {
		text += fmt.Sprintf(", pushed %s for %s", strings.Join(step.Pushes, " and "),
			strings.Join(step.Platforms, " and "))
	}
	return text
}

func (a *App) printPipeline(run pipelineRun) {
	a.printf("Pipeline %s: %s (%s)\n", run.ID, run.State, pipelineCost(run))
	if run.Error != nil && *run.Error != "" {
		a.printf("%s\n", *run.Error)
	}
	for _, step := range run.Steps {
		line := "  " + step.Name + ": " + stepStatus(step)
		if step.WaitingReason != nil && *step.WaitingReason != "" {
			line += " (" + *step.WaitingReason + ")"
		}
		if len(step.Needs) > 0 {
			line += "  [needs " + strings.Join(step.Needs, ", ") + "]"
		}
		if step.OutputExpiresAt != nil && step.OutputBytes != nil {
			line += fmt.Sprintf("  [%s of outputs until %s]", humanBytes(*step.OutputBytes), step.OutputExpiresAt.Local().Format("2 Jan 15:04"))
		}
		a.printf("%s\n", line)
	}
}

// pipelineCost is the run's cost, and what the cache saved when it saved
// anything.
func pipelineCost(run pipelineRun) string {
	text := dollarsFromMicros(run.CostMicros)
	if run.SavedMicros > 0 {
		text += ", " + dollarsFromMicros(run.SavedMicros) + " saved by the cache"
	}
	return text
}

// dollarsFromMicros shows millionths of a dollar as dollars, to the cent
// (or "less than $0.01").
func dollarsFromMicros(micros int64) string {
	if micros > 0 && micros < 10_000 {
		return "less than $0.01"
	}
	return fmt.Sprintf("$%.2f", float64(micros)/1_000_000)
}
