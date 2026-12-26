package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// promote --------------------------------------------------------------------
//
// Build once, promote by digest (docs/promote-by-digest.md): a version of
// another of the account's projects, the same images with no build, as this
// project's next version. Behind the promote_by_digest feature flag.

const promoteFlag = "promote_by_digest"

func (a *App) promote(ctx context.Context, args []string) error {
	usage := "promote --from PROJECT [VERSION] [--project NAME] [--detach] [--json]"
	fs := a.flags(usage, "promote")
	projectName := projectFlag(fs, "the project to promote to (name or id)")
	from := fs.String("from", "", "the project to promote from (name or id)")
	detach := fs.Bool("detach", false, "don't wait for it to finish")
	a.jsonFlag(fs, "print the project, the deployment and its addresses as JSON (progress goes to stderr)")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "from": true})); err != nil {
		return err
	}
	if *from == "" || fs.NArg() > 1 {
		return usagef("usage: cargoforge %s", usage)
	}
	version := 0
	if fs.NArg() == 1 {
		v, err := strconv.Atoi(strings.TrimPrefix(fs.Arg(0), "v"))
		if err != nil || v < 1 {
			return usagef("%q isn't a version number (see `cargoforge deployments --project %s`)", fs.Arg(0), *from)
		}
		version = v
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, promoteFlag, "`promote`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	source, err := findProject(ctx, client, *from)
	if err != nil {
		return err
	}
	if source == nil {
		return notFoundf("no project %q (see `cargoforge projects`)", *from)
	}
	if source.ID == project.ID {
		return errors.New("that's the same project: to run an earlier version here, use `cargoforge rollback`")
	}
	body := map[string]any{"from_project_id": source.ID}
	if version > 0 {
		body["version"] = version
	}
	var d struct {
		api.Deployment
		PromotedFrom *struct {
			Version int `json:"version"`
		} `json:"promoted_from"`
	}
	path := fmt.Sprintf("/projects/%s/deployments/promote", api.Escape(project.ID))
	if err := client.Do(ctx, http.MethodPost, path, body, &d, map[string]string{"Idempotency-Key": newKey("cli-promote-")}); err != nil {
		return err
	}
	fromVersion := version
	if d.PromotedFrom != nil {
		fromVersion = d.PromotedFrom.Version
	}
	a.printf("Promoting v%d of %s to %s, as version %d: the same images, no build.\n", fromVersion, source.Name, project.Name, d.Version)
	if a.json {
		return a.deployJSON(ctx, client, project, d.Deployment, *detach,
			&deployResult{PromotedFrom: &promotedFrom{Project: source, Version: fromVersion}})
	}
	if *detach {
		a.printf("Follow it with `cargoforge status`.\n")
		return nil
	}
	return a.waitAndReport(ctx, client, project, d.ID)
}
