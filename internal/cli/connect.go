package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// `cargoforge connect db:5432`: a service's port on this computer, for a
// database client or a CI job, without making it public
// (docs/private-access.md).

const privateAccessFlag = "private_access"

type connectTarget struct {
	Service string `json:"service"`
	Port    int    `json:"port"`
	Local   string `json:"local"` // 127.0.0.1:PORT, once listening
	wanted  int    // the local port asked for; 0: the same one if it's free
	listen  net.Listener
}

// parseTarget reads [LOCALPORT:]SERVICE:PORT.
func parseTarget(text string) (*connectTarget, error) {
	parts := strings.Split(text, ":")
	bad := fmt.Errorf("%q: name a service and its port, like db:5432, or 15432:db:5432 for another port here", text)
	t := &connectTarget{}
	var err error
	if len(parts) == 3 {
		if t.wanted, err = strconv.Atoi(parts[0]); err != nil || t.wanted < 1 || t.wanted > 65535 {
			return nil, bad
		}
		parts = parts[1:]
	}
	if len(parts) != 2 || parts[0] == "" {
		return nil, bad
	}
	t.Service = parts[0]
	if t.Port, err = strconv.Atoi(parts[1]); err != nil || t.Port < 1 || t.Port > 65535 {
		return nil, bad
	}
	return t, nil
}

func (t *connectTarget) start() error {
	var err error
	if t.wanted != 0 {
		t.listen, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", t.wanted))
	} else if t.listen, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", t.Port)); err != nil {
		// Taken by a database on this computer, say: any free one.
		t.listen, err = net.Listen("tcp", "127.0.0.1:0")
	}
	if err != nil {
		return err
	}
	t.Local = t.listen.Addr().String()
	return nil
}

func (a *App) privateConnect(ctx context.Context, args []string) error {
	usage := "connect [LOCALPORT:]SERVICE:PORT... [--project NAME] [-- COMMAND...]"
	var command []string
	if at := slices.Index(args, "--"); at >= 0 {
		args, command = args[:at], args[at+1:]
		if len(command) == 0 {
			return errors.New("name a command after --")
		}
	}
	fs := a.flags(usage, "connect")
	projectName := projectFlag(fs, "project name or id")
	code := fs.String("code", "", "a two-factor `code`, instead of being asked for it")
	asJSON := a.jsonFlag(fs, "print where each service is reachable as JSON, once it is")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true, "p": true, "code": true})); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: cargoforge " + usage)
	}
	var targets []*connectTarget
	for _, arg := range fs.Args() {
		t, err := parseTarget(arg)
		if err != nil {
			return err
		}
		targets = append(targets, t)
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, privateAccessFlag, "`connect`"); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	link := &privateLink{app: a, client: client, project: project, targets: targets, code: *code}
	defer link.close()
	// Before listening: a wrong name or a stopped project is said at once.
	if _, err := link.get(ctx, nil); err != nil {
		return err
	}
	for _, t := range targets {
		if err := t.start(); err != nil {
			return err
		}
		defer t.listen.Close()
		go link.accept(ctx, t)
	}
	if *asJSON && command == nil {
		if err := a.printJSON(map[string]any{"connections": targets}); err != nil {
			return err
		}
	} else {
		for _, t := range targets {
			fmt.Fprintf(a.Err, "%s:%d is at %s\n", t.Service, t.Port, t.Local)
		}
	}
	if command != nil {
		return a.runConnected(ctx, targets, command)
	}
	fmt.Fprintln(a.Err, "Press Ctrl-C to stop.")
	<-ctx.Done()
	return nil
}

// connectVariable is what COMMAND finds a service's address in:
// CARGOFORGE_CONNECT_MY_DB for my-db.
func connectVariable(service string) string {
	return "CARGOFORGE_CONNECT_" + strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' {
			return r - 'a' + 'A'
		}
		if r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			return r
		}
		return '_'
	}, service)
}

func (a *App) runConnected(ctx context.Context, targets []*connectTarget, command []string) error {
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Env = os.Environ()
	for _, t := range targets {
		cmd.Env = append(cmd.Env, connectVariable(t.Service)+"="+t.Local)
	}
	cmd.Dir = a.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, a.Out, a.Err
	err := cmd.Run()
	var exited *exec.ExitError
	if errors.As(err, &exited) && exited.ExitCode() > 0 {
		return &exitCodeError{code: exited.ExitCode()}
	}
	return err
}

// privateLink holds the tunnel, and opens another when it's gone: the project
// was deployed again or moved, or nothing used it for an hour.
type privateLink struct {
	app     *App
	client  *api.Client
	project *api.Project
	targets []*connectTarget
	code    string
	mu      sync.Mutex
	tunnel  *tunnel
}

func (l *privateLink) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tunnel != nil {
		l.tunnel.close()
	}
}

// get is the open tunnel, or a new one. `not` is one that's no use any more.
func (l *privateLink) get(ctx context.Context, not *tunnel) (*tunnel, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.tunnel != nil && l.tunnel != not && l.tunnel.alive() {
		return l.tunnel, nil
	}
	if l.tunnel != nil {
		l.tunnel.close()
		l.tunnel = nil
	}
	body := map[string]any{"targets": l.targets}
	if l.code != "" {
		body["code"], l.code = l.code, ""
	}
	var opened struct {
		Token       string `json:"token"`
		ConnectPath string `json:"connect_path"`
	}
	for attempt := 0; ; attempt++ {
		err := l.client.Post(ctx, "/projects/"+api.Escape(l.project.ID)+"/tunnels", body, &opened)
		if err == nil {
			break
		}
		wrong := api.IsCode(err, "invalid_two_factor_code")
		if !l.app.Interactive || attempt >= 2 || !wrong && !api.IsCode(err, "two_factor_required") {
			return nil, err
		}
		if wrong {
			fmt.Fprintln(l.app.Err, err.Error())
		}
		body["code"] = l.app.readLine("Two-factor code: ")
	}
	url, err := l.client.WebSocketURL(opened.ConnectPath + "?token=" + api.Escape(opened.Token))
	if err != nil {
		return nil, err
	}
	l.tunnel, err = dialTunnel(ctx, url)
	return l.tunnel, err
}

func (l *privateLink) accept(ctx context.Context, t *connectTarget) {
	for {
		local, err := t.listen.Accept()
		if err != nil {
			return
		}
		go func() {
			// Said before the connection ends: a command that fails for it
			// would end this too.
			defer local.Close()
			if err := l.serve(ctx, t, local); err != nil && ctx.Err() == nil {
				fmt.Fprintf(l.app.Err, "%s:%d: %s\n", t.Service, t.Port, err)
			}
		}()
	}
}

func (l *privateLink) serve(ctx context.Context, t *connectTarget, local net.Conn) error {
	var not *tunnel
	for attempt := 0; ; attempt++ {
		tun, err := l.get(ctx, not)
		if err != nil {
			return err
		}
		stream, err := tun.open(ctx, t.Service, t.Port)
		if err == nil {
			tun.join(ctx, stream, local)
			return nil
		}
		var refused *refusedError
		if errors.As(err, &refused) && (refused.code != "not_running" || time.Since(tun.opened) < 5*time.Second) {
			return err
		}
		// The tunnel is gone, or leads to the version before the last deploy.
		if attempt > 0 {
			return err
		}
		not = tun
	}
}
