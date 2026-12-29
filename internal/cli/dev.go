package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/compose"
	"github.com/cargoforge/cli/internal/config"
)

// `cargoforge dev` keeps its files in .cargoforge/dev/ next to the compose
// file, git-ignored: the generated override, and `env`, the person's local
// values for the project's env vars (which CargoForge never gives back).
const devDir = ".cargoforge/dev"

// overrideNames are the override files `docker compose` reads on its own
// next to a default-named compose file. Passing -f turns that off, so
// `dev` passes them itself.
var overrideNames = []string{"compose.override.yaml", "compose.override.yml", "docker-compose.override.yaml", "docker-compose.override.yml"}

const devUsage = `dev [-f compose.yml] [--engine docker|podman|nerdctl|builtin] [--detach] [--no-watch]
       cargoforge dev --remote [--project NAME] [--no-watch] [--no-logs]   in a sandbox on CargoForge, syncing changed files
       cargoforge dev PROJECT [--fresh] [--dir DIR]   run a copy of a project that's on CargoForge
       cargoforge dev logs [SERVICE...] [-f] [--tail N]   what the local services printed
       cargoforge dev ps                   each local service's state and exit code
       cargoforge dev attach               back to a running app's logs (and file watching) after detaching
       cargoforge dev stats [SERVICE...] [--no-stream]   each local container's CPU, memory, network and disk use
       cargoforge dev shell SERVICE [--root]           a shell in a local service
       cargoforge dev exec [--root] [--new] SERVICE CMD...   run a command in a local service
       cargoforge dev restart [SERVICE...]  restart services
       cargoforge dev build [SERVICE...]    rebuild services and restart them
       cargoforge dev env pull              add the project's env var names to the local env file
       cargoforge dev down [--volumes]     stop and remove the local app
       cargoforge dev cron NAME            run a scheduled service once
       cargoforge dev config               print the generated compose override
       cargoforge dev runtime [status|stop|delete]   the built-in runtime
       cargoforge dev runtime resize [--cpus N] [--memory GiB]   change its VM's size (none: this machine's default)`

// devRun is what every `dev` subcommand shares: the compose files and the
// generated override, ready to hand to an engine.
type devRun struct {
	dir     string
	files   []string
	given   []string // the compose files themselves: files, without the overrides
	plan    *compose.DevPlan
	envPath string
	// expanded: files[0] is a copy in .cargoforge with the modules put in,
	// so relative paths need the folder named.
	expanded bool
}

// composeFiles is `-f` for each file, for Docker Compose.
func (r *devRun) composeFiles() []string {
	var args []string
	if r.expanded {
		args = append(args, "--project-directory", r.dir)
	}
	for _, f := range r.files {
		args = append(args, "-f", f)
	}
	return args
}

func (a *App) dev(ctx context.Context, args []string) error {
	sub, project := "", ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "up", "down", "cron", "config", "runtime", "logs", "ps", "attach", "stats", "shell", "exec", "restart", "build", "env":
			sub = args[0]
		default:
			project = args[0]
		}
		args = args[1:]
	}
	if sub == "logs" {
		// `-f` means follow here, as in `docker compose logs -f`.
		args = interspersed(args, map[string]bool{"tail": true, "engine": true, "file": true})
		for i, arg := range args {
			if arg == "-f" || arg == "--f" {
				args[i] = "--follow"
			}
		}
		for i, arg := range args {
			if arg == "--file" || strings.HasPrefix(arg, "--file=") {
				args[i] = "-f" + strings.TrimPrefix(arg, "--file")
			}
		}
	}
	if sub == "shell" || sub == "restart" || sub == "build" || sub == "env" || sub == "stats" {
		args = interspersed(args, map[string]bool{"engine": true, "f": true})
	}
	if sub == "runtime" {
		args = interspersed(args, map[string]bool{"cpus": true, "memory": true})
	}
	fs := a.flags(devUsage, "dev")
	var file compose.Files
	fs.Var(&file, "f", "the compose `file` (default: compose.yaml or docker-compose.yml here); again for one that goes on top of it")
	engineName := fs.String("engine", os.Getenv("CARGOFORGE_ENGINE"), "docker, podman, nerdctl or builtin (default: the first one running, else the built-in runtime)")
	fresh := fs.Bool("fresh", false, "with PROJECT: take a new backup, even if there's a copy here")
	into := fs.String("dir", "", "with PROJECT: the folder to put the copy in (default: ./PROJECT)")
	detach := fs.Bool("detach", false, "start it in the background")
	noWatch := fs.Bool("no-watch", false, "don't rebuild a service when its files change")
	volumes := fs.Bool("volumes", false, "with down: also delete the app's volumes")
	follow := fs.Bool("follow", false, "with logs: keep printing new lines")
	fs.BoolVar(follow, "F", false, "with logs: same as --follow")
	tail := fs.String("tail", "", "with logs: only the last N lines of each service")
	timestamps := fs.Bool("timestamps", false, "with logs: show when each line was printed")
	root := fs.Bool("root", false, "with shell or exec: as root")
	newContainer := fs.Bool("new", false, "with exec: in a new container, even if the service is running")
	noStream := fs.Bool("no-stream", false, "with stats: print the numbers once and exit")
	vmCPUs := fs.String("cpus", "", "with runtime resize: the VM's CPUs")
	vmMemory := fs.String("memory", "", "with runtime resize: the VM's memory in GiB (like 3, 2.5 or 3072M)")
	openOutbound := fs.Bool("open-outbound", false, "don't apply the project's outbound rules here")
	remote := fs.Bool("remote", false, "run it in a sandbox on CargoForge, and copy changed files into it (develop.watch in the compose file)")
	remoteProject := fs.String("project", "", "with --remote: a sandbox's name or id (default: this folder's, or a new one)")
	noLogs := fs.Bool("no-logs", false, "with --remote: don't show the services' output")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *remote {
		if sub != "" && sub != "up" || project != "" || fs.NArg() > 0 {
			return errors.New("--remote goes with plain `cargoforge dev`")
		}
		if *detach || *engineName != "" && *engineName != os.Getenv("CARGOFORGE_ENGINE") {
			return errors.New("--detach and --engine don't go with --remote (`cargoforge up --ttl 1h` deploys to a sandbox and returns)")
		}
		return a.devRemote(ctx, file, *remoteProject, !*noWatch, !*noLogs)
	}
	if *remoteProject != "" || *noLogs {
		return errors.New("--project and --no-logs go with --remote")
	}
	switch sub {
	case "logs":
	case "", "up", "down", "config", "ps", "attach":
		if fs.NArg() > 0 {
			return errors.New("usage: cargoforge " + devUsage)
		}
	case "cron":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge dev cron NAME")
		}
	case "shell":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge dev shell SERVICE [--root]")
		}
	case "exec":
		if fs.NArg() < 2 || (fs.NArg() == 2 && fs.Arg(1) == "--") {
			return errors.New("usage: cargoforge dev exec [--root] [--new] SERVICE COMMAND...")
		}
	case "env":
		if fs.NArg() != 1 || fs.Arg(0) != "pull" {
			return errors.New("usage: cargoforge dev env pull")
		}
	case "restart", "build":
	case "runtime":
		if fs.NArg() > 1 {
			return errors.New("usage: cargoforge dev runtime [status|stop|delete|resize]")
		}
		var cpus int
		var mem float64
		var err error
		if (*vmCPUs != "" || *vmMemory != "") && fs.Arg(0) != "resize" {
			return errors.New("--cpus and --memory go with `cargoforge dev runtime resize`")
		}
		if *vmCPUs != "" {
			if cpus, err = parseVMCPUs(*vmCPUs); err != nil {
				return fmt.Errorf("--cpus: %w", err)
			}
		}
		if *vmMemory != "" {
			if mem, err = parseVMMemory(*vmMemory); err != nil {
				return fmt.Errorf("--memory: %w", err)
			}
		}
		return a.devRuntime(ctx, fs.Arg(0), cpus, mem)
	}

	dir := a.Dir
	if project != "" {
		if len(file) > 0 {
			return errors.New("-f doesn't go with PROJECT: the copy has its own compose file")
		}
		pulled, err := a.pullProject(ctx, project, *into, *fresh)
		if err != nil {
			return err
		}
		dir = pulled
	}
	run, err := a.prepareDev(ctx, dir, file, sub == "" || sub == "up", *openOutbound)
	if err != nil {
		return err
	}
	if sub == "env" {
		return a.devEnvPull(ctx, run)
	}
	var services []string
	switch sub {
	case "logs", "shell", "exec", "restart", "build", "stats":
		typed := fs.Args()
		if sub == "shell" || sub == "exec" {
			typed = fs.Args()[:1]
		}
		parsed, err := compose.ParseAll(run.given)
		if err != nil {
			return err
		}
		if services, err = resolveServices(typed, parsed.Services); err != nil {
			return err
		}
	}
	if sub == "config" {
		_, err := a.Out.Write(run.plan.Override)
		return err
	}
	if sub == "cron" {
		if err := checkCron(run.plan, fs.Arg(0)); err != nil {
			return err
		}
	}

	e, err := a.chooseEngine(ctx, run.dir, *engineName)
	if err != nil {
		return err
	}
	switch sub {
	case "down":
		downArgs := []string{"down", "--remove-orphans"}
		if *volumes {
			downArgs = append(downArgs, "--volumes")
		}
		return a.compose(ctx, e, run, downArgs...)
	case "cron":
		return a.compose(ctx, e, run, "--profile", compose.CronProfile, "run", "--rm", fs.Arg(0))
	case "logs":
		return a.compose(ctx, e, run, devLogArgs(services, *follow, *tail, *timestamps)...)
	case "ps":
		return a.compose(ctx, e, run, "ps", "--all")
	case "attach":
		return a.devAttach(ctx, e, run, !*noWatch)
	case "stats":
		return a.devStats(ctx, e, run, services, *noStream)
	case "shell":
		return a.devExec(ctx, e, run, services[0], shellCommand, *root, *newContainer)
	case "exec":
		command := fs.Args()[1:]
		if command[0] == "--" {
			command = command[1:]
		}
		return a.devExec(ctx, e, run, services[0], command, *root, *newContainer)
	case "restart":
		return a.compose(ctx, e, run, append([]string{"restart"}, services...)...)
	case "build":
		upArgs := []string{"up", "--detach", "--build"}
		if len(services) > 0 {
			upArgs = append(upArgs, "--no-deps")
		}
		// A service's outbound rules go with its container's network.
		for _, name := range services {
			if slices.Contains(run.plan.Limited, name) {
				services = append(services, name+compose.OutboundSuffix)
			}
		}
		if err := a.compose(ctx, e, run, append(upArgs, services...)...); err != nil {
			if ctx.Err() == nil {
				a.explainFailure(ctx, e, run)
			}
			return fmt.Errorf("%s couldn't rebuild it (see above)", e.Name)
		}
		return nil
	}
	return a.devUp(ctx, e, run, *detach, !*noWatch)
}

// prepareDev finds the compose file, writes the override, and (when
// starting) checks the project's env vars against the local env file.
func (a *App) prepareDev(ctx context.Context, base string, names []string, starting, open bool) (*devRun, error) {
	given, err := compose.FindAll(base, names)
	if err != nil {
		return nil, err
	}
	p := given[0]
	pulled := fileExists(filepath.Join(filepath.Dir(p), filepath.FromSlash(pulledMarker)))
	if pulled && starting {
		parsed, err := compose.Parse(p)
		if err != nil {
			return nil, err
		}
		if err := checkBuildSources(filepath.Dir(p), parsed); err != nil {
			return nil, err
		}
	}
	run := &devRun{dir: filepath.Dir(p), files: append([]string{}, given...), given: given}
	if len(names) == 0 {
		for _, name := range overrideNames {
			if o := filepath.Join(run.dir, name); fileExists(o) {
				run.files = append(run.files, o)
				break
			}
		}
	}
	dir := filepath.Join(run.dir, filepath.FromSlash(devDir))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if !fileExists(filepath.Join(dir, ".gitignore")) {
		_ = os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("# Local only: generated files and your env var values.\n*\n"), 0o644)
	}
	run.envPath = filepath.Join(dir, "env")
	// A copy from a backup has its own .env (and an override that gives
	// it to every service), so it doesn't need dev's env file.
	if starting && !pulled {
		a.syncEnvNames(ctx, run.dir, run.envPath)
	}
	full, err := a.expandForDev(ctx, p, dir, run.envPath)
	if err != nil {
		return nil, err
	}
	if full != p {
		p, run.files[0], run.expanded = full, full, true
	}
	opts := compose.DevOptions{WasmFolder: filepath.Join(dir, "wasm")}
	if starting {
		a.checkParity(ctx, run.dir, dir, given, open)
	}
	if saved := readOutbound(dir); saved != nil {
		opts.Outbound = &compose.Outbound{Hosts: saved.Hosts, Folder: filepath.Join(dir, "outbound")}
		if err := compose.WriteOutbound(opts.Outbound.Folder); err != nil {
			return nil, err
		}
	}
	if set, _ := readEnvFile(run.envPath); len(set) > 0 {
		opts.EnvFile = run.envPath
	}
	run.plan, err = compose.Dev(p, opts)
	if err != nil {
		return nil, err
	}
	override := filepath.Join(dir, "compose.yml")
	if err := os.WriteFile(override, run.plan.Override, 0o644); err != nil {
		return nil, err
	}
	run.files = append(run.files, override)
	return run, nil
}

func checkCron(plan *compose.DevPlan, name string) error {
	for _, c := range plan.CronServices {
		if c == name {
			return nil
		}
	}
	if len(plan.CronServices) == 0 {
		return errors.New("no service here has x-cargoforge.schedule")
	}
	return fmt.Errorf("%s isn't a scheduled service; these are: %s", name, strings.Join(plan.CronServices, ", "))
}

// compose runs one Docker Compose command in the foreground.
func (a *App) compose(ctx context.Context, e *engine, run *devRun, args ...string) error {
	full := append([]string{}, e.Compose[1:]...)
	full = append(full, run.composeFiles()...)
	full = append(full, args...)
	return a.execute(ctx, ExecRequest{Name: e.Compose[0], Args: full, Dir: run.dir, Env: e.Env, Stdin: a.In, Stdout: a.Out, Stderr: a.Err})
}

func (a *App) devUp(ctx context.Context, e *engine, run *devRun, detach, watch bool) error {
	shown := filepath.Base(run.given[0])
	if run.dir != a.Dir {
		shown = relTo(a.Dir, run.given[0])
	}
	a.printf("Running %s with %s.\n", shown, e.Name)
	for _, note := range run.plan.Notes {
		a.printf("  %s\n", note)
	}
	if len(run.plan.CronServices) > 0 {
		a.printf("  Scheduled (not started): %s. Run one with `cargoforge dev cron NAME`.\n", strings.Join(run.plan.CronServices, ", "))
	}
	if err := a.compose(ctx, e, run, "up", "--detach", "--build", "--remove-orphans"); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		a.explainFailure(ctx, e, run)
		return fmt.Errorf("%s couldn't start the app (see above)", e.Name)
	}
	a.printAddresses(ctx, e, run)
	if detach {
		a.printf("Running in the background. `cargoforge dev attach` follows its output; `cargoforge dev down` stops it.\n")
		return nil
	}
	return a.devForeground(ctx, e, run, watch)
}

// devForeground follows a started app in the terminal, watching its files
// where it can, until Ctrl-C (which stops it) or a detach (which doesn't).
func (a *App) devForeground(ctx context.Context, e *engine, run *devRun, watch bool) error {
	if watch && e.Watch && len(run.plan.Watched) > 0 {
		a.printf("Watching %s: saving a file rebuilds it. Ctrl-C stops the app.\n", strings.Join(run.plan.Watched, ", "))
		_ = a.compose(ctx, e, run, "up", "--watch")
		a.printf("`cargoforge dev attach` gets back to it if it's still running.\n")
		return nil
	}
	if watch && !e.Watch && len(run.plan.Watched) > 0 {
		a.printf("%s's Compose can't watch files, so run `cargoforge dev` again after a change.\n", e.Name)
	}
	a.printf("Showing logs. Ctrl-C stops the app.\n")
	_ = a.compose(ctx, e, run, "logs", "--follow")
	// Ctrl-C ended the logs, not the app: stop it, as `up` in the
	// foreground would. ctx is done by now, so this gets its own.
	stopCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return a.compose(stopCtx, e, run, "stop")
}

type psEntry struct {
	Service    string `json:"Service"`
	Publishers []struct {
		PublishedPort int    `json:"PublishedPort"`
		Protocol      string `json:"Protocol"`
	} `json:"Publishers"`
}

// printAddresses lists each service's published ports as local URLs.
func (a *App) printAddresses(ctx context.Context, e *engine, run *devRun) {
	args := append([]string{}, e.Compose[1:]...)
	args = append(args, run.composeFiles()...)
	out, err := a.probeEnv(ctx, run.dir, e.Env, e.Compose[0], append(args, "ps", "--format", "json")...)
	if err != nil {
		return
	}
	urls := parsePS(out)
	if len(urls) == 0 {
		a.printf("No service publishes a port (add ports: to reach one from your browser).\n")
		return
	}
	a.printf("Addresses:\n")
	for _, u := range urls {
		a.printf("  %-16s %s\n", u[0], u[1])
	}
}

// parsePS reads `compose ps --format json` (a JSON array from older
// Compose, one object per line from newer) into [service, URL] pairs.
func parsePS(out string) [][2]string {
	var entries []psEntry
	trimmed := strings.TrimSpace(out)
	if strings.HasPrefix(trimmed, "[") {
		_ = json.Unmarshal([]byte(trimmed), &entries)
	} else {
		for _, line := range strings.Split(trimmed, "\n") {
			var e psEntry
			if json.Unmarshal([]byte(line), &e) == nil {
				entries = append(entries, e)
			}
		}
	}
	seen := map[string]bool{}
	var urls [][2]string
	for _, e := range entries {
		for _, p := range e.Publishers {
			if p.PublishedPort == 0 || (p.Protocol != "" && p.Protocol != "tcp") {
				continue
			}
			u := fmt.Sprintf("http://localhost:%d", p.PublishedPort)
			if !seen[e.Service+u] {
				seen[e.Service+u] = true
				urls = append(urls, [2]string{e.Service, u})
			}
		}
	}
	sort.SliceStable(urls, func(i, j int) bool { return urls[i][0] < urls[j][0] })
	return urls
}

// syncEnvNames compares the linked project's env vars with the local env
// file. Best effort: signed out, not linked or offline, it says nothing.
func (a *App) syncEnvNames(ctx context.Context, dir, envPath string) {
	apiURL, token, err := config.Resolve()
	if err != nil || token == "" {
		return
	}
	link, err := readLink(dir)
	if err != nil || link == nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var vars []api.EnvVar
	if err := api.New(apiURL, token).Get(ctx, "/projects/"+api.Escape(link.ProjectID)+"/env-vars", &vars); err != nil || len(vars) == 0 {
		return
	}
	rel := filepath.ToSlash(filepath.Join(devDir, "env"))
	set, err := readEnvFile(envPath)
	if errors.Is(err, os.ErrNotExist) {
		var b strings.Builder
		b.WriteString("# Values for your CargoForge project's environment variables, for\n")
		b.WriteString("# `cargoforge dev`. CargoForge never gives a value back once it's set,\n")
		b.WriteString("# so fill them in here. This folder is git-ignored.\n")
		for _, v := range vars {
			fmt.Fprintf(&b, "# %s=\n", v.Key)
		}
		_ = os.WriteFile(envPath, []byte(b.String()), 0o600)
		a.printf("Your project has %d environment variables on CargoForge. Fill in their values in %s.\n", len(vars), rel)
		return
	}
	var missing []string
	for _, v := range vars {
		if !set[v.Key] {
			missing = append(missing, v.Key)
		}
	}
	if len(missing) > 0 {
		a.printf("Not set in %s: %s.\n", rel, strings.Join(missing, ", "))
	}
}

// readEnvFile returns the names an env file assigns (KEY=..., not
// commented out).
func readEnvFile(p string) (map[string]bool, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	set := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		if k, _, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) != "" {
			set[strings.TrimSpace(k)] = true
		}
	}
	return set, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
