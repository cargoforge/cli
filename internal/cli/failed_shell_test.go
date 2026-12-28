package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/cargoforge/cli/internal/api"
)

func TestPickFailure(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	app := &App{}
	client, err := app.client()
	if err != nil {
		t.Fatal(err)
	}
	project := &api.Project{ID: projectID, Name: "shop"}
	pick := func(name string) (*api.Failure, error) {
		return app.pickFailure(context.Background(), client, project, name)
	}
	flags := func(on bool) {
		f.json("GET /feature-flags", 200, map[string]any{
			"flags": map[string]bool{failedShellFlag: on}, "early_access": false,
		})
	}
	path := "GET /projects/" + projectID + "/failures"

	flags(false)
	if _, err := pick(""); err == nil || !strings.Contains(err.Error(), "rolling out") {
		t.Errorf("flag off: %v", err)
	}
	flags(true)
	f.json(path, 200, []any{})
	if _, err := pick(""); err == nil || !strings.Contains(err.Error(), "nothing that failed") {
		t.Errorf("none: %v", err)
	}
	f.json(path, 200, []any{
		map[string]any{"id": "service:web", "kind": "service", "name": "web", "title": "service web"},
		map[string]any{"id": "b1", "kind": "build", "name": "api", "title": "build of api"},
		map[string]any{"id": "r1", "kind": "run", "name": "nightly", "title": "cron job nightly"},
	})
	for name, want := range map[string]string{
		"": "b1", "web": "service:web", "nightly": "r1", "build of api": "b1", "r1": "r1",
	} {
		got, err := pick(name)
		if err != nil || got.ID != want {
			t.Errorf("%q picked %+v, %v", name, got, err)
		}
	}
	if _, err := pick("nope"); err == nil || !strings.Contains(err.Error(), "nightly (cron job nightly)") {
		t.Errorf("unknown: %v", err)
	}
}
