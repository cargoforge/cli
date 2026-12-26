package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/config"
)

func (a *App) login(ctx context.Context, args []string) error {
	fs := a.flags("login [--api-url URL] [--no-browser]", "login")
	apiURL := fs.String("api-url", "", "the API to sign in to (default "+config.DefaultAPIURL+")")
	noBrowser := fs.Bool("no-browser", false, "don't try to open the browser; just print the link")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *apiURL == "" {
		*apiURL, _, _ = config.Resolve()
	}
	client := api.New(*apiURL, "")

	hostname, _ := os.Hostname()
	var started api.LoginStarted
	if err := client.Post(ctx, "/cli/login", map[string]string{"client_name": hostname}, &started); err != nil {
		return err
	}
	a.printf("To sign in, open this link and check that it shows the code %s:\n\n  %s\n\n", started.UserCode, started.VerificationURL)
	overSSH := os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_TTY") != ""
	if !*noBrowser && a.Interactive && !overSSH && a.OpenBrowser(started.VerificationURL) == nil {
		a.printf("(Opened in your browser.)\n")
	}
	a.printf("Waiting for you to approve it...\n")
	defer a.waiting("Waiting for your approval in the browser")()

	interval := time.Duration(started.Interval) * time.Second
	if interval <= 0 {
		interval = 3 * time.Second
	}
	for {
		if err := a.Sleep(ctx, interval); err != nil {
			return err
		}
		var got api.LoginToken
		err := client.Post(ctx, "/cli/login/token", map[string]string{"device_code": started.DeviceCode}, &got)
		if api.IsStatus(err, http.StatusTooManyRequests) {
			interval *= 2
			continue
		}
		if err != nil {
			return err
		}
		switch got.Status {
		case "pending":
			continue
		case "denied":
			return errors.New("the sign-in was denied in the dashboard")
		case "expired":
			return errors.New("the sign-in expired before it was approved; run `cargoforge login` again")
		case "approved":
			creds := config.Credentials{
				APIURL: *apiURL, Token: got.Token, TokenID: got.TokenID,
				Email: got.Email, Scope: got.Scope, ExpiresAt: got.ExpiresAt,
			}
			if err := config.Save(creds); err != nil {
				return fmt.Errorf("signed in, but couldn't store it: %w", err)
			}
			a.printf("Signed in as %s", got.Email)
			if got.Scope != "" && got.Scope != "full" {
				a.printf(" (%s access)", got.Scope)
			}
			a.printf(".\n")
			if os.Getenv("CARGOFORGE_TOKEN") != "" {
				a.printf("Note: CARGOFORGE_TOKEN is set, and is used instead while it is.\n")
			}
			return nil
		default:
			return fmt.Errorf("unexpected answer from the API: %q", got.Status)
		}
	}
}

func (a *App) logout(ctx context.Context, args []string) error {
	fs := a.flags("logout", "logout")
	if err := fs.Parse(args); err != nil {
		return err
	}
	creds, err := config.Load()
	if err != nil {
		return err
	}
	if creds.Token == "" {
		a.printf("Not signed in.\n")
		return nil
	}
	// Revoke the token on the server too; signing out locally happens anyway.
	revokeErr := api.New(creds.APIURL, creds.Token).Post(ctx, "/cli/logout", nil, nil)
	if err := config.Clear(); err != nil {
		return err
	}
	if revokeErr != nil && !api.IsStatus(revokeErr, http.StatusUnauthorized) {
		a.printf("Signed out here. The server didn't confirm (%v); you can revoke it under API Keys.\n", revokeErr)
		return nil
	}
	a.printf("Signed out.\n")
	return nil
}

func (a *App) whoami(ctx context.Context, args []string) error {
	fs := a.flags("whoami [--json]", "whoami")
	a.jsonFlag(fs, "print the account, the API and how this machine is signed in as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	var me api.User
	if err := client.Get(ctx, "/auth/me", &me); err != nil {
		return err
	}
	if a.json {
		out := map[string]any{"email": me.Email, "api_url": client.BaseURL,
			"using_token_env": os.Getenv("CARGOFORGE_TOKEN") != "", "expires_at": nil}
		if os.Getenv("CARGOFORGE_TOKEN") == "" {
			if creds, _ := config.Load(); creds.ExpiresAt != nil {
				out["expires_at"] = creds.ExpiresAt
			}
		}
		return a.printJSON(out)
	}
	a.printf("%s on %s\n", me.Email, client.BaseURL)
	if os.Getenv("CARGOFORGE_TOKEN") != "" {
		a.printf("(using CARGOFORGE_TOKEN)\n")
	} else if creds, _ := config.Load(); creds.ExpiresAt != nil {
		a.printf("This sign-in expires %s.\n", creds.ExpiresAt.Local().Format("2 Jan 2006"))
	}
	return nil
}

// Projects -----------------------------------------------------------------

func (a *App) projects(ctx context.Context, args []string) error {
	fs := a.flags("projects [NAME] [--json]", "projects [NAME] [--json]")
	asJSON := a.jsonFlag(fs, "print them as JSON")
	if err := fs.Parse(interspersed(args, nil)); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("usage: cargoforge projects [NAME]")
	}
	if fs.NArg() == 1 {
		// One project: what `status` shows for it.
		statusArgs := []string{"--project", fs.Arg(0)}
		if *asJSON {
			statusArgs = append(statusArgs, "--json")
		}
		return a.status(ctx, statusArgs)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	var list []api.Project
	if err := client.Get(ctx, "/projects", &list); err != nil {
		return err
	}
	if *asJSON {
		if list == nil {
			list = []api.Project{}
		}
		return a.printJSON(list)
	}
	if len(list) == 0 {
		a.printf("No projects yet. Run `cargoforge up` in a folder with a compose file.\n")
		return nil
	}
	linked, _ := readLink(a.Dir)
	for _, p := range list {
		marker := " "
		if linked != nil && linked.ProjectID == p.ID {
			marker = "*"
		}
		note := ""
		if p.ExpiresAt != nil {
			note = "  sandbox, deleted " + expiryText(*p.ExpiresAt)
		}
		a.printf("%s %-30s %-10s %s%s\n", marker, p.Name, p.Status, p.ID, note)
	}
	return nil
}

func (a *App) link(ctx context.Context, args []string) error {
	fs := a.flags("link [project name or id] [--create] [--region ID] [--stateless] [--json]", "link")
	create := fs.Bool("create", false, "create the project if there's none by that name")
	region := fs.String("region", "", "when this creates the project: the region to run in (see `cargoforge regions`)")
	stateless := fs.Bool("stateless", false, "when this creates the project: make it stateless (no volumes, nothing kept, free while asleep)")
	a.jsonFlag(fs, "print the linked project, and whether this created it, as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"region": true})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if *region != "" {
		if err := checkRegion(ctx, client, *region); err != nil {
			return err
		}
	}
	name := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if name == "" {
		name = defaultProjectName(a.Dir)
	}
	project, err := findProject(ctx, client, name)
	if err != nil {
		return err
	}
	if project == nil && !*create && len(fs.Args()) == 0 && fileExists(filepath.Join(a.Dir, filepath.FromSlash(devDir), "compose.yml")) {
		// `cargoforge dev` runs here, and link can look like the way back
		// to the local app. It isn't: say what is, rather than offer to
		// create a project on CargoForge.
		a.printf("This folder runs on this machine with `cargoforge dev`, and there's no project %q on CargoForge.\n", name)
		a.printf("To get back to the local app: `cargoforge dev attach` (or `cargoforge dev logs -f`, `dev ps`, `dev stats`).\n")
		a.printf("To deploy it to CargoForge: `cargoforge link --create` makes the project, or `cargoforge up` makes it and deploys.\n")
		return &exitCodeError{code: exitNotFound, msg: jsonOnly(a.json, fmt.Sprintf("no project %q on CargoForge (this folder runs locally with `cargoforge dev`)", name))}
	}
	created := false
	if project == nil {
		if !*create && !a.confirm(fmt.Sprintf("There's no project %q. Create it?", name)) {
			return notFoundf("no project %q (use --create to make it)", name)
		}
		created = true
		project, err = createProject(ctx, client, name, *region, *stateless)
		if err != nil {
			return err
		}
		a.printf("Created project %s.\n", project.Name)
	} else if err := regionMatches(project, *region); err != nil {
		return err
	}
	if err := writeLink(a.Dir, projectLink{ProjectID: project.ID, Name: project.Name}); err != nil {
		return err
	}
	a.printf("Linked this folder to %s.\n", project.Name)
	if a.json {
		return a.printJSON(map[string]any{"project": project, "created": created})
	}
	return nil
}
