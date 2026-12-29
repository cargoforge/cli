package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// `second-region` (docs-site run/failover.md). Behind the second_region flag.
const secondRegionFlag = "second_region"

type regionRef struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

type secondRegion struct {
	Available   bool        `json:"available"`
	Region      *regionRef  `json:"region"`
	Home        *regionRef  `json:"home"`
	Away        bool        `json:"away"`
	MovedAt     *string     `json:"moved_at"`
	Moving      bool        `json:"moving"`
	Choices     []regionRef `json:"choices"`
	BackupEvery int         `json:"backup_every_hours"`
	LastBackup  *string     `json:"last_backup_at"`
}

func (a *App) secondRegion(ctx context.Context, args []string) error {
	usage := "second-region [show | set REGION | off | return] [--project NAME] [--json]"
	fs := a.flags(usage, "second-region")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true})); err != nil {
		return err
	}
	what := "show"
	if fs.NArg() > 0 {
		what = fs.Arg(0)
	}
	wantArgs := 1
	if what == "set" {
		wantArgs = 2
	}
	known := map[string]bool{"show": true, "set": true, "off": true, "return": true}
	if !known[what] || fs.NArg() > wantArgs || (what == "set" && fs.NArg() < 2) {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, secondRegionFlag, "`second-region`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/second-region"
	var got secondRegion
	switch what {
	case "show":
		err = client.Get(ctx, path, &got)
	case "return":
		err = client.Do(ctx, http.MethodPost, path+"/go-home", nil, &got, nil)
	default:
		var region *string
		if what == "set" {
			id := fs.Arg(1)
			region = &id
		}
		err = client.Do(ctx, http.MethodPut, path, map[string]*string{"region": region}, &got, nil)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(got)
	}
	switch {
	case got.Moving && got.Away && got.Home != nil:
		a.printf("%s is moving back to %s. It's down until its data is there.\n", project.Name, got.Home.Label)
	case got.Away:
		a.printf("%s runs in its second region, %s. Move it back with `cargoforge second-region return`: it's down for a few minutes meanwhile.\n", project.Name, got.Region.Label)
	case got.Region != nil:
		a.printf("If its own region is lost, %s moves to %s.\n", project.Name, got.Region.Label)
		every := "hour"
		if got.BackupEvery != 1 {
			every = fmt.Sprintf("%d hours", got.BackupEvery)
		}
		a.printf("It's backed up every %s", every)
		if got.LastBackup != nil {
			a.printf(", last at %s", localStamp(*got.LastBackup))
		}
		a.printf(". What's written after the last backup would be lost.\n")
	case !got.Available:
		a.printf("No second region. It needs the Cargo plan.\n")
	case len(got.Choices) == 0:
		a.printf("No second region, and there's no other one to choose right now.\n")
	default:
		var ids []string
		for _, choice := range got.Choices {
			ids = append(ids, choice.ID)
		}
		a.printf("No second region. Choose one with `cargoforge second-region set REGION`: %s.\n", strings.Join(ids, ", "))
	}
	return nil
}
