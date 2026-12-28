package cli

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// Project settings in the compose file (docs-site compose/project-settings.md).

const projectAsCodeFlag = "project_as_code"

type settingChange struct {
	Setting string `json:"setting"`
	Now     string `json:"now"`
	File    string `json:"file"`
}

type settingsFile struct {
	Version *int `json:"version"`
	Failed  []struct {
		Setting string `json:"setting"`
		Message string `json:"message"`
	} `json:"failed"`
	Drift []settingChange `json:"drift"`
	Block string          `json:"block"`
}

func (a *App) printSettingChanges(changes []settingChange) {
	for _, c := range changes {
		a.printf("Setting: %s from %s to %s\n", c.Setting, c.Now, c.File)
	}
}

func (a *App) settings(ctx context.Context, args []string) error {
	usage := "settings [show | export] [--project NAME]"
	sub, rest := "show", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "settings")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if fs.NArg() != 0 || !slices.Contains([]string{"show", "export"}, sub) {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, projectAsCodeFlag, "`settings`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var got settingsFile
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/settings-file", &got); err != nil {
		return err
	}
	if *asJSON {
		got.Drift = orEmpty(got.Drift)
		return a.printJSON(got)
	}
	if sub == "export" {
		a.printf("%s", got.Block)
		return nil
	}
	if got.Version == nil {
		a.printf("The compose file of %s sets nothing in the project. `cargoforge settings export` prints a block to start from.\n", project.Name)
		return nil
	}
	for _, f := range got.Failed {
		a.printf("Not set: %s: %s\n", f.Setting, f.Message)
	}
	for _, d := range got.Drift {
		a.printf("Changed since: %s is %s, the file says %s. The next deploy sets it back.\n", d.Setting, d.Now, d.File)
	}
	if len(got.Failed)+len(got.Drift) == 0 {
		a.printf("%s has the settings its compose file (v%d) says.\n", project.Name, *got.Version)
	}
	return nil
}
