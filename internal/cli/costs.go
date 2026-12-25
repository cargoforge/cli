package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// `costs` (docs-site account/cost-breakdown.md): what a project cost, per
// version, run, preview and branch. Behind the cost_breakdown flag.
const costsFlag = "cost_breakdown"

type costTotals struct {
	CostCents       int64 `json:"cost_cents"`
	PeriodCostCents int64 `json:"period_cost_cents"`
	Seconds         int64 `json:"seconds"`
}

type projectCosts struct {
	ProjectID       string     `json:"project_id"`
	Kind            string     `json:"kind"`
	ExpiresAt       *time.Time `json:"expires_at"`
	PeriodStartedAt *time.Time `json:"period_started_at"`
	Total           costTotals `json:"total"`
	Services        costTotals `json:"services"`
	Runs            costTotals `json:"runs"`
	Versions        []struct {
		Version         int       `json:"version"`
		CreatedAt       time.Time `json:"created_at"`
		CostCents       int64     `json:"cost_cents"`
		PeriodCostCents int64     `json:"period_cost_cents"`
		Seconds         int64     `json:"seconds"`
	} `json:"versions"`
	CronJobs []struct {
		Name      string `json:"name"`
		CostCents int64  `json:"cost_cents"`
		Runs      int    `json:"runs"`
	} `json:"cron_jobs"`
	Previews []struct {
		PRNumber  *int    `json:"pr_number"`
		Branch    *string `json:"branch"`
		Open      bool    `json:"open"`
		CostCents int64   `json:"cost_cents"`
	} `json:"previews"`
	Branches []struct {
		Branch    *string `json:"branch"`
		CostCents int64   `json:"cost_cents"`
		Previews  int     `json:"previews"`
	} `json:"branches"`
}

func dollarsFromCents(cents int64) string {
	return fmt.Sprintf("$%d.%02d", cents/100, cents%100)
}

func (a *App) costs(ctx context.Context, args []string) error {
	usage := "costs [--project NAME] [--json]"
	fs := a.flags(usage, "costs")
	projectName := projectFlag(fs, "project name or id")
	asJSON := fs.Bool("json", false, "print the costs as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, costsFlag, "`costs`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var c projectCosts
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/costs", &c); err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(c)
	}
	header := fmt.Sprintf("%s: %s in total, %s this billing period", project.Name,
		dollarsFromCents(c.Total.CostCents), dollarsFromCents(c.Total.PeriodCostCents))
	if c.Kind == "sandbox" && c.ExpiresAt != nil {
		header += fmt.Sprintf(" (a sandbox, ends %s)", c.ExpiresAt.Local().Format("2006-01-02 15:04"))
	}
	a.printf("%s\n", header)
	a.printf("  services %s, runs %s\n", dollarsFromCents(c.Services.CostCents), dollarsFromCents(c.Runs.CostCents))
	if len(c.Versions) > 0 {
		a.printf("\nVersions:\n")
		for _, v := range c.Versions {
			a.printf("  v%-4d %s  %s  %s awake\n", v.Version, v.CreatedAt.Local().Format("2006-01-02 15:04"),
				dollarsFromCents(v.CostCents), (time.Duration(v.Seconds) * time.Second).String())
		}
	}
	if len(c.CronJobs) > 0 {
		a.printf("\nRuns:\n")
		for _, j := range c.CronJobs {
			a.printf("  %-24s %s  %d run(s)\n", j.Name, dollarsFromCents(j.CostCents), j.Runs)
		}
	}
	if len(c.Previews) > 0 {
		a.printf("\nPreviews:\n")
		for _, p := range c.Previews {
			state := "closed"
			if p.Open {
				state = "open"
			}
			pr := "?"
			if p.PRNumber != nil {
				pr = fmt.Sprint(*p.PRNumber)
			}
			a.printf("  #%-5s %-30s %-6s %s\n", pr, orDash(p.Branch), state, dollarsFromCents(p.CostCents))
		}
	}
	if len(c.Branches) > 0 {
		a.printf("\nBranches:\n")
		for _, b := range c.Branches {
			a.printf("  %-30s %s\n", orDash(b.Branch), dollarsFromCents(b.CostCents))
		}
	}
	return nil
}

func orDash(s *string) string {
	if s == nil || strings.TrimSpace(*s) == "" {
		return "-"
	}
	return *s
}
