package cli

import (
	"context"
	"fmt"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// regions --------------------------------------------------------------------
//
// Where a new project can run (docs/regions.md), including premium hardware
// regions (docs/premium-hardware.md), read from the same endpoint as the
// dashboard's New project dialog. A region is chosen when a project is
// created (`up --region`, `link --create --region`); it can't be changed
// into or out of a premium region afterwards. Behind the cli_mcp_regions
// feature flag.

const regionsFlag = "cli_mcp_regions"

type regionOption struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Premium     bool   `json:"premium"`
}

type regionChoices struct {
	SuggestedRegion        *string        `json:"suggested_region"`
	UnavailableRegions     []string       `json:"unavailable_regions"`
	ComingSoonRegions      []string       `json:"coming_soon_regions"`
	PausedRegions          []string       `json:"paused_regions"`
	UpgradeRequiredRegions []string       `json:"upgrade_required_regions"`
	Regions                []regionOption `json:"regions"`
}

// regionRow is one line of `cargoforge regions --json`.
type regionRow struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description"`
	Premium     bool   `json:"premium"`
	// available, coming_soon, paused, upgrade_required or no_servers.
	Status    string `json:"status"`
	Suggested bool   `json:"suggested"`
}

func contains(list []string, v string) bool {
	for _, item := range list {
		if item == v {
			return true
		}
	}
	return false
}

func (c regionChoices) rows() []regionRow {
	rows := make([]regionRow, 0, len(c.Regions))
	for _, r := range c.Regions {
		status := "available"
		switch {
		case contains(c.ComingSoonRegions, r.ID):
			status = "coming_soon"
		case contains(c.UpgradeRequiredRegions, r.ID):
			status = "upgrade_required"
		case contains(c.PausedRegions, r.ID):
			status = "paused"
		case contains(c.UnavailableRegions, r.ID):
			status = "no_servers"
		}
		rows = append(rows, regionRow{
			ID: r.ID, Label: r.Label, Description: r.Description, Premium: r.Premium,
			Status: status, Suggested: c.SuggestedRegion != nil && *c.SuggestedRegion == r.ID,
		})
	}
	return rows
}

func statusText(status string) string {
	switch status {
	case "coming_soon":
		return "coming soon"
	case "upgrade_required":
		return "needs the Cargo plan"
	case "paused":
		return "full for now"
	case "no_servers":
		return "no servers available right now"
	}
	return "available"
}

func fetchRegions(ctx context.Context, client *api.Client) (regionChoices, error) {
	var choices regionChoices
	err := client.Get(ctx, "/projects/suggested-region", &choices)
	return choices, err
}

func (a *App) regions(ctx context.Context, args []string) error {
	fs := a.flags("regions [--json]", "regions")
	asJSON := fs.Bool("json", false, "print them as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, regionsFlag, "`cargoforge regions`"); err != nil {
		return err
	}
	choices, err := fetchRegions(ctx, client)
	if err != nil {
		return err
	}
	rows := choices.rows()
	if *asJSON {
		return a.printJSON(rows)
	}
	for _, r := range rows {
		name := r.Label
		if r.Premium {
			name += " (premium hardware)"
		}
		line := fmt.Sprintf("%-18s %s, %s", r.ID, name, statusText(r.Status))
		if r.Suggested {
			line += " (closest to you)"
		}
		a.printf("%s\n", line)
	}
	a.printf("Pick one when creating a project: `cargoforge up --region ID`. It can't be moved into or out of a premium region later.\n")
	return nil
}

// checkRegion: --region names a region this account can create a project
// in now, with a clear reason when it can't (the API refuses it too).
func checkRegion(ctx context.Context, client *api.Client, region string) error {
	if err := requireFlag(ctx, client, regionsFlag, "--region"); err != nil {
		return err
	}
	choices, err := fetchRegions(ctx, client)
	if err != nil {
		return err
	}
	var ids []string
	for _, r := range choices.rows() {
		ids = append(ids, r.ID)
		if r.ID != region {
			continue
		}
		switch r.Status {
		case "upgrade_required":
			return fmt.Errorf("%s runs on premium hardware, which needs the Cargo plan: upgrade in the dashboard under Billing", region)
		case "available":
			return nil
		}
		return fmt.Errorf("can't create a project in %s: it's %s", region, statusText(r.Status))
	}
	return fmt.Errorf("no region %q (choose from: %s)", region, strings.Join(ids, ", "))
}

// regionMatches: --region on a project that already exists only passes when
// it's already that project's region, since a region is chosen at creation.
func regionMatches(project *api.Project, region string) error {
	if region == "" || project == nil {
		return nil
	}
	if project.PreferredRegion != nil && *project.PreferredRegion == region {
		return nil
	}
	return fmt.Errorf("project %s already exists, and --region only applies when a project is created: create a new one in %s instead", project.Name, region)
}
