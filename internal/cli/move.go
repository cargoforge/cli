package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/archive"
	"github.com/cargoforge/cli/internal/compose"
	"github.com/cargoforge/cli/internal/move"
)

// `cargoforge move user@server` brings a running Compose app from another
// server here: its compose file, variables and the data in its volumes
// (docs/move.md). It uses the machine's own ssh and the server's own
// Docker, and changes nothing on the server: the app is paused while its
// data is copied, then goes on. Behind the data_uploads feature flag.

const moveFlag = "data_uploads"

const moveUsage = `move [user@]server [APP] [--name NAME] [--region ID] [--skip SERVICE,...] [--plan] [--stop] [--yes]
       cargoforge move --here [APP] ...   (run on the server itself)`

// remote runs scripts on the server.
type remote struct {
	app  *App
	args []string // the ssh command line; empty runs them on this machine
}

func (r *remote) run(ctx context.Context, script string, out io.Writer) error {
	name, args := "sh", []string{"-s"}
	if len(r.args) > 0 {
		name, args = "ssh", append(append([]string{}, r.args...), "sh -s")
	}
	var stderr bytes.Buffer
	err := r.app.execute(ctx, ExecRequest{
		Name: name, Args: args, Dir: r.app.Dir,
		Stdin: strings.NewReader(script), Stdout: out, Stderr: &stderr,
	})
	if err == nil {
		return nil
	}
	switch exitCode(err) {
	case move.ExitNoDocker:
		return errors.New("Docker can't be used there: sign in as a user who can run `docker ps` (or `sudo docker ps` without a password)")
	case move.ExitNoCompose:
		return errors.New("the docker compose plugin (Compose v2) isn't installed there")
	case move.ExitNoApp:
		return errors.New("that app has no containers there")
	case move.ExitNoHelper:
		return errors.New("the server couldn't pull curlimages/curl, which copies the data. Run `docker pull curlimages/curl:8.11.1` there to see why")
	}
	text := strings.TrimSpace(stderr.String())
	if text == "" {
		text = err.Error()
	}
	return errors.New(text)
}

// exitCode is a program's exit code, or -1 if it didn't exit by itself.
func exitCode(err error) int {
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) {
		return coded.ExitCode()
	}
	return -1
}

var _ interface{ ExitCode() int } = (*exec.ExitError)(nil)

func (r *remote) output(ctx context.Context, script string) ([]byte, error) {
	var out bytes.Buffer
	err := r.run(ctx, script, &out)
	return out.Bytes(), err
}

// connect prepares the ssh command. One connection is kept for the whole
// move, so a password or a key's passphrase is asked for once.
func (a *App) connect(target string, port string) (*remote, func(), error) {
	if strings.HasPrefix(target, "-") || strings.ContainsAny(target, " \t\n") {
		return nil, nil, fmt.Errorf("%q isn't a server: use user@host, or a name from your ssh config", target)
	}
	if !a.lookPath("ssh") {
		return nil, nil, errors.New("ssh isn't installed on this machine")
	}
	args := []string{"-o", "ServerAliveInterval=30"}
	cleanup := func() {}
	if runtime.GOOS != "windows" {
		dir, err := os.MkdirTemp("", "cf-move-")
		if err != nil {
			return nil, nil, err
		}
		control := []string{"-o", "ControlPath=" + filepath.Join(dir, "s")}
		args = append(append(args, control...), "-o", "ControlMaster=auto", "-o", "ControlPersist=120")
		cleanup = func() {
			_ = a.execute(context.Background(), ExecRequest{Name: "ssh", Args: append(control, "-O", "exit", "--", target)})
			_ = os.RemoveAll(dir)
		}
	}
	if port != "" {
		args = append(args, "-p", port)
	}
	return &remote{app: a, args: append(args, "--", target)}, cleanup, nil
}

type moveOptions struct {
	name, region string
	planOnly     bool
	stop, yes    bool
}

func (a *App) move(ctx context.Context, args []string) error {
	fs := a.flags(moveUsage, "move")
	var o moveOptions
	fs.StringVar(&o.name, "name", "", "the new project's name (default: the app's)")
	fs.StringVar(&o.region, "region", "", "the region to run in (see `cargoforge regions`)")
	fs.BoolVar(&o.planOnly, "plan", false, "only show what would be moved")
	fs.BoolVar(&o.stop, "stop", false, "leave the app stopped on the server once its data is copied, so nothing is written there afterwards")
	fs.BoolVar(&o.yes, "yes", false, "don't ask before starting")
	here := fs.Bool("here", false, "the app runs on this machine (no ssh)")
	port := fs.String("ssh-port", "", "the server's ssh port, if it isn't in your ssh config")
	skip := fs.String("skip", "", "services to leave behind, separated by commas")
	if err := fs.Parse(interspersed(args, map[string]bool{"name": true, "region": true, "ssh-port": true, "skip": true})); err != nil {
		return err
	}
	rest := fs.Args()
	if !*here && len(rest) == 0 {
		return errors.New("which server? cargoforge move user@server")
	}
	var server *remote
	from := "this machine"
	if *here {
		server = &remote{app: a}
	} else {
		from, rest = rest[0], rest[1:]
	}
	if len(rest) > 1 {
		return fmt.Errorf("one app at a time: %s", strings.Join(rest, ", "))
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, moveFlag, "`cargoforge move`"); err != nil {
		return err
	}
	if o.region != "" {
		if err := checkRegion(ctx, client, o.region); err != nil {
			return err
		}
	}
	if server == nil {
		var disconnect func()
		if server, disconnect, err = a.connect(from, *port); err != nil {
			return err
		}
		defer disconnect()
	}

	wanted := ""
	if len(rest) == 1 {
		wanted = rest[0]
	}
	app, err := a.readApp(ctx, server, from, wanted, *skip)
	if err != nil {
		return err
	}
	if o.name == "" {
		o.name = defaultProjectName(app.Name)
	}
	return a.moveApp(ctx, client, server, app, o)
}

// readApp reads the app wanted (or the only one, or the one picked) from
// the server.
func (a *App) readApp(ctx context.Context, server *remote, from, wanted, skip string) (*move.App, error) {
	a.printf("Looking at the apps on %s...\n", from)
	out, err := server.output(ctx, move.ListScript())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", from, err)
	}
	apps, err := move.ParseList(out)
	if err != nil {
		return nil, err
	}
	name, err := a.pickApp(apps, wanted)
	if err != nil {
		return nil, err
	}
	defer a.waiting("Reading " + name)()
	if out, err = server.output(ctx, move.InspectScript(name)); err != nil {
		return nil, err
	}
	app := &move.App{Name: name, Skip: map[string]bool{}}
	if app.Containers, err = move.ParseInspect(out); err != nil {
		return nil, err
	}
	if len(app.Containers) == 0 {
		return nil, fmt.Errorf("%s has no containers", name)
	}
	if out, err = server.output(ctx, move.ConfigScript(name, app.Containers[0])); err != nil {
		return nil, fmt.Errorf("the compose file of %s can't be read on the server (it was started from %s): %w",
			name, strings.Join(app.Containers[0].ConfigFiles(), ", "), err)
	}
	if app.Config, err = move.ParseConfig(out); err != nil {
		return nil, err
	}
	services := map[string]bool{}
	for _, c := range app.Containers {
		services[c.Service()] = true
	}
	for _, s := range strings.Split(skip, ",") {
		if s = strings.TrimSpace(s); s != "" {
			if !services[s] {
				return nil, fmt.Errorf("--skip: %s has no service %q", name, s)
			}
			app.Skip[s] = true
		}
	}
	// Only a hint for memory limits: a move goes on without it.
	if out, err = server.output(ctx, move.MemoryScript(running(app))); err == nil {
		app.MemoryMB = move.ParseMemory(out)
	}
	return app, nil
}

func running(app *move.App) []string {
	var ids []string
	for _, c := range app.Containers {
		if c.State.Running {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

func (a *App) pickApp(apps []move.Listed, wanted string) (string, error) {
	var names []string
	for _, app := range apps {
		if app.Name == wanted {
			return wanted, nil
		}
		names = append(names, app.Name)
	}
	switch {
	case len(apps) == 0:
		return "", errors.New("no Compose app is running there")
	case wanted != "":
		return "", fmt.Errorf("no app %q is running there; these are: %s", wanted, strings.Join(names, ", "))
	case len(apps) == 1:
		return names[0], nil
	case !a.Interactive:
		return "", fmt.Errorf("which app? %s", strings.Join(names, ", "))
	}
	for i, app := range apps {
		a.printf("  %d. %s  %s\n", i+1, app.Name, app.Status)
	}
	answer := a.readLine("Which one? ")
	for i, name := range names {
		if answer == name || answer == fmt.Sprint(i+1) {
			return name, nil
		}
	}
	return "", errors.New("nothing moved: no app picked")
}

func (a *App) moveApp(ctx context.Context, client *api.Client, server *remote, app *move.App, o moveOptions) error {
	sources, err := app.Sources()
	if err != nil {
		return err
	}
	work := newKey("cargoforge-move-")
	var ids []string // paused while copying
	deployed := false
	// Whatever happens, even Ctrl-C: the app goes on and the copy is gone.
	defer func() {
		cleaning, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		_ = server.run(cleaning, move.CleanScript(work, ids, o.stop && !deployed), io.Discard)
	}()
	var free int64
	if len(sources) > 0 {
		done := a.waiting("Measuring its data")
		out, err := server.output(ctx, move.MeasureScript(work, sources))
		done()
		if err != nil {
			return err
		}
		if free, err = move.ParseMeasure(out, sources); err != nil {
			return err
		}
	}
	plan, err := app.Build()
	if err != nil {
		return err
	}
	a.printPlan(app, plan, o)
	if len(plan.Copies) > 0 && free < plan.Bytes()+plan.Bytes()/10 {
		return fmt.Errorf("the server has %s free, and the copy needs %s. Free some space there first", humanBytes(free), humanBytes(plan.Bytes()+plan.Bytes()/10))
	}
	if o.planOnly {
		return nil
	}

	dir := filepath.Join(a.Dir, o.name)
	if _, err := os.Stat(dir); err == nil {
		return fmt.Errorf("there's already a folder %s here: the app's compose file goes in one of that name. Move it, or pick another --name", o.name)
	}
	if existing, err := findProject(ctx, client, o.name); err != nil {
		return err
	} else if existing != nil {
		return fmt.Errorf("you already have a project named %s: pick another --name", existing.Name)
	}
	if !o.yes && !a.confirm("Move it?") {
		return errors.New("nothing moved (--yes goes ahead without asking)")
	}

	project, err := createProject(ctx, client, o.name, o.region, false)
	if err != nil {
		return err
	}
	defer func() {
		if !deployed {
			undoing, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_ = client.Do(undoing, http.MethodDelete, "/projects/"+api.Escape(project.ID), nil, nil, nil)
			_ = os.RemoveAll(dir)
		}
	}()
	parsed, err := a.writeApp(ctx, client, server, plan, project, dir)
	if err != nil {
		return err
	}
	base := "/projects/" + api.Escape(project.ID)
	for key, value := range plan.Variables {
		if err := client.Do(ctx, http.MethodPut, base+"/env-vars/"+api.Escape(key), map[string]string{"value": value}, nil, nil); err != nil {
			return fmt.Errorf("couldn't set %s: %w", key, err)
		}
	}
	if err := a.checkMoved(ctx, client, base, parsed); err != nil {
		return err
	}

	uploadID := ""
	if len(plan.Copies) > 0 {
		moving := map[string]bool{}
		for _, s := range plan.Services {
			moving[s] = true
		}
		for _, c := range app.Containers {
			if c.State.Running && moving[c.Service()] {
				ids = append(ids, c.ID)
			}
		}
		if uploadID, err = a.copyData(ctx, client, server, base, work, ids, plan, o.stop); err != nil {
			return err
		}
	}

	var d api.Deployment
	if len(parsed.Builds) > 0 {
		err = a.deployBuild(ctx, client, project, parsed, uploadID, &d)
	} else {
		body := map[string]any{"compose_yaml": parsed.Text}
		if uploadID != "" {
			body["data_upload_id"] = uploadID
		}
		err = client.Do(ctx, http.MethodPost, base+"/deployments", body, &d, map[string]string{"Idempotency-Key": newKey("cli-move-")})
	}
	if err != nil {
		return err
	}
	deployed = true
	a.printf("Starting %s here.\n", project.Name)
	if err := a.waitAndReport(ctx, client, project, d.ID); err != nil {
		return err
	}
	a.printMoved(plan, o, dir)
	return nil
}

// printPlan shows what moves and what's different, before anything happens.
func (a *App) printPlan(app *move.App, plan *move.Plan, o moveOptions) {
	a.printf("\n%s moves to a new project, %s:\n", app.Name, o.name)
	a.printf("  Services   %s\n", strings.Join(plan.Services, ", "))
	for _, c := range plan.Copies {
		a.printf("  Data       %s (%s)\n", c.Key, humanBytes(c.Source.Bytes))
	}
	if len(plan.Variables) > 0 {
		keys := make([]string, 0, len(plan.Variables))
		for key := range plan.Variables {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		a.printf("  Secrets    %d, kept as encrypted project variables: %s\n", len(keys), strings.Join(keys, ", "))
	}
	if len(plan.Left) > 0 {
		a.printf("Stays behind:\n")
		for _, line := range plan.Left {
			a.printf("  - %s\n", line)
		}
	}
	if len(plan.Notes) > 0 {
		a.printf("What's different here:\n")
		for _, line := range plan.Notes {
			a.printf("  - %s\n", line)
		}
	}
	switch {
	case len(plan.Copies) == 0:
		a.printf("The app on the server isn't touched.\n")
	case o.stop:
		a.printf("The app is stopped on the server once its data is copied. Nothing there is deleted.\n")
	default:
		a.printf("The app is paused on the server while its data is copied there, then goes on. Nothing there is changed.\n")
	}
	a.printf("\n")
}

// writeApp puts the compose file, and the folders of what it builds, in
// dir, linked to the project.
func (a *App) writeApp(ctx context.Context, client *api.Client, server *remote, plan *move.Plan, project *api.Project, dir string) (*compose.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	content := any(plan.Compose)
	if requireFlag(ctx, client, "compose_interpolation", "") == nil {
		content = move.Escape(content)
	}
	text, err := move.YAML(content)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "compose.yaml")
	if err := os.WriteFile(path, text, 0o644); err != nil {
		return nil, err
	}
	for _, b := range plan.Builds {
		done := a.waiting("Fetching " + b.Service + "'s source")
		err := server.fetch(ctx, b.Remote, filepath.Join(dir, filepath.FromSlash(b.Dir)))
		done()
		if err != nil {
			return nil, fmt.Errorf("%s is built from %s on the server, which couldn't be fetched: %w", b.Service, b.Remote, err)
		}
	}
	if err := writeLink(dir, projectLink{ProjectID: project.ID, Name: project.Name}); err != nil {
		return nil, err
	}
	return compose.Parse(path)
}

// fetch copies a folder of the server into dir.
func (r *remote) fetch(ctx context.Context, folder, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	reader, writer := io.Pipe()
	ran := make(chan error, 1)
	go func() {
		err := r.run(ctx, move.ContextScript(folder), writer)
		_ = writer.CloseWithError(err)
		ran <- err
	}()
	err := unpack(reader, dir)
	_ = reader.CloseWithError(err)
	if runErr := <-ran; runErr != nil && err == nil {
		return runErr
	}
	return err
}

// unpack writes a tar's folders and files under dir, and nothing outside
// it. Links are only kept when they stay inside.
func unpack(r io.Reader, dir string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	entries := tar.NewReader(r)
	for {
		h, err := entries.Next()
		if errors.Is(err, io.EOF) {
			// Read to the end, or the sender is cut off while it pads.
			_, err = io.Copy(io.Discard, r)
			return err
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(filepath.FromSlash(h.Name))
		if name == "." {
			continue
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.Mkdir(name, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		case tar.TypeReg:
			f, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, h.FileInfo().Mode().Perm()|0o600)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, entries)
			if closeErr := f.Close(); err == nil {
				err = closeErr
			}
			if err != nil {
				return err
			}
		case tar.TypeSymlink:
			if !filepath.IsAbs(h.Linkname) && archive.Within(dir, filepath.Join(dir, filepath.Dir(name), h.Linkname)) {
				_ = os.Symlink(h.Linkname, filepath.Join(dir, name))
			}
		}
	}
}

// checkMoved has the server check the compose file before the app on the
// other server is paused.
func (a *App) checkMoved(ctx context.Context, client *api.Client, base string, parsed *compose.File) error {
	if len(parsed.Builds) > 0 {
		// Only whether builds are allowed: the file is checked by the build.
		return client.Post(ctx, base+"/deployments/uploads", nil, nil)
	}
	var check api.Validation
	if err := client.Post(ctx, base+"/deployments/validate", map[string]any{"compose_yaml": parsed.Text}, &check); err != nil {
		return err
	}
	for _, notice := range check.Notices {
		a.printf("Note: %s\n", notice)
	}
	if !check.Valid {
		return fmt.Errorf("it can't run here as it is, so nothing was moved:\n%s\nLeave a service out with --skip, or change the compose file on the server", strings.Join(check.Errors, "\n"))
	}
	return nil
}

// copyData copies the volumes and sends them to CargoForge; returns the
// upload's id.
func (a *App) copyData(ctx context.Context, client *api.Client, server *remote, base, work string, ids []string, plan *move.Plan, stop bool) (string, error) {
	// First, so nothing is paused for a copy that can't be sent.
	var upload api.BuildUpload
	if err := client.Post(ctx, base+"/deployments/data-uploads", nil, &upload); err != nil {
		return "", err
	}
	fits := func(size int64) error {
		if upload.MaxBytes > 0 && size > upload.MaxBytes {
			return fmt.Errorf("the app has %s of data; %s is the most that can be moved at once", humanBytes(size), humanBytes(upload.MaxBytes))
		}
		return nil
	}
	if err := fits(plan.Bytes()); err != nil {
		return "", err
	}
	started := time.Now()
	what := fmt.Sprintf("Copying %s on the server, with the app paused", humanBytes(plan.Bytes()))
	a.printf("%s...\n", what)
	done := a.waiting(what)
	out, err := server.output(ctx, move.PackScript(work, ids, plan.Copies, stop))
	done()
	if err != nil {
		return "", fmt.Errorf("copying the data failed: %w", err)
	}
	packed, err := move.ParsePack(out, plan.Copies)
	if err != nil {
		return "", err
	}
	took := time.Since(started).Round(time.Second)
	if stop {
		a.printf("Copied in %s. The app is stopped on the server now.\n", took)
	} else {
		a.printf("Copied in %s. The app is running on the server again.\n", took)
	}

	size := move.ArchiveBytes(packed)
	if err := fits(size); err != nil {
		return "", err
	}
	script, err := move.SendScript(work, upload.UploadURL, packed)
	if err != nil {
		return "", err
	}
	a.printf("Sending it to CargoForge...\n")
	defer a.waiting("Sending " + humanBytes(size))()
	if err := server.run(ctx, script, io.Discard); err != nil {
		return "", fmt.Errorf("sending the data failed: %w", urlHidden(err))
	}
	return upload.UploadID, nil
}

// urlHidden keeps the upload address, which works like a password, out of
// an error message.
func urlHidden(err error) error {
	return errors.New(signedURL.ReplaceAllString(err.Error(), "the upload address"))
}

var signedURL = regexp.MustCompile(`https?://\S+`)

// printMoved says what's left for the person to do.
func (a *App) printMoved(plan *move.Plan, o moveOptions, dir string) {
	a.printf("\nMoved. Its compose file is in %s, linked to the project: change it and run `cargoforge up` there.\n", dir)
	a.printf("\nNext:\n")
	a.printf("  1. Check it at the address above. It's a copy: the old app is still on the server.\n")
	step := 2
	if !o.stop && len(plan.Copies) > 0 {
		a.printf("  %d. What's written on the old server from now on doesn't come along. When you're ready to\n"+
			"     switch, delete this project and run the move again with --stop.\n", step)
		step++
	}
	if len(plan.Domains) > 0 {
		a.printf("  %d. Add its domains in the dashboard, then point their DNS here: %s\n", step, strings.Join(plan.Domains, ", "))
	} else {
		a.printf("  %d. Add your domain in the dashboard, then point its DNS here.\n", step)
	}
}
