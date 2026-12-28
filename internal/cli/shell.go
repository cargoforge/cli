package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/coder/websocket"
	"golang.org/x/term"

	"github.com/cargoforge/cli/internal/api"
)

const failedShellFlag = "failed_shell"

func (a *App) shell(ctx context.Context, args []string) error {
	fs := a.flags("shell [service] [--root] [--failed] [--project NAME]", "shell")
	failed := fs.Bool("failed", false, "in a copy of what failed: a build step, cron run, one-off run, pipeline step or crashed service")
	asRoot := fs.Bool("root", false, "as root, instead of the image's own user")
	projectName := projectFlag(fs, "project name or id")
	if err := fs.Parse(interspersed(args, map[string]bool{"project": true})); err != nil {
		return err
	}
	if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return errors.New("a shell needs a terminal (run it from one, not a pipe)")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	project, err := a.resolveProject(ctx, client, *projectName)
	if err != nil {
		return err
	}
	var path string
	body := map[string]any{"as_root": *asRoot}
	if *failed {
		failure, err := a.pickFailure(ctx, client, project, fs.Arg(0))
		if err != nil {
			return err
		}
		if failure.Error != nil {
			fmt.Fprintf(a.Err, "%s: %s\n", failure.Title, strings.TrimSpace(*failure.Error))
		}
		path = fmt.Sprintf("/projects/%s/failures/%s/shell-sessions", api.Escape(project.ID), api.Escape(failure.ID))
	} else {
		d, err := currentDeployment(ctx, client, project)
		if err != nil {
			return err
		}
		names, err := serviceNames(ctx, client, project, d)
		if err != nil {
			return err
		}
		service, err := pickService(names, fs.Arg(0))
		if err != nil {
			return err
		}
		path = fmt.Sprintf("/projects/%s/deployments/%s/shell-sessions", api.Escape(project.ID), api.Escape(d.ID))
		body["service"] = service
	}
	var opened api.ShellOpened
	for attempt := 0; ; attempt++ {
		err = client.Post(ctx, path, body, &opened)
		needsCode := api.IsCode(err, "two_factor_required") || api.IsCode(err, "invalid_two_factor_code")
		if err == nil || !needsCode || attempt >= 2 {
			break
		}
		if api.IsCode(err, "invalid_two_factor_code") {
			fmt.Fprintln(a.Err, err.Error())
		}
		body["code"] = a.readLine("Two-factor code: ")
	}
	if err != nil {
		return err
	}
	url, err := client.WebSocketURL(opened.ConnectPath + "?token=" + api.Escape(opened.Token))
	if err != nil {
		return err
	}
	who := ""
	if opened.AsRoot {
		who = " as root"
	}
	fmt.Fprintf(a.Err, "Connecting to %s%s... (exit the shell, or press Ctrl-] then q, to leave)\n", opened.Service, who)
	return runShell(ctx, url, os.Stdin, os.Stdout, os.Stderr)
}

// pickFailure is what `shell --failed [NAME]` opens: the failure named (by
// its name, title or id), else the newest one.
func (a *App) pickFailure(ctx context.Context, client *api.Client, project *api.Project, name string) (*api.Failure, error) {
	if err := requireFlag(ctx, client, failedShellFlag, "`shell --failed`"); err != nil {
		return nil, err
	}
	var failures []api.Failure
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/failures", &failures); err != nil {
		return nil, err
	}
	if len(failures) == 0 {
		return nil, fmt.Errorf("nothing that failed in %s is kept: a failed run or build step is kept for 30 minutes, a crashed service until the next deploy", project.Name)
	}
	if name == "" {
		return newestFailure(failures), nil
	}
	titles := make([]string, 0, len(failures))
	for i, f := range failures {
		if name == f.ID || name == f.Name || name == f.Title {
			return &failures[i], nil
		}
		titles = append(titles, f.Name+" ("+f.Title+")")
	}
	return nil, fmt.Errorf("nothing named %q failed lately; what did: %s", name, strings.Join(titles, ", "))
}

// newestFailure prefers a failed run or build step, which came with a time;
// the API lists those newest first, after the services that are down.
func newestFailure(failures []api.Failure) *api.Failure {
	for i := range failures {
		if failures[i].Kind != "service" {
			return &failures[i]
		}
	}
	return &failures[0]
}

// runShell joins the session's WebSocket to this terminal: binary frames are
// terminal bytes both ways; text frames are small JSON messages (resize out;
// ready, exit, error and closed in), the browser's protocol (docs/web-shell.md).
func runShell(ctx context.Context, url string, stdin io.Reader, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: api.Transport},
		HTTPHeader: map[string][]string{"User-Agent": {api.UserAgent()}},
	})
	if err != nil {
		return fmt.Errorf("couldn't connect to the shell: %w", err)
	}
	conn.SetReadLimit(4 << 20)
	defer conn.CloseNow()

	// Raw mode, when it's a real terminal (tests pass pipes).
	restore := func() {}
	if f, ok := stdin.(*os.File); ok && term.IsTerminal(int(f.Fd())) {
		state, err := term.MakeRaw(int(f.Fd()))
		if err != nil {
			return err
		}
		restore = func() { _ = term.Restore(int(f.Fd()), state) }
	}
	defer restore()

	sendSize := func() {
		cols, rows := 80, 24
		if f, ok := stdout.(*os.File); ok {
			if w, h, err := term.GetSize(int(f.Fd())); err == nil {
				cols, rows = w, h
			}
		}
		msg, _ := json.Marshal(map[string]any{"type": "resize", "cols": cols, "rows": rows})
		_ = conn.Write(ctx, websocket.MessageText, msg)
	}
	stopResize := watchResize(ctx, sendSize)
	defer stopResize()

	// Keystrokes to the shell. Ctrl-] then q leaves, as in telnet.
	go func() {
		buf := make([]byte, 4096)
		escaped := false
		for {
			n, err := stdin.Read(buf)
			if err != nil {
				cancel()
				return
			}
			data := buf[:n]
			if n == 1 && data[0] == 0x1d { // Ctrl-]
				escaped = true
				continue
			}
			if escaped && n == 1 && (data[0] == 'q' || data[0] == 'Q') {
				cancel()
				return
			}
			escaped = false
			if err := conn.Write(ctx, websocket.MessageBinary, data); err != nil {
				return
			}
		}
	}()

	reason := ""
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			if ctx.Err() != nil {
				reason = "Left the shell."
			} else if status := websocket.CloseStatus(err); status != -1 {
				var ce websocket.CloseError
				if errors.As(err, &ce) && ce.Reason != "" {
					reason = ce.Reason
				} else if status == 4403 {
					reason = "The shell session was refused (it may have expired; try again)."
				} else {
					reason = "Disconnected."
				}
			} else {
				reason = "Disconnected."
			}
			break
		}
		if kind == websocket.MessageBinary {
			_, _ = stdout.Write(data)
			continue
		}
		var msg struct {
			Type    string `json:"type"`
			Code    *int   `json:"code"`
			Message string `json:"message"`
			Reason  string `json:"reason"`
		}
		if json.Unmarshal(data, &msg) != nil {
			continue
		}
		switch msg.Type {
		case "ready":
			sendSize()
		case "exit":
			reason = "The shell exited."
			if msg.Code != nil {
				reason = fmt.Sprintf("The shell exited with code %d.", *msg.Code)
			}
		case "error":
			reason = msg.Message
		case "closed":
			reason = msg.Reason
		}
		if msg.Type == "exit" || msg.Type == "error" || msg.Type == "closed" {
			break
		}
	}
	restore()
	if reason != "" {
		fmt.Fprintf(stderr, "\r\n[%s]\r\n", strings.TrimSpace(reason))
	}
	return nil
}
