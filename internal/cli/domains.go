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

// domains --------------------------------------------------------------------
//
// Custom domains (docs-site run/domains.md) and the Edge domain add-on
// (docs/edge-domains.md): list them with the DNS records each needs, add or
// remove one, and turn Edge on or off. Behind the cli_domains_and_restore
// feature flag; Edge itself also needs the account to have edge_domains,
// which the API checks.

type customDomain struct {
	ID                          string     `json:"id"`
	ServiceName                 string     `json:"service_name"`
	Hostname                    string     `json:"hostname"`
	TargetHostname              string     `json:"target_hostname"`
	AcmeChallengeRecordName     *string    `json:"acme_challenge_record_name"`
	AcmeChallengeTargetHostname *string    `json:"acme_challenge_target_hostname"`
	VerifiedAt                  *time.Time `json:"verified_at"`
	LastCheckError              *string    `json:"last_check_error"`
	CertExpiresAt               *time.Time `json:"cert_expires_at"`
	CertLastError               *string    `json:"cert_last_error"`
	EdgeAvailable               bool       `json:"edge_available"`
	EdgeNeedsUpgrade            bool       `json:"edge_needs_upgrade"`
	EdgeStatus                  *string    `json:"edge_status"`
	EdgeTargetHostname          *string    `json:"edge_target_hostname"`
	EdgeCNAMESwitched           bool       `json:"edge_cname_switched"`
	EdgeLastError               *string    `json:"edge_last_error"`
}

const domainsFlag = "cli_domains_and_restore"

// requireFlag: the account has a feature flag that's still rolling out.
func requireFlag(ctx context.Context, client *api.Client, key, what string) error {
	var flags struct {
		Flags map[string]bool `json:"flags"`
	}
	if err := client.Get(ctx, "/feature-flags", &flags); err != nil {
		return err
	}
	if !flags.Flags[key] {
		return fmt.Errorf("%s isn't available on your account yet: it's still rolling out", what)
	}
	return nil
}

func (a *App) domains(ctx context.Context, args []string) error {
	usage := "domains [ls] | domains add HOSTNAME --service NAME | domains rm HOSTNAME | domains edge HOSTNAME on|off"
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		args = append([]string{"ls"}, args...)
	}
	fs := a.flags(usage, "domains")
	projectName := projectFlag(fs, "project name or id")
	service := fs.String("service", "", "with add: the service to serve (one with a published port)")
	asJSON := a.jsonFlag(fs, "print the result as JSON")
	yes := fs.Bool("yes", false, "with edge on: don't ask before turning on the $1-a-month add-on")
	if err := fs.Parse(interspersed(args[1:], map[string]bool{"project": true, "p": true, "service": true})); err != nil {
		return err
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, domainsFlag, "`cargoforge domains`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID) + "/custom-domains"
	var list []customDomain
	find := func(hostname string) (*customDomain, error) {
		if err := client.Get(ctx, base, &list); err != nil {
			return nil, err
		}
		for i := range list {
			if strings.EqualFold(list[i].Hostname, strings.TrimSuffix(hostname, ".")) {
				return &list[i], nil
			}
		}
		return nil, fmt.Errorf("%s isn't a custom domain of %s; see `cargoforge domains`", hostname, project.Name)
	}

	switch args[0] {
	case "ls", "list", "status":
		if err := client.Get(ctx, base, &list); err != nil {
			return err
		}
		if *asJSON {
			if list == nil {
				list = []customDomain{}
			}
			return a.printJSON(list)
		}
		if len(list) == 0 {
			a.printf("No custom domains. Add one with `cargoforge domains add HOSTNAME --service NAME`.\n")
			return nil
		}
		for i := range list {
			a.printDomain(&list[i])
		}
		return nil
	case "add":
		if fs.NArg() != 1 || *service == "" {
			return errors.New("usage: cargoforge domains add HOSTNAME --service NAME")
		}
		var d customDomain
		body := map[string]string{"hostname": fs.Arg(0), "service_name": *service}
		if err := client.Post(ctx, base, body, &d); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(d)
		}
		a.printDomain(&d)
		return nil
	case "rm", "remove":
		if fs.NArg() != 1 {
			return errors.New("usage: cargoforge domains rm HOSTNAME")
		}
		d, err := find(fs.Arg(0))
		if err != nil {
			return err
		}
		if err := client.Do(ctx, http.MethodDelete, base+"/"+api.Escape(d.ID), nil, nil, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(map[string]any{"removed": d})
		}
		a.printf("Removed %s. Its DNS records are left as they are.\n", d.Hostname)
		return nil
	case "edge":
		if fs.NArg() != 2 || (fs.Arg(1) != "on" && fs.Arg(1) != "off") {
			return errors.New("usage: cargoforge domains edge HOSTNAME on|off")
		}
		d, err := find(fs.Arg(0))
		if err != nil {
			return err
		}
		on := fs.Arg(1) == "on"
		if on && d.EdgeStatus == nil && !*yes &&
			!a.confirm(fmt.Sprintf("Serve %s through Cloudflare for $1 a month?", d.Hostname)) {
			return errors.New("not turned on (pass --yes to skip the question)")
		}
		var updated customDomain
		body := map[string]bool{"enabled": on}
		if err := client.Do(ctx, http.MethodPut, base+"/"+api.Escape(d.ID)+"/edge", body, &updated, nil); err != nil {
			return err
		}
		if *asJSON {
			return a.printJSON(updated)
		}
		a.printDomain(&updated)
		return nil
	}
	return errors.New("usage: cargoforge " + usage)
}

func (a *App) printDomain(d *customDomain) {
	state := "waiting for DNS"
	switch {
	case d.VerifiedAt != nil && d.CertExpiresAt != nil:
		state = "live"
	case d.VerifiedAt != nil:
		state = "verified, getting a certificate"
	}
	a.printf("%s -> %s (%s)\n", d.Hostname, d.ServiceName, state)
	if d.VerifiedAt == nil {
		a.printf("  CNAME %s -> %s\n", d.Hostname, d.TargetHostname)
		if d.AcmeChallengeRecordName != nil && d.AcmeChallengeTargetHostname != nil {
			a.printf("  CNAME %s -> %s\n", *d.AcmeChallengeRecordName, *d.AcmeChallengeTargetHostname)
		}
	}
	for _, problem := range []*string{d.LastCheckError, d.CertLastError} {
		if problem != nil && *problem != "" {
			a.printf("  problem: %s\n", *problem)
		}
	}
	if d.EdgeStatus != nil {
		a.printf("  Edge: %s\n", *d.EdgeStatus)
		if *d.EdgeStatus == "pending" && !d.EdgeCNAMESwitched && d.EdgeTargetHostname != nil {
			a.printf("  Change the CNAME to %s (DNS only); leave the _acme-challenge record as it is.\n", *d.EdgeTargetHostname)
		}
		if d.EdgeLastError != nil && *d.EdgeLastError != "" {
			a.printf("  Edge problem: %s\n", *d.EdgeLastError)
		}
	}
}
