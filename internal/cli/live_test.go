package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cargoforge/cli/internal/api"
)

// term is what a terminal shows after the live view's escape codes: \r, a
// line cleared, the cursor moved up; colors and the cursor's own codes are
// dropped.
func termShows(raw string) []string {
	var lines []string
	row, col := 0, 0
	put := func(r rune) {
		for len(lines) <= row {
			lines = append(lines, "")
		}
		cells := []rune(lines[row])
		for len(cells) < col {
			cells = append(cells, ' ')
		}
		if col < len(cells) {
			cells[col] = r
		} else {
			cells = append(cells, r)
		}
		lines[row] = string(cells)
		col++
	}
	esc := regexp.MustCompile(`^\x1b\[(\??)(\d*)([A-Za-z])`)
	for i := 0; i < len(raw); {
		if m := esc.FindStringSubmatch(raw[i:]); m != nil {
			n, _ := strconv.Atoi(m[2])
			switch {
			case m[1] == "?":
			case m[3] == "A":
				row = max(row-max(n, 1), 0)
			case m[3] == "K":
				for len(lines) <= row {
					lines = append(lines, "")
				}
				lines[row] = ""
			}
			i += len(m[0])
			continue
		}
		r, size := []rune(raw[i:])[0], len(string([]rune(raw[i:])[0]))
		i += size
		switch r {
		case '\r':
			col = 0
		case '\n':
			row, col = row+1, 0
		default:
			put(r)
		}
	}
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// liveTerm is a terminal for the live view, in a buffer.
type liveTerm struct {
	bytes.Buffer
	color, plainToo bool
	width           int
}

func (lt *liveTerm) screen() *liveScreen {
	w := lt.width
	if w == 0 {
		w = 100
	}
	return &liveScreen{w: lt, width: func() int { return w }, color: lt.color, plainToo: lt.plainToo}
}

func liveRun(t *testing.T, lt *liveTerm, dir string, args ...string) *run {
	t.Helper()
	r := &run{}
	app := &App{
		Out: &r.out, Err: &r.err, In: strings.NewReader(""), Dir: dir,
		OpenBrowser:  func(string) error { return nil },
		Sleep:        func(context.Context, time.Duration) error { return nil },
		PollInterval: time.Millisecond,
		screen:       lt.screen(),
	}
	r.code = app.Run(context.Background(), args)
	return r
}

func (f *fakeAPI) liveFlag(on bool) {
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{liveFlag: on}})
}

// jobs answers the deployment's job list with each of lists in turn, the
// last one again once they run out.
func (f *fakeAPI) jobs(lists ...[]map[string]any) {
	i := 0
	f.on("GET /projects/"+projectID+"/deployments/"+deploymentID+"/jobs", func(w http.ResponseWriter, r *http.Request) {
		list := lists[min(i, len(lists)-1)]
		i++
		_ = json.NewEncoder(w).Encode(list)
	})
}

func job(kind, status string) map[string]any {
	return map[string]any{"id": "job-" + kind, "job_type": kind, "status": status}
}

func upWithBuild(t *testing.T, f *fakeAPI) string {
	t.Helper()
	dir := t.TempDir()
	linked(t, dir)
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    build: .\n    ports: ['80:80']\n  db:\n    image: postgres:17\n")
	writeFile(t, dir, "Dockerfile", "FROM scratch\n")
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/uploads", 201, map[string]any{
		"upload_id": "up-1", "upload_url": f.srv.URL + "/bucket/up-1", "max_bytes": 10 << 20,
	})
	f.on("PUT /bucket/up-1", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	f.json("POST /projects/"+projectID+"/deployments/uploads/up-1/build", 202, map[string]any{"id": deploymentID, "version": 4})
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{
		{"service_name": "web", "hostname": "web-1a2b.fastlayer.com", "container_port": 80, "protocol": "tcp", "ready": true},
	})
	return dir
}

func TestUpDrawsALineForEachImageAndServiceAndTicksThemOff(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_PROGRESS", "")
	f.liveFlag(true)
	dir := upWithBuild(t, f)
	f.deployment("unknown", "unknown", "unknown", "unknown", "running")
	f.jobs(
		[]map[string]any{job("build", "running")},
		[]map[string]any{job("deploy", "queued"), job("build", "succeeded")},
		[]map[string]any{job("deploy", "running"), job("build", "succeeded")},
		[]map[string]any{job("deploy", "succeeded"), job("build", "succeeded")},
	)
	lt := &liveTerm{}

	r := liveRun(t, lt, dir, "up")

	if r.code != 0 {
		t.Fatalf("exit %d: %s\n%s", r.code, r.err.String(), r.out.String())
	}
	shown := strings.Join(termShows(lt.String()), "\n")
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`(?m)^\[\+\] Built 1/1 +\d+s$`),
		regexp.MustCompile(`(?m)^ ✔ Image   web  Built$`),
		regexp.MustCompile(`(?m)^\[\+\] Deployed 2/2 +\d+s$`),
		regexp.MustCompile(`(?m)^ ✔ Service db   Started$`),
		regexp.MustCompile(`(?m)^ ✔ Service web  Started$`),
	} {
		if !want.MatchString(shown) {
			t.Errorf("the screen lacks %s:\n%s", want, shown)
		}
	}
	// Each step it went through was drawn on the way.
	for _, step := range []string{"Building", "Waiting for a server", "Starting VM", "Health check"} {
		if !strings.Contains(lt.String(), step) {
			t.Errorf("never drew %q", step)
		}
	}
	// The plain state lines don't go to the same terminal as well; the
	// result does.
	out := r.out.String()
	if strings.Contains(out, "waiting for its server") {
		t.Errorf("plain lines on top of the view:\n%s", out)
	}
	// The view's own last line says it's deployed; the addresses follow.
	if strings.Contains(out, "Deployed.") || !strings.Contains(out, "https://web-1a2b.fastlayer.com") {
		t.Errorf("output = %s", out)
	}
	if strings.Contains(lt.String(), "\x1b[3") {
		t.Error("colors without color")
	}
}

func TestTheLiveViewIsOffWithoutTheFlag(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_PROGRESS", "")
	f.liveFlag(false)
	dir := upWithBuild(t, f)
	f.deployment("unknown", "running")
	lt := &liveTerm{}

	r := liveRun(t, lt, dir, "up")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if lt.Len() != 0 {
		t.Errorf("drew %q", lt.String())
	}
	if !strings.Contains(r.out.String(), "waiting for its server") {
		t.Errorf("the plain lines are gone:\n%s", r.out.String())
	}
	if f.called("GET /projects/" + projectID + "/deployments/" + deploymentID + "/jobs") {
		t.Error("asked for the jobs with the view off")
	}
}

func TestProgressPlainTurnsTheLiveViewOffAndLiveOnWithoutTheFlag(t *testing.T) {
	for _, tc := range []struct {
		env  string
		drew bool
	}{{"plain", false}, {"live", true}} {
		t.Run(tc.env, func(t *testing.T) {
			f := newFakeAPI(t)
			signedIn(t, f)
			t.Setenv("CARGOFORGE_PROGRESS", tc.env)
			dir := upWithBuild(t, f)
			f.deployment("unknown", "running")
			f.jobs([]map[string]any{job("deploy", "succeeded"), job("build", "succeeded")})
			lt := &liveTerm{}

			r := liveRun(t, lt, dir, "up")

			if r.code != 0 {
				t.Fatalf("exit %d: %s", r.code, r.err.String())
			}
			if drew := strings.Contains(lt.String(), "[+]"); drew != tc.drew {
				t.Errorf("drew = %v: %q", drew, lt.String())
			}
			if f.called("GET /feature-flags") {
				t.Error("asked for the flag though the variable says")
			}
		})
	}
}

func TestTheLiveViewIsNeverDrawnWithJSON(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_PROGRESS", "live")
	dir := upWithBuild(t, f)
	f.deployment("unknown", "running")
	lt := &liveTerm{}

	r := liveRun(t, lt, dir, "up", "--json")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if lt.Len() != 0 {
		t.Errorf("drew %q", lt.String())
	}
	var res deployResult
	if err := json.Unmarshal(r.out.Bytes(), &res); err != nil || !res.Settled {
		t.Errorf("JSON = %s (%v)", r.out.String(), err)
	}
}

func TestPipedStdoutStillGetsThePlainLines(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_PROGRESS", "live")
	dir := upWithBuild(t, f)
	f.deployment("unknown", "running")
	f.jobs([]map[string]any{job("deploy", "running"), job("build", "succeeded")})
	lt := &liveTerm{plainToo: true}

	r := liveRun(t, lt, dir, "up")

	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	if !strings.Contains(r.out.String(), "  waiting for its server") || !strings.Contains(r.out.String(), "  running") ||
		!strings.Contains(r.out.String(), "Deployed.") {
		t.Errorf("stdout = %s", r.out.String())
	}
	if !strings.Contains(lt.String(), "[+] Deployed 2/2") {
		t.Errorf("the terminal = %q", lt.String())
	}
}

func TestADegradedDeployCrossesOutTheServiceItNames(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_PROGRESS", "live")
	dir := upWithBuild(t, f)
	f.json("GET /projects/"+projectID+"/deployments/"+deploymentID, 200, map[string]any{
		"id": deploymentID, "version": 4, "status": "degraded", "actual_state": "degraded",
		"degraded_reason": "Service 'web' exited repeatedly (exit code 1) and exceeded its automatic-restart budget.",
	})
	f.jobs([]map[string]any{job("deploy", "succeeded"), job("build", "succeeded")})
	lt := &liveTerm{color: true}

	r := liveRun(t, lt, dir, "up")

	if r.code != exitFailed {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	shown := strings.Join(termShows(lt.String()), "\n")
	for _, want := range []string{"[+] Deployed, not all healthy 1/2", " ✘ Service web  Unhealthy", " ✔ Service db   Started"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the screen lacks %q:\n%s", want, shown)
		}
	}
	if !strings.Contains(lt.String(), ansiRed+"✘"+ansiReset) || !strings.Contains(lt.String(), ansiGreen+"✔"+ansiReset) {
		t.Errorf("not in color: %q", lt.String())
	}
	if !strings.HasSuffix(lt.String(), "\x1b[?25h") {
		t.Error("the cursor wasn't shown again")
	}
}

func TestAFailedBuildCrossesOutTheImageAndStartsNothing(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_PROGRESS", "live")
	dir := upWithBuild(t, f)
	f.json("GET /projects/"+projectID+"/deployments/"+deploymentID, 200, map[string]any{
		"id": deploymentID, "version": 4, "status": "failed", "actual_state": "failed",
		"last_error": "the build failed: RUN make exited with code 2",
	})
	f.jobs([]map[string]any{job("build", "failed")})
	// The run timeline names the step and the service.
	f.json("GET /projects/"+projectID+"/timeline", 200, map[string]any{"steps": []map[string]any{
		{"name": "build web", "service": "web", "failing": true},
	}})
	lt := &liveTerm{}

	r := liveRun(t, lt, dir, "up")

	if r.code != exitFailed {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	shown := strings.Join(termShows(lt.String()), "\n")
	for _, want := range []string{"[+] Build failed 0/1", " ✘ Image   web  Failed: build web", "[+] Not deployed 0/2", " - Service db   Not started"} {
		if !strings.Contains(shown, want) {
			t.Errorf("the screen lacks %q:\n%s", want, shown)
		}
	}
}

func TestOtherCommandsReadTheServicesFromTheDeployment(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	t.Setenv("CARGOFORGE_PROGRESS", "live")
	f.deployment("unknown", "running")
	f.jobs([]map[string]any{job("deploy", "running")})
	f.json("GET /projects/"+projectID+"/deployments/"+deploymentID+"/compose", 200, map[string]any{
		"processed_spec": map[string]any{"services": []map[string]any{{"name": "web"}, {"name": gatewayService}, {"name": "api"}}},
	})
	lt := &liveTerm{}
	app := &App{
		Out: &bytes.Buffer{}, Err: &bytes.Buffer{},
		Sleep:        func(context.Context, time.Duration) error { return nil },
		PollInterval: time.Millisecond, screen: lt.screen(),
	}
	client := api.New(f.srv.URL, "tok.secret")

	d, settled, err := app.waitDeployment(context.Background(), client, &api.Project{ID: projectID, Name: "shop"}, deploymentID)

	if err != nil || !settled || d.ActualState != "running" {
		t.Fatalf("%v %v %v", d.ActualState, settled, err)
	}
	shown := strings.Join(termShows(lt.String()), "\n")
	if want := "[+] Deployed 2/2"; !strings.Contains(shown, want) || strings.Contains(shown, gatewayService) || !strings.Contains(shown, " ✔ Service api  Started") {
		t.Errorf("the screen:\n%s", shown)
	}
}

func TestLiveLinesFitTheTerminal(t *testing.T) {
	lt := &liveTerm{width: 30}
	v := newLiveView(lt.screen(), []string{"a-service-with-a-very-long-name"}, []string{"db", "a-service-with-a-very-long-name"})
	v.update(api.Deployment{ActualState: "unknown"}, []deploymentJob{{JobType: "build", Status: "queued"}})
	for _, line := range v.lines() {
		if n := len([]rune(line)); n > 29 {
			t.Errorf("%d wide: %q", n, line)
		}
	}
}

func TestNamedInFindsTheServicesAnErrorNames(t *testing.T) {
	names := []string{"web", "db", "api", "web-2"}
	for text, want := range map[string]string{
		"Service 'web' could not start and was skipped.":                  "web",
		"web: exited with code 1":                                         "web",
		"Services 'db' (exit code 1), 'api' (exit code 2) exited":         "api db",
		"the web server timed out":                                        "",
		"web-2: no such image":                                            "web-2",
		"Deploy failed (api: image not found)":                            "api",
		"pulling the database image timed out; check the db's image name": "",
	} {
		got := namedIn(text, names)
		var keys []string
		for k := range got {
			keys = append(keys, k)
		}
		if strings.Join(uniqueSorted(keys), " ") != want {
			t.Errorf("%q: %v, want %q", text, keys, want)
		}
	}
}
