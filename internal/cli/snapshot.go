package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// snapshot ------------------------------------------------------------------
//
// Snapshots (docs/snapshots.md, backend app/services/sandbox_snapshots.py):
// freeze the linked project's volumes, variables, settings and images, then
// fork several sandboxes from it in one call, each with its own hostnames.
// Behind the sandbox_snapshots feature flag.

const snapshotsFlag = "sandbox_snapshots"

type snapshotSandbox struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Status    string     `json:"status"`
	ExpiresAt *time.Time `json:"expires_at"`
}

type snapshot struct {
	ID        string  `json:"id"`
	ProjectID string  `json:"project_id"`
	Name      *string `json:"name"`
	State     string  `json:"state"`
	Error     *string `json:"error"`
	HasData   bool    `json:"has_data"`
	SizeBytes *int64  `json:"size_bytes"`
	// Nothing written after this is in its copy of the volumes; nil until
	// the worker has frozen them (taking one waits for that, mostly).
	DataFrozenAt *time.Time        `json:"data_frozen_at"`
	Services     []string          `json:"services"`
	Built        bool              `json:"built"`
	Variables    int               `json:"variables"`
	CreatedAt    time.Time         `json:"created_at"`
	ExpiresAt    time.Time         `json:"expires_at"`
	Sandboxes    []snapshotSandbox `json:"sandboxes"`
}

func (a *App) snapshot(ctx context.Context, args []string) error {
	usage := "snapshot [ls] | snapshot create [--name TEXT] | snapshot show ID | snapshot fork ID [--count 3] [--ttl 1h] [--prefix NAME] | snapshot rm ID"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "snapshot")
	projectName := projectFlag(fs, "project name or id")
	name := fs.String("name", "", "with create: a label for it")
	count := fs.Int("count", 1, "with fork: how many sandboxes (up to 5)")
	ttlFlag := fs.String("ttl", "1h", "with fork: each sandbox deletes itself this long from now (1m to 1h)")
	prefix := fs.String("prefix", "", "with fork: name them PREFIX-1, PREFIX-2, ... (default: the project's name)")
	asJSON := a.jsonFlag(fs, "print the result as JSON")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{
		"project": true, "p": true, "name": true, "count": true, "ttl": true, "prefix": true,
	})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, snapshotsFlag, "`cargoforge snapshot`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/snapshots"
	one := func(what string) (*snapshot, error) {
		if fs.NArg() != 1 {
			return nil, fmt.Errorf("usage: cargoforge snapshot %s ID", what)
		}
		var list []snapshot
		if err := client.Get(ctx, base, &list); err != nil {
			return nil, err
		}
		var found *snapshot
		for i := range list {
			if strings.HasPrefix(list[i].ID, fs.Arg(0)) {
				if found != nil {
					return nil, fmt.Errorf("%s matches more than one snapshot; give more of its id", fs.Arg(0))
				}
				found = &list[i]
			}
		}
		if found == nil {
			return nil, fmt.Errorf("%s isn't a snapshot of %s; see `cargoforge snapshot`", fs.Arg(0), project.Name)
		}
		return found, nil
	}

	switch args[0] {
	case "ls", "list":
		var list []snapshot
		if err := client.Get(ctx, base, &list); err != nil {
			return err
		}
		if *asJSON {
			if list == nil {
				list = []snapshot{}
			}
			return a.printJSON(list)
		}
		if len(list) == 0 {
			a.printf("No snapshots of %s. Take one with `cargoforge snapshot create`.\n", project.Name)
		}
		for i := range list {
			a.printSnapshotLine(&list[i])
		}
		return nil
	case "create":
		body := map[string]any{}
		if *name != "" {
			body["name"] = *name
		}
		var made snapshot
		if err := client.Do(ctx, http.MethodPost, base, body, &made, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(made)
		}
		a.printf("Took snapshot %s of %s; %s keeps running.\n", shortID(made.ID), project.Name, project.Name)
		if made.HasData && made.DataFrozenAt == nil {
			a.printf("Its volumes aren't frozen yet (the server is busy): changes made before `cargoforge snapshot show %s` gives a \"Frozen at\" time may still reach its sandboxes.\n", shortID(made.ID))
		}
		if made.State == "making" {
			a.printf("Its volumes are being copied. Fork it now with `cargoforge snapshot fork %s --count 3`; the sandboxes wait for the copy.\n", shortID(made.ID))
		} else {
			a.printf("Fork it with `cargoforge snapshot fork %s --count 3`.\n", shortID(made.ID))
		}
		return nil
	case "show":
		found, err := one("show")
		if err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(found)
		}
		a.printSnapshot(found)
		return nil
	case "fork":
		found, err := one("fork")
		if err != nil {
			return err
		}
		ttl, err := parseTTL(*ttlFlag)
		if err != nil {
			return fmt.Errorf("--ttl: %w", err)
		}
		body := map[string]any{"count": *count, "ttl_seconds": ttl}
		if *prefix != "" {
			body["name_prefix"] = *prefix
		}
		var forked struct {
			Sandboxes []api.Project `json:"sandboxes"`
		}
		if err := client.Do(ctx, http.MethodPost, base+"/"+api.Escape(found.ID)+"/forks", body, &forked,
			map[string]string{"Idempotency-Key": newKey("cli-snapshot-fork-")}); err != nil {
			return ttlError(err)
		}
		if *asJSON {
			return a.printJSON(forked.Sandboxes)
		}
		a.printf("Forked %d sandbox(es) from snapshot %s:\n", len(forked.Sandboxes), shortID(found.ID))
		for _, p := range forked.Sandboxes {
			expiry := ""
			if p.ExpiresAt != nil {
				expiry = ", deleted " + expiryText(*p.ExpiresAt)
			}
			a.printf("  %s%s\n", p.Name, expiry)
		}
		if found.State == "making" {
			a.printf("They start once the snapshot's volumes are copied.\n")
		}
		a.printf("Follow one, and see its addresses, with `cargoforge status --project NAME`.\n")
		return nil
	case "rm", "delete":
		found, err := one("rm")
		if err != nil {
			return err
		}
		if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(found.ID), nil, nil, nil); err != nil {
			return err
		}
		if a.json {
			return a.printJSON(map[string]any{"removed": found})
		}
		a.printf("Deleted snapshot %s. Sandboxes forked from it keep running until they expire.\n", shortID(found.ID))
		return nil
	}
	return errors.New("usage: cargoforge " + usage)
}

func (a *App) printSnapshotLine(s *snapshot) {
	label := ""
	if s.Name != nil && *s.Name != "" {
		label = "  " + *s.Name
	}
	a.printf("%s  %s  %s  %d sandbox(es)%s\n", shortID(s.ID), s.State, s.CreatedAt.Local().Format("Jan 2 15:04"), len(s.Sandboxes), label)
}

func (a *App) printSnapshot(s *snapshot) {
	a.printSnapshotLine(s)
	a.printf("Services: %s\n", strings.Join(s.Services, ", "))
	data := "no volumes"
	if s.HasData {
		data = "volumes copied"
		if s.SizeBytes != nil {
			data += fmt.Sprintf(" (%s)", humanBytes(*s.SizeBytes))
		}
	}
	built := ""
	if s.Built {
		built = ", built again from the same source"
	}
	a.printf("Data: %s; %d variable(s)%s\n", data, s.Variables, built)
	if s.HasData {
		if s.DataFrozenAt != nil {
			a.printf("Frozen at %s: nothing written after that is in it\n", s.DataFrozenAt.Local().Format("Jan 2 15:04:05"))
		} else {
			a.printf("Frozen at: not yet\n")
		}
	}
	if s.Error != nil {
		a.printf("Failed: %s\n", *s.Error)
	}
	a.printf("Kept until %s\n", s.ExpiresAt.Local().Format("Jan 2 15:04"))
	for _, p := range s.Sandboxes {
		a.printf("  %s  %s\n", p.Name, p.Status)
	}
}
