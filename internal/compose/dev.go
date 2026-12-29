package compose

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// What CargoForge gives a service that declares no CPU or memory limit
// (backend Settings.default_cpu_cores_per_container and
// default_memory_mb_per_container). `cargoforge dev` applies the same, so an
// app that's starved for memory on CargoForge is starved locally too.
const (
	DefaultCPUs   = "0.5"
	DefaultMemory = "1024M"
)

// CronProfile holds the services with x-cargoforge.schedule. On CargoForge
// they're cron jobs that run on their schedule and exit, not services that
// stay up, so `cargoforge dev` doesn't start them; `cargoforge dev cron NAME`
// runs one once.
const CronProfile = "cargoforge-cron"

// DevOptions are the parts of the local run that don't come from the
// compose file.
type DevOptions struct {
	// EnvFile, when set, is given to every service with env_file, the way
	// CargoForge gives a project's env vars to every service. A value the
	// compose file sets itself in environment: still wins, as on CargoForge.
	EnvFile string
	// Outbound, when set, limits what every service may connect to, as the
	// project's outbound rules do on CargoForge (docs/dev-parity.md).
	Outbound *Outbound
	// WasmFolder is where the Dockerfiles of services with
	// x-cargoforge.wasm go. Without it they're left as written.
	WasmFolder string
}

// Outbound is the project's outbound rules, for the local run: a container
// beside each service, in its network namespace, holds the firewall rules.
type Outbound struct {
	Hosts []string
	// Folder has the helper's Dockerfile.
	Folder string
}

// OutboundSuffix names a service's helper: web-outbound.
const OutboundSuffix = "-outbound"

// OutboundLabel marks one.
const OutboundLabel = "dev.cargoforge.outbound"

// DevPlan is how `cargoforge dev` runs a compose file on a local engine:
// an override file Docker Compose reads after the user's own, which
// carries over what CargoForge does that plain Compose doesn't.
type DevPlan struct {
	// Override is the generated compose file (YAML).
	Override []byte
	// CronServices have x-cargoforge.schedule and are left out of `up`.
	CronServices []string
	// Watched services build from a folder and rebuild when it changes.
	Watched []string
	// Notes say what runs differently than on CargoForge.
	Notes []string
	// Limited services may only connect to the project's outbound hosts.
	Limited []string
}

type override struct {
	Services map[string]map[string]any `yaml:"services"`
}

// Dev works out the local-run override for the compose file at p.
func Dev(p string, opts DevOptions) (*DevPlan, error) {
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var raw struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s isn't valid YAML: %w", filepath.Base(p), err)
	}
	if len(raw.Services) == 0 {
		return nil, fmt.Errorf("%s has no services", filepath.Base(p))
	}

	plan := &DevPlan{}
	out := override{Services: map[string]map[string]any{}}
	names := make([]string, 0, len(raw.Services))
	for name := range raw.Services {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		svc := raw.Services[name]
		if svc == nil {
			svc = map[string]any{}
		}
		o := map[string]any{}
		x := mapping(svc["x-cargoforge"])
		if x == nil {
			x = mapping(svc["x-dockerstation"]) // the old name, still accepted
		}

		if opts.EnvFile != "" {
			o["env_file"] = []string{opts.EnvFile}
		}

		if x["schedule"] != nil {
			plan.CronServices = append(plan.CronServices, name)
			o["profiles"] = []string{CronProfile}
			out.Services[name] = o
			continue
		}

		deploy := mapping(svc["deploy"])
		resources := mapping(deploy["resources"])
		limits := mapping(resources["limits"])
		reservations := mapping(resources["reservations"])
		newLimits := map[string]any{}
		// CargoForge's rule (compose/normalizer.py): a limit as written,
		// else the reservation, else the platform default.
		if svc["cpus"] == nil && limits["cpus"] == nil {
			if reservations["cpus"] != nil {
				newLimits["cpus"] = reservations["cpus"]
			} else {
				newLimits["cpus"] = DefaultCPUs
				if x["wasm"] != nil {
					newLimits["cpus"] = wasmCPUs
				}
			}
		}
		if svc["mem_limit"] == nil && limits["memory"] == nil {
			switch {
			case reservations["memory"] != nil:
				newLimits["memory"] = reservations["memory"]
			case svc["mem_reservation"] != nil:
				newLimits["memory"] = svc["mem_reservation"]
			default:
				newLimits["memory"] = DefaultMemory
				if x["wasm"] != nil {
					newLimits["memory"] = wasmMemory
				}
			}
		}
		newDeploy := map[string]any{}
		// Write them in the form the service already uses: Compose refuses
		// deploy.resources.limits next to mem_limit or cpus unless both
		// give the same value.
		if len(newLimits) > 0 && limits == nil {
			if v, ok := newLimits["cpus"]; ok {
				o["cpus"] = v
			}
			if v, ok := newLimits["memory"]; ok {
				o["mem_limit"] = v
			}
		} else if len(newLimits) > 0 {
			newDeploy["resources"] = map[string]any{"limits": newLimits}
		}
		// One copy is enough to develop against, and two copies of a
		// service that publishes a fixed port can't both bind it locally.
		if n, ok := deploy["replicas"].(int); ok && n > 1 {
			newDeploy["replicas"] = 1
			plan.Notes = append(plan.Notes, fmt.Sprintf("%s runs 1 copy here, not %d.", name, n))
		}
		if len(newDeploy) > 0 {
			o["deploy"] = newDeploy
		}

		for _, key := range []string{"storage_limit_gb", "scratch_limit_mb"} {
			if x[key] != nil {
				plan.Notes = append(plan.Notes, fmt.Sprintf(
					"%s: x-cargoforge.%s isn't enforced here.", name, key))
			}
		}

		// Live reload: a service that builds from a folder and has no
		// develop: section of its own rebuilds when that folder changes.
		if context, ok := buildContext(svc["build"]); ok && svc["develop"] == nil {
			o["develop"] = map[string]any{
				"watch": []map[string]any{{
					"action": "rebuild",
					"path":   context,
					"ignore": []string{"node_modules/", ".cargoforge/"},
				}},
			}
			plan.Watched = append(plan.Watched, name)
		} else if svc["develop"] != nil {
			plan.Watched = append(plan.Watched, name)
		}

		if component, ok := x["wasm"].(string); ok && opts.WasmFolder != "" {
			more, err := wasmOverride(name, svc, component, filepath.Dir(p), opts.WasmFolder)
			if err != nil {
				return nil, err
			}
			for key, value := range more {
				o[key] = value
			}
		}

		if len(o) > 0 {
			out.Services[name] = o
		}

		if opts.Outbound == nil {
			continue
		}
		if mode, _ := svc["network_mode"].(string); mode != "" && mode != "bridge" {
			plan.Notes = append(plan.Notes, fmt.Sprintf(
				"%s: outbound rules don't apply here with network_mode: %s.", name, mode))
			continue
		}
		plan.Limited = append(plan.Limited, name)
		helper := map[string]any{
			"build":        map[string]any{"context": opts.Outbound.Folder},
			"image":        OutboundImage,
			"network_mode": "service:" + name,
			"cap_add":      []string{"NET_ADMIN"},
			"environment":  map[string]string{"ALLOWED": strings.Join(opts.Outbound.Hosts, " ")},
			"labels":       map[string]string{OutboundLabel: name},
			"restart":      "always",
			"init":         true,
		}
		if svc["profiles"] != nil {
			helper["profiles"] = svc["profiles"]
		}
		out.Services[name+OutboundSuffix] = helper
	}

	var body bytes.Buffer
	body.WriteString("# Generated by `cargoforge dev` on every run; edits here are overwritten.\n" +
		"# Docker Compose reads it after your compose file, so it adds to it.\n")
	enc := yaml.NewEncoder(&body)
	enc.SetIndent(2)
	if err := enc.Encode(out); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	plan.Override = body.Bytes()
	return plan, nil
}

// buildContext is a service's build context as written, if it builds.
func buildContext(build any) (string, bool) {
	switch b := build.(type) {
	case string:
		return b, true
	case map[string]any:
		if c, ok := b["context"].(string); ok && c != "" {
			return c, true
		}
		return ".", true
	}
	return "", false
}

func mapping(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}
