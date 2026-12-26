package cli

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// webhooks -------------------------------------------------------------------
//
// A project's signed webhooks (docs-site run/webhooks.md): list them, add
// one (the signing secret is printed once), remove one, send a test and
// read the last deliveries. Behind the webhooks feature flag.

const webhooksFlag = "webhooks"

type webhook struct {
	ID          string    `json:"id"`
	URL         string    `json:"url"`
	Events      []string  `json:"events"`
	Description *string   `json:"description"`
	CreatedAt   time.Time `json:"created_at"`
	Secret      string    `json:"secret,omitempty"`
}

type webhookDelivery struct {
	ID             string     `json:"id"`
	Event          string     `json:"event"`
	Status         string     `json:"status"`
	Attempts       int        `json:"attempts"`
	LastStatusCode *int       `json:"last_status_code"`
	LastError      *string    `json:"last_error"`
	CreatedAt      time.Time  `json:"created_at"`
	DeliveredAt    *time.Time `json:"delivered_at"`
	NextAttemptAt  *time.Time `json:"next_attempt_at"`
}

func (a *App) webhooks(ctx context.Context, args []string) error {
	usage := "webhooks [ls] | webhooks add URL --events E1,E2 [--description TEXT] | webhooks rm ID|URL | webhooks test ID|URL | webhooks deliveries ID|URL"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "webhooks")
	projectName := projectFlag(fs, "project name or id")
	events := fs.String("events", "", "with add: the events to send, comma-separated (see `cargoforge webhooks`)")
	description := fs.String("description", "", "with add: a note on what receives it")
	limit := fs.Int("limit", 20, "with deliveries: how many to show (up to 100)")
	asJSON := a.jsonFlag(fs, "print the result as JSON")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{
		"project": true, "p": true, "events": true, "description": true, "limit": true,
	})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, webhooksFlag, "`cargoforge webhooks`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/webhooks"
	var list struct {
		Webhooks []webhook `json:"webhooks"`
		Events   []string  `json:"events"`
	}
	find := func(idOrURL string) (*webhook, error) {
		if err := client.Get(ctx, base, &list); err != nil {
			return nil, err
		}
		for i := range list.Webhooks {
			if list.Webhooks[i].ID == idOrURL || list.Webhooks[i].URL == idOrURL {
				return &list.Webhooks[i], nil
			}
		}
		return nil, fmt.Errorf("%s isn't a webhook of %s; see `cargoforge webhooks`", idOrURL, project.Name)
	}
	one := func(what string) (*webhook, error) {
		if fs.NArg() != 1 {
			return nil, fmt.Errorf("usage: cargoforge webhooks %s ID|URL", what)
		}
		return find(fs.Arg(0))
	}

	switch args[0] {
	case "ls", "list":
		if err := client.Get(ctx, base, &list); err != nil {
			return err
		}
		if *asJSON {
			if list.Webhooks == nil {
				list.Webhooks = []webhook{}
			}
			return a.printJSON(list.Webhooks)
		}
		if len(list.Webhooks) == 0 {
			a.printf("No webhooks. Add one with `cargoforge webhooks add URL --events %s`.\n", firstOr(list.Events, "deploy.failed"))
		}
		for i := range list.Webhooks {
			a.printWebhook(&list.Webhooks[i])
		}
		a.printf("Events: %s\n", strings.Join(list.Events, ", "))
		return nil
	case "add":
		if fs.NArg() != 1 || *events == "" {
			return errors.New("usage: cargoforge webhooks add URL --events E1,E2")
		}
		chosen := []string{}
		for _, e := range strings.Split(*events, ",") {
			if e = strings.TrimSpace(e); e != "" {
				chosen = append(chosen, e)
			}
		}
		body := map[string]any{"url": fs.Arg(0), "events": chosen}
		if *description != "" {
			body["description"] = *description
		}
		var w webhook
		if err := client.Post(ctx, base, body, &w); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(w)
		}
		a.printWebhook(&w)
		a.printf("Signing secret (shown only now; store it with the receiver):\n  %s\n", w.Secret)
		a.printf("Each request's CargoForge-Signature is t=<unix>,v1=<HMAC-SHA256 of \"<t>.<body>\">.\n")
		return nil
	case "rm", "remove":
		w, err := one("rm")
		if err != nil {
			return err
		}
		if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(w.ID), nil, nil, nil); err != nil {
			return err
		}
		if a.json {
			return a.printJSON(map[string]any{"removed": w})
		}
		a.printf("Removed the webhook to %s.\n", w.URL)
		return nil
	case "test":
		w, err := one("test")
		if err != nil {
			return err
		}
		var d webhookDelivery
		if err := client.Post(ctx, base+"/"+api.Escape(w.ID)+"/test", nil, &d); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(d)
		}
		a.printf("Sending a webhook.test event to %s. See how it went with `cargoforge webhooks deliveries %s`.\n", w.URL, w.ID)
		return nil
	case "deliveries":
		w, err := one("deliveries")
		if err != nil {
			return err
		}
		var ds []webhookDelivery
		path := base + "/" + api.Escape(w.ID) + "/deliveries?limit=" + strconv.Itoa(*limit)
		if err := client.Get(ctx, path, &ds); err != nil {
			return err
		}
		if *asJSON {
			if ds == nil {
				ds = []webhookDelivery{}
			}
			return a.printJSON(ds)
		}
		if len(ds) == 0 {
			a.printf("Nothing sent to %s yet.\n", w.URL)
			return nil
		}
		for _, d := range ds {
			line := fmt.Sprintf("%s  %-20s %s", d.CreatedAt.Local().Format("2006-01-02 15:04:05"), d.Event, d.Status)
			if d.Attempts > 1 {
				line += fmt.Sprintf(" after %d tries", d.Attempts)
			}
			if d.Status != "delivered" && d.LastError != nil && *d.LastError != "" {
				line += ": " + *d.LastError
			}
			if d.NextAttemptAt != nil {
				line += ", next try " + d.NextAttemptAt.Local().Format("15:04:05")
			}
			a.printf("%s\n", line)
		}
		return nil
	}
	return errors.New("usage: cargoforge " + usage)
}

func firstOr(list []string, fallback string) string {
	if len(list) > 0 {
		return list[0]
	}
	return fallback
}

func (a *App) printWebhook(w *webhook) {
	a.printf("%s  %s\n", w.ID, w.URL)
	a.printf("  events: %s\n", strings.Join(w.Events, ", "))
	if w.Description != nil && *w.Description != "" {
		a.printf("  %s\n", *w.Description)
	}
}
