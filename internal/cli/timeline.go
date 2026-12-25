package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// timeline -------------------------------------------------------------------
//
// A build or deploy as a waterfall, from GET /projects/{id}/timeline: each
// step (waiting for a server, clone, build, pull, start, the waits between
// services, the test gate, the traffic switch) with how long it took, the
// cache hits, the slowest step and the one that failed. `--runs` lists the
// latest builds and deploys to pick one from. Read-only. Behind the
// run_timeline feature flag.

const timelineFlag = "run_timeline"

type timelineLayer struct {
	Step   string `json:"step"`
	Cached bool   `json:"cached"`
}

type timelineStep struct {
	Kind       string          `json:"kind"`
	Name       string          `json:"name"`
	Service    *string         `json:"service"`
	OffsetMs   int64           `json:"offset_ms"`
	DurationMs *int64          `json:"duration_ms"`
	Status     string          `json:"status"`
	Source     string          `json:"source"`
	CacheHit   *bool           `json:"cache_hit"`
	Detail     *string         `json:"detail"`
	Layers     []timelineLayer `json:"layers"`
	Slowest    bool            `json:"slowest"`
	Failing    bool            `json:"failing"`
	Running    bool            `json:"running"`
}

type runTimeline struct {
	JobID             string         `json:"job_id"`
	JobType           string         `json:"job_type"`
	Status            string         `json:"status"`
	DeploymentVersion int            `json:"deployment_version"`
	Attempt           int            `json:"attempt"`
	Attempts          []int          `json:"attempts"`
	TotalMs           *int64         `json:"total_ms"`
	Recorded          bool           `json:"recorded"`
	CacheHits         int            `json:"cache_hits"`
	CacheChecks       int            `json:"cache_checks"`
	LayersCached      int            `json:"layers_cached"`
	LayersTotal       int            `json:"layers_total"`
	LastError         *string        `json:"last_error"`
	Steps             []timelineStep `json:"steps"`
}

type timelineRun struct {
	JobID             string  `json:"job_id"`
	JobType           string  `json:"job_type"`
	Status            string  `json:"status"`
	DeploymentVersion int     `json:"deployment_version"`
	CreatedAt         string  `json:"created_at"`
	TotalMs           *int64  `json:"total_ms"`
	FailingStep       *string `json:"failing_step"`
}

func (a *App) timeline(ctx context.Context, args []string) error {
	fs := a.flags("timeline [JOB_ID] [--attempt N] [--runs] [--layers] [--project NAME] [--json]", "timeline")
	projectName := projectFlag(fs, "project name or id")
	attempt := fs.Int("attempt", 0, "an earlier try of a job that was tried again")
	runs := fs.Bool("runs", false, "list the latest builds and deploys instead")
	layers := fs.Bool("layers", false, "show each build's Dockerfile steps and their cache hits")
	asJSON := fs.Bool("json", false, "print it as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "attempt": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: cargoforge timeline [JOB_ID] [--attempt N] [--runs]")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, timelineFlag, "`cargoforge timeline`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := fmt.Sprintf("/projects/%s/timeline", api.Escape(project.ID))
	if *runs {
		var list []timelineRun
		if err := client.Get(ctx, base+"/runs", &list); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(list)
		}
		a.printRuns(project.Name, list)
		return nil
	}
	q := url.Values{}
	if fs.NArg() == 1 {
		q.Set("job_id", fs.Arg(0))
	}
	if *attempt > 0 {
		q.Set("attempt", strconv.Itoa(*attempt))
	}
	path := base
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var t runTimeline
	if err := client.Get(ctx, path, &t); err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(t)
	}
	a.printTimeline(t, *layers)
	return nil
}

func (a *App) printRuns(name string, list []timelineRun) {
	if len(list) == 0 {
		a.printf("%s has no builds or deploys yet.\n", name)
		return
	}
	for _, r := range list {
		line := fmt.Sprintf("%s  %-7s v%-4d %-9s %8s", r.JobID, r.JobType, r.DeploymentVersion, r.Status, msText(r.TotalMs))
		if r.FailingStep != nil {
			line += "  failed at: " + *r.FailingStep
		}
		a.printf("%s\n", line)
	}
	a.printf("`cargoforge timeline JOB_ID` shows one of them.\n")
}

const timelineBarWidth = 30

func (a *App) printTimeline(t runTimeline, showLayers bool) {
	head := fmt.Sprintf("%s of v%d: %s, %s", t.JobType, t.DeploymentVersion, t.Status, msText(t.TotalMs))
	if len(t.Attempts) > 1 {
		head += fmt.Sprintf(" (attempt %d of %d)", t.Attempt, len(t.Attempts))
	}
	a.printf("%s\n", head)
	total := int64(1)
	for _, s := range t.Steps {
		if end := s.OffsetMs + valueOr(s.DurationMs); end > total {
			total = end
		}
	}
	if t.TotalMs != nil && *t.TotalMs > total {
		total = *t.TotalMs
	}
	nameWidth := 12
	for _, s := range t.Steps {
		if n := len(s.Name); n > nameWidth {
			nameWidth = n
		}
	}
	if nameWidth > 34 {
		nameWidth = 34
	}
	for _, s := range t.Steps {
		mark := " "
		switch {
		case s.Failing:
			mark = "x"
		case s.Running:
			mark = ">"
		case s.Slowest:
			mark = "*"
		}
		notes := []string{}
		if s.CacheHit != nil && *s.CacheHit {
			notes = append(notes, "cached")
		}
		if n := len(s.Layers); n > 0 {
			cached := 0
			for _, l := range s.Layers {
				if l.Cached {
					cached++
				}
			}
			notes = append(notes, fmt.Sprintf("%d of %d steps cached", cached, n))
		}
		if s.Slowest {
			notes = append(notes, "slowest")
		}
		if s.Running {
			notes = append(notes, "still running")
		}
		if s.Failing && s.Detail != nil {
			notes = append(notes, "failed: "+*s.Detail)
		}
		a.printf("%s %-*s [%s] %7s  %s\n", mark, nameWidth, clip(s.Name, nameWidth),
			bar(s.OffsetMs, valueOr(s.DurationMs), total), msText(s.DurationMs), strings.Join(notes, ", "))
		if showLayers {
			for _, l := range s.Layers {
				state := "built"
				if l.Cached {
					state = "cached"
				}
				a.printf("      %-6s %s\n", state, l.Step)
			}
		}
	}
	if !t.Recorded && t.Status != "queued" && t.Status != "assigned" {
		a.printf("The server didn't send its steps for this one (it ran before the timeline was on, or its worker is older).\n")
	}
	var cache []string
	if t.CacheChecks > 0 {
		cache = append(cache, fmt.Sprintf("%d of %d images were already on the server", t.CacheHits, t.CacheChecks))
	}
	if t.LayersTotal > 0 {
		cache = append(cache, fmt.Sprintf("%d of %d build steps came from the cache", t.LayersCached, t.LayersTotal))
	}
	if len(cache) > 0 {
		a.printf("Cache: %s.\n", strings.Join(cache, "; "))
	}
}

// bar draws one step's place in the run, timelineBarWidth wide.
func bar(offset, duration, total int64) string {
	if total <= 0 {
		total = 1
	}
	start := int(offset * timelineBarWidth / total)
	length := int((duration*timelineBarWidth + total - 1) / total)
	if length < 1 {
		length = 1
	}
	if start >= timelineBarWidth {
		start = timelineBarWidth - 1
	}
	if start+length > timelineBarWidth {
		length = timelineBarWidth - start
	}
	return strings.Repeat(" ", start) + strings.Repeat("=", length) + strings.Repeat(" ", timelineBarWidth-start-length)
}

func valueOr(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

func msText(ms *int64) string {
	if ms == nil {
		return "-"
	}
	d := time.Duration(*ms) * time.Millisecond
	switch {
	case d < time.Second:
		return fmt.Sprintf("%dms", *ms)
	case d < time.Minute:
		return fmt.Sprintf("%.1fs", d.Seconds())
	default:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-3] + "..."
}
