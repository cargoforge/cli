package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// `telemetry` and `traces`: what a project's apps send over OpenTelemetry
// (docs-site run/opentelemetry.md). Behind the opentelemetry flag.
const telemetryFlag = "opentelemetry"

type telemetrySettings struct {
	Enabled        bool   `json:"enabled"`
	Endpoint       string `json:"endpoint"`
	DaysKept       int    `json:"days_kept"`
	StoredBytes    int64  `json:"stored_bytes"`
	MaxStoredBytes int64  `json:"max_stored_bytes"`
	LogsKept       bool   `json:"logs_kept"`
	FromParent     bool   `json:"from_parent"`
}

type telemetryExport struct {
	ID         string   `json:"id"`
	URL        string   `json:"url"`
	Signals    []string `json:"signals"`
	LastSentAt *string  `json:"last_sent_at"`
	Failing    bool     `json:"failing"`
	LastError  *string  `json:"last_error"`
	Dropped    int64    `json:"dropped"`
}

type appMetric struct {
	Name    string `json:"name"`
	Service string `json:"service"`
	Kind    string `json:"kind"`
	Unit    string `json:"unit"`
	Series  int    `json:"series"`
}

type appMetricSeries struct {
	Service string   `json:"service"`
	Series  string   `json:"series"`
	Points  [][2]any `json:"points"`
}

type traceSummary struct {
	TraceID     string   `json:"trace_id"`
	StartedAt   string   `json:"started_at"`
	DurationMS  float64  `json:"duration_ms"`
	RootService *string  `json:"root_service"`
	RootName    *string  `json:"root_name"`
	Services    []string `json:"services"`
	Spans       int      `json:"spans"`
	Errors      int      `json:"errors"`
}

type traceSpan struct {
	ID         string         `json:"id"`
	Parent     *string        `json:"parent"`
	Service    string         `json:"service"`
	Name       string         `json:"name"`
	Kind       string         `json:"kind"`
	Start      int64          `json:"start"`
	Duration   int64          `json:"duration"`
	Error      bool           `json:"error"`
	Message    string         `json:"message"`
	Attributes map[string]any `json:"attributes"`
	Events     []any          `json:"events"`
}

type traceDetail struct {
	traceSummary
	Spans []traceSpan `json:"span_list"`
}

func (a *App) telemetryProject(ctx context.Context, name, what string) (*api.Client, *api.Project, error) {
	client, err := a.client()
	if err != nil {
		return nil, nil, err
	}
	if err := requireFlag(ctx, client, telemetryFlag, what); err != nil {
		return nil, nil, err
	}
	project, err := a.resolveProject(ctx, client, name)
	return client, project, err
}

func (a *App) telemetry(ctx context.Context, args []string) error {
	usage := "telemetry [status] | telemetry on|off | telemetry metrics [NAME] [--service NAME] [--since 3h] | telemetry send URL [--header 'Name: value'] [--only traces,metrics,logs] | telemetry test ID|URL | telemetry unsend ID|URL"
	sub, rest := "status", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "telemetry")
	projectName := projectFlag(fs, "project name or id")
	service := fs.String("service", "", "with metrics: only this service's")
	since := fs.String("since", "3h", "with metrics: from this long ago")
	only := fs.String("only", "", "with send: only these of traces, metrics and logs")
	var headers stringList
	fs.Var(&headers, "header", "with send: a header to send, like 'Authorization: Bearer KEY'; - reads it from standard input; can be repeated")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(rest, map[string]bool{"project": true, "p": true, "service": true, "since": true, "only": true, "header": true})); err != nil {
		return err
	}
	least, most := 0, 0
	switch sub {
	case "status", "on", "off":
	case "metrics":
		most = 1
	case "send", "test", "unsend":
		least, most = 1, 1
	default:
		return errors.New("usage: cargoforge " + usage)
	}
	if fs.NArg() < least || fs.NArg() > most {
		return errors.New("usage: cargoforge " + usage)
	}
	client, project, err := a.telemetryProject(ctx, *projectName, "`telemetry`")
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID)
	switch sub {
	case "on", "off":
		var now telemetrySettings
		body := map[string]bool{"enabled": sub == "on"}
		if err := client.Do(ctx, http.MethodPut, base+"/otel", body, &now, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(now)
		}
		if now.Enabled {
			a.printf("%s takes OpenTelemetry data now. Its services get the address with the next deploy: run `cargoforge up`.\n", project.Name)
		} else {
			a.printf("Turned off, and what was kept is deleted.\n")
		}
		return nil
	case "metrics":
		return a.appMetrics(ctx, client, base, fs.Arg(0), *service, *since, *asJSON)
	case "send":
		return a.telemetrySend(ctx, client, project, fs.Arg(0), headers, *only, *asJSON)
	}
	var places []telemetryExport
	if err := client.Get(ctx, base+"/otel-exports", &places); err != nil {
		return err
	}
	if sub == "status" {
		return a.telemetryStatus(ctx, client, project, places, *asJSON)
	}
	at := slices.IndexFunc(places, func(p telemetryExport) bool { return p.ID == fs.Arg(0) || p.URL == fs.Arg(0) })
	if at < 0 {
		return notFoundf("%s doesn't send to %s; see `cargoforge telemetry`", project.Name, fs.Arg(0))
	}
	path := base + "/otel-exports/" + api.Escape(places[at].ID)
	if sub == "unsend" {
		if err := client.Do(ctx, http.MethodDelete, path, nil, nil, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(places[at])
		}
		a.printf("Stopped sending to %s.\n", places[at].URL)
		return nil
	}
	var result struct {
		OK    bool    `json:"ok"`
		Error *string `json:"error"`
	}
	if err := client.Post(ctx, path+"/test", nil, &result); err != nil {
		return err
	}
	if !result.OK {
		return fmt.Errorf("the test didn't arrive: %s", orDefault(result.Error, "no reason given"))
	}
	if *asJSON {
		return a.printJSON(result)
	}
	a.printf("%s took a test.\n", places[at].URL)
	return nil
}

func (a *App) telemetryStatus(ctx context.Context, client *api.Client, project *api.Project, places []telemetryExport, asJSON bool) error {
	var now telemetrySettings
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/otel", &now); err != nil {
		return err
	}
	if asJSON {
		return a.printJSON(map[string]any{"settings": now, "sends_to": orEmpty(places)})
	}
	if !now.Enabled {
		a.printf("Off. Turn it on with `cargoforge telemetry on`.\n")
		return nil
	}
	a.printf("On: services send to %s\n", now.Endpoint)
	a.printf("Kept for %s, using %s of %s.\n", counted(now.DaysKept, "day"), humanBytes(now.StoredBytes), humanBytes(now.MaxStoredBytes))
	if !now.LogsKept {
		a.printf("Logs sent over OpenTelemetry aren't kept: turn that on with `cargoforge log-settings set --days 7`.\n")
	}
	for _, p := range places {
		state := "nothing sent yet"
		if p.Failing {
			state = "failing: " + orDefault(p.LastError, "unknown")
		} else if p.LastSentAt != nil {
			state = "last sent " + localStamp(*p.LastSentAt)
		}
		if p.Dropped > 0 {
			state += fmt.Sprintf(", %d batches dropped", p.Dropped)
		}
		a.printf("Also sends to %s (%s): %s\n  %s\n", p.URL, strings.Join(p.Signals, ", "), state, p.ID)
	}
	return nil
}

func (a *App) telemetrySend(ctx context.Context, client *api.Client, project *api.Project, to string, given []string, only string, asJSON bool) error {
	headers := map[string]string{}
	for _, header := range given {
		if header == "-" {
			line, err := bufio.NewReader(a.In).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			header = strings.TrimSpace(line)
		}
		name, value, ok := strings.Cut(header, ":")
		if !ok {
			return errors.New("write the header like 'Authorization: Bearer KEY'")
		}
		headers[strings.TrimSpace(name)] = strings.TrimSpace(value)
	}
	body := map[string]any{"url": to, "headers": headers}
	if only != "" {
		var signals []string
		for signal := range strings.SplitSeq(only, ",") {
			signals = append(signals, strings.TrimSpace(signal))
		}
		body["signals"] = signals
	}
	var made telemetryExport
	if err := client.Post(ctx, "/projects/"+api.Escape(project.ID)+"/otel-exports", body, &made); err != nil {
		return err
	}
	if asJSON {
		return a.printJSON(made)
	}
	a.printf("%s goes to %s from now on. Try it with `cargoforge telemetry test %s`.\n", strings.Join(made.Signals, ", "), made.URL, made.ID)
	return nil
}

func (a *App) appMetrics(ctx context.Context, client *api.Client, base, name, service, since string, asJSON bool) error {
	from, err := pastTime(since, time.Now())
	if err != nil {
		return err
	}
	params := url.Values{"hours": {strconv.FormatFloat(time.Since(from).Hours(), 'f', 3, 64)}}
	if name == "" {
		var found []appMetric
		if err := client.Get(ctx, base+"/app-metrics?"+params.Encode(), &found); err != nil {
			return err
		}
		found = slices.DeleteFunc(found, func(m appMetric) bool { return service != "" && m.Service != service })
		if asJSON {
			return a.printJSON(orEmpty(found))
		}
		if len(found) == 0 {
			a.printf("No metrics have arrived in this time.\n")
			return nil
		}
		rows := make([][]string, 0, len(found))
		for _, m := range found {
			rows = append(rows, []string{m.Service, m.Name, m.Kind, m.Unit, strconv.Itoa(m.Series)})
		}
		a.table([]string{"SERVICE", "METRIC", "KIND", "UNIT", "SERIES"}, rows)
		return nil
	}
	params.Set("name", name)
	if service != "" {
		params.Set("service", service)
	}
	var series []appMetricSeries
	if err := client.Get(ctx, base+"/app-metrics/points?"+params.Encode(), &series); err != nil {
		return err
	}
	if asJSON {
		return a.printJSON(orEmpty(series))
	}
	if len(series) == 0 {
		return notFoundf("no values of %s in this time; see `cargoforge telemetry metrics`", name)
	}
	rows := make([][]string, 0, len(series))
	for _, s := range series {
		var last, low, high, sum float64
		for i, point := range s.Points {
			last, _ = point[1].(float64)
			if i == 0 {
				low, high = last, last
			}
			low, high, sum = min(low, last), max(high, last), sum+last
		}
		row := []string{s.Service, s.Series}
		for _, v := range []float64{last, low, sum / float64(max(len(s.Points), 1)), high} {
			row = append(row, strconv.FormatFloat(v, 'g', 4, 64))
		}
		rows = append(rows, row)
	}
	a.table([]string{"SERVICE", "SERIES", "LAST", "LOWEST", "AVERAGE", "HIGHEST"}, rows)
	return nil
}

func (a *App) traces(ctx context.Context, args []string) error {
	usage := "traces [TRACE_ID] [--service NAME] [--name TEXT] [--errors] [--slower 500ms] [--since 1h] [--until TIME] [--limit N] [--project NAME]"
	fs := a.flags(usage, "traces")
	projectName := projectFlag(fs, "project name or id")
	service := fs.String("service", "", "only traces this service is part of")
	name := fs.String("name", "", "only those whose first span's name has this text, like 'GET /cart'")
	failed := fs.Bool("errors", false, "only traces with a failed span")
	slower := fs.String("slower", "", "only those that took at least this long, like `500ms` or 2s")
	since := fs.String("since", "", "from this long ago (`1h`, 3d) or since a time")
	until := fs.String("until", "", "up to this long ago, or up to a time")
	limit := fs.Int("limit", 20, "at most this many (up to 200)")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "service": true, "name": true, "slower": true, "since": true, "until": true, "limit": true})); err != nil {
		return err
	}
	if fs.NArg() > 1 || *limit < 1 || *limit > 200 {
		return errors.New("usage: cargoforge " + usage)
	}
	params := url.Values{"limit": {strconv.Itoa(*limit)}}
	if *slower != "" {
		d, err := time.ParseDuration(*slower)
		if err != nil || d < 0 {
			return fmt.Errorf("%q isn't a duration: write it like 500ms or 2s", *slower)
		}
		params.Set("slower_ms", strconv.FormatFloat(float64(d)/float64(time.Millisecond), 'f', -1, 64))
	}
	for key, text := range map[string]string{"since": *since, "before": *until} {
		if text == "" {
			continue
		}
		at, err := pastTime(text, time.Now())
		if err != nil {
			return err
		}
		params.Set(key, at.UTC().Format("2006-01-02T15:04:05.000000Z"))
	}
	if *service != "" {
		params.Set("service", *service)
	}
	if *name != "" {
		params.Set("name", *name)
	}
	if *failed {
		params.Set("errors", "true")
	}
	client, project, err := a.telemetryProject(ctx, *projectName, "`traces`")
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID)
	if fs.NArg() == 1 {
		var trace traceDetail
		if err := client.Get(ctx, base+"/traces/"+api.Escape(strings.ToLower(fs.Arg(0))), &trace); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(trace)
		}
		a.printTrace(trace)
		return nil
	}
	var found []traceSummary
	if err := client.Get(ctx, base+"/traces?"+params.Encode(), &found); err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(orEmpty(found))
	}
	if len(found) == 0 {
		var now telemetrySettings
		if err := client.Get(ctx, base+"/otel", &now); err == nil && !now.Enabled {
			a.printf("%s doesn't take OpenTelemetry data. Turn it on with `cargoforge telemetry on`.\n", project.Name)
			return nil
		}
		a.printf("No traces found.\n")
		return nil
	}
	rows := make([][]string, 0, len(found))
	for _, t := range found {
		errs := ""
		if t.Errors > 0 {
			errs = strconv.Itoa(t.Errors) + " failed"
		}
		rows = append(rows, []string{localStamp(t.StartedAt), t.TraceID, traceTime(t.DurationMS), strconv.Itoa(t.Spans), errs, orDefault(t.RootName, "(its first span hasn't arrived)")})
	}
	a.table([]string{"STARTED", "TRACE", "TOOK", "SPANS", "", "NAME"}, rows)
	return nil
}

func traceTime(ms float64) string {
	switch {
	case ms >= 1000:
		return strconv.FormatFloat(ms/1000, 'f', 2, 64) + "s"
	case ms >= 10:
		return strconv.FormatFloat(ms, 'f', 0, 64) + "ms"
	}
	return strconv.FormatFloat(ms, 'f', 2, 64) + "ms"
}

// printTrace shows each span under the one that caused it.
func (a *App) printTrace(trace traceDetail) {
	known := map[string]bool{}
	for _, s := range trace.Spans {
		known[s.ID] = true
	}
	under := map[string][]traceSpan{}
	var first int64
	for i, s := range trace.Spans {
		if i == 0 || s.Start < first {
			first = s.Start
		}
		parent := ""
		if s.Parent != nil && *s.Parent != s.ID && known[*s.Parent] {
			parent = *s.Parent
		}
		under[parent] = append(under[parent], s)
	}
	a.printf("%s  %s, %s in %s\n\n", localStamp(trace.StartedAt), traceTime(trace.DurationMS), counted(len(trace.Spans), "span"), strings.Join(trace.Services, ", "))
	seen := map[string]bool{}
	var rows [][]string
	var walk func(spans []traceSpan, depth int)
	walk = func(spans []traceSpan, depth int) {
		for _, s := range spans {
			if seen[s.ID] {
				continue
			}
			seen[s.ID] = true
			said := ""
			if s.Error {
				said = strings.TrimSuffix("failed: "+s.Message, ": ")
			}
			rows = append(rows, []string{"+" + traceTime(float64(s.Start-first)/1000), traceTime(float64(s.Duration) / 1000), strings.Repeat("  ", min(depth, 20)) + s.Name, s.Service, said})
			walk(under[s.ID], depth+1)
		}
	}
	walk(under[""], 0)
	walk(trace.Spans, 0) // spans that name each other as their parent
	a.table([]string{"BEGAN", "TOOK", "SPAN", "SERVICE", ""}, rows)
}

func counted(n int, what string) string {
	return strconv.Itoa(n) + " " + what + plural(n)
}

func (a *App) table(head []string, rows [][]string) {
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	for _, row := range append([][]string{head}, rows...) {
		fmt.Fprintln(w, strings.TrimRight(strings.Join(row, "\t"), "\t"))
	}
	w.Flush()
}
