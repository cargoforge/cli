// Package move turns a Compose app running on a server into one that runs
// on CargoForge (`cargoforge move`, docs/move.md): the compose file with
// what only makes sense on that server taken out, its secrets apart, and
// the list of data to bring. It works from what `docker compose config` and
// `docker inspect` say and does nothing itself.
package move

import (
	"encoding/json"
	"fmt"
	"math"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

const (
	// maxStorageGB is the most disk one service can have.
	maxStorageGB = 25
	// maxMemoryMB is the most memory one service can have; a service gets
	// defaultMemoryMB unless the file says otherwise.
	maxMemoryMB     = 4096
	defaultMemoryMB = 1024
	// MaxFileBytes is the largest single file that goes along as a config.
	MaxFileBytes = 60 * 1024
	helperRoot   = "/src"
)

// Container is what this package reads of `docker inspect`.
type Container struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	State  struct{ Running bool }
	Config struct {
		Image        string
		Env          []string
		Labels       map[string]string
		ExposedPorts map[string]struct{}
	}
	Mounts []Mount
}

// Mount is one of a container's mounts, as Docker made it.
type Mount struct {
	Type        string // volume, bind, tmpfs
	Name        string // of a volume
	Source      string // of a bind: the path on the server
	Destination string
	RW          bool
}

func (c Container) label(name string) string { return c.Config.Labels["com.docker.compose."+name] }

// Service is the compose service a container belongs to.
func (c Container) Service() string { return c.label("service") }

// WorkingDir, ConfigFiles and EnvFiles are how `docker compose up` was run.
func (c Container) WorkingDir() string { return c.label("project.working_dir") }

func (c Container) ConfigFiles() []string { return splitList(c.label("project.config_files")) }

func (c Container) EnvFiles() []string { return splitList(c.label("project.environment_file")) }

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// Source is something on the server to look at and perhaps copy: a volume
// or a path, mounted in the helper container at Path().
type Source struct {
	Index  int
	Volume string
	Bind   string

	// Filled in by the measurement.
	Dir     bool
	Other   bool // neither a file nor a folder (a socket, or gone)
	HasData bool
	Bytes   int64
	Mode    string
	Content []byte // of a small file
}

// Path is where the source is in the helper container.
func (s *Source) Path() string { return fmt.Sprintf("%s/%d/volume-data", helperRoot, s.Index) }

// MountArg is its --mount for the helper container, read-only.
func (s *Source) MountArg() string {
	if s.Volume != "" {
		return "type=volume,src=" + s.Volume + ",dst=" + s.Path() + ",readonly"
	}
	return "type=bind,src=" + s.Bind + ",dst=" + s.Path() + ",readonly"
}

// Copy is one volume of the new project and where its data comes from.
type Copy struct {
	Key    string // the volume's name in the new compose file
	Source *Source
}

// BuildContext is a service built on the server, whose folder is fetched.
type BuildContext struct {
	Service string
	Remote  string // on the server
	Dir     string // where the new compose file expects it
}

// Plan is the app as it will run on CargoForge.
type Plan struct {
	Compose   map[string]any
	Services  []string
	Variables map[string]string
	Copies    []Copy
	Builds    []BuildContext
	// Domains the server's reverse proxy answered for.
	Domains []string
	// Notes say what's different from the server, for the person to read
	// before going on.
	Notes []string
	// Left names the services that stay behind, with why.
	Left []string
}

// Bytes is how much data goes along.
func (p *Plan) Bytes() int64 {
	var n int64
	for _, c := range p.Copies {
		n += c.Source.Bytes
	}
	return n
}

// App is the app as it is on the server.
type App struct {
	Name       string
	Config     map[string]any // `docker compose config --format json`
	Containers []Container
	// MemoryMB is what each container (by id) uses now.
	MemoryMB map[string]int
	Skip     map[string]bool

	sources map[string]*Source
	order   []*Source
}

// Paths a container mounts to work with its server, which mean nothing on
// another one.
var hostOnly = regexp.MustCompile(`^(/|/etc|/etc/(localtime|timezone|hosts|resolv\.conf|hostname|machine-id|passwd|group)|/(proc|sys|dev|run|boot|lib/modules|var/run|var/lib/docker|var/log)(/.*)?)$`)

func dockerSocket(m Mount) bool {
	return strings.HasSuffix(m.Source, "/docker.sock") || strings.HasSuffix(m.Source, "/podman.sock")
}

// containers is one container per service, by service name.
func (a *App) containers() map[string]Container {
	out := map[string]Container{}
	for _, c := range a.Containers {
		name := c.Service()
		if had, ok := out[name]; ok && (had.State.Running || !c.State.Running) {
			continue
		}
		out[name] = c
	}
	return out
}

// managesDocker is why a service stays behind: it works on the server's
// own Docker (a proxy, an updater, a dashboard).
func managesDocker(c Container) bool {
	for _, m := range c.Mounts {
		if dockerSocket(m) {
			return true
		}
	}
	return false
}

// Sources lists what has to be measured before Build.
func (a *App) Sources() ([]*Source, error) {
	a.sources, a.order = map[string]*Source{}, nil
	byService := a.containers()
	for _, name := range sortedKeys(byService) {
		c := byService[name]
		if a.Skip[name] || managesDocker(c) {
			continue
		}
		managed := a.managedTargets(name)
		for _, m := range c.Mounts {
			if managed[m.Destination] || !a.movable(m) {
				continue
			}
			if err := a.addSource(m.Type+":"+m.Name+m.bindSource(), Source{Volume: m.volumeName(), Bind: m.bindSource()}); err != nil {
				return nil, err
			}
		}
	}
	for _, kind := range []string{"secrets", "configs"} {
		for _, def := range asMap(a.Config[kind]) {
			if file := asString(asMap(def)["file"]); file != "" {
				if err := a.addSource("bind:"+file, Source{Bind: file}); err != nil {
					return nil, err
				}
			}
		}
	}
	return a.order, nil
}

func (m Mount) volumeName() string {
	if m.Type == "volume" {
		return m.Name
	}
	return ""
}

func (m Mount) bindSource() string {
	if m.Type == "bind" {
		return m.Source
	}
	return ""
}

func (a *App) movable(m Mount) bool {
	return m.Type == "volume" || (m.Type == "bind" && !hostOnly.MatchString(m.Source))
}

func (a *App) addSource(key string, s Source) error {
	if a.sources[key] != nil {
		return nil
	}
	for _, name := range []string{s.Volume, s.Bind} {
		// Docker reads --mount as CSV.
		if strings.ContainsAny(name, ",\"'\n") {
			return fmt.Errorf("%q can't be copied: its name has a comma, a quote or a line break", name)
		}
	}
	s.Index = len(a.order)
	a.sources[key] = &s
	a.order = append(a.order, &s)
	return nil
}

// managedTargets are the paths where the service's compose secrets and
// configs are mounted: they come along as those, not as volumes.
func (a *App) managedTargets(service string) map[string]bool {
	out := map[string]bool{}
	svc := asMap(asMap(a.Config["services"])[service])
	for kind, dir := range map[string]string{"secrets": "/run/secrets/", "configs": "/"} {
		for _, entry := range asList(svc[kind]) {
			e := asMap(entry)
			target := asString(e["target"])
			if target == "" {
				target = asString(e["source"])
			}
			if !strings.HasPrefix(target, "/") {
				target = dir + target
			}
			out[target] = true
		}
	}
	return out
}

// Settings that tie a service to its server, with what to say about the
// ones a person would miss. The rest go quietly.
var dropped = []struct{ key, note string }{
	{"privileged", "ran privileged there; it doesn't here"},
	{"devices", "used devices of the server, which it can't reach here"},
	{"network_mode", "used the server's own network; here it gets the project's"},
	{"pid", ""}, {"ipc", ""}, {"uts", ""}, {"userns_mode", ""}, {"cgroup", ""}, {"cgroup_parent", ""},
	{"security_opt", ""}, {"sysctls", ""}, {"runtime", ""}, {"logging", ""}, {"labels", ""},
	{"networks", ""}, {"links", ""}, {"external_links", ""}, {"volumes_from", ""}, {"profiles", ""},
	{"container_name", ""}, {"pull_policy", ""}, {"platform", ""}, {"env_file", ""}, {"develop", ""},
	{"volumes", ""}, {"configs", ""}, {"secrets", ""}, {"environment", ""}, {"ports", ""},
}

// Docker's default capabilities, and the one that's opt-in here.
var allowedCaps = map[string]bool{
	"AUDIT_WRITE": true, "CHOWN": true, "DAC_OVERRIDE": true, "FOWNER": true, "FSETID": true, "KILL": true,
	"MKNOD": true, "NET_BIND_SERVICE": true, "NET_RAW": true, "SETFCAP": true, "SETGID": true, "SETPCAP": true,
	"SETUID": true, "SYS_CHROOT": true,
}

// Ports only the app itself should reach: an address on the internet for
// them would be a mistake.
var privatePorts = map[int]string{
	5432: "Postgres", 3306: "MySQL", 6379: "Redis", 27017: "MongoDB", 11211: "Memcached", 9042: "Cassandra",
	9200: "Elasticsearch", 5672: "RabbitMQ", 1433: "SQL Server", 9092: "Kafka", 2375: "Docker",
}

var (
	secretKey   = regexp.MustCompile(`(?i)(passw|passwd|secret|token|private|credential|api_?key|access_?key|encryption|signing|salt|_key$|_pass$|^pass$|_dsn$)`)
	secretValue = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://[^/\s:@]*:[^@\s/]+@`)
	secretFile  = regexp.MustCompile(`(?i)(secret|passw|credential|token|private|\.env|\.key$|\.pem$|\.p12$|htpasswd|id_rsa|id_ed25519)`)
	variable    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	anonymous   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	hostRule    = regexp.MustCompile("Host(?:SNI)?\\(([^)]*)\\)")
	hostName    = regexp.MustCompile("[`\"']([a-zA-Z0-9.-]+\\.[a-zA-Z]{2,})[`\"']")
	plainHost   = regexp.MustCompile(`^[a-zA-Z0-9.-]+\.[a-zA-Z]{2,}$`)
	notInName   = regexp.MustCompile(`[^a-z0-9_-]+`)
	proxyPort   = regexp.MustCompile(`^traefik\.http\.services\..+\.loadbalancer\.server\.port$`)
)

// builder is Build's working state.
type builder struct {
	*App
	plan      *Plan
	volumes   map[string]any
	configs   map[string]any
	secrets   map[string]any
	copied    map[string]bool // volume keys in use
	mountedBy map[*Source]string
	keys      map[*Source]string
}

// Build makes the plan, once the sources have been measured.
func (a *App) Build() (*Plan, error) {
	b := &builder{
		App: a, plan: &Plan{Variables: map[string]string{}},
		volumes: map[string]any{}, configs: map[string]any{}, secrets: map[string]any{},
		copied: map[string]bool{}, mountedBy: map[*Source]string{}, keys: map[*Source]string{},
	}
	byService := a.containers()
	defined := asMap(a.Config["services"])
	services := map[string]any{}
	for _, name := range sortedKeys(defined) {
		c, exists := byService[name]
		switch {
		case a.Skip[name]:
			b.leave(name, "you left it out")
		case !exists:
			b.leave(name, "it isn't running there")
		case managesDocker(c):
			b.leave(name, "it works on the server's own Docker (HTTPS addresses, restarts and updates are built in here)")
		default:
			b.plan.Services = append(b.plan.Services, name)
		}
	}
	if len(b.plan.Services) == 0 {
		return nil, fmt.Errorf("nothing in %s can be moved: %s", a.Name, strings.Join(b.plan.Left, "; "))
	}
	b.variables(byService)
	b.owners(byService)
	for _, name := range b.plan.Services {
		svc, err := b.service(name, asMap(defined[name]), byService[name])
		if err != nil {
			return nil, err
		}
		services[name] = svc
	}
	b.plan.Compose = map[string]any{"services": services}
	for key, section := range map[string]map[string]any{"volumes": b.volumes, "configs": b.configs, "secrets": b.secrets} {
		if len(section) > 0 {
			b.plan.Compose[key] = section
		}
	}
	b.plan.Domains = domains(a.Containers)
	return b.plan, nil
}

func (b *builder) leave(service, why string) {
	b.plan.Left = append(b.plan.Left, service+": "+why)
}

func (b *builder) note(format string, args ...any) {
	b.plan.Notes = append(b.plan.Notes, fmt.Sprintf(format, args...))
}

// environment is a service's `environment:`, with the values its container
// really has: a variable that was only set in the shell that ran `docker
// compose up` is missing from the file.
func (b *builder) environment(name string, c Container) map[string]string {
	actual := map[string]string{}
	for _, pair := range c.Config.Env {
		key, value, _ := strings.Cut(pair, "=")
		actual[key] = value
	}
	out := map[string]string{}
	for key, value := range asMap(asMap(asMap(b.Config["services"])[name])["environment"]) {
		if have, ok := actual[key]; ok {
			out[key] = have
		} else if value != nil {
			out[key] = unescape(asString(value))
		}
	}
	return out
}

func isSecret(key, value string) bool {
	return value != "" && (secretKey.MatchString(key) || secretValue.MatchString(value))
}

// variables decides which values become project variables: the secret ones
// that every service agrees on, since a project variable has one value.
func (b *builder) variables(byService map[string]Container) {
	values := map[string]map[string]bool{}
	secret := map[string]bool{}
	for _, name := range b.plan.Services {
		for key, value := range b.environment(name, byService[name]) {
			if values[key] == nil {
				values[key] = map[string]bool{}
			}
			values[key][value] = true
			secret[key] = secret[key] || isSecret(key, value)
		}
	}
	for _, key := range sortedKeys(secret) {
		if !secret[key] || !variable.MatchString(key) {
			continue
		}
		if len(values[key]) > 1 {
			b.note("%s has a different value in different services, so it stays in the compose file, where it can be read. Give each service its own name for it to make it a project variable.", key)
			continue
		}
		for value := range values[key] {
			b.plan.Variables[key] = value
		}
	}
}

func (b *builder) service(name string, from map[string]any, c Container) (map[string]any, error) {
	svc := map[string]any{}
	for key, value := range from {
		if value != nil {
			svc[key] = unescapeAll(value)
		}
	}
	for _, d := range dropped {
		if value, ok := svc[d.key]; ok && d.note != "" && value != false {
			b.note("%s %s.", name, d.note)
		}
		delete(svc, d.key)
	}
	b.capabilities(name, svc)
	b.dependencies(svc)

	if env := b.environment(name, c); len(env) > 0 {
		out := map[string]any{}
		for key, value := range env {
			if _, isVariable := b.plan.Variables[key]; isVariable {
				value = "" // filled in from the project's variable
			}
			out[key] = value
		}
		svc["environment"] = out
	}

	if build := asMap(svc["build"]); len(build) > 0 {
		remote := asString(build["context"])
		if !strings.HasPrefix(remote, "/") {
			return nil, fmt.Errorf("%s is built from %s, which isn't a folder on the server. Push its image to a registry and use image: instead", name, remote)
		}
		dir := "builds/" + slug(name)
		clean := map[string]any{"context": "./" + dir}
		for _, key := range []string{"dockerfile", "args", "target"} {
			if v, ok := build[key]; ok {
				clean[key] = v
			}
		}
		if dockerfile := asString(build["dockerfile"]); path.IsAbs(dockerfile) {
			rel := strings.TrimPrefix(dockerfile, strings.TrimSuffix(remote, "/")+"/")
			if path.IsAbs(rel) {
				return nil, fmt.Errorf("%s's Dockerfile %s is outside its build folder %s", name, dockerfile, remote)
			}
			clean["dockerfile"] = rel
		}
		svc["build"] = clean
		delete(svc, "image")
		b.plan.Builds = append(b.plan.Builds, BuildContext{Service: name, Remote: remote, Dir: dir})
	}

	if err := b.mounts(name, svc, from, c); err != nil {
		return nil, err
	}
	b.files(name, svc, from)
	b.ports(name, svc, from, c)
	b.memory(svc, c)
	return svc, nil
}

func (b *builder) capabilities(name string, svc map[string]any) {
	var keep []any
	var lost []string
	for _, value := range asList(svc["cap_add"]) {
		cap := strings.TrimPrefix(strings.ToUpper(asString(value)), "CAP_")
		if allowedCaps[cap] {
			keep = append(keep, cap)
		} else {
			lost = append(lost, cap)
		}
	}
	delete(svc, "cap_add")
	if len(keep) > 0 {
		svc["cap_add"] = keep
	}
	if len(lost) > 0 {
		b.note("%s asks for %s, which containers can't have here. Check it works without.", name, strings.Join(lost, ", "))
	}
}

// dependencies forgets the services that stay behind.
func (b *builder) dependencies(svc map[string]any) {
	stays := map[string]bool{}
	for _, name := range b.plan.Services {
		stays[name] = true
	}
	out := map[string]any{}
	for dep, how := range asMap(svc["depends_on"]) {
		if stays[dep] {
			out[dep] = how
		}
	}
	delete(svc, "depends_on")
	if len(out) > 0 {
		svc["depends_on"] = out
	}
}

// mounts turns what's mounted in the container into volumes with the data
// to put in them, and single files into configs or secrets.
func (b *builder) mounts(name string, svc, from map[string]any, c Container) error {
	var volumes []any
	for _, v := range asList(from["volumes"]) {
		if asString(asMap(v)["type"]) == "tmpfs" {
			volumes = append(volumes, v)
		}
	}
	managed := b.managedTargets(name)
	mounts := append([]Mount{}, c.Mounts...)
	sort.Slice(mounts, func(i, j int) bool { return mounts[i].Destination < mounts[j].Destination })
	var bytes int64
	for _, m := range mounts {
		if managed[m.Destination] || m.Type == "tmpfs" {
			continue
		}
		if !b.movable(m) {
			if !strings.HasPrefix(m.Source, "/etc/") {
				b.note("%s doesn't get the server's own %s (at %s).", name, m.Source, m.Destination)
			}
			continue
		}
		s := b.sources[m.Type+":"+m.Name+m.bindSource()]
		if s == nil {
			return fmt.Errorf("%s: %s wasn't measured", name, m.Destination)
		}
		switch {
		case s.Other:
			b.note("%s doesn't get %s (at %s): it's neither a file nor a folder.", name, s.Bind, m.Destination)
		case !s.Dir:
			b.file(name, svc, s, m)
		case anonymous.MatchString(m.Name) && !s.HasData:
			// A path the image declares that nothing was ever written to.
		default:
			key := b.volume(name, s, m)
			entry := map[string]any{"type": "volume", "source": key, "target": m.Destination}
			if !m.RW {
				entry["read_only"] = true
			}
			volumes = append(volumes, entry)
			bytes += s.Bytes
		}
	}
	if len(volumes) == 0 {
		return nil
	}
	svc["volumes"] = volumes
	return b.storage(name, svc, bytes)
}

// owners picks, for each source, the service that writes to it: that one
// keeps the volume's name.
func (b *builder) owners(byService map[string]Container) {
	for _, writers := range []bool{true, false} {
		for _, name := range b.plan.Services {
			for _, m := range byService[name].Mounts {
				s := b.sources[m.Type+":"+m.Name+m.bindSource()]
				if s != nil && m.RW == writers && b.mountedBy[s] == "" {
					b.mountedBy[s] = name
				}
			}
		}
	}
}

// volume is the new project's volume for a source. Each service has its own
// disk there, so one that two services share becomes a copy for each.
func (b *builder) volume(service string, s *Source, m Mount) string {
	owner := b.mountedBy[s]
	if owner != service {
		b.note("%s and %s share %s. Here each service has its own disk, so each gets a copy and won't see the other's changes.",
			owner, service, s.label())
	} else if key, ok := b.keys[s]; ok {
		return key // mounted twice in one service
	}
	var key string
	for name, def := range asMap(b.Config["volumes"]) {
		if m.Type == "volume" && (asString(asMap(def)["name"]) == m.Name) {
			key = slug(name)
		}
	}
	if key == "" {
		key = slug(service) + "-" + slug(path.Base(m.Destination))
	}
	if owner != service {
		return b.newVolume(slug(service)+"-"+key, s)
	}
	b.keys[s] = b.newVolume(key, s)
	return b.keys[s]
}

func (s *Source) label() string {
	if s.Volume != "" {
		return "the volume " + s.Volume
	}
	return s.Bind
}

func (b *builder) newVolume(want string, s *Source) string {
	key := want
	for i := 2; b.copied[key]; i++ {
		key = fmt.Sprintf("%s-%d", want, i)
	}
	b.copied[key] = true
	b.volumes[key] = map[string]any{}
	b.plan.Copies = append(b.plan.Copies, Copy{Key: key, Source: s})
	return key
}

// storage gives a service with volumes a disk with room for its data to
// grow by half.
func (b *builder) storage(name string, svc map[string]any, bytes int64) error {
	gb := float64(bytes) / (1 << 30)
	if gb > maxStorageGB*0.9 {
		return fmt.Errorf("%s has %.1f GB of data; a service can have %d GB here at most", name, gb, maxStorageGB)
	}
	own := asMap(svc["x-cargoforge"])
	if set, ok := own["storage_limit_gb"]; ok {
		if n, err := strconv.ParseFloat(asString(set), 64); err == nil && n > gb {
			return nil
		}
	}
	out := map[string]any{}
	for k, v := range own {
		out[k] = v
	}
	out["storage_limit_gb"] = int(math.Min(maxStorageGB, math.Max(1, math.Ceil(gb*1.5))))
	svc["x-cargoforge"] = out
	return nil
}

// file is a single mounted file: a config with its text or, when it looks
// like one, a secret from a project variable.
func (b *builder) file(service string, svc map[string]any, s *Source, m Mount) {
	if s.Content == nil || !utf8.Valid(s.Content) || strings.ContainsRune(string(s.Content), 0) {
		b.note("%s doesn't get %s (at %s): only text files up to %d KB can go along on their own. Put it in the image or a volume.",
			service, s.Bind, m.Destination, MaxFileBytes/1024)
		return
	}
	entry := map[string]any{"target": m.Destination}
	if mode, err := strconv.ParseInt(s.Mode, 8, 32); err == nil {
		entry["mode"] = fmt.Sprintf("%04o", mode&0o777)
	}
	base := slug(path.Base(m.Destination))
	if secretFile.MatchString(s.Bind) {
		entry["source"] = b.secret(base, string(s.Content))
		svc["secrets"] = append(asList(svc["secrets"]), entry)
		return
	}
	entry["source"] = b.config(base, string(s.Content))
	svc["configs"] = append(asList(svc["configs"]), entry)
}

func (b *builder) config(want, content string) string {
	return unique(b.configs, want, map[string]any{"content": content})
}

func (b *builder) secret(want, content string) string {
	key := strings.ToUpper(strings.ReplaceAll(want, "-", "_"))
	if !variable.MatchString(key) {
		key = "FILE_" + key
	}
	name := key
	for i := 2; ; i++ {
		had, taken := b.plan.Variables[name]
		if !taken || had == content {
			break
		}
		name = fmt.Sprintf("%s_%d", key, i)
	}
	b.plan.Variables[name] = content
	return unique(b.secrets, want, map[string]any{"environment": name})
}

// unique adds def to section under want, or a numbered name if want is
// something else already.
func unique(section map[string]any, want string, def map[string]any) string {
	name := want
	for i := 2; ; i++ {
		had, taken := section[name]
		if !taken {
			section[name] = def
			return name
		}
		if fmt.Sprint(had) == fmt.Sprint(def) {
			return name
		}
		name = fmt.Sprintf("%s-%d", want, i)
	}
}

// files brings the service's compose secrets and configs.
func (b *builder) files(service string, svc, from map[string]any) {
	for _, kind := range []string{"secrets", "configs"} {
		for _, value := range asList(from[kind]) {
			entry := map[string]any{}
			for k, v := range asMap(value) {
				if k == "source" || k == "target" || k == "mode" {
					entry[k] = v
				}
			}
			source := asString(entry["source"])
			def := asMap(asMap(b.Config[kind])[source])
			var content string
			switch {
			case asString(def["file"]) != "":
				s := b.sources["bind:"+asString(def["file"])]
				if s == nil || s.Content == nil || !utf8.Valid(s.Content) {
					b.note("%s doesn't get %s: only text files up to %d KB can go along.", service, asString(def["file"]), MaxFileBytes/1024)
					continue
				}
				content = string(s.Content)
			case asString(def["content"]) != "":
				content = unescape(asString(def["content"]))
			case asString(def["environment"]) != "":
				b.secrets[source] = map[string]any{"environment": asString(def["environment"])}
				if _, known := b.plan.Variables[asString(def["environment"])]; !known {
					b.note("The secret %s comes from the variable %s, which isn't in the app's files. Set it with `cargoforge env set` and deploy again.", source, asString(def["environment"]))
				}
				svc[kind] = append(asList(svc[kind]), entry)
				continue
			default:
				b.note("%s doesn't get %s: it's kept outside the compose file.", service, source)
				continue
			}
			if kind == "secrets" {
				entry["source"] = b.secret(slug(source), content)
				if entry["target"] == nil {
					entry["target"] = source
				}
			} else {
				entry["source"] = b.config(slug(source), content)
				if entry["target"] == nil {
					entry["target"] = "/" + source
				}
			}
			svc[kind] = append(asList(svc[kind]), entry)
		}
	}
}

// ports keeps the published ports people should reach. Behind a reverse
// proxy that stays on the server nothing is published, so the port the
// proxy used is.
func (b *builder) ports(service string, svc, from map[string]any, c Container) {
	var ports []any
	seen := map[int]bool{}
	for _, value := range asList(from["ports"]) {
		p := asMap(value)
		target, _ := strconv.Atoi(asString(p["target"]))
		if target == 0 || seen[target] {
			continue
		}
		seen[target] = true
		if what, private := privatePorts[target]; private {
			b.note("%s's port %d (%s) isn't published here: other services reach it as %s:%d, and `cargoforge shell` gets you in.", service, target, what, service, target)
			continue
		}
		if protocol := asString(p["protocol"]); protocol == "udp" {
			b.note("%s's port %d is UDP, which has no public address here.", service, target)
			continue
		}
		if ip := asString(p["host_ip"]); strings.HasPrefix(ip, "127.") || ip == "::1" {
			b.note("%s's port %d was only open on the server itself. Here it gets a public address.", service, target)
		}
		ports = append(ports, strconv.Itoa(target))
	}
	if len(ports) == 0 {
		port, behind := proxiedPort(c)
		if behind && port == 0 {
			b.note("%s was reached through the reverse proxy, on a port that isn't written down. Add it under ports: in the new compose file to give it an address.", service)
		}
		if port != 0 {
			b.note("%s was reached through the reverse proxy; here its port %d gets its own address.", service, port)
			ports = append(ports, strconv.Itoa(port))
		}
	}
	if len(ports) > 0 {
		svc["ports"] = ports
	}
}

// proxiedPort is the port a reverse proxy on the server sent visitors to,
// from Traefik's labels or nginx-proxy's variables, or 0 if it can't be
// told, and whether it was behind one at all.
func proxiedPort(c Container) (port int, behind bool) {
	for key, value := range c.Config.Labels {
		if proxyPort.MatchString(key) {
			if port, err := strconv.Atoi(strings.TrimSpace(value)); err == nil {
				return port, true
			}
		}
		if strings.HasPrefix(key, "traefik.http.routers.") || (key == "caddy" && value != "") {
			behind = true
		}
	}
	for _, pair := range c.Config.Env {
		key, value, _ := strings.Cut(pair, "=")
		if key == "VIRTUAL_PORT" {
			if port, err := strconv.Atoi(value); err == nil {
				return port, true
			}
		}
		behind = behind || (key == "VIRTUAL_HOST" && value != "")
	}
	if !behind {
		return 0, false
	}
	var exposed []int
	for spec := range c.Config.ExposedPorts {
		number, protocol, _ := strings.Cut(spec, "/")
		if port, err := strconv.Atoi(number); err == nil && protocol != "udp" {
			exposed = append(exposed, port)
		}
	}
	if len(exposed) == 1 {
		return exposed[0], true
	}
	return 0, true
}

// memory gives a service without a limit that already uses most of the
// default one enough to keep running.
func (b *builder) memory(svc map[string]any, c Container) {
	used := b.MemoryMB[c.ID]
	deploy := asMap(svc["deploy"])
	limits := asMap(asMap(deploy["resources"])["limits"])
	if limits["memory"] != nil || svc["mem_limit"] != nil || used < defaultMemoryMB*7/10 {
		return
	}
	mb := int(math.Min(maxMemoryMB, math.Ceil(float64(used)*1.5/256)*256))
	out := map[string]any{}
	for k, v := range deploy {
		out[k] = v
	}
	newLimits := map[string]any{"memory": fmt.Sprintf("%dM", mb)}
	for k, v := range limits {
		newLimits[k] = v
	}
	out["resources"] = map[string]any{"limits": newLimits}
	svc["deploy"] = out
}

// domains are the names the server's reverse proxy answered for.
func domains(containers []Container) []string {
	found := map[string]bool{}
	for _, c := range containers {
		for key, value := range c.Config.Labels {
			if strings.HasPrefix(key, "traefik.") {
				for _, rule := range hostRule.FindAllStringSubmatch(value, -1) {
					for _, host := range hostName.FindAllStringSubmatch(rule[1], -1) {
						found[host[1]] = true
					}
				}
			}
		}
		for _, pair := range c.Config.Env {
			if value, ok := strings.CutPrefix(pair, "VIRTUAL_HOST="); ok {
				for _, host := range splitList(value) {
					if plainHost.MatchString(host) {
						found[host] = true
					}
				}
			}
		}
	}
	return sortedKeys(found)
}

func slug(s string) string {
	s = strings.Trim(notInName.ReplaceAllString(strings.ToLower(s), "-"), "-_")
	if s == "" {
		return "data"
	}
	return s
}

// unescape undoes `docker compose config`'s $$ for a literal $.
func unescape(s string) string { return strings.ReplaceAll(s, "$$", "$") }

func unescapeAll(v any) any {
	return mapStrings(v, func(s string) any { return unescape(s) })
}

// Escape is unescape's opposite for the whole file, for a server that
// interpolates compose files.
func Escape(v any) any {
	return mapStrings(v, func(s string) any { return strings.ReplaceAll(s, "$", "$$") })
}

// YAML writes the compose file. yaml.v3 writes a string of several lines as
// a block, and one that starts with a space or an empty line comes out as a
// block it can't read back, so those are written in quotes.
func YAML(v any) ([]byte, error) {
	return yaml.Marshal(mapStrings(v, func(s string) any {
		first, _ := utf8.DecodeRuneInString(s)
		if !unicode.IsSpace(first) || !strings.Contains(s, "\n") {
			return s
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Style: yaml.DoubleQuotedStyle, Value: s}
	}))
}

func mapStrings(v any, f func(string) any) any {
	switch v := v.(type) {
	case string:
		return f(v)
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, item := range v {
			out[k] = mapStrings(item, f)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, item := range v {
			out[i] = mapStrings(item, f)
		}
		return out
	}
	return v
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func asString(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case string:
		return v
	case json.Number:
		return v.String()
	}
	return fmt.Sprint(v)
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
