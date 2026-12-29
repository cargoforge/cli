package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/cargoforge/cli/internal/api"
)

// `cargoforge links`: another project's service, reached by name over the
// private network (docs/project-links.md).

const projectLinksFlag = "project_links"

type linkEnd struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type serviceLink struct {
	ID          string  `json:"id"`
	Direction   string  `json:"direction"`
	Source      linkEnd `json:"source"`
	Target      linkEnd `json:"target"`
	Service     string  `json:"service"`
	Port        int     `json:"port"`
	Name        string  `json:"name"`
	Address     string  `json:"address"`
	State       string  `json:"state"`
	Detail      *string `json:"detail"`
	NeedsDeploy bool    `json:"needs_deploy"`
	CreatedAt   string  `json:"created_at"`
}

func (a *App) links(ctx context.Context, args []string) error {
	usage := "links [ls] | links add PROJECT/SERVICE[:PORT] [--name NAME] | links rm NAME|ID"
	sub, rest := "ls", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "links")
	projectName := projectFlag(fs, "project name or id")
	port := fs.Int("port", 0, "with add: the service's `port` (default: the one it publishes)")
	name := fs.String("name", "", "with add: the `name` this project reaches it by (default: the service's)")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(rest, map[string]bool{
		"project": true, "p": true, "port": true, "name": true,
	})); err != nil {
		return err
	}
	wantArgs := 1
	if sub == "ls" || sub == "list" {
		wantArgs = 0
	}
	if fs.NArg() != wantArgs || !slices.Contains([]string{"ls", "list", "add", "rm"}, sub) {
		return errors.New("usage: cargoforge " + usage)
	}
	var body map[string]any
	if sub == "add" {
		// A project's name can hold a slash, a service's can't.
		at := strings.LastIndex(fs.Arg(0), "/")
		if at < 1 || at == len(fs.Arg(0))-1 {
			return fmt.Errorf("%q: name the project and its service, like shared/postgres:5432", fs.Arg(0))
		}
		service, portText, hasPort := strings.Cut(fs.Arg(0)[at+1:], ":")
		if hasPort {
			if _, err := fmt.Sscanf(portText, "%d", port); err != nil || fmt.Sprint(*port) != portText {
				return fmt.Errorf("%q isn't a port", portText)
			}
		}
		body = map[string]any{"project": fs.Arg(0)[:at], "service": service}
		if *port != 0 {
			body["port"] = *port
		}
		if *name != "" {
			body["name"] = *name
		}
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/links"
	if sub == "add" {
		if err := requireFlag(ctx, client, projectLinksFlag, "`links add`"); err != nil {
			return err
		}
		var made serviceLink
		if err := client.Post(ctx, base, body, &made); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(made)
		}
		a.printf("%s can reach %s in %s at %s:%d.\n", made.Source.Name, made.Service, made.Target.Name, made.Name, made.Port)
		if made.NeedsDeploy {
			a.printf("The name works from the next deploy (`cargoforge redeploy`). Until then, use %s:%d.\n", made.Address, made.Port)
		}
		return nil
	}
	var links []serviceLink
	if err := client.Get(ctx, base, &links); err != nil {
		return err
	}
	if sub == "rm" {
		at := slices.IndexFunc(links, func(l serviceLink) bool {
			return l.ID == fs.Arg(0) || l.Direction == "out" && l.Name == fs.Arg(0)
		})
		if at < 0 {
			return fmt.Errorf("%s has no link %q", project.Name, fs.Arg(0))
		}
		if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(links[at].ID), nil, nil, nil); err != nil {
			return err
		}
		if a.json {
			return a.printJSON(map[string]string{"removed": links[at].ID})
		}
		a.printf("Removed: %s no longer reaches %s in %s.\n", links[at].Source.Name, links[at].Service, links[at].Target.Name)
		return nil
	}
	if *asJSON {
		return a.printJSON(orEmpty(links))
	}
	if len(links) == 0 {
		a.printf("No links. Reach another project's service with `cargoforge links add PROJECT/SERVICE`.\n")
		return nil
	}
	w := tabwriter.NewWriter(a.Out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "FROM\tCONNECTS TO\tREACHES\tSTATE\tID")
	for _, l := range links {
		state := l.State
		if l.Detail != nil {
			state += ": " + *l.Detail
		}
		fmt.Fprintf(w, "%s\t%s:%d\t%s/%s\t%s\t%s\n", l.Source.Name, l.Name, l.Port, l.Target.Name, l.Service, state, l.ID)
	}
	return w.Flush()
}
