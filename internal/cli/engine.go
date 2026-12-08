package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// ExecRequest is one program the CLI runs (a container engine, for `dev`).
type ExecRequest struct {
	Name string
	Args []string
	Dir  string
	// Env is added to the CLI's own environment.
	Env    []string
	Stdin  io.Reader
	Stdout io.Writer
	Stderr io.Writer
}

// runProgram runs a program to the end. It isn't tied to ctx: an engine in
// the foreground gets the terminal's Ctrl-C itself and stops its containers
// cleanly, which killing it would skip.
func runProgram(_ context.Context, r ExecRequest) error {
	cmd := exec.Command(r.Name, r.Args...)
	cmd.Dir, cmd.Stdin, cmd.Stdout, cmd.Stderr = r.Dir, r.Stdin, r.Stdout, r.Stderr
	if len(r.Env) > 0 {
		cmd.Env = append(os.Environ(), r.Env...)
	}
	return cmd.Run()
}

// How long a probe (`docker info` and the like) may take: an engine whose
// VM is stopped can hang rather than fail.
const probeTimeout = 20 * time.Second

func (a *App) execute(ctx context.Context, r ExecRequest) error {
	if a.Exec != nil {
		return a.Exec(ctx, r)
	}
	return runProgram(ctx, r)
}

func (a *App) lookPath(name string) bool {
	look := a.LookPath
	if look == nil {
		look = exec.LookPath
	}
	_, err := look(name)
	return err == nil
}

// probe runs a short command and returns what it printed.
func (a *App) probe(ctx context.Context, dir, name string, args ...string) (string, error) {
	return a.probeEnv(ctx, dir, nil, name, args...)
}

func (a *App) probeEnv(ctx context.Context, dir string, env []string, name string, args ...string) (string, error) {
	var out bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- a.execute(ctx, ExecRequest{Name: name, Args: args, Dir: dir, Env: env, Stdout: &out, Stderr: io.Discard})
	}()
	select {
	case err := <-done:
		return out.String(), err
	case <-time.After(probeTimeout):
		return "", fmt.Errorf("%s %s didn't answer", name, strings.Join(args, " "))
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

// engine is a container engine with Compose, found on this machine.
type engine struct {
	// Name is what to call it: "Docker Desktop", "OrbStack", "Podman"...
	Name string
	// Compose runs Docker Compose with it: ["docker", "compose"].
	Compose []string
	// Watch: its Compose has `up --watch` (rebuild on change).
	Watch bool
	// CLI runs the engine's own CLI ("docker", "podman"...): for stats.
	CLI []string
	// Env is set for every command it runs (the built-in runtime's LIMA_HOME).
	Env []string
	// Builtin: it's CargoForge's built-in runtime (a Lima VM).
	Builtin bool
}

// engineNames are the engines `dev` looks for, in this order. Docker's CLI
// covers Docker Desktop, Docker Engine, OrbStack, Colima and Rancher
// Desktop (dockerd), which all serve the Docker API.
var engineNames = []string{"docker", "podman", "nerdctl"}

// chooseEngine is the engine `dev` uses: `want` if given ("builtin" for
// the built-in runtime), else a running engine on this machine, else the
// built-in runtime: used without asking once it's been set up, offered
// otherwise.
func (a *App) chooseEngine(ctx context.Context, dir, want string) (*engine, error) {
	if strings.EqualFold(want, "builtin") {
		return a.startBuiltin(ctx, dir)
	}
	e, err := a.findEngine(ctx, dir, want)
	if err == nil || want != "" || builtinSupported() != nil {
		return e, err
	}
	if p, perr := builtinPaths(); perr == nil && fileExists(p.limactl) {
		return a.startBuiltin(ctx, dir)
	}
	if !a.Interactive {
		return nil, fmt.Errorf("%v\nOr run it in CargoForge's built-in runtime: `cargoforge dev --engine builtin`", err)
	}
	a.printf("%v\n", err)
	if !a.confirm("Run it in CargoForge's built-in runtime instead? It sets up a small Linux VM with Docker, once (about 1 GB)") {
		return nil, errors.New("no container engine to run the app with")
	}
	return a.startBuiltin(ctx, dir)
}

// findEngine finds a running engine: `want` if given (docker, podman or
// nerdctl), else the first of engineNames that's installed and running.
func (a *App) findEngine(ctx context.Context, dir, want string) (*engine, error) {
	candidates := engineNames
	if want != "" {
		want = strings.ToLower(want)
		ok := false
		for _, n := range engineNames {
			ok = ok || n == want
		}
		if !ok {
			return nil, fmt.Errorf("unknown engine %q: use docker, podman or nerdctl", want)
		}
		candidates = []string{want}
	}
	var stopped, noCompose []string
	for _, name := range candidates {
		if !a.lookPath(name) {
			continue
		}
		var e engine
		switch name {
		case "docker":
			info, err := a.probe(ctx, dir, "docker", "info", "--format", "{{.OperatingSystem}}")
			if err != nil {
				stopped = append(stopped, "Docker is installed but not running: open Docker Desktop, OrbStack or Rancher Desktop, or run `colima start`.")
				continue
			}
			context, _ := a.probe(ctx, dir, "docker", "context", "show")
			e.Name = dockerName(info, context)
			if _, err := a.probe(ctx, dir, "docker", "compose", "version"); err == nil {
				e.Compose = []string{"docker", "compose"}
			} else if a.lookPath("docker-compose") {
				e.Compose = []string{"docker-compose"}
			} else {
				noCompose = append(noCompose, e.Name+" has no Docker Compose: install the compose plugin (https://docs.docker.com/compose/install/).")
				continue
			}
		case "podman":
			if _, err := a.probe(ctx, dir, "podman", "info"); err != nil {
				stopped = append(stopped, "Podman is installed but not running: run `podman machine start`.")
				continue
			}
			e.Name = "Podman"
			if _, err := a.probe(ctx, dir, "podman", "compose", "version"); err != nil {
				noCompose = append(noCompose, "Podman has no Compose provider: install docker-compose or podman-compose.")
				continue
			}
			e.Compose = []string{"podman", "compose"}
		case "nerdctl":
			if _, err := a.probe(ctx, dir, "nerdctl", "info"); err != nil {
				stopped = append(stopped, "nerdctl is installed but containerd isn't running (start Rancher Desktop or Lima).")
				continue
			}
			e.Name, e.Compose = "nerdctl", []string{"nerdctl", "compose"}
		}
		e.CLI = []string{name}
		help, _ := a.probe(ctx, dir, e.Compose[0], append(e.Compose[1:], "up", "--help")...)
		e.Watch = strings.Contains(help, "--watch")
		return &e, nil
	}
	if problems := append(stopped, noCompose...); len(problems) > 0 {
		return nil, errors.New(strings.Join(problems, "\n"))
	}
	if want != "" {
		return nil, fmt.Errorf("%s isn't installed", want)
	}
	return nil, errors.New(noEngineHelp())
}

func dockerName(info, context string) string {
	info, context = strings.TrimSpace(info), strings.TrimSpace(context)
	switch {
	case strings.Contains(info, "Docker Desktop"):
		return "Docker Desktop"
	case strings.Contains(info, "OrbStack") || context == "orbstack":
		return "OrbStack"
	case strings.HasPrefix(context, "colima"):
		return "Colima"
	case context == "rancher-desktop":
		return "Rancher Desktop"
	}
	return "Docker"
}

func noEngineHelp() string {
	var options string
	switch runtime.GOOS {
	case "darwin":
		options = "OrbStack, Docker Desktop, Colima (`brew install colima docker docker-compose`) or Podman Desktop"
	case "windows":
		options = "Docker Desktop, Rancher Desktop or Podman Desktop"
	default:
		options = "Docker Engine (https://docs.docker.com/engine/install/) or Podman"
	}
	return "No container engine found. `cargoforge dev` runs your app with one installed on this machine: " +
		options + ". Install one and run `cargoforge dev` again."
}
