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
	usage := "egress [status] | egress on | egress off | egress allow HOST... | egress disallow HOST... | egress ip [on|off]"
	if len(args) == 0 || asksForHelp(args) {
		args = append([]string{"status"}, args...)
	}
	fs := a.flags(usage, "egress")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the result as JSON")
	yes := fs.Bool("yes", false, "with `ip off`: don't ask")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{"project": true})); err != nil {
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
	if args[0] == "ip" {
		return a.outboundIP(ctx, client, project, fs.Args(), *asJSON, *yes)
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

// egress ip ------------------------------------------------------------------
//
// docs/outbound-ips.md: a static address the project's connections to the
// internet come from, for a partner that allows only addresses it knows.

const outboundIPsFlag = "outbound_ips"

type outboundIP struct {
	Address *string `json:"address"`
	State   string  `json:"state"`
	Since   *string `json:"since"`
}

func (a *App) outboundIP(ctx context.Context, client *api.Client, project *api.Project, args []string, asJSON, yes bool) error {
	action := "status"
	if len(args) > 0 {
		action = args[0]
	}
	if len(args) > 1 || (action != "status" && action != "on" && action != "off") {
		return errors.New("usage: cargoforge egress ip [on|off]")
	}
	path := "/projects/" + api.Escape(project.ID) + "/outbound-ip"
	var ip outboundIP
	// Giving one up works with the flag off too.
	if action != "off" {
		if err := requireFlag(ctx, client, outboundIPsFlag, "`egress ip`"); err != nil {
			return err
		}
	}
	var err error
	switch action {
	case "on":
		err = client.Do(ctx, http.MethodPut, path, nil, &ip, nil)
	case "off":
		if err := client.Get(ctx, path, &ip); err != nil {
			return err
		}
		if ip.Address != nil && !yes {
			if !a.Interactive {
				return errors.New("pass --yes to give up the address: you can't get the same one back")
			}
			answer := a.readLine(fmt.Sprintf("Give up %s? You can't get it back. [y/N] ", *ip.Address))
			if !strings.EqualFold(strings.TrimSpace(answer), "y") {
				return errors.New("nothing changed")
			}
		}
		err = client.Do(ctx, http.MethodDelete, path, nil, &ip, nil)
	default:
		err = client.Get(ctx, path, &ip)
	}
	if err != nil {
		return err
	}
	if asJSON {
		return a.printJSON(ip)
	}
	if ip.Address == nil {
		a.printf("No static outbound IP. Its connections come from its server's address, which can change.\n")
		return nil
	}
	a.printf("Outbound IP: %s\n", *ip.Address)
	switch ip.State {
	case "active":
		a.printf("Active: the project's connections come from it.\n")
	case "away":
		a.printf("Not in use: the project moved to another server, and the address has to follow. We're on it.\n")
	default:
		a.printf("Not in use yet. It takes a few seconds, and the project has to be running.\n")
	}
	return nil
}
