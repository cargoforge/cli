package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/cargoforge/cli/internal/api"
)

// `cargoforge environment` (docs/agent-environments.md, flag
// agent_environments): a branch of the project's connected GitHub repo and
// a sandbox built from it. Commands run in the sandbox (`cargoforge exec
// --project SANDBOX`) are recorded with their output; `environment commit`
// puts files on the branch and rebuilds the sandbox; `environment pr`
// opens a pull request that lists what was run and committed.

const environmentsFlag = "agent_environments"

type environmentStep struct {
	Kind     string         `json:"kind"`
	Sha      *string        `json:"sha"`
	Message  *string        `json:"message"`
	Command  []string       `json:"command"`
	Service  *string        `json:"service"`
	Status   *string        `json:"status"`
	ExitCode *int           `json:"exit_code"`
	Output   *string        `json:"output"`
	Detail   map[string]any `json:"detail"`
}

type environment struct {
	ID                string  `json:"id"`
	Name              string  `json:"name"`
	State             string  `json:"state"`
	Repo              string  `json:"repo"`
	Branch            string  `json:"branch"`
	BaseBranch        string  `json:"base_branch"`
	HeadSha           string  `json:"head_sha"`
	BranchURL         string  `json:"branch_url"`
	PullRequestNumber *int    `json:"pull_request_number"`
	PullRequestURL    *string `json:"pull_request_url"`
	Sandbox           *struct {
		ID        string     `json:"id"`
		Name      string     `json:"name"`
		Status    string     `json:"status"`
		ExpiresAt *time.Time `json:"expires_at"`
	} `json:"sandbox"`
	Steps []environmentStep `json:"steps"`
}

// repeated is a flag that can be given more than once (--rm a --rm b).
type repeated []string

func (r *repeated) String() string     { return strings.Join(*r, ",") }
func (r *repeated) Set(v string) error { *r = append(*r, v); return nil }

func (a *App) environment(ctx context.Context, args []string) error {
	usage := "environment [ls] | start [--name NAME] [--ttl 1h] | show ID | commit ID -m MESSAGE [FILE...] [--rm PATH] [--no-redeploy] | sandbox ID [--ttl 1h] | pr ID [--title T] [--body B] [--ready] | merge ID [--method squash|merge|rebase] | end ID [--delete-branch]"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "environment")
	projectName := projectFlag(fs, "the project with the connected repo (default: the folder's linked project)")
	name := fs.String("name", "", "with start: the branch is cargoforge/NAME (lowercase letters, digits, dashes)")
	ttl := fs.Duration("ttl", time.Hour, "with start and sandbox: delete the sandbox after this long")
	message := fs.String("m", "", "with commit: the commit message")
	var removed repeated
	fs.Var(&removed, "rm", "with commit: a path to delete from the branch (again for more)")
	noRedeploy := fs.Bool("no-redeploy", false, "with commit: don't rebuild the sandbox from the new commit")
	title := fs.String("title", "", "with pr: the pull request's title")
	prBody := fs.String("body", "", "with pr: text above the list of what was run and committed")
	ready := fs.Bool("ready", false, "with pr: open it ready for review, not as a draft")
	method := fs.String("method", "squash", "with merge: squash, merge or rebase")
	deleteBranch := fs.Bool("delete-branch", false, "with end: delete the branch too (closes an open pull request)")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{
		"project": true, "p": true, "name": true, "ttl": true, "m": true, "rm": true,
		"title": true, "body": true, "method": true,
	})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, environmentsFlag, "`cargoforge environment`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/environments"
	one := func(what string, extraArgs bool) (string, error) {
		if fs.NArg() < 1 || (!extraArgs && fs.NArg() != 1) {
			return "", fmt.Errorf("usage: cargoforge environment %s ID", what)
		}
		return base + "/" + api.Escape(fs.Arg(0)), nil
	}
	show := func(env environment) error {
		if *asJSON {
			return a.printJSON(env)
		}
		a.printEnvironment(env)
		return nil
	}

	var env environment
	switch args[0] {
	case "ls", "list":
		var envs []environment
		if err := client.Get(ctx, base, &envs); err != nil {
			return err
		}
		if *asJSON {
			if envs == nil {
				envs = []environment{}
			}
			return a.printJSON(envs)
		}
		if len(envs) == 0 {
			a.printf("No agent environments for %s. Start one with `cargoforge environment start`.\n", project.Name)
		}
		for _, e := range envs {
			line := fmt.Sprintf("%s  %-8s %s", e.ID, e.State, e.Branch)
			if e.PullRequestURL != nil {
				line += "  " + *e.PullRequestURL
			}
			a.printf("%s\n", line)
		}
		return nil
	case "start":
		body := map[string]any{"ttl_seconds": int(ttl.Seconds())}
		if *name != "" {
			body["name"] = *name
		}
		if err := client.Post(ctx, base, body, &env); err != nil {
			return err
		}
		if !*asJSON {
			a.printf("Made the branch %s of %s.\n", env.Branch, env.Repo)
		}
		return show(env)
	case "show":
		path, err := one("show", false)
		if err != nil {
			return err
		}
		if err := client.Get(ctx, path, &env); err != nil {
			return err
		}
		return show(env)
	case "commit":
		path, err := one("commit -m MESSAGE", true)
		if err != nil {
			return err
		}
		if *message == "" {
			return errors.New("usage: cargoforge environment commit ID -m MESSAGE [FILE...] [--rm PATH]")
		}
		files, err := a.environmentFiles(fs.Args()[1:], removed)
		if err != nil {
			return err
		}
		body := map[string]any{"message": *message, "files": files, "redeploy": !*noRedeploy}
		if err := client.Post(ctx, path+"/commits", body, &env); err != nil {
			return err
		}
		if !*asJSON {
			a.printf("Committed %s to %s.\n", shortSha(env.HeadSha), env.Branch)
		}
		return show(env)
	case "sandbox":
		path, err := one("sandbox", false)
		if err != nil {
			return err
		}
		if err := client.Post(ctx, path+"/sandbox", map[string]any{"ttl_seconds": int(ttl.Seconds())}, &env); err != nil {
			return err
		}
		return show(env)
	case "pr":
		path, err := one("pr", false)
		if err != nil {
			return err
		}
		body := map[string]any{"draft": !*ready}
		if *title != "" {
			body["title"] = *title
		}
		if *prBody != "" {
			body["body"] = *prBody
		}
		if err := client.Post(ctx, path+"/pull-request", body, &env); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(env)
		}
		if env.PullRequestURL != nil {
			a.printf("Pull request: %s\n", *env.PullRequestURL)
		}
		return nil
	case "merge":
		path, err := one("merge", false)
		if err != nil {
			return err
		}
		if err := client.Post(ctx, path+"/merge", map[string]any{"method": *method}, &env); err != nil {
			return err
		}
		if !*asJSON {
			a.printf("Merged %s into %s.\n", env.Branch, env.BaseBranch)
		}
		return show(env)
	case "end":
		path, err := one("end", false)
		if err != nil {
			return err
		}
		if err := client.Post(ctx, path+"/end", map[string]any{"delete_branch": *deleteBranch}, &env); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(env)
		}
		if *deleteBranch {
			a.printf("Ended %s: its sandbox and branch are deleted.\n", env.Branch)
		} else {
			a.printf("Ended %s: its sandbox is deleted; the branch stays.\n", env.Branch)
		}
		return nil
	}
	return errors.New("usage: cargoforge " + usage)
}

// environmentFiles reads each FILE (relative to the folder) as its new text
// at the same path in the repo, and adds each --rm path as a delete.
func (a *App) environmentFiles(paths []string, removed []string) (map[string]any, error) {
	files := map[string]any{}
	for _, p := range paths {
		local := p
		if !filepath.IsAbs(local) {
			local = filepath.Join(a.Dir, p)
		}
		rel, err := filepath.Rel(a.Dir, local)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return nil, fmt.Errorf("%s is outside this folder: commit files from inside the repo's folder", p)
		}
		data, err := os.ReadFile(local)
		if err != nil {
			return nil, err
		}
		if !utf8.Valid(data) {
			return nil, fmt.Errorf("%s isn't text: only text files can be committed this way", p)
		}
		files[filepath.ToSlash(rel)] = string(data)
	}
	for _, p := range removed {
		files[filepath.ToSlash(filepath.Clean(p))] = nil
	}
	if len(files) == 0 {
		return nil, errors.New("nothing to commit: name the files, or --rm PATH")
	}
	return files, nil
}

func shortSha(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func (a *App) printEnvironment(env environment) {
	a.printf("%s  %s  %s\n", env.ID, env.State, env.BranchURL)
	if env.Sandbox != nil {
		line := fmt.Sprintf("Sandbox: %s (%s)", env.Sandbox.Name, env.Sandbox.Status)
		if env.Sandbox.ExpiresAt != nil {
			line += ", deleted at " + env.Sandbox.ExpiresAt.Local().Format("15:04")
		}
		a.printf("%s. Run commands with `cargoforge exec --project %s SERVICE COMMAND...`.\n", line, env.Sandbox.Name)
	}
	if env.PullRequestURL != nil {
		a.printf("Pull request: %s\n", *env.PullRequestURL)
	}
	for _, s := range env.Steps {
		switch s.Kind {
		case "command":
			line := "  ran " + strings.Join(s.Command, " ")
			switch {
			case s.ExitCode != nil:
				line += fmt.Sprintf(": exit %d", *s.ExitCode)
			case s.Status != nil:
				line += ": " + *s.Status
			}
			a.printf("%s\n", line)
		case "commit":
			msg := ""
			if s.Message != nil {
				msg = strings.SplitN(*s.Message, "\n", 2)[0]
			}
			sha := ""
			if s.Sha != nil {
				sha = shortSha(*s.Sha)
			}
			a.printf("  commit %s %s\n", sha, msg)
		}
	}
}
