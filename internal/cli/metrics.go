package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"

	"github.com/cargoforge/cli/internal/api"
)

// `metrics` and `alerts` (docs-site run/metrics.md). Behind the
// service_metrics flag.
const serviceMetricsFlag = "service_metrics"

type metricValues struct {
	Requests             int64    `json:"requests"`
	RequestsPerMinute    float64  `json:"requests_per_minute"`
	Errors4xx            int64    `json:"errors_4xx"`
	Errors5xx            int64    `json:"errors_5xx"`
	ErrorRate            *float64 `json:"error_rate"`
	LatencyP50Ms         *float64 `json:"latency_p50_ms"`
	LatencyP95Ms         *float64 `json:"latency_p95_ms"`
	LatencyP99Ms         *float64 `json:"latency_p99_ms"`
	CPUPercentOfLimit    *float64 `json:"cpu_percent_of_limit"`
	MemoryPercentOfLimit *float64 `json:"memory_percent_of_limit"`
	Restarts             int      `json:"restarts"`
}

type metricAlert struct {
	ID            string   `json:"id"`
	Summary       string   `json:"summary"`
	Service       *string  `json:"service"`
	Metric        string   `json:"metric"`
	Direction     string   `json:"direction"`
	Threshold     float64  `json:"threshold"`
	WindowMinutes int      `json:"window_minutes"`
	Email         bool     `json:"email"`
	Firing        bool     `json:"firing"`
	FiringSince   *string  `json:"firing_since"`
	FiringService *string  `json:"firing_service"`
	LastFiredAt   *string  `json:"last_fired_at"`
	LastValue     *float64 `json:"last_value"`
}

// inHours reads "1h", "24h" or "7d" as whole hours.
func inHours(text string) (int, error) {
	number, unit := text, 1
	if days, ok := strings.CutSuffix(text, "d"); ok {
		number, unit = days, 24
	} else {
		number = strings.TrimSuffix(text, "h")
	}
	n, err := strconv.Atoi(number)
	if err != nil || n < 1 || n*unit > 720 {
		return 0, fmt.Errorf("%q isn't a time to look back: write it like 1h, 24h or 7d (at most 30d)", text)
	}
	return n * unit, nil
}

func (a *App) metrics(ctx context.Context, args []string) error {
	usage := "metrics [service] [--since 1h] [--project NAME] [--json]"
	fs := a.flags(usage, "metrics")
	projectName := projectFlag(fs, "project name or id")
	since := fs.String("since", "1h", "over the last `time`: 1h, 24h, 7d")
	asJSON := a.jsonFlag(fs, "print the numbers as JSON, with one point per step")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "since": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: cargoforge " + usage)
	}
	hours, err := inHours(*since)
	if err != nil {
		return err
	}
	client, project, err := a.metricsProject(ctx, *projectName, "`metrics`")
	if err != nil {
		return err
	}
	params := url.Values{"hours": {strconv.Itoa(hours)}}
	if fs.NArg() == 1 {
		params.Set("service", fs.Arg(0))
	}
	path := "/projects/" + api.Escape(project.ID) + "/metrics?" + params.Encode()
	if *asJSON {
		var raw map[string]any
		if err := client.Get(ctx, path, &raw); err != nil {
			return err
		}
		return a.printJSON(raw)
	}
	var got struct {
		Services []struct {
			Service string       `json:"service"`
			Total   metricValues `json:"total"`
		} `json:"services"`
	}
	if err := client.Get(ctx, path, &got); err != nil {
		return err
	}
	if len(got.Services) == 0 {
		a.printf("No numbers for the last %s. They start within two minutes of a service running.\n", *since)
		return nil
	}
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "SERVICE\tREQ/MIN\tERRORS\tP50\tP95\tP99\tCPU\tMEMORY\tRESTARTS")
	for _, s := range got.Services {
		t := s.Total
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\n", s.Service,
			strconv.FormatFloat(t.RequestsPerMinute, 'f', -1, 64), shown(t.ErrorRate, "%"),
			shown(t.LatencyP50Ms, " ms"), shown(t.LatencyP95Ms, " ms"), shown(t.LatencyP99Ms, " ms"),
			shown(t.CPUPercentOfLimit, "%"), shown(t.MemoryPercentOfLimit, "%"), t.Restarts)
	}
	return w.Flush()
}

func shown(value *float64, unit string) string {
	if value == nil {
		return "-"
	}
	return strconv.FormatFloat(*value, 'f', -1, 64) + unit
}

func (a *App) metricsProject(ctx context.Context, name, what string) (*api.Client, *api.Project, error) {
	client, err := a.client()
	if err != nil {
		return nil, nil, err
	}
	if err := requireFlag(ctx, client, serviceMetricsFlag, what); err != nil {
		return nil, nil, err
	}
	project, err := a.resolveProject(ctx, client, name)
	return client, project, err
}

func (a *App) alerts(ctx context.Context, args []string) error {
	usage := "alerts [ls] | alerts add METRIC --above N|--below N [--service NAME] [--over 5m] [--no-email] | alerts rm ID"
	sub, rest := "ls", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "alerts")
	projectName := projectFlag(fs, "project name or id")
	above := fs.Float64("above", -1, "with add: alert when it's above this `number`")
	below := fs.Float64("below", -1, "with add: alert when it's below this `number` (request_rate)")
	service := fs.String("service", "", "with add: only this `service` (default: any)")
	over := fs.String("over", "5m", "with add: measured over this `time`, 5m to 60m")
	noEmail := fs.Bool("no-email", false, "with add: only send webhooks")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(rest, map[string]bool{
		"project": true, "p": true, "above": true, "below": true, "service": true, "over": true,
	})); err != nil {
		return err
	}
	wantArgs := 1
	if sub == "ls" || sub == "list" {
		wantArgs = 0
	}
	if fs.NArg() != wantArgs || !slices.Contains([]string{"ls", "list", "add", "rm"}, sub) ||
		(sub == "add") != ((*above >= 0) != (*below >= 0)) {
		return errors.New("usage: cargoforge " + usage)
	}
	minutes, err := strconv.Atoi(strings.TrimSuffix(*over, "m"))
	if err != nil {
		return fmt.Errorf("%q isn't a number of minutes: write it like 10m", *over)
	}
	client, project, err := a.metricsProject(ctx, *projectName, "`alerts`")
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/alerts"
	switch sub {
	case "add":
		body := map[string]any{
			"metric": strings.ReplaceAll(fs.Arg(0), "-", "_"), "threshold": *above, "direction": "above",
			"window_minutes": minutes, "email": !*noEmail,
		}
		if *below >= 0 {
			body["threshold"], body["direction"] = *below, "below"
		}
		if *service != "" {
			body["service"] = *service
		}
		var made metricAlert
		if err := client.Post(ctx, base, body, &made); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(made)
		}
		a.printf("Added: %s of %s.\n", made.Summary, orDefault(made.Service, "any service"))
		return nil
	case "rm":
		if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(fs.Arg(0)), nil, nil, nil); err != nil {
			return err
		}
		if a.json {
			return a.printJSON(map[string]string{"removed": fs.Arg(0)})
		}
		a.printf("Removed the alert.\n")
		return nil
	}
	var alerts []metricAlert
	if err := client.Get(ctx, base, &alerts); err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(orEmpty(alerts))
	}
	if len(alerts) == 0 {
		a.printf("No alerts. Add one with `cargoforge alerts add error_rate --above 5`.\n")
	}
	for _, alert := range alerts {
		state := "ok"
		if alert.Firing {
			state = "firing for " + orDefault(alert.FiringService, "a service")
			if alert.FiringSince != nil {
				state += " since " + localStamp(*alert.FiringSince)
			}
		}
		a.printf("%s  %s of %s: %s\n", alert.ID, alert.Summary, orDefault(alert.Service, "any service"), state)
	}
	return nil
}
