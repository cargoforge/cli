package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// --json and exit codes ---------------------------------------------------------
//
// Agents and scripts read the CLI's output, so every command that does
// something on CargoForge takes --json (docs-site automate/cli.md,
// "Scripting"). With it, stdout holds exactly one JSON document, and
// everything meant for a person (progress, "Deploying..." lines, hints) goes
// to stderr. When the command fails, that document has a "cli_error" object
// (not "error", which API objects use for their own state); when it
// succeeds, it has none. `logs -f --json` is the one stream: a JSON
// object per line.
//
// The exit code says what kind of failure it was, the same with or without
// --json. These numbers are part of the CLI's interface: don't renumber
// them, only add new ones.

const (
	exitOK = 0
	// exitError is any failure without a more specific code below.
	exitError = 1
	// exitUsage: an unknown command, flag or argument.
	exitUsage = 2
	// exitAuth: not signed in, or the sign-in expired or was revoked. (Not
	// allowed for another reason, like the plan, is exitError, with
	// api_status 403.)
	exitAuth = 3
	// exitNotFound: the project, version, service or other thing named
	// doesn't exist.
	exitNotFound = 4
	// exitFailed: the deployment, build or snapshot the command waited for
	// failed, or came up with a service that isn't healthy.
	exitFailed = 5
	// exitTimeout: the command stopped waiting before it settled. What it
	// started carries on.
	exitTimeout = 6
	// exitUnavailable: CargoForge didn't answer, answered with a server
	// error, or asked to slow down. Trying again later is safe.
	exitUnavailable = 7
	// exitCancelled: interrupted (Ctrl-C).
	exitCancelled = 130
)

// jsonError is the "cli_error" object of --json output.
type jsonError struct {
	// Code is the kind of failure, one per exit code: error, usage, auth,
	// not_found, failed, timeout, unavailable, cancelled, and
	// command_failed for a run/exec/test command that exited non-zero.
	Code     string `json:"code"`
	Message  string `json:"message"`
	ExitCode int    `json:"exit_code"`
	// The API's HTTP status and its own error code, when the API refused.
	APIStatus int    `json:"api_status,omitempty"`
	APICode   string `json:"api_code,omitempty"`
}

var exitKinds = map[int]string{
	exitError:       "error",
	exitUsage:       "usage",
	exitAuth:        "auth",
	exitNotFound:    "not_found",
	exitFailed:      "failed",
	exitTimeout:     "timeout",
	exitUnavailable: "unavailable",
	exitCancelled:   "cancelled",
}

// codedError is a failure with a given exit code.
type codedError struct {
	code int
	msg  string
	err  error // what it wraps, if anything
}

func (e *codedError) Error() string {
	if e.msg == "" && e.err != nil {
		return e.err.Error()
	}
	return e.msg
}

func (e *codedError) Unwrap() error { return e.err }

func usagef(format string, args ...any) error {
	return &codedError{code: exitUsage, msg: fmt.Sprintf(format, args...)}
}

func notFoundf(format string, args ...any) error {
	return &codedError{code: exitNotFound, msg: fmt.Sprintf(format, args...)}
}

func authf(format string, args ...any) error {
	return &codedError{code: exitAuth, msg: fmt.Sprintf(format, args...)}
}

func failedf(format string, args ...any) error {
	return &codedError{code: exitFailed, msg: fmt.Sprintf(format, args...)}
}

// reportedError is a failure whose JSON document (with its "cli_error" object)
// is already on stdout: Run only sets the exit code.
type reportedError struct{ err error }

func (e *reportedError) Error() string { return e.err.Error() }
func (e *reportedError) Unwrap() error { return e.err }

// jsonFlag is --json. It sets a.json, which sends human output to stderr
// and makes a failure print a JSON error.
func (a *App) jsonFlag(fs *flag.FlagSet, usage string) *bool {
	fs.BoolVar(&a.json, "json", false, usage)
	return &a.json
}

// classify is an error's exit code and the jsonError that describes it.
func (a *App) classify(err error) jsonError {
	je := jsonError{Message: err.Error()}
	je.ExitCode = exitError
	var coded *codedError
	var exit *exitCodeError
	var apiErr *api.Error
	var urlErr *url.Error
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		je.ExitCode = exitCancelled
	case errors.As(err, &exit):
		je.ExitCode = exit.code
		je.Code = exit.kind
	case errors.As(err, &coded):
		je.ExitCode = coded.code
	case a.badFlags || strings.HasPrefix(je.Message, "usage: "):
		je.ExitCode = exitUsage
	case errors.As(err, &apiErr):
		switch {
		case apiErr.Status == http.StatusUnauthorized:
			je.ExitCode = exitAuth
		case apiErr.Status == http.StatusNotFound:
			je.ExitCode = exitNotFound
		case apiErr.Status == http.StatusTooManyRequests || apiErr.Status >= 500:
			je.ExitCode = exitUnavailable
		}
	case errors.As(err, &urlErr), errors.As(err, &netErr):
		je.ExitCode = exitUnavailable
	}
	if errors.As(err, &apiErr) {
		je.APIStatus, je.APICode = apiErr.Status, apiErr.Code
	}
	if je.Code == "" {
		je.Code = exitKinds[je.ExitCode]
		if je.Code == "" {
			je.Code = "error"
		}
	}
	if je.Message == "" {
		je.Message = je.Code
	}
	return je
}

// printResult writes a command's --json document. With err, the document
// gets err's "cli_error" object (setErr puts it in place) and the command fails
// with err's exit code, without a second JSON document.
func (a *App) printResult(v any, err error, setErr func(*jsonError)) error {
	if err == nil {
		return a.printJSON(v)
	}
	je := a.classify(err)
	setErr(&je)
	if perr := a.printJSON(v); perr != nil {
		return perr
	}
	return &reportedError{err}
}

// finish turns what a command returned into the exit code. The error goes
// to stderr, or with --json into the JSON document on stdout instead.
func (a *App) finish(err error, args []string) int {
	if errors.Is(err, flag.ErrHelp) {
		return exitOK
	}
	if err == nil {
		if a.json && !a.printedJSON {
			// Every --json success prints a document, even with nothing
			// more to say.
			_ = a.printJSON(struct{}{})
		}
		return exitOK
	}
	je := a.classify(err)
	var reported *reportedError
	if errors.As(err, &reported) {
		// The document is out, with its "cli_error" object.
		return je.ExitCode
	}
	if a.printedJSON {
		// A document is out already: a second one would break it, so the
		// error only goes to stderr.
		if msg := err.Error(); msg != "" {
			fmt.Fprintln(a.Err, "Error: "+msg)
		}
		return je.ExitCode
	}
	if a.json || (a.badFlags && wantsJSON(args)) {
		_ = a.printJSON(struct {
			Error jsonError `json:"cli_error"`
		}{je})
		return je.ExitCode
	}
	var exit *exitCodeError
	switch {
	case errors.As(err, &exit) && exit.msg == "":
		// Said already (a remote command's own exit code, or printed).
	case je.ExitCode == exitCancelled:
	default:
		fmt.Fprintln(a.Err, "Error: "+err.Error())
	}
	return je.ExitCode
}

// printLine writes v as one line of JSON (a stream of them, for logs -f).
func (a *App) printLine(v any) {
	a.printedJSON = true
	_ = json.NewEncoder(a.Out).Encode(v)
}

// jsonOnly is msg with --json, where the lines a person reads went to
// stderr, and "" without it, where they already said it.
func jsonOnly(asJSON bool, msg string) string {
	if asJSON {
		return msg
	}
	return ""
}

// wantsJSON says whether args ask for --json, for a failure before the
// flags were read.
func wantsJSON(args []string) bool {
	for _, arg := range args {
		if arg == "--" {
			return false
		}
		if arg == "--json" || arg == "-json" || arg == "--json=true" || arg == "-json=true" {
			return true
		}
	}
	return false
}

// jsonEndpoint is an endpoint with its address spelled out.
type jsonEndpoint struct {
	api.Endpoint
	URL string `json:"url"`
}

func jsonEndpoints(list []api.Endpoint) []jsonEndpoint {
	out := make([]jsonEndpoint, 0, len(list))
	for _, e := range list {
		out = append(out, jsonEndpoint{Endpoint: e, URL: e.URL()})
	}
	return out
}
