package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// Sandboxes (docs-site automate/sandboxes): projects that delete themselves.
// `up --ttl 30m` makes one for the folder and remembers it in
// .cargoforge/sandbox.json, next to project.json but git-ignored, since a
// sandbox is one person's and lasts an hour at most. While it lives, the
// commands that take --project act on it by default; plain `up` still
// deploys to the linked project.

const sandboxFile = "sandbox.json"

// sandboxLink returns the folder's remembered sandbox and the folder whose
// .cargoforge holds it (found in the folder or any folder above it).
func sandboxLink(dir string) (*projectLink, string) {
	for d := dir; ; {
		data, err := os.ReadFile(filepath.Join(d, linkDir, sandboxFile))
		if err == nil {
			var link projectLink
			if json.Unmarshal(data, &link) == nil && link.ProjectID != "" {
				return &link, d
			}
			return nil, ""
		}
		parent := filepath.Dir(d)
		if parent == d {
			return nil, ""
		}
		d = parent
	}
}

func writeSandboxLink(dir string, link projectLink) error {
	folder := filepath.Join(dir, linkDir)
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return err
	}
	ignore := filepath.Join(folder, ".gitignore")
	text, _ := os.ReadFile(ignore)
	if !strings.Contains("\n"+string(text), "\n"+sandboxFile+"\n") {
		if len(text) > 0 && !strings.HasSuffix(string(text), "\n") {
			text = append(text, '\n')
		}
		text = append(text, sandboxFile+"\n"...)
		if err := os.WriteFile(ignore, text, 0o644); err != nil {
			return err
		}
	}
	data, _ := json.MarshalIndent(link, "", "  ")
	return os.WriteFile(filepath.Join(folder, sandboxFile), append(data, '\n'), 0o644)
}

// forgetSandbox removes the remembered sandbox if it's this project (any,
// for an empty id).
func forgetSandbox(dir, projectID string) {
	link, at := sandboxLink(dir)
	if link != nil && (projectID == "" || link.ProjectID == projectID) {
		_ = os.Remove(filepath.Join(at, linkDir, sandboxFile))
	}
}

// liveSandbox is the folder's remembered sandbox, if it still exists. A
// sandbox that's gone is forgotten.
func (a *App) liveSandbox(ctx context.Context, client *api.Client) (*api.Project, error) {
	link, _ := sandboxLink(a.Dir)
	if link == nil {
		return nil, nil
	}
	var project api.Project
	if err := client.Get(ctx, "/projects/"+api.Escape(link.ProjectID), &project); err != nil {
		if api.IsStatus(err, http.StatusNotFound) {
			forgetSandbox(a.Dir, link.ProjectID)
			return nil, nil
		}
		return nil, err
	}
	if project.ExpiresAt == nil {
		forgetSandbox(a.Dir, link.ProjectID)
		return nil, nil
	}
	return &project, nil
}

// parseTTL reads a --ttl or `extend` duration ("30m", "1h", "90s") as whole
// seconds. The server holds the bounds (1 minute to 1 hour today).
func parseTTL(value string) (int, error) {
	d, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("%q isn't a duration: use something like 30m or 1h", value)
	}
	if d < time.Second {
		return 0, fmt.Errorf("%q is too short: use something like 30m or 1h", value)
	}
	return int(d.Round(time.Second).Seconds()), nil
}

// ttlError explains the server's refusals in the CLI's words.
func ttlError(err error) error {
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		return err
	}
	switch apiErr.Code {
	case "invalid_ttl":
		return errors.New("a sandbox's time limit has to be between 1m and 1h, or longer with a key that allows it (" + apiErr.Message + ")")
	case "sandbox_limit_reached":
		return errors.New(apiErr.Message + " List them with `cargoforge projects`; end one with `cargoforge end --project NAME`.")
	}
	return err
}

// expiryText is "in 29m (at 14:05)", in the local time zone.
func expiryText(t time.Time) string {
	left := time.Until(t)
	if left <= 0 {
		return "any second now"
	}
	return fmt.Sprintf("in %s (at %s)", shortDuration(left), t.Local().Format("15:04"))
}

func shortDuration(d time.Duration) string {
	if d < time.Minute {
		return d.Round(time.Second).String()
	}
	d = d.Round(time.Minute)
	h, m := int(d/time.Hour), int(d%time.Hour/time.Minute)
	switch {
	case h == 0:
		return fmt.Sprintf("%dm", m)
	case m == 0:
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

// sandboxForUp is the sandbox `up --ttl` deploys to: the one --project
// names, or the folder's live one, given ttl more time; else a new one.
func (a *App) sandboxForUp(ctx context.Context, client *api.Client, name, dir string, ttl int) (*api.Project, error) {
	var project *api.Project
	if name != "" {
		existing, err := findProject(ctx, client, name)
		if err != nil {
			return nil, err
		}
		if existing != nil && existing.ExpiresAt == nil {
			return nil, fmt.Errorf("%s isn't a sandbox, so --ttl can't apply to it. Leave out --project for a new sandbox, or --ttl to deploy to %s", existing.Name, existing.Name)
		}
		project = existing
	} else {
		live, err := a.liveSandbox(ctx, client)
		if err != nil {
			return nil, err
		}
		project = live
	}

	if project != nil {
		var extended api.Project
		err := client.Post(ctx, "/projects/"+api.Escape(project.ID)+"/extend", map[string]int{"ttl_seconds": ttl}, &extended)
		switch {
		case err == nil:
			project = &extended
		case api.IsCode(err, "sandbox_lifetime_reached"):
			a.printf("Note: %s can't be extended any further.\n", project.Name)
		case api.IsStatus(err, http.StatusNotFound):
			// Expired between the two requests: make a new one below.
			forgetSandbox(a.Dir, project.ID)
			project = nil
		default:
			return nil, ttlError(err)
		}
	}
	if project != nil {
		if err := writeSandboxLink(a.Dir, projectLink{ProjectID: project.ID, Name: project.Name}); err != nil {
			return nil, err
		}
		if project.ExpiresAt != nil {
			a.printf("Deploying to sandbox %s, deleted %s.\n", project.Name, expiryText(*project.ExpiresAt))
		}
		return project, nil
	}

	if name == "" {
		name = sandboxName(dir)
	}
	var created api.Project
	err := client.Do(ctx, http.MethodPost, "/projects", map[string]any{"name": name, "ttl_seconds": ttl}, &created,
		map[string]string{"Idempotency-Key": newKey("cli-sandbox-")})
	if err != nil {
		return nil, ttlError(err)
	}
	if err := writeSandboxLink(a.Dir, projectLink{ProjectID: created.ID, Name: created.Name}); err != nil {
		return nil, err
	}
	when := "when its time is up"
	if created.ExpiresAt != nil {
		when = expiryText(*created.ExpiresAt)
	}
	a.printf("Created sandbox %s. It's deleted %s, with everything in it.\n", created.Name, when)
	return &created, nil
}

// sandboxName is the folder's name plus a short random suffix, so a new
// sandbox never collides with the folder's project or an older sandbox.
func sandboxName(dir string) string {
	base := defaultProjectName(dir)
	suffix := "-sbx-" + newKey("")[:4]
	if len(base)+len(suffix) > 63 {
		base = strings.TrimRight(base[:63-len(suffix)], "-_.")
	}
	return base + suffix
}

// extend ---------------------------------------------------------------------

func (a *App) extend(ctx context.Context, args []string) error {
	fs := a.flags("extend [--project NAME] [--json] DURATION", "extend [--project NAME] [--json] DURATION (like 30m)")
	projectName := projectFlag(fs, "the sandbox's name or id (default: this folder's sandbox)")
	a.jsonFlag(fs, "print the sandbox, with its new expires_at, as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true})); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return usagef("usage: cargoforge extend DURATION (like 30m): the sandbox is deleted that long from now")
	}
	ttl, err := parseTTL(fs.Arg(0))
	if err != nil {
		return &codedError{code: exitUsage, err: err}
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	if project.ExpiresAt == nil {
		return fmt.Errorf("%s isn't a sandbox; it doesn't expire", project.Name)
	}
	var extended api.Project
	if err := client.Post(ctx, "/projects/"+api.Escape(project.ID)+"/extend", map[string]int{"ttl_seconds": ttl}, &extended); err != nil {
		var apiErr *api.Error
		if errors.As(err, &apiErr) && apiErr.Code == "sandbox_lifetime_reached" {
			return fmt.Errorf("%s It's deleted %s", apiErr.Message, expiryText(*project.ExpiresAt))
		}
		return ttlError(err)
	}
	if a.json {
		return a.printJSON(map[string]any{"project": &extended})
	}
	if extended.ExpiresAt != nil {
		a.printf("%s is deleted %s.\n", extended.Name, expiryText(*extended.ExpiresAt))
	}
	return nil
}

// end ------------------------------------------------------------------------

func (a *App) end(ctx context.Context, args []string) error {
	fs := a.flags("end [--project NAME] [--yes] [--json]", "end")
	projectName := projectFlag(fs, "the sandbox's name or id (default: this folder's sandbox)")
	yes := fs.Bool("yes", false, "don't ask first")
	a.jsonFlag(fs, "print the sandbox and whether it was already gone as JSON")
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
	if project.ExpiresAt == nil {
		return fmt.Errorf("%s isn't a sandbox, so `end` won't delete it. Delete projects in the dashboard", project.Name)
	}
	if !*yes && !a.confirm(fmt.Sprintf("Delete sandbox %s and everything in it now?", project.Name)) {
		return errors.New("not ended: run with --yes to end it without asking")
	}
	if err := client.Post(ctx, "/projects/"+api.Escape(project.ID)+"/end", nil, nil); err != nil {
		if api.IsStatus(err, http.StatusNotFound) {
			forgetSandbox(a.Dir, project.ID)
			if a.json {
				return a.printJSON(map[string]any{"project": project, "ended": true, "already_gone": true})
			}
			a.printf("%s is already gone.\n", project.Name)
			return nil
		}
		return err
	}
	forgetSandbox(a.Dir, project.ID)
	if a.json {
		return a.printJSON(map[string]any{"project": project, "ended": true, "already_gone": false})
	}
	a.printf("Ended %s. It's being deleted.\n", project.Name)
	return nil
}
