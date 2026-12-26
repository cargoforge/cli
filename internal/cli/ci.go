package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// OIDC deploys from CI (docs/oidc-deploys.md, flag oidc_deploys).
//
// `cargoforge ci trust add|ls|rm` says which CI jobs may deploy a project.
// In a CI job with no CARGOFORGE_TOKEN, every command trades the job's
// identity token for a short-lived key first (ciExchange): GitHub Actions
// with `permissions: id-token: write`, or any CI that puts a token for the
// API's address in CARGOFORGE_ID_TOKEN (GitLab's `id_tokens:`).
const oidcFlag = "oidc_deploys"

type ciTrust struct {
	ID           string     `json:"id"`
	Provider     string     `json:"provider"`
	Repository   string     `json:"repository"`
	RepositoryID *string    `json:"repository_id"`
	Ref          *string    `json:"ref"`
	Environment  *string    `json:"environment"`
	LastUsedAt   *time.Time `json:"last_used_at"`
}

type ciTrusts struct {
	Audience string    `json:"audience"`
	Trusts   []ciTrust `json:"trusts"`
}

func (a *App) ci(ctx context.Context, args []string) error {
	usage := "ci trust add (--github OWNER/REPO | --gitlab GROUP/PROJECT) [--ref BRANCH|refs/...] [--environment NAME] | ci trust ls | ci trust rm ID"
	if asksForHelp(args) {
		args = append([]string{"trust"}, args...)
	}
	if len(args) == 0 || args[0] != "trust" {
		return errors.New("usage: cargoforge " + usage)
	}
	args = args[1:]
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	sub, rest := args[0], args[1:]
	fs := a.flags(usage, "ci")
	projectName := projectFlag(fs, "project name or id (default: the folder's linked project)")
	github := fs.String("github", "", "with add: the GitHub repository, owner/repo")
	gitlab := fs.String("gitlab", "", "with add: the GitLab project's path, group/project")
	ref := fs.String("ref", "", "with add: only this branch, or refs/tags/v* (default: any branch or tag)")
	environment := fs.String("environment", "", "with add: only jobs in this deployment environment")
	asJSON := a.jsonFlag(fs, "print JSON")
	if err := fs.Parse(interspersed(rest, map[string]bool{"project": true, "p": true, "github": true, "gitlab": true, "ref": true, "environment": true})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, oidcFlag, "`cargoforge ci`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/ci-trusts"

	switch sub {
	case "ls", "list":
		if fs.NArg() != 0 {
			return errors.New("usage: cargoforge ci trust ls")
		}
		var got ciTrusts
		if err := client.Get(ctx, base, &got); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(got)
		}
		if len(got.Trusts) == 0 {
			a.printf("No CI jobs may deploy %s. Add one with `cargoforge ci trust add --github OWNER/REPO`.\n", project.Name)
			return nil
		}
		a.printf("CI jobs that may deploy %s (their token's audience: %s):\n", project.Name, got.Audience)
		for _, t := range got.Trusts {
			a.printf("  %s  %s\n", t.ID, describeTrust(t))
		}
		return nil
	case "add":
		if fs.NArg() != 0 {
			return errors.New("usage: cargoforge " + usage)
		}
		body := map[string]any{}
		switch {
		case *github != "" && *gitlab != "":
			return errors.New("give --github or --gitlab, not both")
		case *github != "":
			body["provider"], body["repository"] = "github", *github
		case *gitlab != "":
			body["provider"], body["repository"] = "gitlab", *gitlab
		default:
			return errors.New("say which repository: --github OWNER/REPO or --gitlab GROUP/PROJECT")
		}
		if *ref != "" {
			body["ref"] = *ref
		}
		if *environment != "" {
			body["environment"] = *environment
		}
		var trust ciTrust
		if err := client.Post(ctx, base, body, &trust); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(trust)
		}
		a.printf("CI jobs of %s may now deploy %s, with a key that lasts minutes.\n", describeTrust(trust), project.Name)
		a.printf("In the job, `cargoforge` needs no token: see https://docs.cargoforge.dev/automate/ci-oidc/\n")
		return nil
	case "rm", "remove":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge ci trust rm ID (see `cargoforge ci trust ls`)")
		}
		if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(fs.Arg(0)), nil, nil, nil); err != nil {
			return err
		}
		if a.json {
			return a.printJSON(map[string]any{"removed": map[string]string{"id": fs.Arg(0)}})
		}
		a.printf("Removed. Keys that trust gave out stop working now.\n")
		return nil
	}
	return fmt.Errorf("unknown `ci trust` command %q; use add, ls or rm", sub)
}

func describeTrust(t ciTrust) string {
	text := t.Provider + " " + t.Repository
	if t.Ref != nil {
		text += " " + strings.TrimPrefix(*t.Ref, "refs/heads/")
	} else {
		text += " (any branch or tag)"
	}
	if t.Environment != nil {
		text += ", environment " + *t.Environment
	}
	return text
}

// The token trade ----------------------------------------------------------

type ciKey struct {
	Token       string    `json:"token"`
	ExpiresAt   time.Time `json:"expires_at"`
	ProjectName string    `json:"project_name"`
}

// ciIdentityToken is this CI job's identity token for audience, or "" when
// the job has none (not in CI, or the job wasn't given one).
func ciIdentityToken(ctx context.Context, hc *http.Client, audience string) (string, error) {
	if token := os.Getenv("CARGOFORGE_ID_TOKEN"); token != "" {
		return token, nil
	}
	requestURL := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_URL")
	requestToken := os.Getenv("ACTIONS_ID_TOKEN_REQUEST_TOKEN")
	if requestURL == "" || requestToken == "" {
		return "", nil
	}
	u, err := url.Parse(requestURL)
	if err != nil {
		return "", fmt.Errorf("ACTIONS_ID_TOKEN_REQUEST_URL is unreadable: %w", err)
	}
	q := u.Query()
	q.Set("audience", audience)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+requestToken)
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("couldn't get this job's identity token from GitHub: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GitHub didn't give this job an identity token (HTTP %d); does the workflow have `permissions: id-token: write`?", resp.StatusCode)
	}
	var got struct {
		Value string `json:"value"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil || got.Value == "" {
		return "", errors.New("GitHub's identity token answer was unreadable")
	}
	return got.Value, nil
}

// ciExchange trades the job's identity token for a key, or returns "" when
// there's no identity token to trade.
func (a *App) ciExchange(apiURL string) (string, error) {
	if a.ciToken != "" && time.Until(a.ciExpires) > time.Minute {
		return a.ciToken, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	anon := api.New(apiURL, "")
	audience := os.Getenv("CARGOFORGE_OIDC_AUDIENCE")
	if audience == "" {
		audience = strings.TrimRight(apiURL, "/")
	}
	identity, err := ciIdentityToken(ctx, anon.HTTP, audience)
	if err != nil || identity == "" {
		return "", err
	}
	body := map[string]any{"token": identity}
	if want := os.Getenv("CARGOFORGE_PROJECT"); want != "" {
		if looksLikeID(want) {
			body["project_id"] = want
		} else {
			body["project"] = want
		}
	}
	var key ciKey
	if err := anon.Post(ctx, "/ci/token", body, &key); err != nil {
		return "", fmt.Errorf("couldn't trade this CI job's identity token for a key: %w", err)
	}
	a.ciToken, a.ciExpires = key.Token, key.ExpiresAt
	return key.Token, nil
}

// looksLikeID: a project id (a UUID) rather than a name.
func looksLikeID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !strings.ContainsRune("0123456789abcdefABCDEF", c) {
				return false
			}
		}
	}
	return true
}
