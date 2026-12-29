package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/cargoforge/cli/internal/api"
)

// `rollout` (docs-site run/rollouts.md). Behind the canary_rollouts flag.
const rolloutsFlag = "canary_rollouts"

type rolloutSettings struct {
	Enabled      bool    `json:"enabled"`
	Steps        []int   `json:"steps"`
	StepMinutes  int     `json:"step_minutes"`
	MaxErrorRate float64 `json:"max_error_rate"`
	MaxSlowdown  *int    `json:"max_slowdown"`
	LastNote     *string `json:"last_note,omitempty"`
}

type rolloutState struct {
	Settings rolloutSettings `json:"settings"`
	Rollouts []struct {
		Status        string  `json:"status"`
		Version       int     `json:"version"`
		StableVersion int     `json:"stable_version"`
		Share         int     `json:"share"`
		Steps         []int   `json:"steps"`
		Step          int     `json:"step"`
		Reason        *string `json:"reason"`
		Traffic       []struct {
			Service   string   `json:"service"`
			Canary    bool     `json:"canary"`
			Requests  int      `json:"requests"`
			ErrorRate *float64 `json:"error_rate"`
			P95       *float64 `json:"latency_p95_ms"`
		} `json:"traffic"`
	} `json:"rollouts"`
}

// parseSteps reads "10,50" or "10%,50%".
func parseSteps(text string) ([]int, error) {
	var steps []int
	for _, part := range strings.Split(text, ",") {
		step, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(part), "%"))
		if err != nil {
			return nil, fmt.Errorf("--steps takes percentages, like 10,50: %q isn't one", part)
		}
		steps = append(steps, step)
	}
	return steps, nil
}

func (a *App) rollout(ctx context.Context, args []string) error {
	usage := "rollout [status | on [--steps 10,50] [--minutes N] [--max-errors PERCENT] [--max-slowdown PERCENT] | off | promote | rollback] [--project NAME] [--json]"
	fs := a.flags(usage, "rollout")
	projectName := projectFlag(fs, "project name or id")
	steps := fs.String("steps", "", "the new version's share of the traffic at each step, in `percent`")
	minutes := fs.Int("minutes", 0, "how many `minutes` each step takes")
	maxErrors := fs.Float64("max-errors", 0, "roll back when more than this `percent` of its requests fail")
	slowdown := fs.Int("max-slowdown", 0, "roll back when its 95th percentile is this `percent` slower (0: don't look)")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{
		"project": true, "p": true, "steps": true, "minutes": true, "max-errors": true, "max-slowdown": true,
	})); err != nil {
		return err
	}
	what := "status"
	if fs.NArg() > 0 {
		what = fs.Arg(0)
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	settings := given["steps"] || given["minutes"] || given["max-errors"] || given["max-slowdown"]
	known := map[string]bool{"status": true, "on": true, "off": true, "promote": true, "rollback": true}
	if fs.NArg() > 1 || !known[what] || (settings && what != "on") {
		return errors.New("usage: cargoforge " + usage)
	}
	var wanted []int
	if given["steps"] {
		var err error
		if wanted, err = parseSteps(*steps); err != nil {
			return err
		}
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, rolloutsFlag, "`rollout`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/rollouts"
	var raw json.RawMessage
	switch what {
	case "status":
		err = client.Get(ctx, path, &raw)
	case "promote", "rollback":
		err = client.Do(ctx, http.MethodPost, path+"/"+what, nil, &raw, nil)
	default:
		// What isn't given stays as it is.
		var now rolloutState
		if err := client.Get(ctx, path, &now); err != nil {
			return err
		}
		next := now.Settings
		next.Enabled, next.LastNote = what == "on", nil
		if given["steps"] {
			next.Steps = wanted
		}
		if given["minutes"] {
			next.StepMinutes = *minutes
		}
		if given["max-errors"] {
			next.MaxErrorRate = *maxErrors
		}
		if given["max-slowdown"] {
			next.MaxSlowdown = nil
			if *slowdown != 0 {
				next.MaxSlowdown = slowdown
			}
		}
		err = client.Do(ctx, http.MethodPut, path+"/settings", next, &raw, nil)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(raw)
	}
	var got rolloutState
	if err := json.Unmarshal(raw, &got); err != nil {
		return err
	}
	return a.printRollout(got)
}

func (a *App) printRollout(got rolloutState) error {
	s := got.Settings
	if !s.Enabled {
		fmt.Fprintln(a.Out, "New versions go live all at once.")
	} else {
		var steps []string
		for _, step := range s.Steps {
			steps = append(steps, strconv.Itoa(step)+"%")
		}
		limit := "at most " + strconv.FormatFloat(s.MaxErrorRate, 'f', -1, 64) + "% failed requests"
		if s.MaxSlowdown != nil {
			limit += fmt.Sprintf(", %d%% slower", *s.MaxSlowdown)
		}
		fmt.Fprintf(a.Out, "New versions get %s of the traffic, %d minutes each, then all of it (%s).\n",
			strings.Join(steps, ", "), s.StepMinutes, limit)
	}
	if s.LastNote != nil {
		fmt.Fprintln(a.Out, *s.LastNote)
	}
	if len(got.Rollouts) == 0 {
		return nil
	}
	r := got.Rollouts[0]
	switch r.Status {
	case "starting":
		fmt.Fprintf(a.Out, "\nVersion %d is starting; all traffic goes to version %d.\n", r.Version, r.StableVersion)
	case "running":
		fmt.Fprintf(a.Out, "\nVersion %d gets %d%% (step %d of %d), version %d the rest.\n",
			r.Version, r.Share, r.Step+1, len(r.Steps), r.StableVersion)
	default:
		fmt.Fprintf(a.Out, "\nLast: version %d was %s: %s.\n",
			r.Version, strings.ReplaceAll(r.Status, "_", " "), orDefault(r.Reason, ""))
	}
	if len(r.Traffic) == 0 {
		return nil
	}
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SERVICE\tVERSION\tREQUESTS\tFAILED\tP95")
	for _, t := range r.Traffic {
		version, failed, p95 := r.StableVersion, "-", "-"
		if t.Canary {
			version = r.Version
		}
		if t.ErrorRate != nil {
			failed = strconv.FormatFloat(*t.ErrorRate, 'f', -1, 64) + "%"
		}
		if t.P95 != nil {
			p95 = fmt.Sprintf("%.0f ms", *t.P95)
		}
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\t%s\n", t.Service, version, t.Requests, failed, p95)
	}
	return w.Flush()
}
