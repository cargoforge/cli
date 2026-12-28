package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/sse"
)

// status ---------------------------------------------------------------------

func (a *App) status(ctx context.Context, args []string) error {
	fs := a.flags("status [--project NAME] [--json]", "status")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the project, its current deployment and its addresses as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	if *asJSON {
		out := map[string]any{"project": project, "deployment": nil, "endpoints": []api.Endpoint{}}
		if d, err := currentDeployment(ctx, client, project); err == nil {
			out["deployment"] = d
		}
		var endpoints []api.Endpoint
		if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/endpoints", &endpoints); err != nil {
			return err
		}
		if endpoints != nil {
			out["endpoints"] = endpoints
		}
		return a.printJSON(out)
	}
	a.printf("%s (%s)\n", project.Name, project.Status)
	if project.ExpiresAt != nil {
		a.printf("  sandbox, deleted %s\n", expiryText(*project.ExpiresAt))
	}
	if project.Status == "parked" && project.ParkedBy != nil && *project.ParkedBy == "system" {
		a.printf("  archived because it wasn't used for a while; bring it back with `cargoforge restore`\n")
	} else if project.IdleArchiveAt != nil {
		a.printf("  will be archived on %s because it isn't being used; `cargoforge keep` keeps it\n",
			project.IdleArchiveAt.Local().Format("Jan 2"))
	}
	d, err := currentDeployment(ctx, client, project)
	if err != nil {
		a.printf("  %s\n", err)
		return nil
	}
	a.printf("  version %d: %s\n", d.Version, describe(*d))
	if problem := d.Problem(); problem != "" {
		a.printf("  problem: %s\n", problem)
	}
	return a.printEndpoints(ctx, client, project)
}

// open -----------------------------------------------------------------------

func (a *App) open(ctx context.Context, args []string) error {
	fs := a.flags("open [service] [--project NAME] [--json]", "open")
	projectName := projectFlag(fs, "project name or id")
	a.jsonFlag(fs, "print the service's address as JSON instead of opening it")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var endpoints []api.Endpoint
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/endpoints", &endpoints); err != nil {
		return err
	}
	web := endpoints
	names := make([]string, 0, len(web))
	for _, e := range web {
		names = append(names, e.ServiceName)
	}
	service, err := pickService(dedupe(names), fs.Arg(0))
	if err != nil {
		if len(web) == 0 {
			return notFoundf("nothing to open: no service publishes a port")
		}
		return err
	}
	for _, e := range web {
		if e.ServiceName == service {
			if a.json {
				return a.printJSON(map[string]any{"project": project, "service": service, "url": e.URL()})
			}
			a.printf("%s\n", e.URL())
			_ = a.OpenBrowser(e.URL())
			return nil
		}
	}
	return nil
}

func dedupe(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// restart / stop / start ----------------------------------------------------

func lifecycle(action string) func(*App, context.Context, []string) error {
	return func(a *App, ctx context.Context, args []string) error {
		fs := a.flags(action+" [--project NAME] [--json]", action)
		projectName := projectFlag(fs, "project name or id")
		a.jsonFlag(fs, "print the project and the deployment it acted on as JSON")
		if err := fs.Parse(args); err != nil {
			return err
		}
		client, err := a.client()
		if err != nil {
			return err
		}
		project, err := a.resolveProject(ctx, client, *projectName)
		if err != nil {
			return err
		}
		d, err := currentDeployment(ctx, client, project)
		if err != nil {
			return err
		}
		path := fmt.Sprintf("/projects/%s/deployments/%s/%s", api.Escape(project.ID), api.Escape(d.ID), action)
		if err := client.Post(ctx, path, nil, nil); err != nil {
			return err
		}
		past := map[string]string{"restart": "Restarting", "stop": "Stopping", "start": "Starting"}[action]
		if a.json {
			return a.printJSON(map[string]any{"action": action, "project": project, "deployment": d})
		}
		a.printf("%s %s (version %d).\n", past, project.Name, d.Version)
		return nil
	}
}

// logs -----------------------------------------------------------------------

func (a *App) logs(ctx context.Context, args []string) error {
	fs := a.flags("logs [service] [-f] [--tail N] [--search TEXT [--since 2h] [--until TIME] [--limit N]] [--project NAME] [--json]", "logs")
	follow := fs.Bool("f", false, "follow: keep showing new lines")
	tail := fs.Int("tail", 0, "only the last N lines of each service")
	search := fs.String("search", "", "find `text` in the logs the project keeps, across versions (see log-settings)")
	since := fs.String("since", "", "with --search, or on its own: kept logs from this `time` on (2h, 3d, 2027-01-31T09:30:00Z)")
	until := fs.String("until", "", "the same, up to this `time`")
	limit := fs.Int("limit", 200, "with --search, --since or --until: at most this many lines, the newest")
	projectName := projectFlag(fs, "project name or id")
	a.jsonFlag(fs, "print {service: text} as JSON; with -f, one JSON object per line as it comes")
	if err := fs.Parse(interspersed(args, map[string]bool{"tail": true, "project": true, "p": true,
		"search": true, "since": true, "until": true, "limit": true})); err != nil {
		return err
	}
	kept := *search != "" || *since != "" || *until != ""
	if kept && (*follow || *tail != 0 || *limit < 1) {
		return errors.New("--search, --since and --until read kept logs: they don't go with -f or --tail, and --limit starts at 1")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	if kept {
		return a.searchLogs(ctx, client, project, logQuery{*search, fs.Arg(0), *since, *until, *limit})
	}
	d, err := currentDeployment(ctx, client, project)
	if err != nil {
		return err
	}
	if *follow {
		names, err := serviceNames(ctx, client, project, d)
		if err != nil {
			return err
		}
		service, err := pickService(names, fs.Arg(0))
		if err != nil {
			return err
		}
		return a.followLogs(ctx, client, project, d, service)
	}
	return a.fetchLogs(ctx, client, project, d, fs.Arg(0), *tail)
}

// lastLines is the last n lines of text (all of it when n <= 0).
func lastLines(text string, n int) string {
	if n <= 0 {
		return text
	}
	trimmed := strings.TrimSuffix(text, "\n")
	lines := strings.Split(trimmed, "\n")
	if len(lines) <= n {
		return text
	}
	return strings.Join(lines[len(lines)-n:], "\n") + "\n"
}

func (a *App) fetchLogs(ctx context.Context, client *api.Client, project *api.Project, d *api.Deployment, service string, tail int) error {
	base := fmt.Sprintf("/projects/%s/deployments/%s/logs", api.Escape(project.ID), api.Escape(d.ID))
	var job api.LogsJob
	if err := client.Post(ctx, base, nil, &job); err != nil {
		return err
	}
	done := a.waiting("Fetching the logs")
	defer done()
	deadline := time.Now().Add(2 * time.Minute)
	for job.Status != "succeeded" && job.Status != "failed" {
		if time.Now().After(deadline) {
			return errors.New("the logs didn't arrive in time; try again, or `cargoforge logs -f`")
		}
		if err := a.Sleep(ctx, time.Second); err != nil {
			return err
		}
		if err := client.Get(ctx, base+"/"+api.Escape(job.JobID), &job); err != nil {
			return err
		}
	}
	if job.Status == "failed" {
		if job.Error != nil {
			return errors.New(*job.Error)
		}
		return errors.New("fetching the logs failed")
	}
	done()
	names := sortedKeys(job.Logs)
	if service != "" {
		if _, ok := job.Logs[service]; !ok {
			return notFoundf("no service %q; the services are: %s", service, strings.Join(names, ", "))
		}
		names = []string{service}
	}
	if a.json {
		logs := map[string]string{}
		for _, name := range names {
			logs[name] = lastLines(job.Logs[name], tail)
		}
		return a.printJSON(map[string]any{"project": project, "deployment": d, "logs": logs})
	}
	for _, name := range names {
		if len(names) > 1 {
			a.printf("==> %s <==\n", name)
		}
		text := lastLines(job.Logs[name], tail)
		a.printf("%s", text)
		if text != "" && !strings.HasSuffix(text, "\n") {
			a.printf("\n")
		}
	}
	return nil
}

func (a *App) followLogs(ctx context.Context, client *api.Client, project *api.Project, d *api.Deployment, service string) error {
	path := fmt.Sprintf("/projects/%s/deployments/%s/log-streams", api.Escape(project.ID), api.Escape(d.ID))
	var stream api.StreamOpened
	if err := client.Post(ctx, path, map[string]string{"service": service}, &stream); err != nil {
		return err
	}
	stop := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = client.Do(closeCtx, http.MethodDelete,
			"/log-streams/"+api.Escape(stream.ID)+"?token="+api.Escape(stream.Token), nil, nil, nil)
	}
	defer stop()

	after := 0
	for {
		resp, err := client.Stream(ctx, fmt.Sprintf("/log-streams/%s/events?token=%s&after=%d",
			api.Escape(stream.ID), api.Escape(stream.Token), after))
		if err != nil {
			return err
		}
		var endReason string
		readErr := sse.Read(resp.Body, func(ev sse.Event) bool {
			switch ev.Name {
			case "logs":
				var payload struct {
					Text string `json:"text"`
				}
				if json.Unmarshal([]byte(ev.Data), &payload) == nil {
					if a.json {
						a.printLine(map[string]string{"service": service, "text": payload.Text})
					} else {
						fmt.Fprint(a.Out, payload.Text)
					}
				}
				if id, err := strconv.Atoi(ev.ID); err == nil {
					after = id
				}
			case "end":
				var payload struct {
					Reason string `json:"reason"`
				}
				_ = json.Unmarshal([]byte(ev.Data), &payload)
				endReason = payload.Reason
				return false
			}
			return true
		})
		resp.Body.Close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		switch {
		case endReason == "reconnect", endReason == "" && (readErr == nil || errors.Is(readErr, io.ErrUnexpectedEOF)):
			continue // the server ends a view after a while; pick up where it left off
		case endReason != "":
			if a.json {
				a.printLine(map[string]string{"service": service, "end": endReason})
				return nil
			}
			fmt.Fprintf(a.Err, "[%s]\n", endReason)
			return nil
		default:
			return readErr
		}
	}
}

// env ------------------------------------------------------------------------

func (a *App) env(ctx context.Context, args []string) error {
	usage := "env ls | env set KEY=VALUE... | env set KEY < file | env unset KEY... | env inherit on|off --for preview|sandbox"
	if len(args) == 0 || asksForHelp(args) {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "env")
	projectName := projectFlag(fs, "project name or id")
	set := fs.String("for", "", "preview or sandbox: the variables new previews or `sandbox`es get, instead of the project's own")
	asJSON := a.jsonFlag(fs, "print the result as JSON (names only: values are write-only)")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{"project": true, "p": true, "for": true})); err != nil {
		return err
	}
	switch *set {
	case "", "production", "preview", "sandbox":
	default:
		return usagef("--for takes preview or sandbox, not %q", *set)
	}
	scoped := *set == "preview" || *set == "sandbox"
	if args[0] == "inherit" && !scoped {
		return usagef("env inherit needs --for preview or --for sandbox")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if scoped {
		if err := requireFlag(ctx, client, "variable_sets", "`env --for`"); err != nil {
			return err
		}
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/env-vars"
	takesEffect := "It takes effect on the next deploy: `cargoforge up` (or `cargoforge restart`)."
	if scoped {
		base = "/projects/" + api.Escape(project.ID) + "/variable-sets/" + *set
		takesEffect = "Every " + *set + " made from now on gets it."
		if args[0] == "ls" || args[0] == "list" || args[0] == "inherit" {
			return a.variableSet(ctx, client, base, *set, args[0], fs.Args(), *asJSON)
		}
	}
	switch args[0] {
	case "ls", "list":
		var vars []api.EnvVar
		if err := client.Get(ctx, base, &vars); err != nil {
			return err
		}
		if *asJSON {
			if vars == nil {
				vars = []api.EnvVar{}
			}
			return a.printJSON(vars)
		}
		if len(vars) == 0 {
			a.printf("No environment variables. Set one with `cargoforge env set KEY=VALUE`.\n")
			return nil
		}
		for _, v := range vars {
			a.printf("%s\n", v.Key)
		}
		a.printf("(Values are write-only: they're never shown again.)\n")
		return nil
	case "set":
		if fs.NArg() == 0 {
			return errors.New("usage: cargoforge " + usage)
		}
		var set []string
		for _, arg := range fs.Args() {
			key, value, hasValue := strings.Cut(arg, "=")
			if !hasValue {
				if fs.NArg() > 1 || a.Interactive {
					return fmt.Errorf("%s: give it as KEY=VALUE, or pipe the value in: cargoforge env set %s < file", arg, arg)
				}
				data, err := io.ReadAll(io.LimitReader(a.in, 65537))
				if err != nil {
					return err
				}
				value = strings.TrimSuffix(string(data), "\n")
			}
			if err := client.Do(ctx, http.MethodPut, base+"/"+api.Escape(key), map[string]string{"value": value}, nil, nil); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			a.printf("Set %s.\n", key)
			set = append(set, key)
		}
		a.printf("%s\n", takesEffect)
		if *asJSON {
			return a.printJSON(map[string]any{"project": project, "set": set})
		}
		return nil
	case "unset", "rm":
		if fs.NArg() == 0 {
			return errors.New("usage: cargoforge " + usage)
		}
		var unset []string
		for _, key := range fs.Args() {
			if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(key), nil, nil, nil); err != nil {
				return fmt.Errorf("%s: %w", key, err)
			}
			a.printf("Unset %s.\n", key)
			unset = append(unset, key)
		}
		if *asJSON {
			return a.printJSON(map[string]any{"project": project, "unset": unset})
		}
		return nil
	}
	return errors.New("usage: cargoforge " + usage)
}

// cron -----------------------------------------------------------------------

func (a *App) cron(ctx context.Context, args []string) error {
	usage := "cron ls | cron run NAME | cron logs NAME | cron download NAME [RUN_ID] [-o FILE] | cron show NAME | " +
		"cron create NAME --image IMAGE --schedule CRON [--command CMD] [--in-project] | " +
		"cron set NAME [--schedule CRON] [--image IMAGE] [--command CMD]... | cron pause NAME | cron resume NAME"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "cron")
	spec := cronSpecFlags(fs)
	out := fs.String("o", "", "with download: the `file` to save to")
	asJSON := a.jsonFlag(fs, "with ls, show, create or set: print the result as JSON")
	if err := fs.Parse(interspersed(args[1:], cronValueFlags)); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if cronManaging[args[0]] {
		return a.cronManage(ctx, client, args[0], fs.Args(), spec, *asJSON)
	}
	var jobs []api.CronJob
	if err := client.Get(ctx, "/cron-jobs", &jobs); err != nil {
		return err
	}
	find := func(name string) (*api.CronJob, error) {
		for _, j := range jobs {
			if j.Name == name || j.ID == name {
				return &j, nil
			}
		}
		return nil, fmt.Errorf("no cron job %q (see `cargoforge cron ls`)", name)
	}
	switch args[0] {
	case "ls", "list":
		if *asJSON {
			if jobs == nil {
				jobs = []api.CronJob{}
			}
			return a.printJSON(jobs)
		}
		if len(jobs) == 0 {
			a.printf("No cron jobs. Add x-cargoforge.schedule to a service, or create one with `cargoforge cron create`.\n")
			return nil
		}
		for _, j := range jobs {
			next := "-"
			if j.NextRunAt != nil && j.Enabled {
				next = j.NextRunAt.Local().Format("2 Jan 15:04")
			}
			last := "-"
			if j.LastResult != nil {
				last = *j.LastResult
			}
			state := ""
			if !j.Enabled {
				state = " (off)"
			}
			a.printf("%-24s %-16s next %-13s last %s%s\n", j.Name, j.Schedule, next, last, state)
		}
		return nil
	case "run":
		job, err := find(fs.Arg(0))
		if err != nil {
			return err
		}
		var run api.CronRun
		if err := client.Post(ctx, "/cron-jobs/"+api.Escape(job.ID)+"/run", nil, &run); err != nil {
			return err
		}
		a.printf("Running %s...\n", job.Name)
		return a.waitForRun(ctx, client, job, run.ID)
	case "download":
		job, err := find(fs.Arg(0))
		if err != nil {
			return err
		}
		runID := fs.Arg(1)
		if runID == "" {
			if job.LastRun == nil {
				a.printf("%s hasn't run yet.\n", job.Name)
				return nil
			}
			runID = job.LastRun.ID
		}
		return a.downloadArtifact(ctx, client, "/cron-jobs/"+api.Escape(job.ID)+"/runs/"+api.Escape(runID)+"/artifact", *out)
	case "logs":
		job, err := find(fs.Arg(0))
		if err != nil {
			return err
		}
		if job.LastRun == nil {
			a.printf("%s hasn't run yet.\n", job.Name)
			return nil
		}
		return a.printRun(ctx, client, job, job.LastRun.ID)
	}
	return errors.New("usage: cargoforge " + usage)
}

func finished(status string) bool {
	switch status {
	case "succeeded", "failed", "timed_out", "skipped":
		return true
	}
	return false
}

func (a *App) waitForRun(ctx context.Context, client *api.Client, job *api.CronJob, runID string) error {
	path := "/cron-jobs/" + api.Escape(job.ID) + "/runs/" + api.Escape(runID)
	var run api.CronRun
	done := a.waiting("Running " + job.Name)
	defer done()
	for {
		if err := client.Get(ctx, path, &run); err != nil {
			return err
		}
		if finished(run.Status) {
			break
		}
		if err := a.Sleep(ctx, a.PollInterval); err != nil {
			return err
		}
	}
	done()
	return a.showRun(job, &run)
}

func (a *App) printRun(ctx context.Context, client *api.Client, job *api.CronJob, runID string) error {
	var run api.CronRun
	if err := client.Get(ctx, "/cron-jobs/"+api.Escape(job.ID)+"/runs/"+api.Escape(runID), &run); err != nil {
		return err
	}
	return a.showRun(job, &run)
}

func (a *App) showRun(job *api.CronJob, run *api.CronRun) error {
	if run.Logs != nil && *run.Logs != "" {
		a.printf("%s", *run.Logs)
		if !strings.HasSuffix(*run.Logs, "\n") {
			a.printf("\n")
		}
	}
	summary := fmt.Sprintf("%s: %s", job.Name, strings.ReplaceAll(run.Status, "_", " "))
	if run.ExitCode != nil {
		summary += fmt.Sprintf(" (exit code %d)", *run.ExitCode)
	}
	a.printf("%s\n", summary)
	if run.Error != nil && *run.Error != "" {
		a.printf("%s\n", *run.Error)
	}
	if run.Status != "succeeded" {
		return errors.New("the run didn't succeed")
	}
	return nil
}
