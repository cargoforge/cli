package cli

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// --json and exit codes (output.go) -------------------------------------------

// Commands kept to people: a browser approval, an interactive shell, a local
// app, a shell script, and a move that asks about the other server.
var withoutJSON = map[string]string{
	"login":      "approved in a browser by a person",
	"logout":     "nothing to report",
	"shell":      "an interactive shell",
	"dev":        "runs the app on this machine",
	"completion": "prints a shell script",
	"move":       "asks about the other server as it goes",
}

func TestEveryCommandTakesJSON(t *testing.T) {
	specs := commandSpecs()
	for _, c := range commands() {
		if _, skip := withoutJSON[c.name]; skip {
			continue
		}
		r := testApp(t, t.TempDir(), "", c.name, "-h")
		if r.code != 0 || !strings.Contains(r.err.String(), "-json") {
			t.Errorf("%s -h: exit %d, no --json in:\n%s", c.name, r.code, r.err.String())
		}
		if specs[c.name].flags["json"] != kBool {
			t.Errorf("%s: completion doesn't offer --json", c.name)
		}
	}
	for name := range withoutJSON {
		found := false
		for _, c := range commands() {
			found = found || c.name == name
		}
		if !found {
			t.Errorf("withoutJSON names %q, which isn't a command", name)
		}
	}
}

// decode parses stdout as exactly one JSON document.
func decode(t *testing.T, r *run, into any) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(r.out.String()))
	if err := dec.Decode(into); err != nil {
		t.Fatalf("stdout isn't JSON (%v):\n%s\nstderr:\n%s", err, r.out.String(), r.err.String())
	}
	if dec.More() {
		t.Fatalf("stdout holds more than one JSON document:\n%s", r.out.String())
	}
}

type cliErrorDoc struct {
	CLIError *jsonError `json:"cli_error"`
}

func upFixture(t *testing.T, states ...string) (*fakeAPI, string) {
	t.Helper()
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := filepath.Join(t.TempDir(), "shop")
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx:1.27\n    ports: ['80:80']\n")
	linked(t, dir)
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": true, "errors": []string{}, "notices": []string{"web: something worth knowing"},
	})
	f.json("POST /projects/"+projectID+"/deployments", 201, map[string]any{"id": deploymentID, "version": 3})
	f.deployment(states...)
	f.json("GET /projects/"+projectID+"/endpoints", 200, []map[string]any{
		{"service_name": "web", "hostname": "web-1a2b.fastlayer.com", "container_port": 80, "protocol": "tcp", "ready": true},
	})
	return f, dir
}

func TestUpJSON(t *testing.T) {
	_, dir := upFixture(t, "provisioning", "running")

	r := testApp(t, dir, "", "up", "--json")

	if r.code != exitOK {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
	var got struct {
		Project    struct{ Name string }
		Deployment struct {
			Version     int
			ActualState string `json:"actual_state"`
		}
		Settled   bool
		Endpoints []struct{ URL string }
		Notices   []string
		CLIError  *jsonError `json:"cli_error"`
	}
	decode(t, r, &got)
	if got.Project.Name != "shop" || got.Deployment.Version != 3 || got.Deployment.ActualState != "running" || !got.Settled {
		t.Errorf("got %+v", got)
	}
	if len(got.Endpoints) != 1 || got.Endpoints[0].URL != "https://web-1a2b.fastlayer.com" {
		t.Errorf("endpoints %+v", got.Endpoints)
	}
	if len(got.Notices) != 1 || got.CLIError != nil {
		t.Errorf("notices %v, error %+v", got.Notices, got.CLIError)
	}
	// What's for a person goes to stderr.
	for _, want := range []string{"Deploying shop (version 3)", "provisioning", "Note: web: something worth knowing"} {
		if !strings.Contains(r.err.String(), want) {
			t.Errorf("stderr lacks %q:\n%s", want, r.err.String())
		}
	}
}

func TestUpJSONWithDetachDoesntWait(t *testing.T) {
	f, dir := upFixture(t, "running")

	r := testApp(t, dir, "", "up", "--detach", "--json")

	var got struct {
		Settled    bool
		Deployment struct{ ID string }
	}
	decode(t, r, &got)
	if r.code != exitOK || got.Settled || got.Deployment.ID != deploymentID {
		t.Errorf("exit %d, got %+v", r.code, got)
	}
	if f.called("GET /projects/" + projectID + "/deployments/" + deploymentID) {
		t.Error("waited anyway")
	}
}

func TestAFailedDeployExits5WithTheDeploymentInTheJSON(t *testing.T) {
	_, dir := upFixture(t, "failed")

	r := testApp(t, dir, "", "up", "--json")

	var got struct {
		Deployment struct {
			Status string
		}
		CLIError *jsonError `json:"cli_error"`
	}
	decode(t, r, &got)
	if r.code != exitFailed || got.Deployment.Status != "failed" || got.CLIError == nil ||
		got.CLIError.Code != "failed" || got.CLIError.ExitCode != exitFailed || !strings.Contains(got.CLIError.Message, "exited with code 1") {
		t.Errorf("exit %d, got %+v %+v", r.code, got, got.CLIError)
	}
	if strings.Contains(r.err.String(), "Error:") {
		t.Errorf("the error went to stderr too: %q", r.err.String())
	}
}

func TestADegradedDeployExits5(t *testing.T) {
	_, dir := upFixture(t, "degraded")

	r := testApp(t, dir, "", "up")

	if r.code != exitFailed || !strings.Contains(r.out.String(), "not every service is healthy") {
		t.Errorf("exit %d:\n%s%s", r.code, r.out.String(), r.err.String())
	}
}

func TestUpExits6WhenItStopsWaiting(t *testing.T) {
	_, dir := upFixture(t, "provisioning")
	defer func(was time.Duration) { upWaitLimit = was }(upWaitLimit)
	upWaitLimit = 0

	r := testApp(t, dir, "", "up")
	if r.code != exitTimeout || !strings.Contains(r.out.String(), "it carries on") {
		t.Errorf("exit %d:\n%s%s", r.code, r.out.String(), r.err.String())
	}

	r = testApp(t, dir, "", "up", "--json")
	var got struct {
		Settled  bool
		CLIError *jsonError `json:"cli_error"`
	}
	decode(t, r, &got)
	if r.code != exitTimeout || got.Settled || got.CLIError == nil || got.CLIError.Code != "timeout" {
		t.Errorf("exit %d, got %+v", r.code, got)
	}
}

func TestErrorsAsJSONWithTheirExitCodes(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /projects", 200, []map[string]any{{"id": projectID, "name": "shop", "status": "active"}})

	cases := []struct {
		name string
		args []string
		code int
		kind string
	}{
		{"unknown project", []string{"status", "--project", "nope", "--json"}, exitNotFound, "not_found"},
		{"bad flag", []string{"up", "--bogus", "--json"}, exitUsage, "usage"},
		{"unknown command", []string{"deploy", "--json"}, exitUsage, "usage"},
		{"bad argument", []string{"redeploy", "web", "--json"}, exitUsage, "usage"},
	}
	for _, c := range cases {
		r := testApp(t, dir, "", c.args...)
		var got cliErrorDoc
		decode(t, r, &got)
		if r.code != c.code || got.CLIError == nil || got.CLIError.Code != c.kind || got.CLIError.ExitCode != c.code || got.CLIError.Message == "" {
			t.Errorf("%s: exit %d, got %+v", c.name, r.code, got.CLIError)
		}
	}
}

func TestSignedOutIsExit3(t *testing.T) {
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")

	r := testApp(t, t.TempDir(), "", "whoami", "--json")

	var got cliErrorDoc
	decode(t, r, &got)
	if r.code != exitAuth || got.CLIError.Code != "auth" || r.err.Len() != 0 {
		t.Errorf("exit %d, got %+v, err %q", r.code, got.CLIError, r.err.String())
	}
}

func TestAPIStatusesMapToExitCodes(t *testing.T) {
	for status, want := range map[int]int{
		http.StatusUnauthorized:        exitAuth,
		http.StatusForbidden:           exitError,
		http.StatusNotFound:            exitNotFound,
		http.StatusTooManyRequests:     exitUnavailable,
		http.StatusBadGateway:          exitUnavailable,
		http.StatusUnprocessableEntity: exitError,
	} {
		f := newFakeAPI(t)
		signedIn(t, f)
		f.json("GET /auth/me", status, map[string]any{"detail": map[string]any{"message": "nope", "code": "some_code"}})

		r := testApp(t, t.TempDir(), "", "whoami", "--json")

		var got cliErrorDoc
		decode(t, r, &got)
		if r.code != want || got.CLIError.APIStatus != status || got.CLIError.APICode != "some_code" {
			t.Errorf("HTTP %d: exit %d, got %+v", status, r.code, got.CLIError)
		}
	}
}

func TestCannotReachTheAPIIsExit7(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.srv.Close()

	r := testApp(t, t.TempDir(), "", "whoami")
	if r.code != exitUnavailable {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
}

func TestExecJSONCollectsTheOutputAndKeepsTheExitCode(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("POST /projects/"+projectID+"/exec", 202, map[string]any{
		"id": "r1", "status": "running", "output": "migrating\n", "next_offset": 10,
	})
	f.json("GET /projects/"+projectID+"/exec/r1", 200, map[string]any{
		"id": "r1", "status": "failed", "finished": true, "exit_code": 3, "output": "boom\n", "next_offset": 15,
	})

	r := testApp(t, dir, "", "exec", "--json", "web", "python", "manage.py", "migrate")

	var got struct {
		Output   string
		ExitCode *int `json:"exit_code"`
		Command  []string
		CLIError *jsonError `json:"cli_error"`
	}
	decode(t, r, &got)
	if r.code != 3 || got.Output != "migrating\nboom\n" || got.ExitCode == nil || *got.ExitCode != 3 || len(got.Command) != 3 {
		t.Errorf("exit %d, got %+v", r.code, got)
	}
	if got.CLIError == nil || got.CLIError.Code != "command_failed" || got.CLIError.ExitCode != 3 {
		t.Errorf("error %+v", got.CLIError)
	}
}

func TestRunJSON(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{oneOffFlag: true}})
	f.project()
	f.json("POST /projects/"+projectID+"/runs", 201, map[string]any{"id": "run1", "service": "web", "status": "queued"})
	f.json("GET /projects/"+projectID+"/runs/run1", 200, map[string]any{
		"id": "run1", "service": "web", "status": "succeeded", "exit_code": 0, "logs": "done\n",
	})

	r := testApp(t, dir, "", "run", "--json", "web", "rake", "db:migrate")

	var got struct {
		ID, Status, Logs string
		CLIError         *jsonError `json:"cli_error"`
	}
	decode(t, r, &got)
	if r.code != 0 || got.ID != "run1" || got.Status != "succeeded" || got.Logs != "done\n" || got.CLIError != nil {
		t.Errorf("exit %d, got %+v", r.code, got)
	}
}

func TestPromoteAndRedeployAndRollbackJSON(t *testing.T) {
	f, dir := promoteSetup(t, true)
	f.json("POST /projects/"+projectID+"/deployments/promote", 201, map[string]any{
		"id": deploymentID, "version": 4, "promoted_from": map[string]any{"version": 7},
	})
	r := testApp(t, dir, "", "promote", "--from", "shop-staging", "--detach", "--json")
	var promoted struct {
		PromotedFrom struct {
			Project struct{ Name string }
			Version int
		} `json:"promoted_from"`
		Deployment struct{ Version int }
	}
	decode(t, r, &promoted)
	if r.code != 0 || promoted.PromotedFrom.Project.Name != "shop-staging" || promoted.PromotedFrom.Version != 7 || promoted.Deployment.Version != 4 {
		t.Errorf("promote: exit %d, got %+v", r.code, promoted)
	}

	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{imageUpdateFlag: true}})
	f.json("GET /projects/"+projectID+"/deployments/redeploy", 200, map[string]any{
		"live_version": 5, "source": "compose", "images": map[string]string{"web": "myapp:1.2"},
	})
	f.json("POST /projects/"+projectID+"/deployments/redeploy", 201, map[string]any{"id": deploymentID, "version": 6})
	r = testApp(t, dir, "", "redeploy", "web=myapp:1.3", "--detach", "--json")
	var redeployed struct {
		RedeployOf int                    `json:"redeploy_of_version"`
		Images     map[string]imageChange `json:"image_changes"`
	}
	decode(t, r, &redeployed)
	if r.code != 0 || redeployed.RedeployOf != 5 || redeployed.Images["web"] != (imageChange{From: "myapp:1.2", To: "myapp:1.3"}) {
		t.Errorf("redeploy: exit %d, got %+v", r.code, redeployed)
	}
}

func TestLifecycleLogsWhoamiVersionAndEnvJSON(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.currentDeployment()
	f.on("POST /projects/"+projectID+"/deployments/"+deploymentID+"/restart", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	base := "/projects/" + projectID + "/deployments/" + deploymentID + "/logs"
	f.json("POST "+base, 202, map[string]any{"job_id": "j1", "status": "queued"})
	f.json("GET "+base+"/j1", 200, map[string]any{
		"job_id": "j1", "status": "succeeded", "logs": map[string]string{"web": "1\n2\n3\n", "db": "ready\n"},
	})
	f.json("GET /auth/me", 200, map[string]any{"email": "ada@example.com"})
	f.on("PUT /projects/"+projectID+"/env-vars/A", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	var restarted struct {
		Action     string
		Deployment struct{ Version int }
	}
	r := testApp(t, dir, "", "restart", "--json")
	decode(t, r, &restarted)
	if r.code != 0 || restarted.Action != "restart" || restarted.Deployment.Version != 3 {
		t.Errorf("restart: exit %d, got %+v", r.code, restarted)
	}

	var logs struct{ Logs map[string]string }
	r = testApp(t, dir, "", "logs", "web", "--tail", "1", "--json")
	decode(t, r, &logs)
	if r.code != 0 || len(logs.Logs) != 1 || logs.Logs["web"] != "3\n" {
		t.Errorf("logs: exit %d, got %+v", r.code, logs)
	}

	var me struct {
		Email  string
		APIURL string `json:"api_url"`
	}
	r = testApp(t, dir, "", "whoami", "--json")
	decode(t, r, &me)
	if r.code != 0 || me.Email != "ada@example.com" || me.APIURL != f.srv.URL {
		t.Errorf("whoami: exit %d, got %+v", r.code, me)
	}

	var v struct{ Version, OS, Arch string }
	r = testApp(t, dir, "", "version", "--json")
	decode(t, r, &v)
	if r.code != 0 || v.Version == "" || v.OS == "" {
		t.Errorf("version: exit %d, got %+v", r.code, v)
	}

	var set struct{ Set []string }
	r = testApp(t, dir, "", "env", "set", "A=1", "--json")
	decode(t, r, &set)
	if r.code != 0 || len(set.Set) != 1 || set.Set[0] != "A" || strings.Contains(r.out.String(), "\"1\"") {
		t.Errorf("env set: exit %d, out %q", r.code, r.out.String())
	}
}

func TestExtendAndEndJSON(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	_ = writeSandboxLink(dir, projectLink{ProjectID: sandboxID, Name: "sbx"})
	f.json("GET /projects/"+sandboxID, 200, sandboxJSON("sbx", 2*time.Minute))
	f.json("POST /projects/"+sandboxID+"/extend", 200, sandboxJSON("sbx", 45*time.Minute))
	f.on("POST /projects/"+sandboxID+"/end", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	var extended struct {
		Project struct {
			ExpiresAt *time.Time `json:"expires_at"`
		}
	}
	r := testApp(t, dir, "", "extend", "45m", "--json")
	decode(t, r, &extended)
	if r.code != 0 || extended.Project.ExpiresAt == nil || time.Until(*extended.Project.ExpiresAt) < 40*time.Minute {
		t.Errorf("extend: exit %d, got %+v", r.code, extended)
	}

	var ended struct {
		Ended       bool
		AlreadyGone bool `json:"already_gone"`
	}
	r = testApp(t, dir, "", "end", "--yes", "--json")
	decode(t, r, &ended)
	if r.code != 0 || !ended.Ended || ended.AlreadyGone {
		t.Errorf("end: exit %d, got %+v", r.code, ended)
	}
}

func TestValidateJSONStillHoldsTheValidationAndSaysWhyItFailed(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", "services:\n  web:\n    image: nginx\n    privileged: true\n")
	linked(t, dir)
	f.project()
	f.json("POST /projects/"+projectID+"/deployments/validate", 200, map[string]any{
		"valid": false, "errors": []string{"web: privileged isn't allowed"}, "notices": []string{},
	})

	r := testApp(t, dir, "", "validate", "--json")

	var got struct {
		Valid    bool
		Errors   []string
		CLIError *jsonError `json:"cli_error"`
	}
	decode(t, r, &got)
	if r.code != exitError || got.Valid || len(got.Errors) != 1 || got.CLIError == nil || got.CLIError.Code != "invalid" {
		t.Errorf("exit %d, got %+v %+v", r.code, got, got.CLIError)
	}
}

func TestASubcommandWithNothingToSayStillPrintsJSON(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.on("DELETE /projects/"+projectID+"/env-vars/A", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) })

	r := testApp(t, dir, "", "env", "unset", "A", "--json")

	var got struct{ Unset []string }
	decode(t, r, &got)
	if r.code != 0 || len(got.Unset) != 1 {
		t.Errorf("exit %d, got %+v", r.code, got)
	}
}
