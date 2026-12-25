package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/cargoforge/cli/internal/api"
)

// ports ----------------------------------------------------------------------
//
// Every port a project publishes and where each is reached, from GET
// /projects/{id}/ports (docs/published-ports.md): an HTTPS address for each
// TCP port, a host:port for UDP ports and TCP ports listed in
// x-cargoforge.raw_tcp, or why a port has neither. Read-only. Behind the
// every_published_port feature flag.

const portsFlag = "every_published_port"

type publishedPort struct {
	Service  string  `json:"service"`
	Port     int     `json:"port"`
	Protocol string  `json:"protocol"`
	Kind     *string `json:"kind"`
	URL      *string `json:"url"`
	Address  *string `json:"address"`
	Note     *string `json:"note"`
}

func (a *App) ports(ctx context.Context, args []string) error {
	fs := a.flags("ports [--project NAME] [--json]", "ports")
	projectName := projectFlag(fs, "project name or id")
	asJSON := fs.Bool("json", false, "print it as JSON")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true})); err != nil {
		return err
	}
	if fs.NArg() > 0 {
		return errors.New("usage: cargoforge ports [--project NAME] [--json]")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, portsFlag, "`cargoforge ports`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var list []publishedPort
	if err := client.Get(ctx, fmt.Sprintf("/projects/%s/ports", api.Escape(project.ID)), &list); err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(list)
	}
	if len(list) == 0 {
		a.printf("%s publishes no ports.\n", project.Name)
		return nil
	}
	service := 0
	for _, p := range list {
		if len(p.Service) > service {
			service = len(p.Service)
		}
	}
	for _, p := range list {
		where := ""
		switch {
		case p.URL != nil:
			where = *p.URL
		case p.Address != nil:
			where = *p.Address + "  (plain " + p.Protocol + ")"
		case p.Note != nil:
			where = *p.Note
		}
		a.printf("%-*s  %-9s %s\n", service, p.Service, fmt.Sprintf("%d/%s", p.Port, p.Protocol), where)
	}
	return nil
}
