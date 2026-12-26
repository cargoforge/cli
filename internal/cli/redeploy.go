package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/cargoforge/cli/internal/api"
)

// `cargoforge redeploy [SERVICE=IMAGE ...]` deploys the live version again
// as the next one, with new images swapped in, without the compose file
// (backend app/services/redeploy.py, the dashboard's Redeploy tab). Every
// image's tag is asked for again on its registry (refresh_images), so a
// moved tag like `latest` or `postgres:16` is pulled. Behind the
// image_update_commands feature flag.

const imageUpdateFlag = "image_update_commands"

type redeployPlan struct {
	LiveVersion int               `json:"live_version"`
	Source      string            `json:"source"`
	Images      map[string]string `json:"images"`
	Blocker     *string           `json:"blocker"`
}

// parseImageArgs reads SERVICE=IMAGE pairs.
func parseImageArgs(args []string) (map[string]string, error) {
	images := map[string]string{}
	for _, arg := range args {
		service, image, ok := strings.Cut(arg, "=")
		service, image = strings.TrimSpace(service), strings.TrimSpace(image)
		if !ok || service == "" || image == "" {
			return nil, usagef("%q isn't SERVICE=IMAGE (like web=myapp:1.3)", arg)
		}
		if _, dup := images[service]; dup {
			return nil, usagef("%s is named twice", service)
		}
		images[service] = image
	}
	return images, nil
}

func (a *App) redeploy(ctx context.Context, args []string) error {
	fs := a.flags("redeploy [SERVICE=IMAGE ...] [--project NAME] [--detach] [--json]", "redeploy")
	projectName := projectFlag(fs, "project name or id")
	detach := fs.Bool("detach", false, "don't wait for it to finish")
	a.jsonFlag(fs, "print the project, the deployment and its addresses as JSON (progress goes to stderr)")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true})); err != nil {
		return err
	}
	images, err := parseImageArgs(fs.Args())
	if err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, imageUpdateFlag, "`cargoforge redeploy`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/deployments/redeploy"
	var plan redeployPlan
	if err := client.Get(ctx, base, &plan); err != nil {
		return err
	}
	if plan.Blocker != nil {
		return errors.New(*plan.Blocker)
	}
	compose := plan.Source == "compose"
	if !compose && len(images) > 0 {
		return fmt.Errorf("v%d was built from source, so its images come from the build: change the compose file there (push, or `cargoforge up`)", plan.LiveVersion)
	}
	var changes []string
	imageChanges := map[string]imageChange{}
	for service, image := range images {
		was, ok := plan.Images[service]
		if !ok {
			names := make([]string, 0, len(plan.Images))
			for name := range plan.Images {
				names = append(names, name)
			}
			sort.Strings(names)
			return notFoundf("v%d has no service named %q (it has: %s)", plan.LiveVersion, service, strings.Join(names, ", "))
		}
		if was != image {
			changes = append(changes, fmt.Sprintf("  %s: %s -> %s", service, was, image))
			imageChanges[service] = imageChange{From: was, To: image}
		}
	}
	sort.Strings(changes)

	body := map[string]any{"images": images}
	if compose {
		body["refresh_images"] = true
	}
	var d api.Deployment
	if err := client.Do(ctx, http.MethodPost, base, body, &d, map[string]string{"Idempotency-Key": newKey("cli-redeploy-")}); err != nil {
		return err
	}
	switch {
	case len(changes) > 0:
		a.printf("Deploying %s v%d again as version %d, with:\n%s\n", project.Name, plan.LiveVersion, d.Version, strings.Join(changes, "\n"))
	case compose:
		a.printf("Deploying %s v%d again as version %d, pulling any image whose tag has moved.\n", project.Name, plan.LiveVersion, d.Version)
	default:
		a.printf("Rebuilding %s v%d as version %d.\n", project.Name, plan.LiveVersion, d.Version)
	}
	if a.json {
		live := plan.LiveVersion
		return a.deployJSON(ctx, client, project, d, *detach, &deployResult{RedeployOf: &live, Images: imageChanges})
	}
	if *detach {
		a.printf("Follow it with `cargoforge status`.\n")
		return nil
	}
	return a.waitAndReport(ctx, client, project, d.ID)
}
