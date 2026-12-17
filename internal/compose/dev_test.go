package compose

import (
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

func devOverride(t *testing.T, text string, opts DevOptions) (*DevPlan, map[string]map[string]any) {
	t.Helper()
	p := write(t, t.TempDir(), "compose.yaml", text)
	plan, err := Dev(p, opts)
	if err != nil {
		t.Fatal(err)
	}
	var out struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(plan.Override, &out); err != nil {
		t.Fatalf("override isn't YAML: %v\n%s", err, plan.Override)
	}
	return plan, out.Services
}

func TestDevFillsCargoForgeDefaultLimits(t *testing.T) {
	_, svcs := devOverride(t, `
services:
  web:
    image: nginx
`, DevOptions{})
	if got := svcs["web"]["cpus"]; got != DefaultCPUs {
		t.Errorf("cpus = %v, want %s", got, DefaultCPUs)
	}
	if got := svcs["web"]["mem_limit"]; got != DefaultMemory {
		t.Errorf("mem_limit = %v, want %s", got, DefaultMemory)
	}
}

func TestDevKeepsTheLimitFormTheServiceUses(t *testing.T) {
	_, svcs := devOverride(t, `
services:
  topLevel:
    image: redis
    mem_limit: 256m
  deployForm:
    image: redis
    deploy:
      resources:
        limits:
          cpus: "2"
  both:
    image: redis
    cpus: 1
    mem_limit: 1g
`, DevOptions{})
	// mem_limit given: cpus goes next to it, not under deploy (Compose
	// refuses the two forms with different values).
	if svcs["topLevel"]["cpus"] != DefaultCPUs || svcs["topLevel"]["mem_limit"] != nil || svcs["topLevel"]["deploy"] != nil {
		t.Errorf("topLevel = %v", svcs["topLevel"])
	}
	limits := svcs["deployForm"]["deploy"].(map[string]any)["resources"].(map[string]any)["limits"].(map[string]any)
	if !reflect.DeepEqual(limits, map[string]any{"memory": DefaultMemory}) {
		t.Errorf("deployForm limits = %v", limits)
	}
	if _, ok := svcs["both"]; ok {
		t.Errorf("both has its own limits, so nothing to add: %v", svcs["both"])
	}
}

func TestDevUsesAReservationAsTheLimit(t *testing.T) {
	_, svcs := devOverride(t, `
services:
  api:
    image: api
    mem_reservation: 300m
    deploy:
      resources:
        reservations:
          cpus: "0.25"
`, DevOptions{})
	if svcs["api"]["cpus"] != "0.25" || svcs["api"]["mem_limit"] != "300m" {
		t.Errorf("api = %v", svcs["api"])
	}
}

func TestDevLeavesScheduledServicesOutOfUp(t *testing.T) {
	plan, svcs := devOverride(t, `
services:
  web:
    image: nginx
  nightly:
    image: backup
    x-cargoforge:
      schedule: "0 3 * * *"
  legacy:
    image: backup
    x-dockerstation:
      schedule: "*/15 * * * *"
`, DevOptions{})
	if !reflect.DeepEqual(plan.CronServices, []string{"legacy", "nightly"}) {
		t.Errorf("cron services = %v", plan.CronServices)
	}
	for _, name := range plan.CronServices {
		if !reflect.DeepEqual(svcs[name]["profiles"], []any{CronProfile}) {
			t.Errorf("%s profiles = %v", name, svcs[name]["profiles"])
		}
		if svcs[name]["cpus"] != nil {
			t.Errorf("%s got limits: %v", name, svcs[name])
		}
	}
}

func TestDevRunsOneReplicaAndNotesWhatDiffers(t *testing.T) {
	plan, svcs := devOverride(t, `
services:
  web:
    image: nginx
    ports: ["8080:80"]
    deploy:
      replicas: 3
    x-cargoforge:
      storage_limit_gb: 5
      scratch_limit_mb: 512
`, DevOptions{})
	if got := svcs["web"]["deploy"].(map[string]any)["replicas"]; got != 1 {
		t.Errorf("replicas = %v", got)
	}
	want := []string{
		"web runs 1 copy here, not 3.",
		"web: x-cargoforge.storage_limit_gb isn't enforced here.",
		"web: x-cargoforge.scratch_limit_mb isn't enforced here.",
	}
	if !reflect.DeepEqual(plan.Notes, want) {
		t.Errorf("notes = %q", plan.Notes)
	}
}

func TestDevWatchesBuiltServices(t *testing.T) {
	plan, svcs := devOverride(t, `
services:
  web:
    build: ./web
  api:
    build:
      dockerfile: api.Dockerfile
  custom:
    build: .
    develop:
      watch:
        - action: sync
          path: ./src
          target: /app/src
  db:
    image: postgres
`, DevOptions{})
	if !reflect.DeepEqual(plan.Watched, []string{"api", "custom", "web"}) {
		t.Errorf("watched = %v", plan.Watched)
	}
	watch := svcs["web"]["develop"].(map[string]any)["watch"].([]any)[0].(map[string]any)
	if watch["action"] != "rebuild" || watch["path"] != "./web" {
		t.Errorf("web watch = %v", watch)
	}
	if path := svcs["api"]["develop"].(map[string]any)["watch"].([]any)[0].(map[string]any)["path"]; path != "." {
		t.Errorf("api watch path = %v", path)
	}
	if svcs["custom"]["develop"] != nil {
		t.Errorf("custom has its own develop: section; it must be left alone: %v", svcs["custom"]["develop"])
	}
	if svcs["db"]["develop"] != nil {
		t.Errorf("db doesn't build: %v", svcs["db"])
	}
}

func TestDevGivesEveryServiceTheEnvFile(t *testing.T) {
	_, svcs := devOverride(t, `
services:
  web:
    image: nginx
    cpus: 1
    mem_limit: 1g
  nightly:
    image: backup
    x-cargoforge:
      schedule: "@daily"
`, DevOptions{EnvFile: "/p/.cargoforge/dev/env"})
	for _, name := range []string{"web", "nightly"} {
		if !reflect.DeepEqual(svcs[name]["env_file"], []any{"/p/.cargoforge/dev/env"}) {
			t.Errorf("%s env_file = %v", name, svcs[name]["env_file"])
		}
	}
}
