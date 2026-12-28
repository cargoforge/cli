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
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// Kept logs, `logs --search`, `log-settings` and `log-drains` (docs-site
// run/logs.md). Behind the log_search flag.
const logSearchFlag = "log_search"

type logLine struct {
	Time         string `json:"time"`
	Service      string `json:"service"`
	Container    string `json:"container"`
	Version      int    `json:"version"`
	DeploymentID string `json:"deployment_id"`
	Text         string `json:"text"`
}

type logSettings struct {
	RetentionDays    int     `json:"retention_days"`
	MaxRetentionDays int     `json:"max_retention_days"`
	StoredBytes      int64   `json:"stored_bytes"`
	MaxStoredBytes   int64   `json:"max_stored_bytes"`
	Oldest           *string `json:"oldest"`
	FromParent       bool    `json:"from_parent"`
}

type logDrain struct {
	ID           string  `json:"id"`
	URL          string  `json:"url"`
	Format       string  `json:"format"`
	HeaderName   *string `json:"header_name"`
	LastSentAt   *string `json:"last_sent_at"`
	Failing      bool    `json:"failing"`
	LastError    *string `json:"last_error"`
	DroppedLines int64   `json:"dropped_lines"`
}

// pastTime reads "2h", "3d" (that long ago) or a time like
// 2027-01-31T09:30:00Z.
func pastTime(text string, now time.Time) (time.Time, error) {
	if days, ok := strings.CutSuffix(text, "d"); ok {
		if n, err := strconv.ParseFloat(days, 64); err == nil && n >= 0 {
			return now.Add(-time.Duration(n * 24 * float64(time.Hour))), nil
		}
	}
	if d, err := time.ParseDuration(text); err == nil && d >= 0 {
		return now.Add(-d), nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04", "2006-01-02"} {
		if at, err := time.ParseInLocation(layout, text, time.Local); err == nil {
			return at, nil
		}
	}
	return time.Time{}, fmt.Errorf("%q isn't a time: write it like 2h, 3d or 2027-01-31T09:30:00Z", text)
}

type logQuery struct {
	text, service, since, until string
	limit                       int
}

func (a *App) searchLogs(ctx context.Context, client *api.Client, project *api.Project, q logQuery) error {
	if err := requireFlag(ctx, client, logSearchFlag, "`logs --search`"); err != nil {
		return err
	}
	params := url.Values{"q": {q.text}}
	if q.service != "" {
		params.Set("service", q.service)
	}
	for name, text := range map[string]string{"since": q.since, "before": q.until} {
		if text == "" {
			continue
		}
		at, err := pastTime(text, time.Now())
		if err != nil {
			return err
		}
		params.Set(name, at.UTC().Format("2006-01-02T15:04:05.000000Z"))
	}
	var lines []logLine
	more := false
	for {
		params.Set("limit", strconv.Itoa(min(q.limit-len(lines), 1000)))
		var page struct {
			Lines  []logLine `json:"lines"`
			Before *string   `json:"before"`
		}
		if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/logs/search?"+params.Encode(), &page); err != nil {
			return err
		}
		lines = append(lines, page.Lines...)
		more = page.Before != nil
		if !more || len(lines) >= q.limit {
			break
		}
		params.Set("before", *page.Before)
	}
	slices.Reverse(lines) // oldest first, as logs read
	if a.json {
		return a.printJSON(map[string]any{"project": project, "lines": orEmpty(lines), "more": more})
	}
	if len(lines) == 0 {
		var settings logSettings
		if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/log-settings", &settings); err == nil && settings.RetentionDays == 0 {
			a.printf("This project doesn't keep its logs, so there's nothing to search. Turn it on with `cargoforge log-settings set --days %d`.\n", min(7, settings.MaxRetentionDays))
			return nil
		}
		a.printf("Nothing found.\n")
		return nil
	}
	for _, line := range lines {
		a.printf("%s %s | %s\n", localStamp(line.Time), line.Container, line.Text)
	}
	if more {
		fmt.Fprintf(a.Err, "[there are older lines too: use --limit or --until]\n")
	}
	return nil
}

func orEmpty[T any](items []T) []T {
	if items == nil {
		return []T{}
	}
	return items
}

func localStamp(text string) string {
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		return text
	}
	return at.Local().Format("2006-01-02 15:04:05.000")
}

func (a *App) logSettings(ctx context.Context, args []string) error {
	usage := "log-settings [show] [--json] | log-settings set --days N"
	sub, rest := "show", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "log-settings")
	projectName := projectFlag(fs, "project name or id")
	days := fs.Int("days", -1, "with set: keep logs for this many `days`; 0 turns it off and deletes them")
	asJSON := a.jsonFlag(fs, "print the settings as JSON")
	if err := fs.Parse(rest); err != nil {
		return err
	}
	if fs.NArg() > 0 || (sub != "show" && sub != "set") || (sub == "set") != (*days >= 0) {
		return errors.New("usage: cargoforge " + usage)
	}
	client, project, err := a.logsProject(ctx, *projectName, "`log-settings`")
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/log-settings"
	var got logSettings
	if sub == "set" {
		err = client.Do(ctx, http.MethodPut, path, map[string]int{"retention_days": *days}, &got, nil)
	} else {
		err = client.Get(ctx, path, &got)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(got)
	}
	if got.RetentionDays == 0 {
		a.printf("%s doesn't keep its logs. `cargoforge log-settings set --days N` turns it on (up to %d).\n", project.Name, got.MaxRetentionDays)
		return nil
	}
	a.printf("%s keeps its logs for %d days: %s of %s used.\n", project.Name, got.RetentionDays, humanBytes(got.StoredBytes), humanBytes(got.MaxStoredBytes))
	return nil
}

func (a *App) logsProject(ctx context.Context, name, what string) (*api.Client, *api.Project, error) {
	client, err := a.client()
	if err != nil {
		return nil, nil, err
	}
	if err := requireFlag(ctx, client, logSearchFlag, what); err != nil {
		return nil, nil, err
	}
	project, err := a.resolveProject(ctx, client, name)
	return client, project, err
}

func (a *App) logDrains(ctx context.Context, args []string) error {
	usage := "log-drains [ls] | log-drains add URL [--format json|loki] [--header 'Name: value'] | log-drains rm ID|URL | log-drains test ID|URL"
	sub, rest := "ls", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "log-drains")
	projectName := projectFlag(fs, "project name or id")
	format := fs.String("format", "json", "with add: `json` (an array of objects) or loki")
	header := fs.String("header", "", "with add: a header to send, like 'Authorization: Bearer KEY'; - reads it from standard input")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(rest, map[string]bool{"project": true, "p": true, "format": true, "header": true})); err != nil {
		return err
	}
	wantArgs := 1
	if sub == "ls" || sub == "list" {
		wantArgs = 0
	}
	if fs.NArg() != wantArgs || !slices.Contains([]string{"ls", "list", "add", "rm", "test"}, sub) {
		return errors.New("usage: cargoforge " + usage)
	}
	client, project, err := a.logsProject(ctx, *projectName, "`log-drains`")
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/log-drains"
	if sub == "add" {
		body := map[string]string{"url": fs.Arg(0), "format": *format}
		if *header == "-" {
			line, err := bufio.NewReader(a.In).ReadString('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return err
			}
			*header = strings.TrimSpace(line)
		}
		if *header != "" {
			name, value, ok := strings.Cut(*header, ":")
			if !ok {
				return errors.New("write the header like 'Authorization: Bearer KEY'")
			}
			body["header_name"], body["header_value"] = strings.TrimSpace(name), strings.TrimSpace(value)
		}
		var made logDrain
		if err := client.Post(ctx, base, body, &made); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(made)
		}
		a.printf("New output of %s goes to %s from now on. Try it with `cargoforge log-drains test %s`.\n", project.Name, made.URL, made.ID)
		return nil
	}
	var drains []logDrain
	if err := client.Get(ctx, base, &drains); err != nil {
		return err
	}
	if wantArgs == 0 {
		if *asJSON {
			return a.printJSON(orEmpty(drains))
		}
		if len(drains) == 0 {
			a.printf("No log drains. Add one with `cargoforge log-drains add URL`.\n")
		}
		for _, d := range drains {
			a.printf("%s  %s (%s)  %s\n", d.ID, d.URL, d.Format, drainState(d))
		}
		return nil
	}
	at := slices.IndexFunc(drains, func(d logDrain) bool { return d.ID == fs.Arg(0) || d.URL == fs.Arg(0) })
	if at < 0 {
		return notFoundf("%s isn't a log drain of %s; see `cargoforge log-drains`", fs.Arg(0), project.Name)
	}
	path := base + "/" + api.Escape(drains[at].ID)
	if sub == "rm" {
		if err := client.Do(ctx, http.MethodDelete, path, nil, nil, nil); err != nil {
			return err
		}
		a.printf("Stopped sending logs to %s.\n", drains[at].URL)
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
		return fmt.Errorf("the test line didn't arrive: %s", orDefault(result.Error, "no reason given"))
	}
	if *asJSON {
		return a.printJSON(result)
	}
	a.printf("%s took a test line.\n", drains[at].URL)
	return nil
}

func drainState(d logDrain) string {
	state := "nothing sent yet"
	if d.Failing {
		state = "failing: " + orDefault(d.LastError, "unknown")
	} else if d.LastSentAt != nil {
		state = "last sent " + localStamp(*d.LastSentAt)
	}
	if d.DroppedLines > 0 {
		state += fmt.Sprintf(", %d lines dropped", d.DroppedLines)
	}
	return state
}
