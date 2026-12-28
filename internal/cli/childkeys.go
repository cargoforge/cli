package cli

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// child-keys -----------------------------------------------------------------
//
// Keys the CLI's own key mints for sub-agents (docs-site automate/api-keys.md,
// "Child keys"): never wider than it in scope, limits, projects or expiry,
// and revoked with it. Behind the child_api_keys feature flag.

const childKeysFlag = "child_api_keys"

type childKey struct {
	ID                     string     `json:"id"`
	Name                   string     `json:"name"`
	Token                  string     `json:"token,omitempty"`
	Scope                  string     `json:"scope"`
	CreatedAt              time.Time  `json:"created_at"`
	ExpiresAt              *time.Time `json:"expires_at"`
	RevokedAt              *time.Time `json:"revoked_at,omitempty"`
	LastUsedAt             *time.Time `json:"last_used_at,omitempty"`
	MonthlySpendLimitCents *int64     `json:"monthly_spend_limit_cents"`
	MaxContainers          *int       `json:"max_containers"`
	MaxSandboxes           *int       `json:"max_sandboxes,omitempty"`
	MaxSandboxHours        *int       `json:"max_sandbox_hours,omitempty"`
	ParentAPIKeyID         *string    `json:"parent_api_key_id"`
	ProjectIDs             []string   `json:"project_ids"`
	SpendThisPeriodCents   *int64     `json:"spend_this_period_cents,omitempty"`
	RunningContainers      *int       `json:"running_containers,omitempty"`
}

// stringList: a repeatable string flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// parseLifetime reads "30m", "2h", "1h30m" or "7d" as whole minutes, rounded up.
func parseLifetime(s string) (int, error) {
	s = strings.TrimSpace(s)
	var d time.Duration
	if days, ok := strings.CutSuffix(s, "d"); ok {
		n, err := strconv.ParseFloat(days, 64)
		if err != nil || n <= 0 {
			return 0, fmt.Errorf("%q: give a length like 30m, 2h or 7d", s)
		}
		d = time.Duration(n * float64(24*time.Hour))
	} else {
		parsed, err := time.ParseDuration(s)
		if err != nil || parsed <= 0 {
			return 0, fmt.Errorf("%q: give a length like 30m, 2h or 7d", s)
		}
		d = parsed
	}
	return int(math.Ceil(d.Minutes())), nil
}

func (a *App) childKeys(ctx context.Context, args []string) error {
	usage := "child-keys [ls] [--json] | child-keys create NAME [--scope read|deploy] [--expires 2h] " +
		"[--spend-limit $] [--max-containers N] [--max-sandboxes N] [--project NAME]... | child-keys rm ID"
	sub := "ls"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	fs := a.flags(usage, "child-keys")
	scope := fs.String("scope", "", "with create: read or deploy (default deploy, or read under a read key)")
	expires := fs.String("expires", "", "with create: how long it lasts, like 30m, 2h or 7d (default 24h, never past this key's own end)")
	spendLimit := fs.String("spend-limit", "", "with create: what its deployments may cost this billing period, in dollars (default this key's)")
	maxContainers := fs.Int("max-containers", 0, "with create: how many containers it may run at once (default this key's)")
	maxSandboxes := fs.Int("max-sandboxes", 0, "with create: how many sandboxes it may have at once (default this key's)")
	var projects stringList
	fs.Var(&projects, "project", "with create: limit it to this project (name or id); repeat for more")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{
		"scope": true, "expires": true, "spend-limit": true, "max-containers": true, "max-sandboxes": true, "project": true,
	})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, childKeysFlag, "`cargoforge child-keys`"); err != nil {
		return err
	}

	switch sub {
	case "ls", "list":
		if fs.NArg() != 0 {
			return errors.New("usage: cargoforge child-keys [ls] [--json]")
		}
		var keys []childKey
		if err := client.Get(ctx, "/api-keys/children", &keys); err != nil {
			return err
		}
		if *asJSON {
			if keys == nil {
				keys = []childKey{}
			}
			return a.printJSON(keys)
		}
		if len(keys) == 0 {
			a.printf("This key has no child keys. Mint one with `cargoforge child-keys create NAME`.\n")
		}
		for i := range keys {
			a.printChildKey(&keys[i])
		}
		return nil
	case "create":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge child-keys create NAME [--scope read|deploy] [--expires 2h]")
		}
		body := map[string]any{"name": fs.Arg(0)}
		if *scope != "" {
			if *scope != "read" && *scope != "deploy" {
				return errors.New("--scope is read or deploy: a child key is never full")
			}
			body["scope"] = *scope
		}
		if *expires != "" {
			minutes, err := parseLifetime(*expires)
			if err != nil {
				return err
			}
			body["expires_in_minutes"] = minutes
		}
		if *spendLimit != "" {
			cents, err := parseDollars(*spendLimit)
			if err != nil {
				return err
			}
			if cents == nil {
				return errors.New("--spend-limit: give dollars, like 5 or 0.50 (a child key can't have more than this key)")
			}
			body["monthly_spend_limit_cents"] = *cents
		}
		if *maxContainers < 0 {
			return errors.New("--max-containers: give a number of containers, 1 or more")
		}
		if *maxContainers > 0 {
			body["max_containers"] = *maxContainers
		}
		if *maxSandboxes < 0 {
			return errors.New("--max-sandboxes: give a number of sandboxes, 1 or more")
		}
		if *maxSandboxes > 0 {
			body["max_sandboxes"] = *maxSandboxes
		}
		if len(projects) > 0 {
			ids := []string{}
			for _, name := range projects {
				project, err := findProject(ctx, client, name)
				if err != nil {
					return err
				}
				if project == nil {
					return fmt.Errorf("no project %q (see `cargoforge projects`)", name)
				}
				ids = append(ids, project.ID)
			}
			body["project_ids"] = ids
		}
		var key childKey
		if err := client.Post(ctx, "/api-keys/children", body, &key); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(key)
		}
		a.printChildKey(&key)
		a.printf("Token (shown only now; give it to the sub-agent as CARGOFORGE_TOKEN):\n  %s\n", key.Token)
		return nil
	case "rm", "revoke":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge child-keys rm ID")
		}
		var key childKey
		if err := client.Do(ctx, http.MethodDelete, "/api-keys/children/"+api.Escape(fs.Arg(0)), nil, &key, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(key)
		}
		a.printf("Revoked child key %q and every key it made.\n", key.Name)
		return nil
	}
	return errors.New("usage: cargoforge " + usage)
}

func (a *App) printChildKey(k *childKey) {
	state := k.Scope
	switch {
	case k.RevokedAt != nil:
		state += ", revoked"
	case k.ExpiresAt != nil:
		state += ", expires " + k.ExpiresAt.Local().Format("Jan 2 15:04")
	}
	a.printf("%s  %s (%s)\n", k.ID, k.Name, state)
	var limits []string
	if k.MonthlySpendLimitCents != nil {
		limits = append(limits, "spend limit "+dollarsFromCents(*k.MonthlySpendLimitCents))
	}
	if k.MaxContainers != nil {
		limits = append(limits, fmt.Sprintf("at most %d containers", *k.MaxContainers))
	}
	if k.ProjectIDs != nil {
		limits = append(limits, fmt.Sprintf("%d project(s) only", len(k.ProjectIDs)))
	}
	if len(limits) > 0 {
		a.printf("  %s\n", strings.Join(limits, ", "))
	}
}
