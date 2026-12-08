package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// `dev attach` and `dev stats`: getting back to an app that's running in
// the background, and seeing what each of its containers uses.

// runningContainers is the local app's running containers, as
// [service, container name] pairs, limited to services when given.
func (a *App) runningContainers(ctx context.Context, e *engine, run *devRun, services []string) ([][2]string, error) {
	args := append([]string{}, e.Compose[1:]...)
	for _, f := range run.files {
		args = append(args, "-f", f)
	}
	out, err := a.probeEnv(ctx, run.dir, e.Env, e.Compose[0], append(args, "ps", "--format", "json")...)
	if err != nil {
		return nil, fmt.Errorf("%s didn't list the app's containers: %w", e.Name, err)
	}
	want := map[string]bool{}
	for _, s := range services {
		want[s] = true
	}
	var found [][2]string
	for _, s := range parsePSStates(out) {
		if s.State != "" && s.State != "running" {
			continue
		}
		if len(want) > 0 && !want[s.Service] {
			continue
		}
		if s.Name != "" {
			found = append(found, [2]string{s.Service, s.Name})
		}
	}
	return found, nil
}

// devAttach goes back to an app started here that's still running: after
// `dev --detach`, after pressing d in Compose's watch menu, or from
// another terminal. It doesn't start or rebuild anything.
func (a *App) devAttach(ctx context.Context, e *engine, run *devRun, watch bool) error {
	running, err := a.runningContainers(ctx, e, run, nil)
	if err != nil {
		return err
	}
	if len(running) == 0 {
		return errors.New("nothing from this folder is running (with " + e.Name + "): `cargoforge dev` starts it")
	}
	a.printf("Attached to the app running with %s.\n", e.Name)
	a.printAddresses(ctx, e, run)
	return a.devForeground(ctx, e, run, watch)
}

// devStats shows each running container's CPU, memory, network and disk
// use, from the engine's own `stats`, so it works in the built-in runtime
// too.
func (a *App) devStats(ctx context.Context, e *engine, run *devRun, services []string, noStream bool) error {
	if len(e.CLI) == 0 {
		return fmt.Errorf("%s has no stats command", e.Name)
	}
	running, err := a.runningContainers(ctx, e, run, services)
	if err != nil {
		return err
	}
	if len(running) == 0 {
		if len(services) > 0 {
			return fmt.Errorf("%s isn't running: `cargoforge dev ps` shows each service's state", strings.Join(services, ", "))
		}
		return errors.New("nothing from this folder is running: `cargoforge dev` starts it")
	}
	args := append([]string{}, e.CLI[1:]...)
	args = append(args, "stats")
	if noStream {
		args = append(args, "--no-stream")
	}
	for _, c := range running {
		args = append(args, c[1])
	}
	if !noStream {
		a.printf("Memory LIMIT is the service's limit, as on CargoForge (1 GiB unless the compose file sets one). Ctrl-C stops.\n")
	}
	return a.execute(ctx, ExecRequest{Name: e.CLI[0], Args: args, Dir: run.dir, Env: e.Env, Stdin: a.In, Stdout: a.Out, Stderr: a.Err})
}
