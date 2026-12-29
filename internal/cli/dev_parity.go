package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/compose"
	"github.com/cargoforge/cli/internal/config"
)

// How close `cargoforge dev` comes to CargoForge, for a linked project
// (docs/dev-parity.md): the compose file is checked as a deploy would, the
// project's outbound rules hold here too, and `cargoforge diff --local` lists
// what's left.

const devParityFlag = "dev_parity"

type devParity struct {
	Valid       bool     `json:"valid"`
	Errors      []string `json:"errors"`
	LiveVersion *int     `json:"live_version"`
	// Plan is what deploying the file would change.
	Plan     *deploymentDiff `json:"plan"`
	EnvNames []string        `json:"env_names"`
	// EgressHosts: nil means that anything may be reached.
	EgressHosts  []string `json:"egress_hosts"`
	Kernel       string   `json:"kernel"`
	Architecture string   `json:"architecture"`
	Images       map[string]struct {
		Image  string  `json:"image"`
		Digest *string `json:"digest"`
	} `json:"images"`
}

func getDevParity(ctx context.Context, client *api.Client, projectID string, file *compose.File) (*devParity, error) {
	files, err := file.ReadReferenced()
	if err != nil {
		return nil, err
	}
	body := map[string]any{"compose_yaml": file.Text}
	if len(files) > 0 {
		body["files"] = files
	}
	var parity devParity
	return &parity, client.Post(ctx, "/projects/"+api.Escape(projectID)+"/dev-parity", body, &parity)
}

// savedOutbound is what the last start found, in .cargoforge/dev: for the
// other `dev` commands, and for working offline.
type savedOutbound struct {
	Limited bool     `json:"limited"`
	Hosts   []string `json:"hosts"`
}

func outboundPath(dir string) string { return filepath.Join(dir, "outbound.json") }

func readOutbound(dir string) *savedOutbound {
	var saved savedOutbound
	data, err := os.ReadFile(outboundPath(dir))
	if err != nil || json.Unmarshal(data, &saved) != nil || !saved.Limited {
		return nil
	}
	return &saved
}

// checkParity asks CargoForge about the linked project before a start. Best
// effort, like syncEnvNames: signed out, not linked or without the feature,
// it changes nothing.
func (a *App) checkParity(ctx context.Context, folder, dir string, given []string, open bool) {
	apiURL, token, err := config.Resolve()
	link, linkErr := readLink(folder)
	if err != nil || token == "" || linkErr != nil || link == nil {
		_ = os.Remove(outboundPath(dir))
		return
	}
	file, err := compose.ParseAll(given)
	if err != nil {
		return // the engine says it better
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	parity, err := getDevParity(ctx, api.New(apiURL, token), link.ProjectID, file)
	if err != nil {
		var answered *api.Error
		if errors.As(err, &answered) {
			_ = os.Remove(outboundPath(dir)) // not for this account, or the project is gone
		} else if saved := readOutbound(dir); saved != nil && !open {
			a.printf("CargoForge can't be reached, so the outbound rules are the ones from last time.\n")
		}
		return
	}
	if !parity.Valid {
		a.printf("This wouldn't deploy to %s as it is:\n", link.Name)
		for _, problem := range parity.Errors {
			a.printf("  %s\n", problem)
		}
	}
	saved := savedOutbound{Limited: parity.EgressHosts != nil && !open, Hosts: parity.EgressHosts}
	if data, err := json.Marshal(saved); err == nil {
		_ = os.WriteFile(outboundPath(dir), data, 0o644)
	}
	if saved.Limited {
		hosts := "no host outside the app"
		if len(saved.Hosts) > 0 {
			hosts = "only " + shortList(saved.Hosts, 6)
		}
		a.printf("Outbound connections reach %s, as on CargoForge (--open-outbound turns that off here).\n", hosts)
	}
}

func shortList(items []string, most int) string {
	if len(items) <= most {
		return strings.Join(items, ", ")
	}
	return fmt.Sprintf("%s and %d more", strings.Join(items[:most], ", "), len(items)-most)
}

// diff --local ---------------------------------------------------------------

type imageDifference struct {
	Service string `json:"service"`
	Image   string `json:"image"`
	There   string `json:"cargoforge_digest"`
	Here    string `json:"local_digest"`
}

type localDiff struct {
	Project     *api.Project `json:"project"`
	LiveVersion *int         `json:"live_version"`
	Same        bool         `json:"same"`
	// Errors: why the compose file wouldn't deploy.
	Errors []string `json:"errors"`
	// Compose is what deploying the file would change; null when nothing
	// would.
	Compose *deploymentDiff `json:"compose"`
	Env     struct {
		OnlyThere []string `json:"only_on_cargoforge"`
		OnlyHere  []string `json:"only_local"`
	} `json:"env"`
	Outbound struct {
		There []string `json:"cargoforge_hosts"` // null: anything
		Here  []string `json:"local_hosts"`
	} `json:"outbound"`
	Images []imageDifference `json:"images"`
	Kernel struct {
		There             string `json:"cargoforge"`
		Here              string `json:"local"`
		ArchitectureThere string `json:"cargoforge_architecture"`
		ArchitectureHere  string `json:"local_architecture"`
	} `json:"kernel"`
	Engine string `json:"engine"`
	// NotApplied is what the compose file asks for that `dev` doesn't do.
	NotApplied []string `json:"not_applied"`
}

func (a *App) diffLocal(ctx context.Context, client *api.Client, project *api.Project, names []string, engineName string, asJSON bool) error {
	if err := requireFlag(ctx, client, devParityFlag, "`diff --local`"); err != nil {
		return err
	}
	given, err := compose.FindAll(a.Dir, names)
	if err != nil {
		return err
	}
	file, err := compose.ParseAll(given)
	if err != nil {
		return err
	}
	parity, err := getDevParity(ctx, client, project.ID, file)
	if err != nil {
		return err
	}
	d := localDiff{Project: project, LiveVersion: parity.LiveVersion, Errors: parity.Errors}
	if parity.Plan != nil && !parity.Plan.empty() {
		d.Compose = parity.Plan
	}

	dir := filepath.Dir(given[0])
	dev := filepath.Join(dir, filepath.FromSlash(devDir))
	here, _ := readEnvFile(filepath.Join(dev, "env"))
	d.Env.OnlyThere, d.Env.OnlyHere = []string{}, []string{}
	for _, name := range parity.EnvNames {
		if !here[name] {
			d.Env.OnlyThere = append(d.Env.OnlyThere, name)
		}
	}
	for name := range here {
		if !slices.Contains(parity.EnvNames, name) {
			d.Env.OnlyHere = append(d.Env.OnlyHere, name)
		}
	}
	sort.Strings(d.Env.OnlyHere)

	d.Outbound.There = parity.EgressHosts
	// The next start takes the project's; until then it's what the last one did.
	started := fileExists(filepath.Join(dev, "compose.yml"))
	saved := readOutbound(dev)
	if !started {
		d.Outbound.Here = parity.EgressHosts
	} else if saved != nil {
		d.Outbound.Here = append([]string{}, saved.Hosts...)
	}

	plan, err := compose.Dev(given[0], compose.DevOptions{})
	if err != nil {
		return err
	}
	d.NotApplied = append([]string{}, plan.Notes...)
	d.Kernel.There, d.Kernel.ArchitectureThere = parity.Kernel, parity.Architecture
	d.Images = []imageDifference{}
	if e, err := a.findEngine(ctx, dir, engineName); err == nil {
		d.Engine = e.Name
		a.compareEngine(ctx, e, dir, parity, &d)
	} else if engineName != "" {
		return err
	}
	d.Same = len(d.Errors) == 0 && d.Compose == nil && len(d.Env.OnlyThere)+len(d.Env.OnlyHere) == 0 &&
		sameHosts(d.Outbound.There, d.Outbound.Here) && len(d.Images) == 0 && len(d.NotApplied) == 0 && sameKernel(&d)
	if asJSON {
		return a.printJSON(d)
	}
	a.printLocalDiff(&d)
	return nil
}

// compareEngine looks at what the local engine has: its kernel, and which
// build of each image a tag means here.
func (a *App) compareEngine(ctx context.Context, e *engine, dir string, parity *devParity, d *localDiff) {
	cli := e.CLI
	if len(cli) == 0 {
		return
	}
	format := "{{.KernelVersion}} {{.Architecture}}"
	if cli[0] == "podman" {
		format = "{{.Host.Kernel}} {{.Host.Arch}}"
	}
	if out, err := a.probeEnv(ctx, dir, e.Env, cli[0], append(slices.Clone(cli[1:]), "info", "--format", format)...); err == nil {
		if parts := strings.Fields(out); len(parts) == 2 {
			d.Kernel.Here, d.Kernel.ArchitectureHere = parts[0], parts[1]
		}
	}
	names := make([]string, 0, len(parity.Images))
	for name := range parity.Images {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		live := parity.Images[name]
		if live.Digest == nil || live.Image == "" || strings.Contains(live.Image, "@") {
			continue // built, or pinned
		}
		out, err := a.probeEnv(ctx, dir, e.Env, cli[0],
			append(slices.Clone(cli[1:]), "image", "inspect", "--format", "{{json .RepoDigests}}", live.Image)...)
		var digests []string
		if err != nil || json.Unmarshal([]byte(strings.TrimSpace(out)), &digests) != nil || len(digests) == 0 {
			continue // not pulled here yet: the first start gets today's
		}
		if !slices.ContainsFunc(digests, func(held string) bool { return strings.HasSuffix(held, "@"+*live.Digest) }) {
			_, digest, _ := strings.Cut(digests[0], "@")
			d.Images = append(d.Images, imageDifference{name, live.Image, *live.Digest, digest})
		}
	}
}

func sameHosts(a, b []string) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// sameKernel compares the versions: 6.18.67-211 is a build of 6.18.67.
func sameKernel(d *localDiff) bool {
	number := func(version string) string { v, _, _ := strings.Cut(version, "-"); return v }
	return d.Kernel.Here == "" || number(d.Kernel.Here) == number(d.Kernel.There) &&
		sameArchitecture(d.Kernel.ArchitectureHere, d.Kernel.ArchitectureThere)
}

func sameArchitecture(a, b string) bool {
	plain := strings.NewReplacer("amd64", "x86_64", "arm64", "aarch64")
	return plain.Replace(a) == plain.Replace(b)
}

func (a *App) printLocalDiff(d *localDiff) {
	at := d.Project.Name
	if d.LiveVersion != nil {
		at += fmt.Sprintf(" (live: v%d)", *d.LiveVersion)
	}
	if d.Same {
		a.printf("Nothing differs between `cargoforge dev` here and %s.\n", at)
		return
	}
	a.printf("`cargoforge dev` here, compared with %s:\n", at)
	for _, problem := range d.Errors {
		a.printf("! the compose file wouldn't deploy: %s\n", problem)
	}
	var same []string
	if d.Compose != nil {
		a.printf("Compose file: deploying it would change\n")
		a.printDiffBody(*d.Compose)
	} else if len(d.Errors) == 0 && d.LiveVersion != nil {
		same = append(same, "the compose file")
	}
	if len(d.Env.OnlyThere) > 0 {
		a.printf("Environment: not set here: %s (%s/env)\n", strings.Join(d.Env.OnlyThere, ", "), devDir)
	}
	if len(d.Env.OnlyHere) > 0 {
		a.printf("Environment: only set here: %s (`cargoforge env set`)\n", strings.Join(d.Env.OnlyHere, ", "))
	}
	if len(d.Env.OnlyThere)+len(d.Env.OnlyHere) == 0 {
		same = append(same, "environment variable names")
	}
	if sameHosts(d.Outbound.There, d.Outbound.Here) {
		same = append(same, "outbound rules")
	} else {
		say := func(hosts []string) string {
			if hosts == nil {
				return "anything"
			}
			if len(hosts) == 0 {
				return "nothing outside the app"
			}
			return shortList(hosts, 6)
		}
		a.printf("Outbound: CargoForge allows %s; here, %s. The next `cargoforge dev` applies the project's rules.\n",
			say(d.Outbound.There), say(d.Outbound.Here))
	}
	for _, i := range d.Images {
		a.printf("Image: %s runs another build of %s there (%s) than here (%s). `cargoforge redeploy` there or `docker pull` here gets the newest.\n",
			i.Service, i.Image, shortDigest(i.There), shortDigest(i.Here))
	}
	switch {
	case d.Engine == "":
		a.printf("Kernel and images: not compared, no container engine is running here.\n")
	case d.Kernel.Here == "":
	case sameKernel(d):
		same = append(same, "kernel version")
	default:
		a.printf("Kernel: %s (%s) on CargoForge, %s (%s) with %s\n",
			d.Kernel.There, d.Kernel.ArchitectureThere, d.Kernel.Here, d.Kernel.ArchitectureHere, d.Engine)
	}
	for _, note := range d.NotApplied {
		a.printf("Not the same here: %s\n", note)
	}
	if len(same) > 0 {
		a.printf("The same: %s.\n", strings.Join(same, ", "))
	}
}

func shortDigest(digest string) string {
	return strings.TrimPrefix(digest, "sha256:")[:min(12, len(strings.TrimPrefix(digest, "sha256:")))]
}
