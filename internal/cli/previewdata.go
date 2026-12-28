package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// `preview-data` (docs-site run/deploys.md): what new pull request previews
// start with, a copy of the project's volumes and a seed command. Behind the
// preview_data flag.
const previewDataFlag = "preview_data"

// The server gives up on a copy after two hours.
const previewDataWaitLimit = 130 * time.Minute

type previewCommand struct {
	Service string `json:"service"`
	Command string `json:"command"`
}

type previewDataSetting struct {
	CopyData   bool            `json:"copy_data"`
	Mask       *previewCommand `json:"mask"`
	Seed       *previewCommand `json:"seed"`
	MaxAgeDays int             `json:"max_age_days"`
}

type previewDataRead struct {
	ProjectID string `json:"project_id"`
	previewDataSetting
	State     string     `json:"state"`
	Error     *string    `json:"error"`
	CopiedAt  *time.Time `json:"copied_at"`
	CopyBytes *int64     `json:"copy_bytes"`
}

func (a *App) previewData(ctx context.Context, args []string) error {
	usage := "preview-data [show] [--json] | preview-data set [--copy on|off] [--mask SERVICE=COMMAND|off] " +
		"[--seed SERVICE=COMMAND|off] [--max-age DAYS] | preview-data refresh [--wait]"
	sub := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := a.flags(usage, "preview-data")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the settings as JSON")
	copyData := fs.String("copy", "", "on or off: new previews start with a copy of the project's volumes")
	mask := fs.String("mask", "", "SERVICE=COMMAND run on a private copy first, or off; previews only get its result. Files in volumes aren't changed by it")
	seed := fs.String("seed", "", "SERVICE=COMMAND run once in each new preview, or off")
	maxAge := fs.Int("max-age", 0, "days a copy is used before a new one is made (1 to 30)")
	wait := fs.Bool("wait", false, "with set or refresh: wait until the copy is made")
	if err := fs.Parse(args); err != nil {
		return err
	}
	set := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { set[f.Name] = true })
	changes := set["copy"] || set["mask"] || set["seed"] || set["max-age"]
	if fs.NArg() != 0 || (sub != "show" && sub != "set" && sub != "refresh") ||
		changes != (sub == "set") || (*wait && sub == "show") {
		return errors.New("usage: cargoforge " + usage)
	}
	if set["copy"] && *copyData != "on" && *copyData != "off" {
		return errors.New("--copy is on or off")
	}
	if set["max-age"] && (*maxAge < 1 || *maxAge > 30) {
		return errors.New("--max-age is 1 to 30 days")
	}
	maskWith, err := parsePreviewCommand("--mask", *mask)
	if err != nil {
		return err
	}
	seedWith, err := parsePreviewCommand("--seed", *seed)
	if err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, previewDataFlag, "`preview-data`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/preview-data"
	var got previewDataRead
	if sub != "refresh" {
		if err := client.Get(ctx, path, &got); err != nil {
			return err
		}
	}
	switch sub {
	case "set":
		// The API takes the whole setting: what isn't named stays as it was.
		want := got.previewDataSetting
		if set["copy"] {
			want.CopyData = *copyData == "on"
			if !want.CopyData && !set["mask"] {
				want.Mask = nil
			}
		}
		if set["mask"] {
			want.Mask = maskWith
		}
		if set["seed"] {
			want.Seed = seedWith
		}
		if set["max-age"] {
			want.MaxAgeDays = *maxAge
		}
		got = previewDataRead{}
		err = client.Do(ctx, http.MethodPut, path, want, &got, nil)
	case "refresh":
		err = client.Post(ctx, path+"/refresh", nil, &got)
	}
	if err != nil {
		return err
	}
	if *wait && got.State != "idle" {
		if err := a.waitForPreviewData(ctx, client, path, &got); err != nil {
			return err
		}
	}
	if *asJSON {
		if err := a.printJSON(got); err != nil {
			return err
		}
	} else {
		a.printPreviewData(project.Name, got)
	}
	if *wait && got.Error != nil {
		return errors.New("the copy wasn't made")
	}
	return nil
}

func parsePreviewCommand(name, value string) (*previewCommand, error) {
	if value == "" || value == "off" {
		return nil, nil
	}
	service, command, ok := strings.Cut(value, "=")
	if !ok || strings.TrimSpace(service) == "" || strings.TrimSpace(command) == "" {
		return nil, fmt.Errorf(`%s is SERVICE=COMMAND, like %s "web=bin/setup", or off`, name, name)
	}
	return &previewCommand{Service: strings.TrimSpace(service), Command: strings.TrimSpace(command)}, nil
}

func (a *App) waitForPreviewData(ctx context.Context, client *api.Client, path string, got *previewDataRead) error {
	defer a.waiting("Copying the project's data")()
	for deadline := time.Now().Add(previewDataWaitLimit); got.State != "idle"; {
		if time.Now().After(deadline) {
			return errors.New("the copy isn't done yet; `cargoforge preview-data` shows how it goes")
		}
		if err := a.Sleep(ctx, 5*a.PollInterval); err != nil {
			return err
		}
		*got = previewDataRead{}
		if err := client.Get(ctx, path, got); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) printPreviewData(project string, d previewDataRead) {
	switch {
	case d.CopyData && d.Mask != nil:
		a.printf("New previews of %s start with a masked copy of its data, at most %s old.\n", project, days(d.MaxAgeDays))
		a.printf("  mask, in %s: %s\n", d.Mask.Service, d.Mask.Command)
	case d.CopyData:
		a.printf("New previews of %s start with a copy of its data as it is, at most %s old.\n", project, days(d.MaxAgeDays))
	default:
		a.printf("New previews of %s start with empty volumes.\n", project)
	}
	if d.Seed != nil {
		a.printf("  seed, in %s: %s\n", d.Seed.Service, d.Seed.Command)
	}
	if !d.CopyData {
		return
	}
	switch {
	case d.CopiedAt != nil:
		a.printf("The copy is from %s.\n", d.CopiedAt.Local().Format("2006-01-02 15:04"))
	case d.State == "idle":
		a.printf("There's no copy yet: previews start empty until there is one.\n")
	}
	if what := map[string]string{
		"queued": "about to start", "starting": "starting the sandbox it's masked in",
		"masking": "running the mask command", "saving": "saving it",
	}[d.State]; what != "" {
		a.printf("A new copy is being made: %s.\n", what)
	}
	if d.Error != nil {
		a.printf("The last copy failed: %s\n", *d.Error)
	}
}

func days(n int) string {
	if n == 1 {
		return "1 day"
	}
	return fmt.Sprintf("%d days", n)
}
