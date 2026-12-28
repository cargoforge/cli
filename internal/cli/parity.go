package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// CLI parity with MCP ---------------------------------------------------------
//
// The MCP server's backup and cron management tools, one for one:
//
//	list_backups, create_backup, get_backup  -> backups [ls], backups create, backups show
//	get_cron_job                             -> cron show
//	create_cron_job                          -> cron create
//	update_cron_job                          -> cron set, cron pause, cron resume
//
// Behind the cli_mcp_parity feature flag. Sandboxes (up --ttl, exec, extend,
// end), domains, egress and rollback already had their commands.

const parityFlag = "cli_mcp_parity"

// cron subcommands that go through cronManage (and the flag).
var cronManaging = map[string]bool{"show": true, "create": true, "set": true, "pause": true, "resume": true}

var cronValueFlags = map[string]bool{
	"image": true, "schedule": true, "command": true, "timezone": true, "cpu": true,
	"memory": true, "timeout": true, "env": true, "project": true, "p": true, "region": true,
	"artifact": true, "o": true,
}

type cronSpec struct {
	fs        *flag.FlagSet
	image     *string
	schedule  *string
	command   *string
	timezone  *string
	cpu       *float64
	memoryMB  *int
	timeout   *time.Duration
	env       *envList
	inProject *bool
	artifacts pathList
	project   *string
	region    *string
}

// envList: a repeatable --env KEY=VALUE.
type envList struct{ values map[string]string }

func (e *envList) String() string { return "" }

func (e *envList) Set(s string) error {
	key, value, ok := strings.Cut(s, "=")
	if !ok || key == "" {
		return fmt.Errorf("--env wants KEY=VALUE, got %q", s)
	}
	if e.values == nil {
		e.values = map[string]string{}
	}
	e.values[key] = value
	return nil
}

func cronSpecFlags(fs *flag.FlagSet) *cronSpec {
	c := &cronSpec{fs: fs, env: &envList{}}
	c.image = fs.String("image", "", "with create or set: the image to run")
	c.schedule = fs.String("schedule", "", `with create or set: five cron fields, like "0 3 * * *"`)
	c.command = fs.String("command", "", "with create or set: the command, instead of the image's own")
	c.timezone = fs.String("timezone", "", "with create or set: the schedule's time zone (default UTC)")
	c.cpu = fs.Float64("cpu", 0, "with create or set: CPUs per run (default 0.5)")
	c.memoryMB = fs.Int("memory", 0, "with create or set: memory per run in MB (default 512)")
	c.timeout = fs.Duration("timeout", 0, "with create or set: stop a run after this long (default 30m)")
	fs.Var(c.env, "env", "with create or set: KEY=VALUE, repeatable; set replaces all of them")
	fs.Var(&c.artifacts, "artifact", "with create or set: "+artifactUsage+`; set --artifact "" keeps none`)
	c.inProject = fs.Bool("in-project", false, "with create: run inside the linked project (or --project), on its network with its variables")
	c.project = projectFlag(fs, "with create --in-project: project name or id")
	c.region = fs.String("region", "", "with create: the region a job on its own runs in")
	return c
}

func (c *cronSpec) given(name string) bool {
	seen := false
	c.fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			seen = true
		}
	})
	return seen
}

// changes: the fields given on the command line, as update_cron_job takes them.
func (c *cronSpec) changes() map[string]any {
	out := map[string]any{}
	if c.given("image") {
		out["image"] = *c.image
	}
	if c.given("schedule") {
		out["schedule"] = *c.schedule
	}
	if c.given("command") {
		out["command"] = *c.command
	}
	if c.given("timezone") {
		out["timezone"] = *c.timezone
	}
	if c.given("cpu") {
		out["cpu_limit"] = *c.cpu
	}
	if c.given("memory") {
		out["memory_limit_mb"] = *c.memoryMB
	}
	if c.given("timeout") {
		out["timeout_seconds"] = int(c.timeout.Seconds())
	}
	if c.given("env") {
		out["environment"] = c.env.values
	}
	if c.given("artifact") {
		kept := []string{}
		for _, path := range c.artifacts {
			if path != "" {
				kept = append(kept, path)
			}
		}
		out["artifacts"] = kept
	}
	return out
}

type cronJobDetail struct {
	ID              string        `json:"id"`
	Name            string        `json:"name"`
	Source          string        `json:"source"`
	ProjectName     *string       `json:"project_name"`
	ServiceName     *string       `json:"service_name"`
	Image           string        `json:"image"`
	Command         []string      `json:"command"`
	Schedule        string        `json:"schedule"`
	Timezone        string        `json:"timezone"`
	CPULimit        float64       `json:"cpu_limit"`
	MemoryLimitMB   int           `json:"memory_limit_mb"`
	TimeoutSeconds  int           `json:"timeout_seconds"`
	Region          *string       `json:"region"`
	Enabled         bool          `json:"enabled"`
	NextRunAt       *time.Time    `json:"next_run_at"`
	EnvironmentKeys []string      `json:"environment_keys"`
	Runs            []api.CronRun `json:"-"`
}

func (a *App) cronManage(ctx context.Context, client *api.Client, sub string, args []string, spec *cronSpec, asJSON bool) error {
	if err := requireFlag(ctx, client, parityFlag, "`cargoforge cron "+sub+"`"); err != nil {
		return err
	}
	if len(args) != 1 {
		return fmt.Errorf("usage: cargoforge cron %s NAME", sub)
	}
	if sub == "create" {
		return a.cronCreate(ctx, client, args[0], spec, asJSON)
	}
	var jobs []api.CronJob
	if err := client.Get(ctx, "/cron-jobs", &jobs); err != nil {
		return err
	}
	var job *api.CronJob
	for i := range jobs {
		if jobs[i].Name == args[0] || jobs[i].ID == args[0] {
			job = &jobs[i]
		}
	}
	if job == nil {
		return fmt.Errorf("no cron job %q (see `cargoforge cron ls`)", args[0])
	}
	path := "/cron-jobs/" + api.Escape(job.ID)
	var changes map[string]any
	switch sub {
	case "show":
		var detail cronJobDetail
		if err := client.Get(ctx, path, &detail); err != nil {
			return err
		}
		var runs []api.CronRun
		if err := client.Get(ctx, path+"/runs", &runs); err != nil {
			return err
		}
		if asJSON {
			return a.printJSON(map[string]any{"cron_job": detail, "runs": runs})
		}
		a.printCronJob(&detail)
		if len(runs) == 0 {
			a.printf("No runs yet.\n")
		}
		for i, r := range runs {
			if i == 10 {
				a.printf("... and %d more\n", len(runs)-10)
				break
			}
			code := ""
			if r.ExitCode != nil {
				code = fmt.Sprintf(" (exit %d)", *r.ExitCode)
			}
			a.printf("  %s  %-9s %s%s\n", r.CreatedAt.Local().Format("2 Jan 15:04"), r.Trigger, strings.ReplaceAll(r.Status, "_", " "), code)
		}
		return nil
	case "pause", "resume":
		changes = map[string]any{"enabled": sub == "resume"}
	case "set":
		changes = spec.changes()
		if len(changes) == 0 {
			return errors.New("nothing to change: give --schedule, --image, --command, --timezone, --cpu, --memory, --timeout or --env")
		}
	}
	var detail cronJobDetail
	if err := client.Do(ctx, http.MethodPatch, path, changes, &detail, nil); err != nil {
		return err
	}
	if asJSON {
		return a.printJSON(detail)
	}
	switch sub {
	case "pause":
		a.printf("Paused %s: it won't run on its schedule until `cargoforge cron resume %s`.\n", detail.Name, detail.Name)
	case "resume":
		a.printf("Resumed %s.\n", detail.Name)
	default:
		a.printf("Changed %s.\n", detail.Name)
		a.printCronJob(&detail)
	}
	return nil
}

func (a *App) cronCreate(ctx context.Context, client *api.Client, name string, spec *cronSpec, asJSON bool) error {
	if *spec.image == "" || *spec.schedule == "" {
		return errors.New("usage: cargoforge cron create NAME --image IMAGE --schedule CRON")
	}
	if (spec.given("project") || spec.given("p")) && !*spec.inProject {
		return errors.New("--project goes with --in-project; without it, the job runs on its own")
	}
	body := map[string]any{"name": name, "environment": map[string]string{}}
	if spec.env.values != nil {
		body["environment"] = spec.env.values
	}
	for k, v := range spec.changes() {
		body[k] = v
	}
	if *spec.inProject {
		project, err := a.resolveProject(ctx, client, *spec.project)
		if err != nil {
			return err
		}
		body["project_id"] = project.ID
	}
	if *spec.region != "" {
		body["region"] = *spec.region
	}
	var detail cronJobDetail
	if err := client.Post(ctx, "/cron-jobs", body, &detail); err != nil {
		return err
	}
	if asJSON {
		return a.printJSON(detail)
	}
	a.printf("Created %s. Try it now with `cargoforge cron run %s`.\n", detail.Name, detail.Name)
	a.printCronJob(&detail)
	return nil
}

func (a *App) printCronJob(j *cronJobDetail) {
	where := "on its own"
	if j.ProjectName != nil {
		where = "in " + *j.ProjectName
		if j.ServiceName != nil {
			where += " (service " + *j.ServiceName + ", from the compose file)"
		}
	}
	state := "on"
	if !j.Enabled {
		state = "paused"
	}
	a.printf("%s: %s, %s %s, %s\n", j.Name, state, j.Schedule, j.Timezone, where)
	cmd := "the image's own command"
	if len(j.Command) > 0 {
		cmd = strings.Join(j.Command, " ")
	}
	a.printf("  image %s, %s\n", j.Image, cmd)
	a.printf("  %.2g CPU, %d MB, stops after %s\n", j.CPULimit, j.MemoryLimitMB, time.Duration(j.TimeoutSeconds)*time.Second)
	if len(j.EnvironmentKeys) > 0 {
		keys := append([]string(nil), j.EnvironmentKeys...)
		sort.Strings(keys)
		a.printf("  variables: %s\n", strings.Join(keys, ", "))
	}
	if j.Enabled && j.NextRunAt != nil {
		a.printf("  next run %s\n", j.NextRunAt.Local().Format("2 Jan 15:04"))
	}
}

// backups --------------------------------------------------------------------

type backupInfo struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	SizeBytes     *int64    `json:"size_bytes"`
	HasVolumeData *bool     `json:"has_volume_data"`
	Error         *string   `json:"error"`
	CreatedAt     time.Time `json:"created_at"`
	ExpiresAt     time.Time `json:"expires_at"`
	DownloadURL   *string   `json:"download_url"`
}

func (b *backupInfo) finished() bool { return b.Status == "succeeded" || b.Status == "failed" }

func (a *App) backups(ctx context.Context, args []string) error {
	usage := "backups [ls] | backups create [--detach] | backups show ID [--wait] | backups download ID [-o FILE]"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "backups")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the result as JSON")
	detach := fs.Bool("detach", false, "with create: don't wait for the backup to finish")
	wait := fs.Bool("wait", false, "with show: wait for the backup to finish")
	output := fs.String("o", "", "with download: the file to write (default: cargoforge-PROJECT-ID.tar)")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{"project": true, "p": true, "o": true})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, parityFlag, "`cargoforge backups`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/backups"
	find := func(id string) (*backupInfo, error) {
		var list []backupInfo
		if err := client.Get(ctx, base, &list); err != nil {
			return nil, err
		}
		for i := range list {
			if list[i].ID == id || (len(id) >= 4 && strings.HasPrefix(list[i].ID, id)) {
				return &list[i], nil
			}
		}
		return nil, fmt.Errorf("%s has no backup %q; see `cargoforge backups`", project.Name, id)
	}

	switch args[0] {
	case "ls", "list":
		var list []backupInfo
		if err := client.Get(ctx, base, &list); err != nil {
			return err
		}
		if *asJSON {
			if list == nil {
				list = []backupInfo{}
			}
			return a.printJSON(list)
		}
		if len(list) == 0 {
			a.printf("No backups of %s. Make one with `cargoforge backups create`.\n", project.Name)
			return nil
		}
		for i := range list {
			a.printBackupLine(&list[i])
		}
		return nil
	case "create":
		var b backupInfo
		if err := client.Post(ctx, base, map[string]any{}, &b); err != nil {
			return err
		}
		if !*detach && !b.finished() {
			got, err := a.waitBackup(ctx, client, base, b.ID)
			if err != nil {
				return err
			}
			b = *got
		}
		return a.showBackup(&b, *asJSON)
	case "show":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge backups show ID [--wait]")
		}
		b, err := find(fs.Arg(0))
		if err != nil {
			return err
		}
		if *wait && !b.finished() {
			if b, err = a.waitBackup(ctx, client, base, b.ID); err != nil {
				return err
			}
		} else if err := client.Get(ctx, base+"/"+api.Escape(b.ID), b); err != nil {
			return err
		}
		return a.showBackup(b, *asJSON)
	case "download":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge backups download ID [-o FILE]")
		}
		b, err := find(fs.Arg(0))
		if err != nil {
			return err
		}
		if err := client.Get(ctx, base+"/"+api.Escape(b.ID), b); err != nil {
			return err
		}
		if b.DownloadURL == nil {
			return fmt.Errorf("backup %s can't be downloaded: it's %s", short(b.ID), b.Status)
		}
		name := *output
		if name == "" {
			name = fmt.Sprintf("cargoforge-%s-%s.tar", project.Name, short(b.ID))
		}
		n, err := download(ctx, *b.DownloadURL, name)
		if err != nil {
			return err
		}
		a.printf("Wrote %s (%s).\n", name, humanBytes(n))
		return nil
	}
	return errors.New("usage: cargoforge " + usage)
}

func (a *App) waitBackup(ctx context.Context, client *api.Client, base, id string) (*backupInfo, error) {
	done := a.waiting("Backing up")
	defer done()
	// Counted in polls rather than by the clock, so tests with a fake Sleep end.
	polls := int(backupWaitLimit / max(a.PollInterval, time.Second))
	var b backupInfo
	for i := 0; ; i++ {
		if err := client.Get(ctx, base+"/"+api.Escape(id), &b); err != nil {
			return nil, err
		}
		if b.finished() {
			return &b, nil
		}
		if i >= polls {
			return nil, fmt.Errorf("backup %s is still %s; check later with `cargoforge backups show %s`", short(id), b.Status, short(id))
		}
		if err := a.Sleep(ctx, a.PollInterval); err != nil {
			return nil, err
		}
	}
}

func (a *App) showBackup(b *backupInfo, asJSON bool) error {
	if asJSON {
		return a.printJSON(b)
	}
	a.printBackupLine(b)
	if b.Error != nil && *b.Error != "" {
		a.printf("  %s\n", *b.Error)
	}
	if b.HasVolumeData != nil && !*b.HasVolumeData {
		a.printf("  It holds the compose file only: no service mounts a volume.\n")
	}
	if b.DownloadURL != nil {
		a.printf("  Download until %s: %s\n", b.ExpiresAt.Local().Format("2 Jan 15:04"), *b.DownloadURL)
		a.printf("  Or: cargoforge backups download %s\n", short(b.ID))
	}
	if b.Status == "failed" {
		return errors.New("the backup failed")
	}
	return nil
}

func (a *App) printBackupLine(b *backupInfo) {
	size := "-"
	if b.SizeBytes != nil {
		size = humanBytes(*b.SizeBytes)
	}
	a.printf("%s  %s  %-9s %s\n", short(b.ID), b.CreatedAt.Local().Format("2 Jan 15:04"), b.Status, size)
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

// download: the backup's presigned link, to a new file (never over one).
func download(ctx context.Context, url, name string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("downloading the backup answered %s", resp.Status)
	}
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, resp.Body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(name)
		return 0, err
	}
	return n, nil
}
