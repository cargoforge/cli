package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// Who may do what in a project, and the account's events as a file
// (docs-site account/teams.md and account/events.md).

const projectRolesFlag = "project_roles"

type projectMember struct {
	UserID string `json:"user_id"`
	Email  string `json:"email"`
	Role   string `json:"role"`
}

func (a *App) members(ctx context.Context, args []string) error {
	usage := "members [ls] | members set EMAIL viewer|deployer|admin | members rm EMAIL"
	sub, rest := "ls", args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, rest = args[0], args[1:]
	}
	fs := a.flags(usage, "members")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the answer as JSON")
	if err := fs.Parse(interspersed(rest, map[string]bool{"project": true, "p": true})); err != nil {
		return err
	}
	wantArgs, known := map[string]int{"ls": 0, "list": 0, "set": 2, "rm": 1}[sub]
	if !known || fs.NArg() != wantArgs {
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, projectRolesFlag, "`members`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/members"
	var members []projectMember
	if sub == "set" {
		body := map[string]string{"email": fs.Arg(0), "role": fs.Arg(1)}
		if err := client.Do(ctx, http.MethodPut, base, body, &members, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(orEmpty(members))
		}
		a.printf("%s is now %s of %s.\n", fs.Arg(0), fs.Arg(1), project.Name)
		return nil
	}
	if err := client.Get(ctx, base, &members); err != nil {
		return err
	}
	if sub == "rm" {
		i := slices.IndexFunc(members, func(m projectMember) bool { return strings.EqualFold(m.Email, fs.Arg(0)) })
		if i < 0 {
			return notFoundf("%s has no role in %s; see `cargoforge members`", fs.Arg(0), project.Name)
		}
		if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(members[i].UserID), nil, nil, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(map[string]string{"removed": members[i].Email})
		}
		a.printf("%s can't open %s any more.\n", members[i].Email, project.Name)
		return nil
	}
	if *asJSON {
		return a.printJSON(orEmpty(members))
	}
	for _, m := range members {
		a.printf("%-9s %s\n", m.Role, m.Email)
	}
	return nil
}

type accountEvent struct {
	OccurredAt  string  `json:"occurred_at"`
	Label       string  `json:"label"`
	Status      *string `json:"status"`
	ProjectName *string `json:"project_name"`
	ActorEmail  *string `json:"actor_email"`
	Source      *string `json:"source"`
}

func (a *App) events(ctx context.Context, args []string) error {
	fs := a.flags("events [--since 7d] [--until TIME] [--project NAME] [--csv]", "events")
	projectName := projectFlag(fs, "only this project's (default: the whole account)")
	since := fs.String("since", "7d", "from this `time` on: 2h, 7d or 2027-01-31")
	until := fs.String("until", "", "up to this `time`")
	asCSV := fs.Bool("csv", false, "print a CSV file")
	asJSON := a.jsonFlag(fs, "print the events as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || (*asCSV && *asJSON) {
		return errors.New("usage: cargoforge events [--since 7d] [--until TIME] [--project NAME] [--csv | --json]")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, projectRolesFlag, "`events`"); err != nil {
		return err
	}
	params := url.Values{"format": {"json"}}
	if *asCSV {
		params.Set("format", "csv")
	}
	for name, text := range map[string]string{"since": *since, "until": *until} {
		if text == "" {
			continue
		}
		at, err := pastTime(text, time.Now())
		if err != nil {
			return err
		}
		params.Set(name, at.UTC().Format(time.RFC3339))
	}
	// Not the folder's project: a list of the account's events that leaves
	// some out without saying so would be a bad audit.
	if *projectName != "" {
		project, err := a.resolveProject(ctx, client, *projectName)
		if err != nil {
			return err
		}
		params.Set("project_id", project.ID)
	}
	resp, err := client.Stream(ctx, "/activity/export?"+params.Encode())
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if before := resp.Header.Get("X-More-Before"); before != "" {
		defer fmt.Fprintf(a.Err, "[there are older events too: use --until %s]\n", before)
	}
	if *asCSV || *asJSON {
		// The server's document is the one --json prints: finish adds none.
		a.printedJSON = true
		_, err := io.Copy(a.Out, resp.Body)
		return err
	}
	var events []accountEvent
	if err := json.NewDecoder(resp.Body).Decode(&events); err != nil {
		return err
	}
	if len(events) == 0 {
		a.printf("Nothing happened in that time.\n")
	}
	for _, e := range events {
		line := e.Label
		if e.ProjectName != nil && !strings.Contains(line, *e.ProjectName) {
			line += " (" + *e.ProjectName + ")"
		}
		if e.Status != nil && *e.Status == "failed" {
			line += ": failed"
		}
		a.printf("%s  %s  %s\n", localStamp(e.OccurredAt), orDefault(e.ActorEmail, orDefault(e.Source, "system")), line)
	}
	return nil
}
