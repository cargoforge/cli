package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
)

// `cargoforge dev logs` and `dev ps` look inside the local app with
// whichever engine runs it, so they work with the built-in runtime too,
// where `docker` on the host can't reach the VM's Docker.

// How many log lines `dev up` shows for a service that failed to start.
const failedLogLines = 30

// failedLogScan is how far back explainFailure looks for the error itself
// when the last lines don't name it (a Python traceback ends with the SQL
// it ran, after the exception line).
const failedLogScan = 300

// errorLine looks like the line that names an error: an exception
// ("sqlalchemy.exc.OperationalError: ..."), "Error: ...", "FATAL: ...".
var errorLine = regexp.MustCompile(`^\s*([\w.]*(Error|Exception)|ERROR|FATAL|panic)\b[^\n]*:`)

// tailWithError is the last n lines of logs, with the latest line before
// them that names the error when none of them does.
func tailWithError(logs string, n int) (lines []string, earlier string) {
	all := strings.Split(strings.TrimRight(logs, "\n"), "\n")
	if len(all) <= n {
		return all, ""
	}
	tail, before := all[len(all)-n:], all[:len(all)-n]
	for _, l := range tail {
		if errorLine.MatchString(l) {
			return tail, ""
		}
	}
	for i := len(before) - 1; i >= 0; i-- {
		if errorLine.MatchString(before[i]) {
			return tail, strings.TrimSpace(before[i])
		}
	}
	return tail, ""
}

// devLogArgs builds `compose logs` arguments. Compose shows the logs of
// stopped and exited containers too, so a one-shot that failed is covered.
func devLogArgs(services []string, follow bool, tail string, timestamps bool) []string {
	args := []string{"logs"}
	if follow {
		args = append(args, "--follow")
	}
	if tail != "" {
		args = append(args, "--tail", tail)
	}
	if timestamps {
		args = append(args, "--timestamps")
	}
	return append(args, services...)
}

var containerSuffix = regexp.MustCompile(`[-_]\d+$`)

// resolveServices maps what the person typed to service names. Compose
// wants a service ("migrate"), but the name people see in Compose's
// output is the container's ("shop-migrate-1"), so that works too.
func resolveServices(typed, services []string) ([]string, error) {
	known := map[string]bool{}
	for _, s := range services {
		known[s] = true
	}
	var out []string
	for _, t := range typed {
		if known[t] {
			out = append(out, t)
			continue
		}
		found := ""
		if trimmed := containerSuffix.ReplaceAllString(t, ""); trimmed != t {
			// Longest match, so "web-api" wins over "api" in "shop-web-api-1".
			for _, s := range services {
				if (trimmed == s || strings.HasSuffix(trimmed, "-"+s) || strings.HasSuffix(trimmed, "_"+s)) && len(s) > len(found) {
					found = s
				}
			}
		}
		if found == "" {
			return nil, fmt.Errorf("no service %q in the compose file; these are: %s", t, strings.Join(services, ", "))
		}
		out = append(out, found)
	}
	return out, nil
}

// interspersed moves flags after positional arguments to the front, so
// `dev logs migrate -f` works like `dev logs -f migrate` (Go's flag
// package stops at the first non-flag). valueFlags take the next argument.
func interspersed(args []string, valueFlags map[string]bool) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flags = append(flags, a)
			name := strings.TrimLeft(a, "-")
			if valueFlags[name] && !strings.Contains(a, "=") && i+1 < len(args) {
				flags = append(flags, args[i+1])
				i++
			}
			continue
		}
		rest = append(rest, a)
	}
	return append(flags, rest...)
}

type psState struct {
	Service  string `json:"Service"`
	Name     string `json:"Name"`
	State    string `json:"State"`
	ExitCode int    `json:"ExitCode"`
}

func parsePSStates(out string) []psState {
	var entries []psState
	trimmed := strings.TrimSpace(out)
	if strings.HasPrefix(trimmed, "[") {
		_ = json.Unmarshal([]byte(trimmed), &entries)
		return entries
	}
	for _, line := range strings.Split(trimmed, "\n") {
		var e psState
		if json.Unmarshal([]byte(line), &e) == nil && e.Service != "" {
			entries = append(entries, e)
		}
	}
	return entries
}

// failedServices are the services whose container exited with an error.
// Services that never started because of them have nothing to show.
func failedServices(states []psState) []psState {
	var failed []psState
	for _, s := range states {
		if (s.State == "exited" || s.State == "dead") && s.ExitCode != 0 {
			failed = append(failed, s)
		}
	}
	return failed
}

// explainFailure runs after `up` fails: it prints the last log lines of
// each service that exited with an error, and how to see the rest.
func (a *App) explainFailure(ctx context.Context, e *engine, run *devRun) {
	base := append([]string{}, e.Compose[1:]...)
	for _, f := range run.files {
		base = append(base, "-f", f)
	}
	out, err := a.probeEnv(ctx, run.dir, e.Env, e.Compose[0], append(append([]string{}, base...), "ps", "--all", "--format", "json")...)
	if err != nil {
		return
	}
	failed := failedServices(parsePSStates(out))
	chownRefused := false
	for _, s := range failed {
		logs, _ := a.probeEnv(ctx, run.dir, e.Env, e.Compose[0],
			append(append([]string{}, base...), "logs", "--no-color", "--no-log-prefix", "--tail", strconv.Itoa(failedLogScan), s.Service)...)
		a.printf("\n%s exited with code %d. Its last lines:\n", s.Service, s.ExitCode)
		logs = strings.TrimRight(logs, "\n")
		if strings.Contains(logs, "chown") && strings.Contains(logs, "Operation not permitted") {
			chownRefused = true
		}
		if logs == "" {
			a.printf("  (it printed nothing)\n")
			continue
		}
		lines, earlier := tailWithError(logs, failedLogLines)
		if earlier != "" {
			a.printf("  %s\n  ...\n", earlier)
		}
		for _, line := range lines {
			a.printf("  %s\n", line)
		}
	}
	if chownRefused && e.Builtin {
		a.printf("\nIn the built-in runtime, files in your folders always belong to you (uid %s), so chown to anyone else is refused. "+
			"Run the service as your own user, or keep the data in a named volume. "+
			"If it already chowns to uid %s, the VM may predate that: `cargoforge dev runtime delete`, then run dev again.\n", hostUID(), hostUID())
	}
	if len(failed) > 0 {
		a.printf("\nAll of it: `cargoforge dev logs %s`. Every service's state: `cargoforge dev ps`.\n", failed[0].Service)
	} else {
		a.printf("\nSee what each service printed with `cargoforge dev logs`, and their states with `cargoforge dev ps`.\n")
	}
}

// hostUID is this user's uid, which files shared into the built-in runtime
// belong to.
func hostUID() string { return strconv.Itoa(os.Getuid()) }
