package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/archive"
	"github.com/cargoforge/cli/internal/compose"
)

// How long `up` waits for a deployment to settle before giving up waiting
// (the deployment carries on; `cargoforge status` shows it).
var upWaitLimit = 20 * time.Minute

func newKey(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

func (a *App) up(ctx context.Context, args []string) error {
	fs := a.flags("up [-f compose.yml | --template KEY] [--project NAME] [--region ID] [--stateless] [--ttl 30m] [--detach] [--yes] [--json]", "up")
	var file compose.Files
	fs.Var(&file, "f", "the compose `file` (default: compose.yaml or docker-compose.yml here); again for one that goes on top of it")
	projectName := projectFlag(fs, "project name or id (default: the one this folder is linked to)")
	detach := fs.Bool("detach", false, "don't wait for the deployment to finish")
	yes := fs.Bool("yes", false, "create the project without asking, if this folder has none")
	region := fs.String("region", "", "when this creates the project: the region to run in (see `cargoforge regions`)")
	stateless := fs.Bool("stateless", false, "when this creates the project: make it stateless (no volumes, nothing kept, free while asleep)")
	ttlFlag := fs.String("ttl", "", "deploy to a sandbox that deletes itself this long from now, like 30m (up to 1h); again extends it")
	template := fs.String("template", "", "make a new project from a template, like wordpress, instead of a compose file (see `cargoforge templates`)")
	a.jsonFlag(fs, "print the project, the deployment and its addresses as JSON (progress goes to stderr)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ttl := 0
	if *ttlFlag != "" {
		var err error
		if ttl, err = parseTTL(*ttlFlag); err != nil {
			return fmt.Errorf("--ttl: %w", err)
		}
	}
	if *stateless && ttl > 0 {
		return errors.New("--stateless can't be combined with --ttl yet")
	}
	if *region != "" && ttl > 0 {
		return errors.New("--region can't be combined with --ttl: a sandbox runs wherever there's room")
	}
	client, err := a.client()
	if err != nil {
		return err
	}
	if *template != "" {
		if len(file) > 0 {
			return errors.New("--template can't be combined with -f: the template is the compose file")
		}
		return a.upTemplate(ctx, client, templateUp{
			template: *template, name: *projectName, region: *region, ttl: ttl, stateless: *stateless, detach: *detach,
		})
	}

	parsed, err := a.composeFiles(ctx, client, file)
	if err != nil {
		return err
	}

	var project *api.Project
	if ttl > 0 {
		project, err = a.sandboxForUp(ctx, client, *projectName, projectDir(a.Dir, file), ttl)
	} else {
		project, err = a.projectForUp(ctx, client, *projectName, projectDir(a.Dir, file), *region, *stateless, *yes)
	}
	if err != nil {
		return err
	}
	files, err := parsed.ReadReferenced()
	if err != nil {
		return err
	}

	var deployment api.Deployment
	if len(parsed.Builds) == 0 {
		if err := a.deployImages(ctx, client, project, parsed, files, &deployment); err != nil {
			return err
		}
	} else {
		if err := a.deployBuild(ctx, client, project, parsed, "", &deployment); err != nil {
			return err
		}
	}
	a.printf("Deploying %s (version %d).\n", project.Name, deployment.Version)
	if a.json {
		return a.deployJSON(ctx, client, project, deployment, *detach, &deployResult{})
	}
	if *detach {
		a.printf("Follow it with `cargoforge status` or `cargoforge logs -f`.\n")
		a.sandboxHint(project)
		return nil
	}
	a.liveHint = &liveHint{services: parsed.Services}
	for _, b := range parsed.Builds {
		a.liveHint.builds = append(a.liveHint.builds, b.Service)
	}
	err = a.waitAndReport(ctx, client, project, deployment.ID)
	a.sandboxHint(project)
	return err
}

// composeFiles is the folder's compose file, or the -f ones: several are one
// deploy, each on top of the ones before it (compose/several.go).
func (a *App) composeFiles(ctx context.Context, client *api.Client, names []string) (*compose.File, error) {
	if len(names) > 1 {
		if err := requireFlag(ctx, client, "compose_file_overrides", "giving -f more than once"); err != nil {
			return nil, err
		}
	}
	paths, err := compose.FindAll(a.Dir, names)
	if err != nil {
		return nil, err
	}
	return compose.ParseAll(paths)
}

// projectDir is the folder a new project is named after: the (first)
// compose file's.
func projectDir(dir string, names []string) string {
	first := ""
	if len(names) > 0 {
		first = names[0]
	}
	p, err := compose.Find(dir, first)
	if err != nil {
		return dir
	}
	return filepath.Dir(p)
}

// sandboxHint is what to do next with a sandbox `up --ttl` deployed.
func (a *App) sandboxHint(project *api.Project) {
	if project.ExpiresAt != nil {
		a.printf("Sandbox: `cargoforge exec SERVICE CMD...` runs a command, `cargoforge extend 30m` adds time, `cargoforge end` deletes it now.\n")
	}
}

// projectForUp is the project to deploy to; with none linked, it offers to
// create one named after the folder and links it. region is only used when
// it creates the project: a region is chosen at creation.
func (a *App) projectForUp(ctx context.Context, client *api.Client, flagValue, dir, region string, stateless, yes bool) (*api.Project, error) {
	if region != "" {
		if err := checkRegion(ctx, client, region); err != nil {
			return nil, err
		}
	}
	if flagValue != "" || os.Getenv("CARGOFORGE_PROJECT") != "" {
		project, err := a.resolveProject(ctx, client, flagValue)
		if err != nil {
			return nil, err
		}
		if err := statelessMatches(project, stateless); err != nil {
			return nil, err
		}
		return project, regionMatches(project, region)
	}
	link, err := readLink(a.Dir)
	if err != nil {
		return nil, err
	}
	if link != nil {
		// The linked project, even while the folder has a sandbox: that
		// takes `up --ttl`.
		project, err := a.linkedProject(ctx, client)
		if err != nil {
			return nil, err
		}
		if err := statelessMatches(project, stateless); err != nil {
			return nil, err
		}
		return project, regionMatches(project, region)
	}
	name := defaultProjectName(dir)
	existing, err := findProject(ctx, client, name)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if err := regionMatches(existing, region); err != nil {
			return nil, err
		}
		if err := statelessMatches(existing, stateless); err != nil {
			return nil, err
		}
		if !yes && !a.confirm(fmt.Sprintf("Deploy to your existing project %q?", existing.Name)) {
			return nil, errors.New("not deployed: pick a project with --project, or `cargoforge link`")
		}
		if err := writeLink(a.Dir, projectLink{ProjectID: existing.ID, Name: existing.Name}); err != nil {
			return nil, err
		}
		return existing, nil
	}
	if !yes && !a.confirm(fmt.Sprintf("This folder isn't linked to a project. Create %q?", name)) {
		return nil, errors.New("not deployed: run with --yes to create the project, or `cargoforge link NAME`")
	}
	project, err := createProject(ctx, client, name, region, stateless)
	if err != nil {
		return nil, err
	}
	if err := writeLink(a.Dir, projectLink{ProjectID: project.ID, Name: project.Name}); err != nil {
		return nil, err
	}
	a.printf("Created project %s and linked this folder to it.\n", project.Name)
	return project, nil
}

func (a *App) deployImages(ctx context.Context, client *api.Client, project *api.Project, parsed *compose.File, files map[string]string, out *api.Deployment) error {
	body := map[string]any{"compose_yaml": parsed.Text}
	if len(parsed.Referenced) > 0 {
		body["files"] = files
	}
	base := "/projects/" + api.Escape(project.ID) + "/deployments"
	var check api.Validation
	if err := client.Post(ctx, base+"/validate", body, &check); err != nil {
		return err
	}
	for _, notice := range check.Notices {
		a.printf("Note: %s\n", notice)
		a.notices = append(a.notices, notice)
	}
	if check.Changes != nil {
		for _, warning := range check.Changes.VolumeWarnings {
			a.printf("Warning: %s\n", warning)
			a.notices = append(a.notices, "Warning: "+warning)
		}
	}
	if !check.Valid {
		return errors.New(strings.Join(check.Errors, "\n"))
	}
	return client.Do(ctx, http.MethodPost, base, body, out, map[string]string{"Idempotency-Key": newKey("cli-up-")})
}

// buildRoot is the folder uploaded for a build: the compose file's folder,
// or the closest folder above it that holds every build context too.
func buildRoot(parsed *compose.File) (string, []archive.Context, error) {
	root, err := filepath.Abs(parsed.Dir())
	if err != nil {
		return "", nil, err
	}
	var contexts []archive.Context
	for _, b := range parsed.Builds {
		dir := filepath.Clean(filepath.Join(parsed.Dir(), filepath.FromSlash(b.Context)))
		dir, err = filepath.Abs(dir)
		if err != nil {
			return "", nil, err
		}
		dockerfile := filepath.Join(dir, filepath.FromSlash(b.Dockerfile))
		contexts = append(contexts, archive.Context{Dir: dir, Dockerfile: dockerfile})
		for !archive.Within(root, dir) || !archive.Within(root, dockerfile) {
			parent := filepath.Dir(root)
			if parent == root {
				return "", nil, fmt.Errorf("service %q's build context %s can't be uploaded", b.Service, b.Context)
			}
			root = parent
		}
	}
	home, _ := os.UserHomeDir()
	if root == filepath.Dir(root) || (home != "" && root == home) {
		return "", nil, fmt.Errorf("a build context reaches up to %s; keep build contexts inside the project folder", root)
	}
	return root, contexts, nil
}

// deployBuild uploads what the build needs and starts it. dataUploadID is
// the data to put in the volumes first (`move`), if any.
func (a *App) deployBuild(ctx context.Context, client *api.Client, project *api.Project, parsed *compose.File, dataUploadID string, out *api.Deployment) error {
	root, contexts, err := buildRoot(parsed)
	if err != nil {
		return err
	}
	composeAbs, _ := filepath.Abs(parsed.Path)
	extra := []string{composeAbs}
	var made []archive.Made
	if parsed.Generated {
		extra = nil
		made = append(made, archive.Made{Path: composeAbs, Text: parsed.Text})
	}
	for _, ref := range parsed.Referenced {
		extra = append(extra, filepath.Join(filepath.Dir(composeAbs), filepath.FromSlash(ref.Path)))
	}
	names := make([]string, 0, len(parsed.Builds))
	for _, b := range parsed.Builds {
		names = append(names, b.Service)
	}
	a.printf("Packing the build context for %s...\n", strings.Join(names, ", "))
	done := a.waiting("Packing")
	packed, err := archive.Pack(root, contexts, extra, made...)
	done()
	if err != nil {
		return err
	}
	defer os.Remove(packed.Path)

	base := "/projects/" + api.Escape(project.ID) + "/deployments"
	var upload api.BuildUpload
	if err := client.Post(ctx, base+"/uploads", nil, &upload); err != nil {
		return err
	}
	if upload.MaxBytes > 0 && packed.Size > upload.MaxBytes {
		return fmt.Errorf("the build context is %s; the limit is %s. Add what the build doesn't need to .dockerignore",
			humanBytes(packed.Size), humanBytes(upload.MaxBytes))
	}
	a.printf("Uploading %d files (%s)...\n", packed.Files, humanBytes(packed.Size))
	if err := a.putFile(ctx, upload.UploadURL, packed.Path, packed.Size); err != nil {
		return err
	}
	composeRel, err := filepath.Rel(root, composeAbs)
	if err != nil {
		return err
	}
	body := map[string]string{"compose_path": filepath.ToSlash(composeRel), "context_sha256": packed.SHA256}
	if dataUploadID != "" {
		body["data_upload_id"] = dataUploadID
	}
	return client.Post(ctx, base+"/uploads/"+api.Escape(upload.UploadID)+"/build", body, out)
}

func (a *App) putFile(ctx context.Context, url, path string, size int64) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	body := &countedReader{r: f}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, body)
	if err != nil {
		return err
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "application/gzip")
	defer a.waitingFor(func() string { return body.label("Uploading", size) })()
	resp, err := (&http.Client{Timeout: 30 * time.Minute, Transport: api.Transport}).Do(req)
	if err != nil {
		return fmt.Errorf("uploading the build context failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("uploading the build context failed: %s", resp.Status)
	}
	return nil
}

// waitAndReport follows the deployment until it settles, then shows its
// addresses (or what went wrong).
func (a *App) waitAndReport(ctx context.Context, client *api.Client, project *api.Project, deploymentID string) error {
	d, settled, err := a.waitDeployment(ctx, client, project, deploymentID)
	if err != nil {
		return err
	}
	if !settled {
		a.printf("Still not settled after %s; it carries on. Check with `cargoforge status`.\n", upWaitLimit)
		return &exitCodeError{code: exitTimeout}
	}
	switch d.ActualState {
	case "running":
		if !a.liveShown {
			a.printf("Deployed.\n") // the live view's last line says so
		}
		a.printImagePathNotices(d)
		return a.printEndpoints(ctx, client, project)
	case "degraded":
		a.printf("Deployed, but not every service is healthy: %s\n", d.Problem())
		a.printImagePathNotices(d)
		_ = a.printEndpoints(ctx, client, project)
		return failedf("see `cargoforge logs SERVICE` for what went wrong")
	default:
		return failedf("%s\nSee `cargoforge logs` for more", deployProblem(d))
	}
}

func deployProblem(d api.Deployment) string {
	if problem := d.Problem(); problem != "" {
		return problem
	}
	return "the deployment ended up " + d.ActualState
}

// waitDeployment follows the deployment until it settles or upWaitLimit
// passes (settled false: it carries on), saying each new state.
func (a *App) waitDeployment(ctx context.Context, client *api.Client, project *api.Project, deploymentID string) (api.Deployment, bool, error) {
	if a.liveOn(ctx, client) {
		return a.waitLive(ctx, client, project, deploymentID)
	}
	path := "/projects/" + api.Escape(project.ID) + "/deployments/" + api.Escape(deploymentID)
	deadline := time.Now().Add(upWaitLimit)
	last := ""
	done := a.waiting("Deploying " + project.Name)
	defer done()
	var d api.Deployment
	for {
		if err := client.Get(ctx, path, &d); err != nil {
			return d, false, err
		}
		state := describe(d)
		if state != last {
			a.printf("  %s\n", state)
			last = state
		}
		if d.Settled() {
			return d, true, nil
		}
		if time.Now().After(deadline) {
			return d, false, nil
		}
		if err := a.Sleep(ctx, a.PollInterval); err != nil {
			return d, false, err
		}
	}
}

// deployResult is what up, fork, promote, redeploy and rollback print with
// --json.
type deployResult struct {
	Project    *api.Project    `json:"project"`
	Deployment *api.Deployment `json:"deployment"`
	// Settled: the deployment finished starting (or failed). False with
	// --detach, or when the CLI stopped waiting (exit code 6).
	Settled   bool           `json:"settled"`
	Endpoints []jsonEndpoint `json:"endpoints"`
	// Notices are the validation's notes and warnings, and paths an image
	// keeps data in that no volume covers.
	Notices []string `json:"notices"`
	// Which command's extras: fork's source, promote's, redeploy's changes,
	// rollback's target.
	ForkedFrom   *api.Project           `json:"forked_from,omitempty"`
	PromotedFrom *promotedFrom          `json:"promoted_from,omitempty"`
	RedeployOf   *int                   `json:"redeploy_of_version,omitempty"`
	Images       map[string]imageChange `json:"image_changes,omitempty"`
	RollbackTo   *int                   `json:"rolled_back_to_version,omitempty"`
	Error        *jsonError             `json:"cli_error,omitempty"`
}

type promotedFrom struct {
	Project *api.Project `json:"project"`
	Version int          `json:"version"`
}

type imageChange struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// deployJSON waits for the deployment (unless detach) and prints res: the
// --json ending of up, fork, promote, redeploy and rollback.
func (a *App) deployJSON(ctx context.Context, client *api.Client, project *api.Project, d api.Deployment, detach bool, res *deployResult) error {
	res.Project, res.Deployment = project, &d
	res.Notices = append(res.Notices, a.notices...)
	res.Endpoints = []jsonEndpoint{}
	if detach {
		return a.printJSON(res)
	}
	var outcome error
	settled, ok, err := a.waitDeployment(ctx, client, project, d.ID)
	res.Settled = ok
	if err != nil {
		return err
	}
	res.Deployment = &settled
	res.Notices = append(res.Notices, settled.ImagePathNotices...)
	switch {
	case !res.Settled:
		outcome = &codedError{code: exitTimeout,
			msg: fmt.Sprintf("still not settled after %s; it carries on (check with `cargoforge status`)", upWaitLimit)}
	case settled.ActualState == "running":
	case settled.ActualState == "degraded":
		outcome = failedf("deployed, but not every service is healthy: %s", settled.Problem())
	default:
		outcome = failedf("%s", deployProblem(settled))
	}
	if res.Settled && (settled.ActualState == "running" || settled.ActualState == "degraded") {
		var endpoints []api.Endpoint
		if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/endpoints", &endpoints); err != nil {
			return err
		}
		res.Endpoints = jsonEndpoints(endpoints)
	}
	return a.printResult(res, outcome, func(e *jsonError) { res.Error = e })
}

// printImagePathNotices says which image paths aren't kept (no volume
// covers them), once the deploy has settled.
func (a *App) printImagePathNotices(d api.Deployment) {
	for _, notice := range d.ImagePathNotices {
		a.printf("Note: %s\n", notice)
	}
	a.printBuildCache(d)
}

// printBuildCache says how many build steps came from the project's build
// cache (docs/build-cache.md), and why a service built without it.
func (a *App) printBuildCache(d api.Deployment) {
	c := d.BuildCache
	if c == nil || len(c.Services) == 0 {
		return
	}
	a.printf("Build cache: %d of %d steps reused.\n", c.CachedSteps, c.Steps)
	names := make([]string, 0, len(c.Services))
	for name := range c.Services {
		names = append(names, name)
	}
	sort.Strings(names)
	why := map[string]string{
		"busy":     "another build of this project was using the cache",
		"low_disk": "the server was short of disk",
	}
	for _, name := range names {
		s := c.Services[name]
		if reason, ok := why[s.Cache]; ok {
			a.printf("  %s built without the cache: %s.\n", name, reason)
		}
		for _, note := range s.Notes {
			if s.Cache == "busy" || s.Cache == "low_disk" {
				continue
			}
			a.printf("  %s: %s\n", name, note)
		}
	}
}

func describe(d api.Deployment) string {
	switch {
	case d.Status == "failed":
		return "failed"
	case d.DataLoad != nil && *d.DataLoad == "waiting":
		return "copying the data"
	case d.DataLoad != nil && *d.DataLoad == "loading":
		return "loading the data into its volumes"
	case d.ScanGate != nil && d.ScanGate.State == "waiting" && d.ActualState == "unknown":
		return "waiting for its images to be built and scanned for vulnerabilities"
	case d.ActualState == "unknown" || d.ActualState == "":
		return "waiting for its server (building first, if it builds)"
	default:
		return strings.ReplaceAll(d.ActualState, "_", " ")
	}
}

func (a *App) printEndpoints(ctx context.Context, client *api.Client, project *api.Project) error {
	var endpoints []api.Endpoint
	if err := client.Get(ctx, "/projects/"+api.Escape(project.ID)+"/endpoints", &endpoints); err != nil {
		return err
	}
	if len(endpoints) == 0 {
		a.printf("No published ports, so no public address (add ports: to a service).\n")
		return nil
	}
	for _, e := range endpoints {
		note := ""
		if e.Starting {
			note = " (starting)"
		}
		a.printf("  %-16s %s%s\n", e.ServiceName, e.URL(), note)
		for _, r := range e.Routes {
			match := r.Path
			for _, name := range slices.Sorted(maps.Keys(r.Headers)) {
				match += " " + name + ": " + r.Headers[name]
			}
			a.printf("  %-16s   %s goes to %s\n", "", match, r.To)
		}
	}
	return nil
}

func humanBytes(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.1f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}
