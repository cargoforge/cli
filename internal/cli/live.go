package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/term"

	"github.com/cargoforge/cli/internal/api"
)

// The live view (flag cli_live_progress): while a deploy runs, a block on
// the terminal with a line per image it builds and a line per service it
// starts, redrawn in place the way `docker compose up` draws its own:
//
//	[+] Built 1/1                                 41s
//	 ✔ Image   web       Built
//	[+] Deploying 1/2                             12s
//	 ✔ Service db        Started
//	 ⠹ Service web       Health check
//
// Each line says the step CargoForge is on: waiting for a server, building,
// starting the service's VM, its health check, then a green tick, or a red
// cross naming what failed. It's drawn on stderr, only at a terminal, and
// never with --json: piped output, CI logs and JSON stay exactly as they
// were. When stdout isn't the terminal (`up > log.txt`), the plain state
// lines still go to stdout, as before. NO_COLOR draws it without colors.
//
// The control plane says what each job is doing (GET .../jobs), not each
// service on its own, so the services of one deploy move through its steps
// together; once it has settled, the service that failed is the one the
// deployment's error names (or the run timeline's failing step).
//
// On when the account has the flag; CARGOFORGE_PROGRESS=live turns it on
// without the flag and CARGOFORGE_PROGRESS=plain off whatever the flag says.

const liveFlag = "cli_live_progress"

// The private network's gateway, which the control plane adds to every
// version (backend app/services/private_network.py): ours, not a service of
// theirs.
const gatewayService = "cargoforge-wg"

var liveFrames = []rune("⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏")

// liveScreen is the terminal the live view draws on.
type liveScreen struct {
	w     io.Writer
	width func() int
	color bool
	// tick redraws the spinners this often; 0 (tests) draws only when
	// something changes.
	tick time.Duration
	// plainToo: stdout isn't this terminal, so the plain state lines still
	// go to it.
	plainToo bool
}

// newLiveScreen is stderr when it's a terminal that can draw the view, or nil.
func newLiveScreen() *liveScreen {
	fd := int(os.Stderr.Fd())
	if os.Getenv("CARGOFORGE_NO_PROGRESS") != "" || os.Getenv("TERM") == "dumb" || !term.IsTerminal(fd) {
		return nil
	}
	if !enableVT(os.Stderr) {
		return nil
	}
	return &liveScreen{
		w: os.Stderr,
		width: func() int {
			if w, _, err := term.GetSize(fd); err == nil && w > 0 {
				return w
			}
			return 80
		},
		color:    os.Getenv("NO_COLOR") == "",
		tick:     100 * time.Millisecond,
		plainToo: !term.IsTerminal(int(os.Stdout.Fd())),
	}
}

// liveHint is what `up` already knows from the compose file: the services,
// and the ones it builds. Without it, the view reads them from the
// deployment.
type liveHint struct {
	builds, services []string
}

// liveOn says whether to draw the live view for this wait.
func (a *App) liveOn(ctx context.Context, client *api.Client) bool {
	if a.screen == nil || a.json || a.noProgress {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CARGOFORGE_PROGRESS"))) {
	case "live":
		return true
	case "plain":
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var flags struct {
		Flags map[string]bool `json:"flags"`
	}
	return client.Get(ctx, "/feature-flags", &flags) == nil && flags.Flags[liveFlag]
}

// deploymentJob is one of GET /projects/{id}/deployments/{id}/jobs, newest
// first.
type deploymentJob struct {
	ID                string `json:"id"`
	JobType           string `json:"job_type"`
	Status            string `json:"status"`
	WaitingForUnlock  bool   `json:"waiting_for_unlock"`
	WaitingForRestore bool   `json:"waiting_for_restore"`
}

// waitLive is waitDeployment with the live view.
func (a *App) waitLive(ctx context.Context, client *api.Client, project *api.Project, deploymentID string) (api.Deployment, bool, error) {
	base := "/projects/" + api.Escape(project.ID) + "/deployments/" + api.Escape(deploymentID)
	var builds, services []string
	if a.liveHint != nil {
		builds, services = a.liveHint.builds, a.liveHint.services
	}
	v := newLiveView(a.screen, builds, services)
	// The one-line progress ("Waiting for CargoForge") would draw over the
	// block.
	quiet := a.noProgress
	a.noProgress = true
	defer func() { a.noProgress = quiet }()
	v.begin()
	defer v.end()
	a.liveShown = !a.screen.plainToo

	deadline := time.Now().Add(upWaitLimit)
	last := ""
	var d api.Deployment
	for {
		if err := client.Get(ctx, base, &d); err != nil {
			return d, false, err
		}
		if services == nil {
			if services = specServices(ctx, client, base); services != nil {
				v.setServices(services)
			}
		}
		var jobs []deploymentJob
		if err := client.Get(ctx, base+"/jobs?limit=10", &jobs); err != nil {
			jobs = nil // an older API: the deployment's own state is enough
		}
		if a.screen.plainToo {
			if state := describe(d); state != last {
				a.printf("  %s\n", state)
				last = state
			}
		}
		if d.Settled() {
			v.settle(d, jobs, failingServices(ctx, client, project, d, jobs, v.names()))
			return d, true, nil
		}
		v.update(d, jobs)
		if time.Now().After(deadline) {
			return d, false, nil
		}
		if err := a.Sleep(ctx, a.PollInterval); err != nil {
			return d, false, err
		}
	}
}

// specServices is the names of the deployment's services, from the spec the
// control plane runs; nil until it has one (a build's comes after the build).
func specServices(ctx context.Context, client *api.Client, base string) []string {
	var compose struct {
		Spec *struct {
			Services []struct {
				Name string `json:"name"`
			} `json:"services"`
		} `json:"processed_spec"`
	}
	if client.Get(ctx, base+"/compose", &compose) != nil || compose.Spec == nil {
		return nil
	}
	names := []string{}
	for _, s := range compose.Spec.Services {
		if s.Name != "" && s.Name != gatewayService {
			names = append(names, s.Name)
		}
	}
	sort.Strings(names)
	return names
}

// failingServices is the services a settled, failed or degraded deployment
// failed on, with what to say for each: the ones its error names, or else
// the run timeline's failing step. Empty when neither says.
func failingServices(ctx context.Context, client *api.Client, project *api.Project, d api.Deployment, jobs []deploymentJob, names []string) map[string]string {
	if d.ActualState != "failed" && d.ActualState != "degraded" && d.Status != "failed" {
		return nil
	}
	if named := namedIn(d.Problem(), names); len(named) > 0 {
		return named
	}
	job := latestFailed(jobs)
	if job == nil {
		return nil
	}
	var t struct {
		Steps []struct {
			Name    string  `json:"name"`
			Service *string `json:"service"`
			Failing bool    `json:"failing"`
		} `json:"steps"`
	}
	path := "/projects/" + api.Escape(project.ID) + "/timeline?job_id=" + api.Escape(job.ID)
	if client.Get(ctx, path, &t) != nil { // the run_timeline flag is off
		return nil
	}
	out := map[string]string{}
	for _, s := range t.Steps {
		if s.Failing && s.Service != nil && *s.Service != "" {
			out[*s.Service] = "Failed: " + s.Name
		}
	}
	return out
}

func latestFailed(jobs []deploymentJob) *deploymentJob {
	for i := range jobs {
		if jobs[i].Status == "failed" {
			return &jobs[i]
		}
	}
	return nil
}

// namedIn is the services text names: 'web', "web", or web: at the start of
// a sentence or a clause, the ways the control plane and the worker name one.
func namedIn(text string, names []string) map[string]string {
	out := map[string]string{}
	if text == "" {
		return out
	}
	for _, name := range names {
		if strings.Contains(text, "'"+name+"'") || strings.Contains(text, `"`+name+`"`) {
			out[name] = ""
			continue
		}
		for i := 0; ; {
			j := strings.Index(text[i:], name+":")
			if j < 0 {
				break
			}
			at := i + j
			if at == 0 || strings.ContainsRune(" (\n", rune(text[at-1])) {
				out[name] = ""
				break
			}
			i = at + 1
		}
	}
	return out
}

// --- the view ------------------------------------------------------------------

type rowState int

const (
	rowWaiting rowState = iota // not started yet
	rowWorking                 // on it: a spinner
	rowDone                    // a green tick
	rowFailed                  // a red cross
	rowWarn                    // a yellow mark: up, but not every service is healthy
	rowIdle                    // won't happen in this deploy
)

type liveRow struct {
	kind, name string
	state      rowState
	text       string
}

type liveView struct {
	screen *liveScreen

	mu       sync.Mutex
	builds   []*liveRow
	services []*liveRow
	// What the deployment as a whole is on, for the header when there are
	// no service lines yet.
	note string
	// verb is the deploy header's word once it has settled.
	verb  string
	start time.Time
	// When the build ended and the deploy settled, for the headers' times.
	built, settled time.Time
	buildFailed    bool
	frame          int
	drawn          int // lines on screen
	stop           chan struct{}
	done           sync.WaitGroup
}

func newLiveView(s *liveScreen, builds, services []string) *liveView {
	v := &liveView{screen: s, start: time.Now(), stop: make(chan struct{})}
	for _, name := range uniqueSorted(builds) {
		v.builds = append(v.builds, &liveRow{kind: "Image", name: name, text: "Waiting"})
	}
	v.setServicesLocked(services)
	return v
}

func uniqueSorted(names []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, n := range names {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func (v *liveView) setServices(names []string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.setServicesLocked(names)
	v.draw()
}

func (v *liveView) setServicesLocked(names []string) {
	v.services = nil
	for _, name := range uniqueSorted(names) {
		if name == gatewayService {
			continue
		}
		v.services = append(v.services, &liveRow{kind: "Service", name: name, text: "Waiting"})
	}
}

func (v *liveView) names() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []string
	for _, r := range v.builds {
		out = append(out, r.name)
	}
	for _, r := range v.services {
		out = append(out, r.name)
	}
	return uniqueSorted(out)
}

// begin draws the first frame and starts the spinners.
func (v *liveView) begin() {
	v.mu.Lock()
	if v.screen.color {
		fmt.Fprint(v.screen.w, "\x1b[?25l") // hide the cursor while it redraws
	}
	v.draw()
	v.mu.Unlock()
	if v.screen.tick <= 0 {
		return
	}
	v.done.Add(1)
	go func() {
		defer v.done.Done()
		t := time.NewTicker(v.screen.tick)
		defer t.Stop()
		for {
			select {
			case <-v.stop:
				return
			case <-t.C:
				v.mu.Lock()
				v.frame++
				v.draw()
				v.mu.Unlock()
			}
		}
	}()
}

// end stops the spinners and leaves the last frame on screen.
func (v *liveView) end() {
	close(v.stop)
	v.done.Wait()
	v.mu.Lock()
	defer v.mu.Unlock()
	v.draw()
	if v.screen.color {
		fmt.Fprint(v.screen.w, "\x1b[?25h")
	}
}

// update sets each line from where the deployment and its jobs are.
func (v *liveView) update(d api.Deployment, jobs []deploymentJob) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if jobs == nil {
		// No job list (an older API): what the deployment says it's on.
		text := upperFirst(describe(d))
		for _, r := range append(append([]*liveRow{}, v.builds...), v.services...) {
			r.state, r.text = rowWorking, text
		}
		v.note = text
		v.draw()
		return
	}
	build, deploy := phaseJobs(jobs)
	buildState, buildText := buildPhase(build)
	if buildState == rowDone && v.built.IsZero() {
		v.built = time.Now()
	}
	for _, r := range v.builds {
		r.state, r.text = buildState, buildText
	}
	state, text := deployPhase(d, build, deploy)
	for _, r := range v.services {
		r.state, r.text = state, text
	}
	v.note = text
	v.draw()
}

// settle draws how the deploy ended. failing names the services it failed
// on, with what to say for each ("" for the usual words).
func (v *liveView) settle(d api.Deployment, jobs []deploymentJob, failing map[string]string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.settled = time.Now()
	build, _ := phaseJobs(jobs)
	buildFailed := build != nil && build.Status == "failed"
	if !buildFailed && v.built.IsZero() {
		v.built = v.settled
	}
	v.buildFailed = buildFailed
	mark := func(rows []*liveRow, onFailing, onOthers rowState, failText, otherText string) {
		someNamed := false
		for _, r := range rows {
			if _, ok := failing[r.name]; ok {
				someNamed = true
			}
		}
		for _, r := range rows {
			why, named := failing[r.name]
			switch {
			case named:
				r.state, r.text = onFailing, failText
				if why != "" {
					r.text = why
				}
			case someNamed:
				r.state, r.text = onOthers, otherText
			default:
				r.state, r.text = onFailing, failText
			}
		}
	}
	switch {
	case buildFailed:
		mark(v.builds, rowFailed, rowDone, "Failed", "Built")
		for _, r := range v.services {
			r.state, r.text = rowIdle, "Not started"
		}
		v.verb = "Not deployed"
	case d.ActualState == "running":
		v.setAll(rowDone, "Built", "Started")
		v.verb = "Deployed"
	case d.ActualState == "degraded":
		v.setAll(rowDone, "Built", "Started")
		if len(failing) == 0 {
			for _, r := range v.services {
				r.state, r.text = rowWarn, "Not all healthy"
			}
		} else {
			mark(v.services, rowFailed, rowDone, "Unhealthy", "Started")
		}
		v.verb = "Deployed, not all healthy"
	case d.ActualState == "stopped" || d.ActualState == "paused":
		v.setAll(rowDone, "Built", "")
		for _, r := range v.services {
			r.state, r.text = rowIdle, upperFirst(d.ActualState)
		}
		v.verb = upperFirst(d.ActualState)
	default: // failed
		v.setAll(rowDone, "Built", "")
		mark(v.services, rowFailed, rowIdle, "Failed", "Not running")
		v.verb = "Deploy failed"
	}
	v.draw()
}

func (v *liveView) setAll(state rowState, buildText, serviceText string) {
	for _, r := range v.builds {
		r.state, r.text = state, buildText
	}
	if serviceText == "" {
		return
	}
	for _, r := range v.services {
		r.state, r.text = state, serviceText
	}
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// phaseJobs is the newest build job and the newest job that starts the
// version (deploy, start, restart, resume).
func phaseJobs(jobs []deploymentJob) (build, deploy *deploymentJob) {
	for i := range jobs {
		j := &jobs[i]
		switch j.JobType {
		case "build":
			if build == nil {
				build = j
			}
		case "deploy", "start", "restart", "resume":
			if deploy == nil {
				deploy = j
			}
		}
	}
	return build, deploy
}

func buildPhase(job *deploymentJob) (rowState, string) {
	if job == nil {
		return rowWaiting, "Waiting"
	}
	switch job.Status {
	case "queued":
		return rowWaiting, "Waiting for a builder"
	case "assigned", "acknowledged":
		return rowWorking, "Preparing"
	case "running":
		return rowWorking, "Building"
	case "succeeded":
		return rowDone, "Built"
	case "failed":
		return rowFailed, "Failed"
	}
	return rowWorking, upperFirst(job.Status)
}

// deployPhase is the step a deploy's services are on, before it settles.
func deployPhase(d api.Deployment, build, deploy *deploymentJob) (rowState, string) {
	switch {
	case d.DataLoad != nil && *d.DataLoad == "waiting":
		return rowWaiting, "Waiting for the data"
	case d.DataLoad != nil && *d.DataLoad == "loading":
		return rowWorking, "Loading data"
	case d.ScanGate != nil && d.ScanGate.State == "waiting" && (build == nil || build.Status == "succeeded"):
		return rowWorking, "Scanning images"
	}
	if deploy == nil {
		if build != nil && build.Status != "succeeded" {
			return rowWaiting, "Waiting for the build"
		}
		return rowWaiting, "Waiting"
	}
	switch deploy.Status {
	case "queued":
		switch {
		case deploy.WaitingForUnlock:
			return rowWaiting, "Waiting to be unlocked"
		case deploy.WaitingForRestore:
			return rowWaiting, "Waiting for the data"
		}
		return rowWaiting, "Waiting for a server"
	case "assigned", "acknowledged":
		return rowWorking, "Preparing"
	case "running":
		return rowWorking, "Starting VM"
	case "succeeded":
		return rowWorking, "Health check"
	case "failed":
		return rowWorking, "Trying again"
	}
	return rowWorking, upperFirst(deploy.Status)
}

// --- drawing -------------------------------------------------------------------

const (
	ansiGreen  = "\x1b[32m"
	ansiRed    = "\x1b[31m"
	ansiYellow = "\x1b[33m"
	ansiBlue   = "\x1b[34m"
	ansiDim    = "\x1b[2m"
	ansiReset  = "\x1b[0m"
)

// draw redraws the block over the last one. The caller holds mu.
func (v *liveView) draw() {
	lines := v.lines()
	var b strings.Builder
	if v.drawn > 0 {
		fmt.Fprintf(&b, "\r\x1b[%dA", v.drawn)
	}
	for _, line := range lines {
		b.WriteString("\r\x1b[2K")
		b.WriteString(line)
		b.WriteString("\n")
	}
	for i := len(lines); i < v.drawn; i++ { // never fewer lines, but just in case
		b.WriteString("\r\x1b[2K\n")
	}
	v.drawn = max(len(lines), v.drawn)
	_, _ = io.WriteString(v.screen.w, b.String())
}

// lines is the block, each line short of the terminal's last column (or
// some terminals wrap it and the redraw goes wrong).
func (v *liveView) lines() []string {
	width := v.screen.width() - 1
	nameWidth := 0
	for _, r := range append(append([]*liveRow{}, v.builds...), v.services...) {
		nameWidth = max(nameWidth, utf8.RuneCountInString(r.name))
	}
	nameWidth = min(nameWidth, max(width/2, 8))
	var out []string
	if len(v.builds) > 0 {
		end := v.built
		verb := "Building"
		switch {
		case v.buildFailed:
			verb = "Build failed"
		case !end.IsZero():
			verb = "Built"
		}
		out = append(out, v.header(verb, v.builds, v.start, end, width))
		for _, r := range v.builds {
			out = append(out, v.row(r, nameWidth, width))
		}
	}
	since := v.start
	if len(v.builds) > 0 && !v.built.IsZero() {
		since = v.built
	}
	verb := "Deploying"
	if !v.settled.IsZero() {
		verb = v.verb
	}
	if len(v.builds) > 0 && v.built.IsZero() && v.settled.IsZero() {
		verb = "Waiting to deploy"
		since = time.Time{}
	}
	out = append(out, v.header(verb, v.services, since, v.settled, width))
	for _, r := range v.services {
		out = append(out, v.row(r, nameWidth, width))
	}
	if len(v.services) == 0 && v.settled.IsZero() && v.note != "" && v.note != "Waiting" {
		out = append(out, v.paint(ansiDim, clipLine("    "+v.note, width)))
	}
	return out
}

func (v *liveView) header(verb string, rows []*liveRow, since, until time.Time, width int) string {
	text := "[+] " + verb
	if len(rows) > 0 {
		done := 0
		for _, r := range rows {
			if r.state == rowDone {
				done++
			}
		}
		text += fmt.Sprintf(" %d/%d", done, len(rows))
	}
	took := ""
	if !since.IsZero() {
		if until.IsZero() {
			until = time.Now()
		}
		took = elapsed(until.Sub(since))
	}
	pad := 1
	if took != "" {
		// Right-aligned like compose's, up to a block about 60 wide.
		pad = max(min(width, 60)-utf8.RuneCountInString(text)-len(took), 1)
	}
	if utf8.RuneCountInString(text)+pad+len(took) > width {
		return clipLine(text, width)
	}
	if took == "" {
		return text
	}
	return text + strings.Repeat(" ", pad) + v.paint(ansiDim, took)
}

func (v *liveView) row(r *liveRow, nameWidth, width int) string {
	sym, symColor, textColor := v.symbol(r.state)
	name := r.name
	if utf8.RuneCountInString(name) > nameWidth {
		name = string([]rune(name)[:max(nameWidth-1, 1)]) + "…"
	}
	lead := fmt.Sprintf(" %c %-7s %s", sym, r.kind, name) + strings.Repeat(" ", nameWidth-utf8.RuneCountInString(name)) + "  "
	room := width - utf8.RuneCountInString(lead)
	if room <= 0 {
		return clipLine(lead, width)
	}
	text := clipLine(r.text, room)
	return " " + v.paint(symColor, string(sym)) + lead[1+utf8.RuneLen(sym):] + v.paint(textColor, text)
}

func (v *liveView) symbol(s rowState) (rune, string, string) {
	switch s {
	case rowWorking:
		return liveFrames[v.frame%len(liveFrames)], ansiBlue, ""
	case rowDone:
		return '✔', ansiGreen, ansiGreen
	case rowFailed:
		return '✘', ansiRed, ansiRed
	case rowWarn:
		return '!', ansiYellow, ansiYellow
	case rowIdle:
		return '-', ansiDim, ansiDim
	}
	return '⠿', ansiDim, ansiDim
}

func (v *liveView) paint(color, s string) string {
	if !v.screen.color || color == "" || s == "" {
		return s
	}
	return color + s + ansiReset
}

func clipLine(s string, n int) string {
	if n <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
