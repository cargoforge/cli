package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/cargoforge/cli/internal/api"
)

// `scale` (docs-site run/scaling.md). Behind the horizontal_autoscaling flag.
const scalingFlag = "horizontal_autoscaling"

type scaledService struct {
	Service  string   `json:"service_name"`
	Enabled  bool     `json:"enabled"`
	Min      *int     `json:"min_replicas"`
	Max      *int     `json:"max_replicas"`
	CPU      *int     `json:"target_cpu_percent"`
	Memory   *int     `json:"target_memory_percent"`
	Requests *float64 `json:"target_requests_per_second"`
	Replicas int      `json:"replicas"`
	Blocked  *string  `json:"blocked"`
	Status   *string  `json:"status"`
}

func (s scaledService) targets() string {
	var parts []string
	if s.CPU != nil {
		parts = append(parts, fmt.Sprintf("CPU %d%%", *s.CPU))
	}
	if s.Memory != nil {
		parts = append(parts, fmt.Sprintf("memory %d%%", *s.Memory))
	}
	if s.Requests != nil {
		parts = append(parts, strconv.FormatFloat(*s.Requests, 'f', -1, 64)+" req/s")
	}
	return strings.Join(parts, ", ")
}

func (a *App) scale(ctx context.Context, args []string) error {
	usage := "scale [SERVICE [--min N] [--max N] [--cpu PERCENT] [--memory PERCENT] [--requests N] | SERVICE --off] [--project NAME] [--json]"
	fs := a.flags(usage, "scale")
	projectName := projectFlag(fs, "project name or id")
	low := fs.Int("min", 1, "never fewer copies than this `number`")
	high := fs.Int("max", 0, "never more copies than this `number` (at most 10)")
	cpu := fs.Int("cpu", 0, "keep the copies' average CPU near this `percent` of the limit (default 70 with no other target)")
	memory := fs.Int("memory", 0, "keep their average memory near this `percent` of the limit")
	requests := fs.Float64("requests", 0, "keep each copy near this `number` of requests a second")
	off := fs.Bool("off", false, "stop scaling it: back to the number in the compose file")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{
		"project": true, "p": true, "min": true, "max": true, "cpu": true, "memory": true, "requests": true,
	})); err != nil {
		return err
	}
	changes := *off || *high != 0 || *low != 1 || *cpu != 0 || *memory != 0 || *requests != 0
	if fs.NArg() > 1 || (changes && fs.NArg() == 0) || (*off && *high != 0) {
		return errors.New("usage: cargoforge " + usage)
	}
	if fs.NArg() == 1 && !*off && *high == 0 && changes {
		return errors.New("add --max, the most copies it may run")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, scalingFlag, "`scale`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/scaling"
	var raw json.RawMessage
	if !changes {
		err = client.Get(ctx, path, &raw)
	} else {
		body := map[string]any{"enabled": !*off}
		if !*off {
			body["min_replicas"], body["max_replicas"] = *low, *high
			if *cpu == 0 && *memory == 0 && *requests == 0 {
				*cpu = 70
			}
			if *cpu != 0 {
				body["target_cpu_percent"] = *cpu
			}
			if *memory != 0 {
				body["target_memory_percent"] = *memory
			}
			if *requests != 0 {
				body["target_requests_per_second"] = *requests
			}
		}
		err = client.Do(ctx, http.MethodPut, path+"/"+api.Escape(fs.Arg(0)), body, &raw, nil)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(raw)
	}
	var got struct {
		Services []scaledService `json:"services"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		return err
	}
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SERVICE\tCOPIES\tLIMITS\tTARGET\tSTATUS")
	for _, s := range got.Services {
		if fs.NArg() == 1 && s.Service != fs.Arg(0) {
			continue
		}
		limits, status := "-", orDefault(s.Status, "")
		if s.Enabled && s.Min != nil && s.Max != nil {
			limits = fmt.Sprintf("%d to %d", *s.Min, *s.Max)
		} else if s.Blocked != nil {
			status = "one copy only: " + *s.Blocked
		}
		target := "-"
		if s.Enabled {
			target = s.targets()
		}
		fmt.Fprintf(w, "%s\t%d\t%s\t%s\t%s\n", s.Service, s.Replicas, limits, target, status)
	}
	return w.Flush()
}
