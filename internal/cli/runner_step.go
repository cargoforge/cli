package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// One pipeline step on this machine (runner.go), as the servers' agent runs
// one (worker/agent/cron): the image pulled, a container of its own with
// /workspace holding the pipeline's files, and the outputs saved after.
//
// /workspace is a Docker volume that files are copied into and out of, never
// a folder of this machine: a step often runs as root, and would leave files
// here only root can delete.

const (
	runnerLabel        = "dev.cargoforge.runner"
	runnerLogBytes     = 64 * 1024
	runnerArchiveBytes = 512 << 20
	runnerStopSeconds  = "10"
)

// runnerFiles moves the files, straight to and from storage. Not the API's
// client: that one gives up after a minute.
var runnerFiles = &http.Client{Timeout: 30 * time.Minute, Transport: api.Transport}

type runnerRun struct {
	ID   string `json:"id"`
	Spec struct {
		TimeoutSeconds int                     `json:"timeout_seconds"`
		RegistryAuth   map[string]registryAuth `json:"registry_auth"`
		Service        struct {
			Name        string            `json:"name"`
			Image       string            `json:"image"`
			Entrypoint  []string          `json:"entrypoint"`
			Command     []string          `json:"command"`
			Environment map[string]string `json:"environment"`
			CapAdd      []string          `json:"cap_add"`
			Resources   struct {
				CPU      float64 `json:"cpu_limit"`
				MemoryMB int     `json:"memory_limit_mb"`
			} `json:"resources"`
		} `json:"service"`
		Workspace struct {
			Inputs []struct {
				URL    string `json:"url"`
				SHA256 string `json:"sha256"`
				Label  string `json:"label"`
			} `json:"inputs"`
			Outputs   []string `json:"outputs"`
			UploadURL string   `json:"upload_url"`
		} `json:"workspace"`
	} `json:"spec"`
}

type registryAuth struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type runnerArtifact struct {
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

type runnerResult struct {
	RunID    string          `json:"run_id"`
	Step     string          `json:"step"`
	Status   string          `json:"status"`
	ExitCode *int            `json:"exit_code,omitempty"`
	Error    string          `json:"error,omitempty"`
	Seconds  float64         `json:"seconds"`
	Logs     string          `json:"-"`
	Artifact *runnerArtifact `json:"-"`
}

func (r runnerResult) line() string {
	text := fmt.Sprintf("%s: %s", r.Step, r.Status)
	if r.Error != "" {
		text += ": " + r.Error
	} else if r.ExitCode != nil && *r.ExitCode != 0 {
		text += fmt.Sprintf(" (exit %d)", *r.ExitCode)
	}
	return text + fmt.Sprintf(", %s", (time.Duration(r.Seconds*float64(time.Second))).Round(time.Second))
}

type stepRunner struct {
	app    *App
	client *api.Client
	builds bool
	// mark is on this runner's containers, so that it clears away its own
	// leftovers and not another runner's on the same machine.
	mark string
}

func (r *stepRunner) removeLeftovers(ctx context.Context) {
	out, err := r.app.probe(ctx, "", "docker", "ps", "-aq", "--filter", "label="+runnerLabel+"="+r.mark)
	if err != nil {
		return
	}
	for _, id := range strings.Fields(out) {
		_, _ = r.app.probe(ctx, "", "docker", "rm", "-f", "-v", id)
	}
}

// docker runs one docker command to its end, whatever becomes of the step.
func (r *stepRunner) docker(stdin io.Reader, stdout io.Writer, env []string, args ...string) error {
	var problem bytes.Buffer
	err := r.app.execute(context.Background(), ExecRequest{
		Name: "docker", Args: args, Env: env, Stdin: stdin, Stdout: stdout, Stderr: &problem,
	})
	if err != nil {
		if text := strings.TrimSpace(problem.String()); text != "" {
			return errors.New(text)
		}
	}
	return err
}

// run runs the step and reports how it ended.
func (r *stepRunner) run(ctx context.Context, run runnerRun) runnerResult {
	result := runnerResult{RunID: run.ID, Step: run.Spec.Service.Name}
	statusPath := "/runners/me/runs/" + api.Escape(run.ID) + "/status"
	if err := r.report(ctx, statusPath, map[string]any{"status": "running", "workspace": true}); err != nil {
		result.Status, result.Error = "failed", "not started: "+err.Error()
		return result
	}
	r.app.errorf("Running %s\n", result.Step)
	container := "cargoforge-" + run.ID
	r.runContainer(ctx, run, container, &result)
	// What a step prints may be anything; JSON needs text.
	body := map[string]any{
		"status": result.Status, "logs": strings.ToValidUTF8(result.Logs, "\uFFFD"), "seconds": result.Seconds,
	}
	if result.ExitCode != nil {
		body["exit_code"] = *result.ExitCode
	}
	if result.Error != "" {
		result.Error = clip(result.Error, 1500)
		body["error"] = result.Error
	}
	if result.Artifact != nil {
		body["artifact"] = result.Artifact
	}
	_ = r.docker(nil, nil, nil, "rm", "-f", "-v", container)
	// Also when this runner is being stopped: the pipeline shouldn't have
	// to wait to find out.
	if err := r.report(context.Background(), statusPath, body); err != nil {
		r.app.errorf("Couldn't report %s: %v\n", result.Step, err)
	}
	return result
}

// report tries for a few minutes: a step that ran for an hour isn't lost to
// a short outage.
func (r *stepRunner) report(ctx context.Context, path string, body any) error {
	var err error
	for try := range 8 {
		if try > 0 {
			if sleepErr := r.app.Sleep(ctx, time.Duration(try)*10*time.Second); sleepErr != nil {
				return sleepErr
			}
		}
		callCtx, cancel := context.WithTimeout(ctx, time.Minute)
		err = r.client.Post(callCtx, path, body, nil)
		cancel()
		var refused *api.Error
		if err == nil || (errors.As(err, &refused) && refused.Status < 500 && refused.Status != http.StatusTooManyRequests) {
			return err
		}
	}
	return err
}

func (r *stepRunner) runContainer(ctx context.Context, run runnerRun, container string, result *runnerResult) {
	fail := func(err error) {
		result.Status, result.Error = "failed", err.Error()
	}
	service := run.Spec.Service
	building := false
	for _, capability := range service.CapAdd {
		building = building || capability == "SYS_ADMIN"
	}
	if building && !r.builds {
		fail(errors.New("this runner doesn't build images: start it with `cargoforge runner start --allow-builds`"))
		return
	}
	if err := r.pull(service.Image, run.Spec.RegistryAuth[service.Image]); err != nil {
		fail(fmt.Errorf("couldn't pull %s: %w", service.Image, err))
		return
	}
	args, env := createArgs(run, container, r.mark, building)
	if err := r.docker(nil, io.Discard, env, args...); err != nil {
		fail(fmt.Errorf("couldn't make its container: %w", err))
		return
	}
	for _, input := range run.Spec.Workspace.Inputs {
		if err := r.putInput(ctx, container, input.URL, input.SHA256); err != nil {
			fail(fmt.Errorf("couldn't put %s in /workspace: %w", firstText(input.Label, "the files"), err))
			return
		}
	}
	if len(run.Spec.Workspace.Inputs) == 0 {
		if err := r.copyIn(container, emptyWorkspace()); err != nil {
			fail(fmt.Errorf("couldn't set up /workspace: %w", err))
			return
		}
	}

	started := time.Now()
	if err := r.docker(nil, io.Discard, nil, "start", container); err != nil {
		fail(err)
		return
	}
	stopped := make(chan string, 1)
	done := make(chan struct{})
	limit := time.Duration(max(run.Spec.TimeoutSeconds, 1)) * time.Second
	watched := make(chan struct{})
	go func() {
		defer close(watched)
		timer := time.NewTimer(limit)
		defer timer.Stop()
		select {
		case <-done:
			return
		case <-timer.C:
			stopped <- "timeout"
		case <-ctx.Done():
			stopped <- "stopped"
		}
		_ = r.docker(nil, io.Discard, nil, "stop", "-t", runnerStopSeconds, container)
	}()
	var waited bytes.Buffer
	waitErr := r.docker(nil, &waited, nil, "wait", container)
	close(done)
	<-watched
	result.Seconds = time.Since(started).Seconds()
	logs := &tail{limit: runnerLogBytes}
	_ = r.app.execute(context.Background(), ExecRequest{
		Name: "docker", Args: []string{"logs", "--tail", "2000", container}, Stdout: logs, Stderr: logs,
	})
	result.Logs = logs.String()
	select {
	case why := <-stopped:
		if why == "timeout" {
			result.Status = "timed_out"
			result.Error = fmt.Sprintf("It ran longer than its timeout (%s) and was stopped.", limit)
		} else {
			fail(errors.New("its runner was stopped while it ran"))
		}
		return
	default:
	}
	if ctx.Err() != nil {
		// Ctrl-C in a terminal also reaches the `docker wait`, sometimes first.
		fail(errors.New("its runner was stopped while it ran"))
		return
	}
	code, err := strconv.Atoi(strings.TrimSpace(waited.String()))
	if waitErr != nil || err != nil {
		fail(errors.New("Docker lost track of its container"))
		return
	}
	result.ExitCode = &code
	if code != 0 {
		result.Status = "failed"
		return
	}
	if outputs := run.Spec.Workspace.Outputs; len(outputs) > 0 && run.Spec.Workspace.UploadURL != "" {
		artifact, err := r.saveOutputs(ctx, container, outputs, run.Spec.Workspace.UploadURL)
		if err != nil {
			fail(err)
			return
		}
		result.Artifact = artifact
	}
	result.Status = "succeeded"
}

// createArgs is the `docker create` of a step, and the environment to run it
// with: a variable's value goes there and not on a command line, which every
// user of the machine can read.
func createArgs(run runnerRun, container, mark string, building bool) (args, env []string) {
	service := run.Spec.Service
	args = []string{
		"create", "--name", container, "--label", runnerLabel + "=" + mark,
		"--volume", "/workspace", "--workdir", "/workspace", "--init",
	}
	if service.Resources.CPU > 0 {
		args = append(args, "--cpus", strconv.FormatFloat(service.Resources.CPU, 'f', -1, 64))
	}
	if service.Resources.MemoryMB > 0 {
		args = append(args, "--memory", strconv.Itoa(service.Resources.MemoryMB)+"m")
	}
	names := make([]string, 0, len(service.Environment))
	for name := range service.Environment {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if forDockerItself(name) {
			args = append(args, "--env", name+"="+service.Environment[name])
			continue
		}
		args = append(args, "--env", name)
		env = append(env, name+"="+service.Environment[name])
	}
	if building {
		// BuildKit, in a step that builds an image (docs-site run/pipelines.md).
		args = append(args, "--security-opt", "seccomp=unconfined", "--security-opt", "apparmor=unconfined")
		for _, capability := range service.CapAdd {
			args = append(args, "--cap-add", capability)
		}
	}
	rest := service.Command
	if len(service.Entrypoint) > 0 {
		args = append(args, "--entrypoint", service.Entrypoint[0])
		rest = append(append([]string{}, service.Entrypoint[1:]...), service.Command...)
	}
	return append(append(args, service.Image), rest...), env
}

// forDockerItself says whether the docker command reads that variable, so
// that setting it would change which Docker it talks to.
func forDockerItself(name string) bool {
	upper := strings.ToUpper(name)
	switch upper {
	case "PATH", "HOME", "HTTP_PROXY", "HTTPS_PROXY", "NO_PROXY", "ALL_PROXY":
		return true
	}
	return strings.HasPrefix(upper, "DOCKER_") && upper != "DOCKER_AUTH_CONFIG" || strings.HasPrefix(upper, "LD_") ||
		strings.HasPrefix(upper, "DYLD_")
}

// pull gets the image, with the account's registry login when it has one.
func (r *stepRunner) pull(image string, login registryAuth) error {
	args := []string{"pull", "--quiet", image}
	var env []string
	if login.Username != "" {
		auth := map[string]any{"auth": base64.StdEncoding.EncodeToString([]byte(login.Username + ":" + login.Password))}
		config, err := json.Marshal(map[string]any{"auths": map[string]any{registryKey(image): auth}})
		if err != nil {
			return err
		}
		dir, err := os.MkdirTemp("", "cargoforge-runner-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		if err := os.WriteFile(filepath.Join(dir, "config.json"), config, 0o600); err != nil {
			return err
		}
		if os.Getenv("DOCKER_HOST") == "" {
			// The other configuration doesn't know the machine's context.
			host, err := r.app.probe(context.Background(), "", "docker", "context", "inspect", "--format", "{{.Endpoints.docker.Host}}")
			if host = strings.TrimSpace(host); err == nil && host != "" {
				env = append(env, "DOCKER_HOST="+host)
			}
		}
		args = append([]string{"--config", dir}, args...)
	}
	return r.docker(nil, io.Discard, env, args...)
}

// registryKey is the name Docker's configuration has a login under.
func registryKey(image string) string {
	first, _, found := strings.Cut(image, "/")
	if found && (strings.ContainsAny(first, ".:") || first == "localhost") && first != "docker.io" && first != "index.docker.io" {
		return first
	}
	return "https://index.docker.io/v1/"
}

// copyIn unpacks a tar whose names start at workspace/: Docker leaves the
// folder it unpacks into as it was, and /workspace must be anyone's to write.
func (r *stepRunner) copyIn(container string, files io.Reader) error {
	return r.docker(files, io.Discard, nil, "cp", "-", container+":/")
}

func emptyWorkspace() io.Reader {
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	_ = tw.WriteHeader(&tar.Header{Name: "workspace/", Typeflag: tar.TypeDir, Mode: 0o777})
	_ = tw.Close()
	return &out
}

// putInput downloads one archive, checks it, and unpacks it in /workspace.
func (r *stepRunner) putInput(ctx context.Context, container, url, sum string) error {
	file, err := os.CreateTemp("", "cargoforge-runner-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := runnerFiles.Do(req)
	if err != nil {
		return withoutURL(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the download answered %s", resp.Status)
	}
	digest := sha256.New()
	size, err := io.Copy(io.MultiWriter(file, digest), io.LimitReader(resp.Body, runnerArchiveBytes+1))
	if err != nil {
		return withoutURL(err)
	}
	if size > runnerArchiveBytes {
		return errors.New("it's over 512 MB")
	}
	if !strings.EqualFold(hex.EncodeToString(digest.Sum(nil)), sum) {
		return errors.New("it didn't match its checksum")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	pipe, writer := io.Pipe()
	go func() { writer.CloseWithError(openedUp(file, writer)) }()
	err = r.copyIn(container, pipe)
	pipe.CloseWithError(errors.New("docker cp ended"))
	return err
}

// openedUp copies a .tar.gz to a plain tar in which anyone may write, so
// the step's image can run as any user, as on the servers.
func openedUp(in io.Reader, out io.Writer) error {
	gz, err := gzip.NewReader(in)
	if err != nil {
		return err
	}
	tr, tw := tar.NewReader(gz), tar.NewWriter(out)
	if err := tw.WriteHeader(&tar.Header{Name: "workspace/", Typeflag: tar.TypeDir, Mode: 0o777}); err != nil {
		return err
	}
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return tw.Close()
		}
		if err != nil {
			return err
		}
		name := path.Clean(header.Name)
		if name == "." {
			continue
		}
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("it has an unsafe path: %q", header.Name)
		}
		name = path.Join("workspace", name)
		clean := &tar.Header{Name: name, Typeflag: header.Typeflag, Linkname: header.Linkname, Size: header.Size, ModTime: header.ModTime}
		switch header.Typeflag {
		case tar.TypeDir:
			clean.Name, clean.Mode = name+"/", 0o777
		case tar.TypeReg:
			clean.Mode = 0o666
			if header.Mode&0o111 != 0 {
				clean.Mode = 0o777
			}
		case tar.TypeSymlink, tar.TypeLink:
			clean.Mode, clean.Size = 0o777, 0
			if header.Typeflag == tar.TypeLink {
				clean.Linkname = path.Join("workspace", path.Clean("/"+header.Linkname))
			}
		default:
			continue
		}
		if err := tw.WriteHeader(clean); err != nil {
			return err
		}
		if _, err := io.Copy(tw, tr); err != nil {
			return err
		}
	}
}

// saveOutputs packs the outputs into one .tar.gz, named from /workspace,
// and uploads it.
func (r *stepRunner) saveOutputs(ctx context.Context, container string, outputs []string, url string) (*runnerArtifact, error) {
	file, err := os.CreateTemp("", "cargoforge-runner-*.tar.gz")
	if err != nil {
		return nil, err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	digest := sha256.New()
	gz := gzip.NewWriter(io.MultiWriter(file, digest))
	tw := tar.NewWriter(gz)
	for _, output := range outputs {
		if err := r.addOutput(tw, container, output); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > runnerArchiveBytes {
		return nil, errors.New("the outputs are over 512 MB packed")
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, io.NopCloser(file))
	if err != nil {
		return nil, err
	}
	req.ContentLength = info.Size()
	req.Header.Set("Content-Type", "application/gzip")
	resp, err := runnerFiles.Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't save the step's outputs: %w", withoutURL(err))
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return nil, fmt.Errorf("couldn't save the step's outputs (%s)", resp.Status)
	}
	return &runnerArtifact{SHA256: hex.EncodeToString(digest.Sum(nil)), Bytes: info.Size()}, nil
}

// addOutput copies one output out of the container. Docker names its
// entries from the output's last part ("dist/x" for build/dist).
func (r *stepRunner) addOutput(tw *tar.Writer, container, output string) error {
	pipe, writer := io.Pipe()
	copied := make(chan error, 1)
	go func() {
		err := r.docker(nil, writer, nil, "cp", container+":/workspace/"+output, "-")
		writer.CloseWithError(err)
		copied <- err
	}()
	parent := path.Dir(output)
	tr := tar.NewReader(pipe)
	var problem error
	for problem == nil {
		header, err := tr.Next()
		if err != nil {
			if err != io.EOF {
				problem = err
			}
			break
		}
		switch header.Typeflag {
		case tar.TypeReg, tar.TypeDir, tar.TypeSymlink, tar.TypeLink:
		default:
			continue
		}
		header.Name = path.Join(parent, header.Name)
		if header.Typeflag == tar.TypeDir {
			header.Name += "/"
		}
		if header.Typeflag == tar.TypeLink {
			header.Linkname = path.Join(parent, header.Linkname)
		}
		if problem = tw.WriteHeader(header); problem == nil {
			_, problem = io.Copy(tw, tr)
		}
	}
	if problem == nil {
		_, _ = io.Copy(io.Discard, pipe)
	}
	pipe.CloseWithError(errors.New("done"))
	// A docker cp that failed explains more than the archive it cut short,
	// unless it only failed because this stopped reading.
	if err := <-copied; err != nil && (problem == nil || errors.Is(problem, err)) {
		if strings.Contains(err.Error(), "ould not find the file") || strings.Contains(err.Error(), "o such file") {
			return fmt.Errorf("the step passed, but its output '%s' wasn't in /workspace", output)
		}
		return fmt.Errorf("couldn't read the output '%s': %w", output, err)
	}
	return problem
}

// withoutURL drops the address from an HTTP error: it's a presigned link.
func withoutURL(err error) error {
	for {
		inner := errors.Unwrap(err)
		if inner == nil {
			return err
		}
		if !strings.Contains(err.Error(), "://") {
			return err
		}
		err = inner
	}
}

func firstText(text, fallback string) string {
	if text != "" {
		return text
	}
	return fallback
}

// tail keeps the end of what's written to it.
type tail struct {
	limit int
	data  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.data = append(t.data, p...)
	if len(t.data) > 2*t.limit {
		t.data = append([]byte{}, t.data[len(t.data)-t.limit:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	if len(t.data) > t.limit {
		return string(t.data[len(t.data)-t.limit:])
	}
	return string(t.data)
}
