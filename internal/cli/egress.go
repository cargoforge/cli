package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// egress ---------------------------------------------------------------------
//
// docs/egress-policy.md: where the project's containers may open
// connections to. "allowlist" (the default for new projects) lets them reach
// only the hosts its compose file declares (x-cargoforge.egress) and the ones
// added here; "open" lets them reach anywhere (Cargo plan, or a project that
// was open already). Inbound requests are never affected. A bundle's name
// (pypi, npm, github...) goes wherever a host does and stands for its hosts.

type egressBlocked struct {
	Address  string  `json:"address"`
	Port     int     `json:"port"`
	Attempts int     `json:"attempts"`
	Hostname *string `json:"hostname"`
}

type egressBundle struct {
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Hosts       []string `json:"hosts"`
}

type egressState struct {
	Policy        string          `json:"policy"`
	CanTurnOff    bool            `json:"can_turn_off"`
	DeclaredHosts []string        `json:"declared_hosts"`
	AllowedHosts  []string        `json:"allowed_hosts"`
	Blocked       []egressBlocked `json:"blocked"`
	Enforced      *bool           `json:"enforced"`
	DefaultDeny   bool            `json:"default_deny"`
	Bundles       []egressBundle  `json:"bundles"`
}

func (a *App) egress(ctx context.Context, args []string) error {
	usage := "egress [status] | egress on | egress off | egress allow HOST... | egress disallow HOST..."
	if len(args) == 0 || asksForHelp(args) {
		args = append([]string{"status"}, args...)
	}
	fs := a.flags(usage, "egress")
	projectName := projectFlag(fs, "project name or id")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	if err := fs.Parse(args[1:]); err != nil {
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
	base := "/projects/" + api.Escape(project.ID) + "/egress"
	var state egressState
	switch args[0] {
	case "status", "ls", "list":
		err = client.Get(ctx, base, &state)
	case "on", "off":
		policy := "allowlist"
		if args[0] == "off" {
			policy = "open"
		}
		err = client.Do(ctx, http.MethodPut, base, map[string]string{"policy": policy}, &state, nil)
	case "allow", "add":
		if fs.NArg() == 0 {
			return errors.New("usage: cargoforge " + usage)
		}
		for _, host := range fs.Args() {
			if err = client.Post(ctx, base+"/hosts", map[string]string{"host": host}, &state); err != nil {
				return fmt.Errorf("%s: %w", host, err)
			}
		}
	case "disallow", "rm", "remove":
		if fs.NArg() == 0 {
			return errors.New("usage: cargoforge " + usage)
		}
		for _, host := range fs.Args() {
			if err = client.Do(ctx, http.MethodDelete, base+"/hosts/"+api.Escape(host), nil, &state, nil); err != nil {
				return fmt.Errorf("%s: %w", host, err)
			}
		}
	default:
		return errors.New("usage: cargoforge " + usage)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(state)
	}
	a.printEgress(&state)
	return nil
}

func (a *App) printEgress(s *egressState) {
	if s.Policy == "open" {
		a.printf("Egress: open. Containers can connect to any public address.\n")
		if !s.CanTurnOff {
			return
		}
		a.printf("Restrict it to the hosts you list with `cargoforge egress on`.\n")
		return
	}
	a.printf("Egress: allowlist. Containers can connect only to these hosts (DNS always works):\n")
	if len(s.DeclaredHosts) == 0 && len(s.AllowedHosts) == 0 {
		a.printf("  (none yet)\n")
	}
	bundles := map[string]egressBundle{}
	for _, b := range s.Bundles {
		bundles[b.Name] = b
	}
	for _, h := range s.DeclaredHosts {
		a.printf("  %s  (compose file)%s\n", h, bundleHosts(bundles, h))
	}
	for _, h := range s.AllowedHosts {
		a.printf("  %s%s\n", h, bundleHosts(bundles, h))
	}
	if s.Enforced != nil && !*s.Enforced {
		a.printf("Note: the server running this project doesn't enforce it yet.\n")
	}
	if len(s.Blocked) > 0 {
		a.printf("\nBlocked in the last hour:\n")
		for _, b := range s.Blocked {
			name := b.Address
			if b.Hostname != nil && *b.Hostname != "" {
				name = *b.Hostname + " (" + b.Address + ")"
			}
			a.printf("  %s port %d, %d attempt%s\n", name, b.Port, b.Attempts, plural(b.Attempts))
		}
		a.printf("Allow one with `cargoforge egress allow HOST`.\n")
	}
	if len(s.Bundles) > 0 {
		names := make([]string, 0, len(s.Bundles))
		for _, b := range s.Bundles {
			names = append(names, b.Name)
		}
		a.printf("Bundles you can allow by name: %s.\n", strings.Join(names, ", "))
	}
	if s.CanTurnOff {
		a.printf("Turn the restriction off with `cargoforge egress off`.\n")
	}
}

// bundleHosts is what a bundle's name stands for, " = host, host", or "" for
// a plain host.
func bundleHosts(bundles map[string]egressBundle, name string) string {
	b, ok := bundles[name]
	if !ok {
		return ""
	}
	return " = " + strings.Join(b.Hosts, ", ")
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}
