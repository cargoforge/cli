// Package cli is the `cargoforge` command: every subcommand, on top of the
// API client.
package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/config"
	"github.com/cargoforge/cli/internal/version"
)

// App is one run of the CLI. Its fields are swappable for tests.
type App struct {
	Out, Err io.Writer
	In       io.Reader
	// Interactive: a person at a terminal, who can answer a prompt.
	Interactive bool
	// Dir is where the command runs (the project folder).
	Dir         string
	OpenBrowser func(url string) error
	Sleep       func(ctx context.Context, d time.Duration) error
	// PollInterval between deployment/run status checks.
	PollInterval time.Duration
	// Exec runs a program and LookPath finds one (for `dev`); nil means the
	// real ones.
	Exec     func(ctx context.Context, r ExecRequest) error
	LookPath func(name string) (string, error)

	in         *bufio.Reader
	progress   *progress // nil shows none
	noProgress bool      // --no-progress
	// screen is the terminal the live view of a deploy draws on (live.go),
	// nil for none; liveHint is what `up` knows of the services.
	screen   *liveScreen
	liveHint *liveHint
	// liveShown: the live view was drawn where stdout goes too.
	liveShown bool
	// json: --json was given, so stdout holds one JSON document and what's
	// for a person goes to stderr (output.go).
	json bool
	// badFlags: the command's flags didn't parse (exit code 2).
	badFlags bool
	// printedJSON: the command's JSON document is out.
	printedJSON bool
	// notices are what a deploy's validation said, for --json.
	notices []string
	// A CI job's traded key and when it expires (ci.go).
	ciToken   string
	ciExpires time.Time
}

// NewApp is the real thing: the process's terminal and working directory.
func NewApp() *App {
	dir, _ := os.Getwd()
	return &App{
		Out:          os.Stdout,
		Err:          os.Stderr,
		In:           os.Stdin,
		Interactive:  isTerminal(os.Stdin) && isTerminal(os.Stdout),
		Dir:          dir,
		OpenBrowser:  openBrowser,
		Sleep:        sleep,
		PollInterval: 3 * time.Second,
		progress:     newProgress(),
		screen:       newLiveScreen(),
	}
}

type command struct {
	name    string
	summary string
	run     func(a *App, ctx context.Context, args []string) error
}

func commands() []command {
	return []command{
		{"login", "Sign in (approve it in the dashboard; works over SSH)", (*App).login},
		{"logout", "Sign this machine out", (*App).logout},
		{"whoami", "Show who you're signed in as", (*App).whoami},
		{"up", "Deploy the compose file in this folder, and wait for it", (*App).up},
		{"validate", "Check the compose file against CargoForge's rules, without deploying", (*App).validate},
		{"plan", "Show what deploying the compose file would change, without deploying", (*App).plan},
		{"dev", "Run the compose file in this folder on this machine, as on CargoForge", (*App).dev},
		{"status", "Show the project's deployment and addresses", (*App).status},
		{"logs", "Show a service's logs (-f to follow, --search to find text in kept ones)", (*App).logs},
		{"metrics", "Requests, errors, latency, CPU and memory of each service", (*App).metrics},
		{"scale", "Run more copies of a service while it's busy", (*App).scale},
		{"rollout", "Give a new version a share of the traffic first", (*App).rollout},
		{"alerts", "Get an email when a service's metric passes a number", (*App).alerts},
		{"settings", "What the compose file sets in the project, and a block with all of it", (*App).settings},
		{"modules", "Ready-made services for the compose file, like a database, and your own", (*App).modules},
		{"members", "Let a teammate see, deploy or manage a project", (*App).members},
		{"events", "What happened on the account and who did it, also as CSV", (*App).events},
		{"log-settings", "Keep a project's logs for some days, to search them", (*App).logSettings},
		{"second-region", "The region a project moves to when its own is lost", (*App).secondRegion},
		{"telemetry", "What a project's apps send over OpenTelemetry, and where else it goes", (*App).telemetry},
		{"traces", "The traces a project's apps sent", (*App).traces},
		{"log-drains", "Send a project's logs to a log service", (*App).logDrains},
		{"shell", "Open a shell in a running service, or (--failed) in what failed", (*App).shell},
		{"exec", "Run a command in a sandbox's service and print its output", (*App).execRemote},
		{"extend", "Give a sandbox more time (like `extend 30m`)", (*App).extend},
		{"end", "Delete a sandbox now", (*App).end},
		{"test", "Run a test command in a copy of the project made for it, and delete the copy", (*App).testRun},
		{"environment", "Work on a branch of the connected repo in a sandbox built from it, then open a pull request", (*App).environment},
		{"ci", "Say which CI jobs may deploy without a stored key (ci trust add|ls|rm)", (*App).ci},
		{"open", "Open a service's address in the browser", (*App).open},
		{"env", "List, set or unset the project's environment variables", (*App).env},
		{"connect", "Reach a service's port from this computer, public or not", (*App).privateConnect},
		{"links", "Let this project reach a service in another of your projects", (*App).links},
		{"egress", "Show or change where the project's containers may connect to", (*App).egress},
		{"costs", "What the project cost: per version, run, preview and branch", (*App).costs},
		{"spend-caps", "Show or set caps per project, preview, branch and run", (*App).spendCaps},
		{"scan-gate", "Block deploys whose images have known vulnerabilities, from a severity up", (*App).scanGate},
		{"provenance", "Show or verify the signed record of what was built, and its package list (SBOM)", (*App).provenance},
		{"identity", "What to trust at AWS, Google Cloud or Vault, so services sign in without a stored key", (*App).identity},
		{"image-signing", "Only run images built here, signed with your keys or trusted by name", (*App).imageSigning},
		{"preview-data", "Give new pull request previews a masked copy of the data, or a seed command", (*App).previewData},
		{"cron", "List, run or read cron jobs", (*App).cron},
		{"run", "Run a service once with a command, like a migration, and exit with its code", (*App).runOneOff},
		{"runs", "List one-off runs, or show one's output", (*App).runs},
		{"pipeline", "Run a pipeline file's steps, each in a VM of its own; list, show or cancel pipelines", (*App).pipeline},
		{"runner", "Run pipeline steps on your own machines", (*App).runner},
		{"dead-man", "Check in on an encrypted project, or set its dead-man switch", (*App).deadMan},
		{"locked-page", "What visitors see while an encrypted project is locked", (*App).lockedPage},
		{"domains", "List, add or remove custom domains, and turn Edge on or off", (*App).domains},
		{"backups", "List, make or download the project's backups", (*App).backups},
		{"webhooks", "List, add, remove or test the project's signed webhooks", (*App).webhooks},
		{"child-keys", "Mint, list or revoke narrower keys for sub-agents, from this key", (*App).childKeys},
		{"keep", "Keep a project that's due to be archived for being idle", (*App).keep},
		{"restore", "Bring back a parked or archived project", (*App).restore},
		{"restart", "Restart the current deployment", lifecycle("restart")},
		{"stop", "Stop the current deployment", lifecycle("stop")},
		{"start", "Start the current deployment again", lifecycle("start")},
		{"deployments", "List the project's versions", (*App).deployments},
		{"rollback", "Deploy an earlier version again", (*App).rollback},
		{"promote", "Deploy another project's version here with the same images", (*App).promote},
		{"diff", "Show what changed between two versions (images, env names, ports...)", (*App).diff},
		{"ports", "List every port a project publishes and where each is reached", (*App).ports},
		{"timeline", "Show a build or deploy as a waterfall of its steps, with cache hits", (*App).timeline},
		{"redeploy", "Deploy the live version again, optionally with new images (web=app:1.3)", (*App).redeploy},
		{"move", "Move a running Compose app here from another server, with its data", (*App).move},
		{"fork", "Copy a project into a new one, with its data (the original keeps running)", (*App).fork},
		{"snapshot", "Freeze a project, then fork several sandboxes from it at once", (*App).snapshot},
		{"projects", "List your projects", (*App).projects},
		{"templates", "Find an app to deploy with up --template", (*App).templates},
		{"regions", "List the regions a new project can run in", (*App).regions},
		{"servers", "Your team's dedicated servers (Fleet), read-only", (*App).servers},
		{"support", "Open a support ticket, or read and answer yours", (*App).support},
		{"link", "Link this folder to a project (or create one)", (*App).link},
		{"version", "Show the CLI's version", (*App).versionCmd},
		{"update", "Update the CLI to the newest release", (*App).update},
		{"completion", "Print a shell completion script (bash, zsh or fish)", (*App).completion},
	}
}

// Run executes args (without the program name) and returns the exit code.
func (a *App) Run(ctx context.Context, args []string) int {
	if a.in == nil {
		a.in = bufio.NewReader(a.In)
	}
	if len(args) > 0 && args[0] == "--no-progress" {
		a.noProgress = true
		args = args[1:]
	}
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		a.usage()
		return 0
	}
	if args[0] == "--version" {
		args[0] = "version"
	}
	if args[0] == "__complete" {
		_ = a.complete(args[1:]) // for the completion scripts; never fails
		return 0
	}
	for _, c := range commands() {
		if c.name == args[0] {
			return a.finish(c.run(a, ctx, args[1:]), args[1:])
		}
	}
	fmt.Fprintf(a.Err, "Unknown command %q. Run `cargoforge help`.\n", args[0])
	if wantsJSON(args[1:]) {
		_ = a.printJSON(map[string]jsonError{"cli_error": {
			Code: "usage", Message: fmt.Sprintf("unknown command %q", args[0]), ExitCode: exitUsage,
		}})
	}
	return exitUsage
}

func (a *App) usage() {
	fmt.Fprintln(a.Out, "cargoforge: deploy docker-compose.yml apps to CargoForge.")
	fmt.Fprintln(a.Out, "\nUsage: cargoforge <command> [flags]\n\nCommands:")
	for _, c := range commands() {
		fmt.Fprintf(a.Out, "  %-12s %s\n", c.name, c.summary)
	}
	fmt.Fprintln(a.Out, "\nRun `cargoforge <command> -h` for a command's flags.")
	fmt.Fprintln(a.Out, "--no-progress hides the line that shows what a command is waiting for.")
	fmt.Fprintln(a.Out, "--json prints one JSON document on stdout. Exit codes: 0 ok, 1 error, 2 usage, 3 auth,")
	fmt.Fprintln(a.Out, "4 not found, 5 failed, 6 timed out waiting, 7 unavailable (retry), 130 cancelled.")
	fmt.Fprintln(a.Out, "Docs: https://docs.cargoforge.dev/automate/cli/")
}

// asksForHelp says whether a command was given only -h or --help, where a
// subcommand is expected.
func asksForHelp(args []string) bool {
	return len(args) > 0 && (args[0] == "-h" || args[0] == "-help" || args[0] == "--help")
}

func (a *App) flags(name, usage string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.Err)
	fs.BoolVar(&a.noProgress, "no-progress", a.noProgress, "don't show the progress line while waiting")
	fs.Usage = func() {
		a.badFlags = true // -h too, but that exits 0 before this counts
		fmt.Fprintf(a.Err, "Usage: cargoforge %s\n", usage)
		fs.PrintDefaults()
	}
	return fs
}

// client is the signed-in API client; an error if signed out.
func (a *App) client() (*api.Client, error) {
	apiURL, token, err := config.Resolve()
	if err != nil {
		return nil, err
	}
	fromCI := false
	if token == "" {
		// In a CI job that can prove who it is (docs/oidc-deploys.md).
		if token, err = a.ciExchange(apiURL); err != nil {
			return nil, err
		}
		fromCI = token != ""
	}
	if token == "" {
		return nil, notSignedIn(apiURL)
	}
	client := api.New(apiURL, token)
	if fromCI {
		client.LoginHint = ciKeyHint
	}
	client.Working = func() func() { return a.waiting("Waiting for CargoForge") }
	return client, nil
}

// projectFlag is --project, and -p for short.
func projectFlag(fs *flag.FlagSet, usage string) *string {
	p := fs.String("project", "", usage)
	fs.StringVar(p, "p", "", "same as --project")
	return p
}

// printf writes a line for a person: to stdout, or to stderr with --json.
func (a *App) printf(format string, args ...any) {
	w := a.personOut()
	a.progress.print(func() { fmt.Fprintf(w, format, args...) })
}

// personOut is where what's for a person goes: stderr with --json, which
// keeps stdout for the JSON.
func (a *App) personOut() io.Writer {
	if a.json {
		return a.Err
	}
	return a.Out
}

// confirm asks a yes/no question; yes by default. False when no one can answer.
func (a *App) confirm(question string) bool {
	if !a.Interactive {
		return false
	}
	fmt.Fprintf(a.personOut(), "%s [Y/n] ", question)
	answer, _ := a.in.ReadString('\n')
	answer = strings.ToLower(strings.TrimSpace(answer))
	return answer == "" || answer == "y" || answer == "yes"
}

func (a *App) readLine(prompt string) string {
	fmt.Fprint(a.personOut(), prompt)
	line, _ := a.in.ReadString('\n')
	return strings.TrimSpace(line)
}

func (a *App) versionCmd(_ context.Context, args []string) error {
	fs := a.flags("version [--json]", "version")
	a.jsonFlag(fs, "print the version, OS and architecture as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if a.json {
		return a.printJSON(map[string]string{"version": version.Version, "os": runtime.GOOS, "arch": runtime.GOARCH})
	}
	a.printf("cargoforge %s (%s/%s)\n", version.Version, runtime.GOOS, runtime.GOARCH)
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func openBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		if os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
			return errors.New("no display")
		}
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Stdout, cmd.Stderr = nil, nil
	return cmd.Start()
}

func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
