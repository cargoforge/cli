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

// `scan-gate` and `validate --scan` (docs-site run/image-advisories.md):
// images scanned for known vulnerabilities before a deploy, and deploys
// blocked over a severity. Behind the scan_gate flag.
const scanGateFlag = "scan_gate"

// How long `validate --scan` waits for scans. A first scan of a large image
// takes a few minutes.
const scanWaitLimit = 10 * time.Minute

type scanGateSetting struct {
	ProjectID  string  `json:"project_id"`
	Block      *string `json:"block"`
	FromParent bool    `json:"from_parent"`
}

func (a *App) scanGate(ctx context.Context, args []string) error {
	usage := "scan-gate [show] [--json] | scan-gate set critical|high|medium|off"
	sub := "show"
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	value := ""
	if sub == "set" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		value, args = strings.ToLower(args[0]), args[1:]
	}
	fs := a.flags(usage, "scan-gate")
	projectName := projectFlag(fs, "project name or id")
	asJSON := a.jsonFlag(fs, "print the setting as JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if value == "" && sub == "set" {
		value = strings.ToLower(fs.Arg(0))
	} else if fs.NArg() != 0 {
		sub = ""
	}
	var block *string
	switch {
	case sub == "show":
	case sub == "set" && (value == "critical" || value == "high" || value == "medium"):
		block = &value
	case sub == "set" && value == "off":
	default:
		return errors.New("usage: cargoforge " + usage)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, scanGateFlag, "`scan-gate`"); err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	path := "/projects/" + api.Escape(project.ID) + "/scan-gate"
	var got scanGateSetting
	if sub == "set" {
		err = client.Do(ctx, http.MethodPut, path, map[string]any{"block": block}, &got, nil)
	} else {
		err = client.Get(ctx, path, &got)
	}
	if err != nil {
		return err
	}
	if *asJSON {
		return a.printJSON(got)
	}
	if got.Block == nil {
		a.printf("%s deploys images whatever vulnerabilities they have.\n", project.Name)
	} else {
		a.printf("%s blocks deploys with fixable vulnerabilities at %s.\n", project.Name, andAbove(*got.Block))
	}
	if got.FromParent {
		a.printf("This is a preview, so the setting is its project's.\n")
	}
	return nil
}

func andAbove(severity string) string {
	if severity == "critical" {
		return severity
	}
	return severity + " or above"
}

// validateFile posts the file to validate. With scan it asks again until
// every image has a result, or scanWaitLimit passes.
func (a *App) validateFile(ctx context.Context, client *api.Client, project *api.Project, body map[string]any, scan bool) (api.Validation, error) {
	path := "/projects/" + api.Escape(project.ID) + "/deployments/validate"
	deadline := time.Now().Add(scanWaitLimit)
	done := func() {}
	defer func() { done() }()
	for asked := false; ; asked = true {
		var check api.Validation
		if err := client.Post(ctx, path, body, &check); err != nil {
			return check, err
		}
		if !scan || !scansPending(check.ImageScans) || time.Now().After(deadline) {
			return check, nil
		}
		if !asked {
			done = a.waiting("Scanning the images")
		}
		// Validate looks every image up in its registry: not every second.
		if err := a.Sleep(ctx, 5*a.PollInterval); err != nil {
			return check, err
		}
	}
}

func scansPending(scans []api.ImageScan) bool {
	for _, s := range scans {
		if s.State == "pending" {
			return true
		}
	}
	return false
}

func (a *App) printImageScans(scans []api.ImageScan) {
	for _, s := range scans {
		what := s.Image
		if s.Scope == "base_image" {
			what += " (base image)"
		}
		switch s.State {
		case "scanned":
			a.printf("Scan of %s, %s: %s\n", s.Service, what, scanSummary(s.Counts))
			for _, v := range s.Vulnerabilities {
				a.printf("  %-8s %s in %s %s, fixed in %s\n", v.Severity, v.ID, v.Package, v.Installed, v.Fixed)
			}
			if more := fixableCount(s.Counts) - len(s.Vulnerabilities); more > 0 {
				a.printf("  and %d more\n", more)
			}
		case "pending":
			a.printf("Scan of %s, %s: not done yet\n", s.Service, what)
		default:
			why := "no result"
			if s.Reason != nil {
				why = *s.Reason
			}
			a.printf("Scan of %s, %s: not scanned (%s)\n", s.Service, what, why)
		}
	}
}

func fixableCount(counts map[string]int) int {
	return counts["critical"] + counts["high"] + counts["medium"]
}

func scanSummary(counts map[string]int) string {
	var parts []string
	for _, severity := range []string{"critical", "high", "medium"} {
		if n := counts[severity]; n > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", n, severity))
		}
	}
	out := "no known vulnerabilities with a fix"
	if len(parts) > 0 {
		out = strings.Join(parts, ", ") + " with a fix"
	}
	if n := counts["unfixed"]; n > 0 {
		out += fmt.Sprintf(" (%d more without one)", n)
	}
	return out
}
