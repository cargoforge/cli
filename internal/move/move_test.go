package move

import (
	"archive/tar"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func container(service string, env []string, labels map[string]string, mounts ...Mount) Container {
	c := Container{ID: "id-" + service, Mounts: mounts}
	c.State.Running = true
	c.Config.Env = env
	c.Config.Labels = map[string]string{"com.docker.compose.service": service}
	for k, v := range labels {
		c.Config.Labels[k] = v
	}
	return c
}

func volume(name, at string, rw bool) Mount {
	return Mount{Type: "volume", Name: name, Destination: at, RW: rw}
}

func bind(source, at string) Mount {
	return Mount{Type: "bind", Source: source, Destination: at, RW: true}
}

func config(t *testing.T, text string) map[string]any {
	t.Helper()
	c, err := ParseConfig([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// build measures every source as a folder of the given size, or as the
// file whose text is in files, and makes the plan.
func build(t *testing.T, app *App, mb int64, files map[string]string) *Plan {
	t.Helper()
	sources, err := app.Sources()
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sources {
		s.HasData = true
		if text, ok := files[s.Bind]; ok && s.Bind != "" {
			s.Content, s.Mode = []byte(text), "644"
			continue
		}
		s.Dir, s.Bytes = true, mb<<20
	}
	plan, err := app.Build()
	if err != nil {
		t.Fatal(err)
	}
	return plan
}

func service(p *Plan, name string) map[string]any {
	return p.Compose["services"].(map[string]any)[name].(map[string]any)
}

func noted(p *Plan, text string) bool { return strings.Contains(strings.Join(p.Notes, "\n"), text) }

func TestAnAppBecomesOneThatRunsHere(t *testing.T) {
	app := &App{
		Name: "shop",
		Config: config(t, `{"services": {
			"traefik": {"image": "traefik:3"},
			"old": {"image": "old:1", "profiles": ["x"]},
			"web": {"image": "shop:1", "privileged": true, "container_name": "web", "cap_add": ["CAP_CHOWN", "NET_ADMIN"],
				"depends_on": {"db": {"condition": "service_started"}, "traefik": {"condition": "service_started"}},
				"environment": {"DATABASE_URL": "postgres://shop:pw@db/shop", "PRICE": "$$5", "FROM_SHELL": null},
				"secrets": [{"source": "apikey", "target": "/run/secrets/apikey"}]},
			"db": {"image": "postgres:16", "environment": {"POSTGRES_PASSWORD": "pw"},
				"ports": [{"target": 5432, "published": "5432", "protocol": "tcp"}]}},
			"volumes": {"pg": {"name": "shop_pg"}},
			"secrets": {"apikey": {"file": "/srv/apikey.txt"}}}`),
		Containers: []Container{
			container("traefik", nil, nil, bind("/var/run/docker.sock", "/var/run/docker.sock")),
			container("web", []string{"DATABASE_URL=postgres://shop:pw@db/shop", "PRICE=$5", "FROM_SHELL=yes", "PATH=/bin"},
				map[string]string{
					"traefik.http.routers.web.rule":                      "Host(`shop.example.com`) || Host(`www.shop.example.com`)",
					"traefik.http.services.web.loadbalancer.server.port": "3000",
				},
				bind("/srv/site.conf", "/etc/app/site.conf"), bind("/srv/uploads", "/uploads"),
				bind("/etc/localtime", "/etc/localtime"), bind("/srv/apikey.txt", "/run/secrets/apikey")),
			container("db", []string{"POSTGRES_PASSWORD=pw"}, nil, volume("shop_pg", "/var/lib/postgresql/data", true)),
		},
	}

	plan := build(t, app, 3000, map[string]string{"/srv/site.conf": "root $dir;", "/srv/apikey.txt": "k3y"})

	if !reflect.DeepEqual(plan.Services, []string{"db", "web"}) || len(plan.Left) != 2 {
		t.Fatalf("services %v, left %v", plan.Services, plan.Left)
	}
	want := map[string]string{"DATABASE_URL": "postgres://shop:pw@db/shop", "POSTGRES_PASSWORD": "pw", "APIKEY": "k3y"}
	if !reflect.DeepEqual(plan.Variables, want) {
		t.Fatalf("variables %v", plan.Variables)
	}
	web, db := service(plan, "web"), service(plan, "db")
	for name, pair := range map[string][2]any{
		"environment": {web["environment"], map[string]any{"DATABASE_URL": "", "PRICE": "$5", "FROM_SHELL": "yes"}},
		"depends_on":  {web["depends_on"], map[string]any{"db": map[string]any{"condition": "service_started"}}},
		"caps":        {web["cap_add"], []any{"CHOWN"}},
		"ports":       {web["ports"], []any{"3000"}},
		"db's ports":  {db["ports"], nil},
		"secrets":     {web["secrets"], []any{map[string]any{"source": "apikey", "target": "/run/secrets/apikey"}}},
		"configs":     {web["configs"], []any{map[string]any{"source": "site-conf", "target": "/etc/app/site.conf", "mode": "0644"}}},
		"disk":        {db["x-cargoforge"], map[string]any{"storage_limit_gb": 5}},
		"top configs": {plan.Compose["configs"], map[string]any{"site-conf": map[string]any{"content": "root $dir;"}}},
		"top secrets": {plan.Compose["secrets"], map[string]any{"apikey": map[string]any{"environment": "APIKEY"}}},
		"domains":     {plan.Domains, []string{"shop.example.com", "www.shop.example.com"}},
	} {
		if !reflect.DeepEqual(pair[0], pair[1]) && fmt.Sprint(pair[0]) != fmt.Sprint(pair[1]) {
			t.Errorf("%s: got %v, want %v", name, pair[0], pair[1])
		}
	}
	for _, key := range []string{"privileged", "container_name", "labels"} {
		if _, ok := web[key]; ok {
			t.Errorf("web kept %s", key)
		}
	}
	var keys []string
	for _, c := range plan.Copies {
		keys = append(keys, c.Key)
	}
	if !reflect.DeepEqual(keys, []string{"pg", "web-uploads"}) {
		t.Errorf("volumes %v", keys)
	}
	for _, text := range []string{"privileged", "NET_ADMIN", "Postgres", "port 3000"} {
		if !noted(plan, text) {
			t.Errorf("nothing about %q in %v", text, plan.Notes)
		}
	}
	// No secret may be readable in the file.
	text, _ := json.Marshal(plan.Compose)
	if strings.Contains(string(text), "pw@") || strings.Contains(string(text), "k3y") {
		t.Errorf("a secret is in the compose file: %s", text)
	}
}

func TestASharedVolumeIsCopiedForEachAndItsWriterKeepsTheName(t *testing.T) {
	app := &App{Name: "a", Config: config(t, `{"services": {"backup": {"image": "x"}, "db": {"image": "y"}}, "volumes": {"pg": {"name": "a_pg"}}}`),
		Containers: []Container{
			container("backup", nil, nil, volume("a_pg", "/pg", false)),
			container("db", nil, nil, volume("a_pg", "/data", true)),
		}}

	plan := build(t, app, 1, nil)

	got := map[string]string{}
	for _, name := range []string{"backup", "db"} {
		got[name] = service(plan, name)["volumes"].([]any)[0].(map[string]any)["source"].(string)
	}
	if got["db"] != "pg" || got["backup"] != "backup-pg" || !noted(plan, "share") {
		t.Fatalf("%v %v", got, plan.Notes)
	}
	if plan.Copies[0].Source != plan.Copies[1].Source {
		t.Fatal("measured twice")
	}
}

func TestAVariableWithTwoValuesStaysInTheFile(t *testing.T) {
	app := &App{Name: "a", Config: config(t, `{"services": {"x": {"image": "i", "environment": {"API_KEY": "1"}}, "y": {"image": "i", "environment": {"API_KEY": "2"}}}}`),
		Containers: []Container{container("x", []string{"API_KEY=1"}, nil), container("y", []string{"API_KEY=2"}, nil)}}

	plan := build(t, app, 1, nil)

	if len(plan.Variables) != 0 || !noted(plan, "API_KEY") {
		t.Fatalf("%v %v", plan.Variables, plan.Notes)
	}
	if v := service(plan, "y")["environment"].(map[string]any)["API_KEY"]; v != "2" {
		t.Fatalf("got %v", v)
	}
}

func TestDataInAnAnonymousVolumeComesAlong(t *testing.T) {
	name := strings.Repeat("ab", 32)
	app := &App{Name: "a", Config: config(t, `{"services": {"db": {"image": "postgres"}}}`),
		Containers: []Container{container("db", nil, nil, volume(name, "/var/lib/postgresql/data", true))}}
	plan := build(t, app, 1, nil)
	if len(plan.Copies) != 1 || plan.Copies[0].Key != "db-data" {
		t.Fatalf("%v", plan.Copies)
	}

	app.sources = nil
	sources, _ := app.Sources()
	sources[0].Dir = true // and nothing in it
	plan, err := app.Build()
	if err != nil || len(plan.Copies) != 0 {
		t.Fatalf("%v %v", plan, err)
	}
}

func TestLimitsAndRefusals(t *testing.T) {
	one := `{"services": {"x": {"image": "i"}}}`
	big := &App{Name: "a", Config: config(t, one), Containers: []Container{container("x", nil, nil, volume("v", "/d", true))}}
	sources, _ := big.Sources()
	sources[0].Dir, sources[0].HasData, sources[0].Bytes = true, true, 24<<30
	if _, err := big.Build(); err == nil || !strings.Contains(err.Error(), "25 GB") {
		t.Errorf("24 GB: %v", err)
	}

	odd := &App{Name: "a", Config: config(t, one), Containers: []Container{container("x", nil, nil, bind("/srv/a,readonly=false", "/d"))}}
	if _, err := odd.Sources(); err == nil {
		t.Error("a path Docker would read as two options was accepted")
	}

	busy := &App{Name: "a", Config: config(t, one), Containers: []Container{container("x", nil, nil)}, MemoryMB: map[string]int{"id-x": 900}}
	limits := service(build(t, busy, 1, nil), "x")["deploy"]
	if fmt.Sprint(limits) != "map[resources:map[limits:map[memory:1536M]]]" {
		t.Errorf("memory: %v", limits)
	}
}

func TestReadingWhatTheServerSays(t *testing.T) {
	use := ParseMemory([]byte("ab12 1.5GiB / 4GiB\ncd34 12.3MiB / 4GiB\n"))
	if use["ab12"] != 1536 || use["cd34"] != 12 {
		t.Errorf("memory %v", use)
	}
	sources := []*Source{{Index: 0}, {Index: 1}, {Index: 2}}
	free, err := ParseMeasure([]byte("free 100\n0 dir 2048 yes\n1 file 2 600 aGk=\n2 other\n"), sources)
	if err != nil || free != 100*1024 || sources[0].Bytes != 2<<20 || string(sources[1].Content) != "hi" || !sources[2].Other {
		t.Errorf("%v %v %+v", free, err, sources[1])
	}
	if _, err := ParseMeasure([]byte("free 100\n"), sources); err == nil {
		t.Error("a cut-off answer was accepted")
	}
	if got := quote(`it's $x`); got != `'it'\''s $x'` {
		t.Errorf("quote: %s", got)
	}
}

// The parts of the pack and send scripts that run in the helper container,
// run here instead: together they have to make a tar a restore can read.
func TestTheArchiveIsWhatARestoreReads(t *testing.T) {
	for _, tool := range []string{"sh", "tar", "dd", "base64", "find"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skip(tool + " isn't installed")
		}
	}
	root := t.TempDir()
	work := filepath.Join(root, "work")
	data := filepath.Join(root, "src", "0", "volume-data")
	for _, dir := range []string{work, filepath.Join(root, "bin"), filepath.Join(data, "sub")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(data, "sub", "f"), bytes.Repeat([]byte("x"), 70000), 0o600); err != nil {
		t.Fatal(err)
	}
	// curl keeps what it was sent.
	curl := "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = -T ] && cp \"$2\" sent.tar; shift; done\n"
	if err := os.WriteFile(filepath.Join(root, "bin", "curl"), []byte(curl), 0o755); err != nil {
		t.Fatal(err)
	}
	inside := func(script string) []byte {
		t.Helper()
		_, script, _ = strings.Cut(script, "<<'CARGOFORGE_END'\n")
		script, _, _ = strings.Cut(script, "CARGOFORGE_END\n")
		script = strings.NewReplacer("/src/", root+"/src/", "/work", work, "/tmp/", root+"/").Replace(script)
		cmd := exec.Command("sh", "-s")
		cmd.Stdin = strings.NewReader(script)
		cmd.Env = append(os.Environ(), "PATH="+filepath.Join(root, "bin")+":"+os.Getenv("PATH"))
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%v: %s", err, stderr.String())
		}
		return out
	}
	source := &Source{Index: 0, Volume: "v"}
	copies := []Copy{{Key: "pg", Source: source}, {Key: "backup-pg", Source: source}}

	packed, err := ParsePack(inside(PackScript("w", []string{"a"}, copies, false)), copies)
	if err != nil {
		t.Fatal(err)
	}
	script, err := SendScript("w", "https://bucket/x?sig=a%2Fb", packed)
	if err != nil {
		t.Fatal(err)
	}
	inside(script)

	sent, err := os.Open(filepath.Join(work, "sent.tar"))
	if err != nil {
		t.Fatal(err)
	}
	defer sent.Close()
	if info, _ := sent.Stat(); info.Size() != ArchiveBytes(packed) {
		t.Errorf("%d bytes sent, %d expected", info.Size(), ArchiveBytes(packed))
	}
	outer := tar.NewReader(sent)
	var names []string
	for {
		h, err := outer.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		inner, found := tar.NewReader(outer), false
		for {
			file, err := inner.Next()
			if err != nil {
				break
			}
			if file.Name == "volume-data/sub/f" && file.Size == 70000 {
				found = true
			}
		}
		if !found {
			t.Errorf("%s doesn't have the file", h.Name)
		}
	}
	if !reflect.DeepEqual(names, []string{"pg.tar", "backup-pg.tar"}) {
		t.Errorf("members %v", names)
	}
}

func TestYAMLReadsBack(t *testing.T) {
	for _, text := range []string{
		"\nimport time\nprint('a: b')\n", "  indented\nthen: not", "\t\n", "\n", "\u2028\n", " \"\n",
		"plain\nlines: here\n", " one line", "",
	} {
		want := map[string]any{"services": map[string]any{"web": map[string]any{
			"command": []any{"python", "-c", text}, "environment": map[string]any{"SCRIPT": text},
		}}}
		written, err := YAML(Escape(want))
		if err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := yaml.Unmarshal(written, &got); err != nil {
			t.Errorf("%q can't be read back: %v\n%s", text, err, written)
		} else if !reflect.DeepEqual(got, want) {
			t.Errorf("%q came back as %v", text, got)
		}
	}
}
