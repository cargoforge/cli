package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// `spend-caps` (docs-site account/spend-caps.md): caps per project,
// preview, branch and run. Behind the project_spend_caps flag.
const spendCapsFlag = "project_spend_caps"

type capReached struct {
	Kind       string  `json:"kind"`
	SpentCents int64   `json:"spent_cents"`
	CapCents   int64   `json:"cap_cents"`
	Branch     *string `json:"branch"`
}

type spendCaps struct {
	ProjectID                  string      `json:"project_id"`
	Kind                       string      `json:"kind"`
	SpendCapCents              *int64      `json:"spend_cap_cents"`
	PreviewSpendCapCents       *int64      `json:"preview_spend_cap_cents"`
	BranchSpendCapCents        *int64      `json:"branch_spend_cap_cents"`
	RunSpendCapCents           *int64      `json:"run_spend_cap_cents"`
	ParentPreviewSpendCapCents *int64      `json:"parent_preview_spend_cap_cents"`
	ParentBranchSpendCapCents  *int64      `json:"parent_branch_spend_cap_cents"`
	SpentCents                 int64       `json:"spent_cents"`
	Reached                    *capReached `json:"reached"`
}

// The `set` flags and the API field each one sets.
var spendCapFlags = []struct{ flag, field, usage string }{
	{"cap", "spend_cap_cents", "the project's own cap (a preview or sandbox too)"},
	{"preview", "preview_spend_cap_cents", "the cap for each of its pull request previews"},
	{"branch", "branch_spend_cap_cents", "the cap for all the previews of one branch"},
	{"run", "run_spend_cap_cents", "the cap for each cron or one-off run"},
}

// parseDollars reads "5", "5.00", "$0.50" or "off" (nil) as cents.
func parseDollars(s string) (*int64, error) {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, "off") || strings.EqualFold(s, "none") {
		return nil, nil
	}
	s = strings.TrimPrefix(s, "$")
	whole, frac, hasFrac := strings.Cut(s, ".")
	if whole == "" {
		whole = "0"
	}
	if hasFrac && (len(frac) == 0 || len(frac) > 2) {
		return nil, fmt.Errorf("%q: give dollars and up to two decimals, like 5 or 0.50, or off", s)
	}
	dollars, err := strconv.ParseInt(whole, 10, 64)
	if err != nil || dollars < 0 {
		return nil, fmt.Errorf("%q: give dollars, like 5 or 0.50, or off", s)
	}
	cents := int64(0)
	if hasFrac {
		frac += strings.Repeat("0", 2-len(frac))
		c, err := strconv.ParseInt(frac, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%q: give dollars, like 5 or 0.50, or off", s)
		}
		cents = c
	}
	total := dollars*100 + cents
	return &total, nil
}

func capText(cents *int64) string {
	if cents == nil {
		return "none"
	}
	return dollarsFromCents(*cents)
}

func (a *App) spendCaps(ctx context.Context, args []string) error {
	usage := "spend-caps [show] [--json] | spend-caps set [--cap $] [--preview $] [--branch $] [--run $]"
	sub := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := a.flags(usage, "spend-caps")
	projectName := projectFlag(fs, "project name or id")
	asJSON := fs.Bool("json", false, "print the caps as JSON")
	values := map[string]*string{}
	if sub == "set" {
		for _, f := range spendCapFlags {
			values[f.flag] = fs.String(f.flag, "", f.usage+", in dollars (off takes it off)")
		}
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (sub != "show" && sub != "set") {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, spendCapsFlag, "`spend-caps`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/spend-caps"
	var caps spendCaps
	if sub == "set" {
		body := map[string]any{}
		fs.Visit(func(f *flag.Flag) {
			for _, c := range spendCapFlags {
				if c.flag == f.Name {
					body[c.field] = f.Value.String()
				}
			}
		})
		if len(body) == 0 {
			return errors.New("nothing to set: give --cap, --preview, --branch or --run")
		}
		for field, raw := range body {
			cents, err := parseDollars(raw.(string))
			if err != nil {
				return err
			}
			if cents == nil {
				body[field] = nil
			} else {
				body[field] = *cents
			}
		}
		err = client.Do(ctx, http.MethodPut, path, body, &caps, nil)
	} else {
		err = client.Get(ctx, path, &caps)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(caps)
	}
	a.printf("%s: %s spent this billing period\n", project.Name, dollarsFromCents(caps.SpentCents))
	a.printf("  project cap:  %s\n", capText(caps.SpendCapCents))
	if caps.Kind == "preview" {
		a.printf("  per preview:  %s (set on its project)\n", capText(caps.ParentPreviewSpendCapCents))
		a.printf("  per branch:   %s (set on its project)\n", capText(caps.ParentBranchSpendCapCents))
	} else {
		a.printf("  per preview:  %s\n", capText(caps.PreviewSpendCapCents))
		a.printf("  per branch:   %s\n", capText(caps.BranchSpendCapCents))
	}
	a.printf("  per run:      %s\n", capText(caps.RunSpendCapCents))
	if r := caps.Reached; r != nil {
		what := map[string]string{"project": "its cap", "preview": "the cap per preview", "branch": "the cap per branch"}[r.Kind]
		if r.Kind == "branch" && r.Branch != nil {
			what += " (" + *r.Branch + ")"
		}
		a.printf("\nAt %s: %s of %s. It's paused until the cap is raised or the period ends.\n",
			what, dollarsFromCents(r.SpentCents), dollarsFromCents(r.CapCents))
	}
	return nil
}
