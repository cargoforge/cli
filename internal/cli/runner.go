package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/config"
)

// runner ---------------------------------------------------------------------
//
// Self-hosted runners (docs-site run/self-hosted-runners.md): this machine
// runs the pipeline steps that say runs_on, with its own Docker. `add`,
// `ls` and `rm` manage them with the account's sign-in; `start` runs on the
// machine and needs only the token `add` printed. Behind the
// self_hosted_runners feature flag. How one step runs: runner_step.go.

const (
	runnersFlag    = "self_hosted_runners"
	runnerTokenEnv = "CARGOFORGE_RUNNER_TOKEN"
	// How often a busy runner says it's still there.
	runnerBeat = 15 * time.Second
	runnerWait = 20
)

type selfHostedRunner struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	Labels     []string   `json:"labels"`
	Online     bool       `json:"online"`
	Running    []string   `json:"running"`
	LastSeenAt *time.Time `json:"last_seen_at"`
	Version    *string    `json:"version"`
	Platform   *string    `json:"platform"`
	CreatedAt  time.Time  `json:"created_at"`
	Token      string     `json:"token,omitempty"`
}

func (a *App) runner(ctx context.Context, args []string) error {
	usage := "runner [ls] | runner add NAME [--label LABEL] | runner rm NAME | runner start [--jobs N] [--allow-builds] [--once]"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "runner")
	var labels stringList
	fs.Var(&labels, "label", "with add: what a step's runs_on may ask for, like gpu (repeat for more)")
	jobs := fs.Int("jobs", 1, "with start: how many steps to run at once")
	builds := fs.Bool("allow-builds", false, "with start: also run steps that build an image, whose container gets extra rights on this machine")
	once := fs.Bool("once", false, "with start: stop after one step")
	tokenFile := fs.String("token-file", "", "with start: a file with the runner's token, instead of "+runnerTokenEnv)
	asJSON := a.jsonFlag(fs, "print the result as JSON (with start, a line per step)")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{"label": true, "jobs": true, "token-file": true})); err != nil {
		return err
	}
	if args[0] == "start" {
		if fs.NArg() != 0 {
			return errors.New("usage: cargoforge runner start [--jobs N] [--allow-builds] [--once]")
		}
		if *jobs < 1 || *jobs > 64 {
			return errors.New("--jobs is from 1 to 64")
		}
		return a.runnerStart(ctx, *tokenFile, *jobs, *builds, *once, *asJSON)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, runnersFlag, "`cargoforge runner`"); err != nil {
		return err
	}
	switch args[0] {
	case "ls", "list":
		var list []selfHostedRunner
		if err := client.Get(ctx, "/runners", &list); err != nil {
			return err
		}
		if *asJSON {
			if list == nil {
				list = []selfHostedRunner{}
			}
			return a.printJSON(list)
		}
		if len(list) == 0 {
			a.printf("No runners. Add one with `cargoforge runner add NAME`.\n")
			return nil
		}
		rows := [][]string{}
		for _, r := range list {
			rows = append(rows, []string{r.Name, runnerState(r), strings.Join(r.Labels, ", "), deref(r.Platform)})
		}
		a.table([]string{"NAME", "STATE", "LABELS", "SYSTEM"}, rows)
		return nil
	case "add":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge runner add NAME [--label LABEL]")
		}
		var made selfHostedRunner
		body := map[string]any{"name": fs.Arg(0), "labels": append([]string{}, labels...)}
		if err := client.Post(ctx, "/runners", body, &made); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(made)
		}
		a.printf("Added the runner %s. Its token, shown only now:\n  %s\n", made.Name, made.Token)
		a.printf("On the machine, with Docker and this CLI installed:\n  %s=TOKEN cargoforge runner start\n", runnerTokenEnv)
		a.printf("Then say `runs_on: %s` in a pipeline step.\n", made.Name)
		return nil
	case "rm", "remove":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge runner rm NAME")
		}
		var list []selfHostedRunner
		if err := client.Get(ctx, "/runners", &list); err != nil {
			return err
		}
		for _, r := range list {
			if r.Name != fs.Arg(0) && r.ID != fs.Arg(0) {
				continue
			}
			if err := client.Do(ctx, http.MethodDelete, "/runners/"+api.Escape(r.ID), nil, nil, nil); err != nil {
				return err
			}
			if a.json {
				return a.printJSON(map[string]any{"removed": r})
			}
			a.printf("Removed the runner %s. Its token no longer works.\n", r.Name)
			return nil
		}
		return fmt.Errorf("you have no runner called %s; see `cargoforge runner`", fs.Arg(0))
	}
	return errors.New("usage: cargoforge " + usage)
}

func runnerState(r selfHostedRunner) string {
	switch {
	case !r.Online && r.LastSeenAt == nil:
		return "never started"
	case !r.Online:
		return "offline since " + r.LastSeenAt.Local().Format("2006-01-02 15:04")
	case len(r.Running) > 0:
		return "running " + strings.Join(r.Running, ", ")
	}
	return "waiting"
}

// The machine's side -----------------------------------------------------------

type runnerWork struct {
	Name string     `json:"name"`
	Run  *runnerRun `json:"run"`
	Over []string   `json:"over"`
}

func runnerToken(file string) (string, error) {
	token := os.Getenv(runnerTokenEnv)
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		token = string(data)
	}
	if token = strings.TrimSpace(token); token == "" {
		return "", fmt.Errorf("set %s (or --token-file) to the token `cargoforge runner add` printed", runnerTokenEnv)
	}
	return token, nil
}

func (a *App) runnerStart(ctx context.Context, tokenFile string, jobs int, builds, once, asJSON bool) error {
	token, err := runnerToken(tokenFile)
	if err != nil {
		return err
	}
	// Never handed to the programs this starts, nor to a step.
	os.Unsetenv(runnerTokenEnv)
	apiURL, _, err := config.Resolve()
	if err != nil {
		return err
	}
	if !a.lookPath("docker") {
		return errors.New("a runner needs Docker on this machine")
	}
	if _, err := a.probe(ctx, "", "docker", "version", "--format", "{{.Server.Version}}"); err != nil {
		return errors.New("Docker isn't answering: start it, or let this user use it (`docker version` must work)")
	}
	ctx, stop := signal.NotifyContext(ctx, syscall.SIGTERM)
	defer stop()
	client := api.New(apiURL, token)
	client.LoginHint = "add the runner again for a new token"

	sum := sha256.Sum256([]byte(token))
	r := &stepRunner{app: a, client: client, builds: builds, mark: hex.EncodeToString(sum[:6])}
	r.removeLeftovers(ctx)

	var mu sync.Mutex
	running := map[string]context.CancelFunc{}
	finished := make(chan struct{}, 64)
	var group sync.WaitGroup
	defer group.Wait()

	greeted, taken, failures := false, 0, 0
	for ctx.Err() == nil {
		mu.Lock()
		ids := make([]string, 0, len(running))
		for id := range running {
			ids = append(ids, id)
		}
		mu.Unlock()
		if once && taken > 0 && len(ids) == 0 {
			return nil
		}
		free := len(ids) < jobs && !(once && taken > 0)
		var work runnerWork
		wait := 0
		if free && len(ids) == 0 {
			wait = runnerWait
		}
		err := client.Post(ctx, "/runners/me/poll", map[string]any{
			"version": api.UserAgent(), "platform": runtime.GOOS + "/" + runtime.GOARCH,
			"free": free, "running": ids, "wait_seconds": wait,
		}, &work)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			if api.IsStatus(err, http.StatusUnauthorized) {
				a.cancelAll(&mu, running)
				return err
			}
			failures++
			pause := min(time.Duration(failures)*5*time.Second, time.Minute)
			a.errorf("%v; trying again in %s\n", err, pause)
			a.runnerPause(ctx, finished, pause)
			continue
		}
		failures = 0
		if !greeted {
			greeted = true
			a.errorf("%s is waiting for steps. Ctrl-C stops it.\n", work.Name)
		}
		mu.Lock()
		for _, id := range work.Over {
			if cancel := running[id]; cancel != nil {
				cancel()
			}
		}
		mu.Unlock()
		if work.Run != nil {
			taken++
			run := *work.Run
			stepCtx, cancel := context.WithCancel(ctx)
			mu.Lock()
			running[run.ID] = cancel
			mu.Unlock()
			group.Add(1)
			go func() {
				defer group.Done()
				result := r.run(stepCtx, run)
				cancel()
				mu.Lock()
				delete(running, run.ID)
				if asJSON {
					_ = a.printJSON(result)
				} else {
					a.printf("%s\n", result.line())
				}
				mu.Unlock()
				finished <- struct{}{}
			}()
			continue
		}
		if !free || len(ids) > 0 {
			a.runnerPause(ctx, finished, a.beat())
		}
	}
	a.errorf("Stopping.\n")
	return nil
}

func (a *App) cancelAll(mu *sync.Mutex, running map[string]context.CancelFunc) {
	mu.Lock()
	defer mu.Unlock()
	for _, cancel := range running {
		cancel()
	}
}

// errorf is for what a person watching wants to know, beside the results.
func (a *App) errorf(format string, args ...any) {
	fmt.Fprintf(a.Err, format, args...)
}

// beat is runnerBeat, or as short as the tests' polling.
func (a *App) beat() time.Duration {
	if a.PollInterval > 0 && a.PollInterval < time.Second {
		return a.PollInterval
	}
	return runnerBeat
}

// runnerPause waits, or until a step has finished.
func (a *App) runnerPause(ctx context.Context, finished <-chan struct{}, d time.Duration) {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
	case <-finished:
	case <-timer.C:
	}
}
