package move

import (
	"archive/tar"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// The shell scripts that run on the server, sent to `sh -s` on standard
// input: nothing is installed there, and no address or secret shows up in
// its process list. Every value goes through quote().

// Exit codes the scripts use to say what's wrong.
const (
	ExitNoDocker  = 41
	ExitNoCompose = 42
	ExitNoApp     = 43
	ExitNoHelper  = 44
)

// The helper container's image: a shell, tar and curl. Docker Hub limits
// how much an address may pull, so there are other places to get it.
var helperImages = []string{
	"curlimages/curl:8.11.1",
	"quay.io/curl/curl:8.11.1",
	"mirror.gcr.io/curlimages/curl:8.11.1",
}

const prelude = `set -u
if docker ps >/dev/null 2>&1; then D="docker"
elif sudo -n docker ps >/dev/null 2>&1; then D="sudo -n docker"
else exit 41
fi
`

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func quoteAll(list []string) string {
	out := make([]string, len(list))
	for i, s := range list {
		out[i] = quote(s)
	}
	return strings.Join(out, " ")
}

// ListScript lists the server's running Compose apps.
func ListScript() string {
	return prelude + `$D compose version >/dev/null 2>&1 || exit 42
$D compose ls --format json </dev/null
`
}

// Listed is one app of ListScript.
type Listed struct {
	Name   string
	Status string
}

// ParseList reads ListScript's output.
func ParseList(out []byte) ([]Listed, error) {
	var apps []Listed
	if err := json.Unmarshal(out, &apps); err != nil {
		return nil, fmt.Errorf("couldn't read the server's list of apps: %w", err)
	}
	return apps, nil
}

// InspectScript describes an app's containers.
func InspectScript(app string) string {
	return prelude + `ids=$($D ps -aq --filter label=com.docker.compose.project=` + quote(app) + ` --filter label=com.docker.compose.oneoff=False </dev/null)
[ -n "$ids" ] || exit 43
$D inspect $ids </dev/null
`
}

// ParseInspect reads InspectScript's output.
func ParseInspect(out []byte) ([]Container, error) {
	var containers []Container
	if err := json.Unmarshal(out, &containers); err != nil {
		return nil, fmt.Errorf("couldn't read the app's containers: %w", err)
	}
	return containers, nil
}

// ConfigScript prints the app's compose file as Compose understands it.
func ConfigScript(app string, c Container) string {
	args := []string{"-p", app, "--project-directory", c.WorkingDir()}
	for _, f := range c.EnvFiles() {
		args = append(args, "--env-file", f)
	}
	for _, f := range c.ConfigFiles() {
		args = append(args, "-f", f)
	}
	args = append(args, "--profile", "*", "config", "--format", "json")
	return prelude + "$D compose " + quoteAll(args) + " </dev/null\n"
}

// ParseConfig reads ConfigScript's output.
func ParseConfig(out []byte) (map[string]any, error) {
	d := json.NewDecoder(bytes.NewReader(out))
	d.UseNumber()
	var config map[string]any
	if err := d.Decode(&config); err != nil {
		return nil, fmt.Errorf("couldn't read the app's compose file: %w", err)
	}
	return plainNumbers(config).(map[string]any), nil
}

// plainNumbers turns json.Number into int or float, which YAML writes as
// numbers.
func plainNumbers(v any) any {
	switch v := v.(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
		f, _ := v.Float64()
		return f
	case map[string]any:
		for k, item := range v {
			v[k] = plainNumbers(item)
		}
	case []any:
		for i, item := range v {
			v[i] = plainNumbers(item)
		}
	}
	return v
}

// MemoryScript prints what the containers use now, one "ID USAGE" each.
func MemoryScript(ids []string) string {
	return prelude + "$D stats --no-stream --no-trunc --format '{{.ID}} {{.MemUsage}}' " + quoteAll(ids) + " </dev/null\n"
}

var memoryUse = regexp.MustCompile(`^([0-9a-f]+) ([0-9.]+)([KMG]iB|B)`)

// ParseMemory reads MemoryScript's output, in MB by container.
func ParseMemory(out []byte) map[string]int {
	units := map[string]float64{"B": 1.0 / (1 << 20), "KiB": 1.0 / 1024, "MiB": 1, "GiB": 1024}
	use := map[string]int{}
	for _, line := range strings.Split(string(out), "\n") {
		if m := memoryUse.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseFloat(m[2], 64)
			use[m[1]] = int(n * units[m[3]])
		}
	}
	return use
}

func pullHelper() string {
	return `H=
for i in ` + strings.Join(helperImages, " ") + `; do
  if $D image inspect "$i" >/dev/null 2>&1 || $D pull -q "$i" </dev/null >/dev/null 2>&1; then H=$i; break; fi
done
[ -n "$H" ] || exit 44
`
}

func helper(extra string, sources []*Source, script string) string {
	var mounts strings.Builder
	for _, s := range sources {
		mounts.WriteString(" --mount " + quote(s.MountArg()))
	}
	return `$D run --rm -i --user 0:0 --entrypoint sh ` + extra + mounts.String() + ` "$H" -s <<'CARGOFORGE_END'
` + script + `CARGOFORGE_END
`
}

// MeasureScript says what each source is, how big, and what's in the small
// files, and how much disk is free for the copy.
func MeasureScript(work string, sources []*Source) string {
	var in strings.Builder
	in.WriteString("echo \"free $(df -k /work | tail -n 1 | awk '{print $(NF-2)}')\"\n")
	for _, s := range sources {
		fmt.Fprintf(&in, `p=%s
if [ -d "$p" ]; then
  some=no; [ -n "$(find "$p" ! -type d | head -n 1)" ] && some=yes
  echo "%d dir $(du -sk "$p" | cut -f1) $some"
elif [ -f "$p" ]; then
  size=$(stat -c %%s "$p"); text=
  [ "$size" -le %d ] && text=$(base64 "$p" | tr -d '\n')
  echo "%d file $size $(stat -c %%a "$p") $text"
else echo "%d other"
fi
`, s.Path(), s.Index, MaxFileBytes, s.Index, s.Index)
	}
	return prelude + pullHelper() + "$D volume create " + quote(work) + " >/dev/null </dev/null\n" +
		helper("--network none -v "+quote(work+":/work"), sources, in.String())
}

// ParseMeasure fills in the sources and returns the free disk space.
func ParseMeasure(out []byte, sources []*Source) (free int64, err error) {
	seen := 0
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		if f[0] == "free" {
			kb, _ := strconv.ParseInt(f[1], 10, 64)
			free = kb * 1024
			continue
		}
		i, convErr := strconv.Atoi(f[0])
		if convErr != nil || i < 0 || i >= len(sources) {
			continue
		}
		s := sources[i]
		seen++
		switch {
		case f[1] == "dir" && len(f) >= 4:
			kb, _ := strconv.ParseInt(f[2], 10, 64)
			s.Dir, s.Bytes, s.HasData = true, kb*1024, f[3] == "yes"
		case f[1] == "file" && len(f) >= 4:
			s.Bytes, _ = strconv.ParseInt(f[2], 10, 64)
			s.Mode, s.HasData = f[3], true
			if s.Bytes <= MaxFileBytes {
				text := ""
				if len(f) > 4 {
					text = f[4]
				}
				if s.Content, err = base64.StdEncoding.DecodeString(text); err != nil {
					return 0, fmt.Errorf("couldn't read %s: %w", s.Bind, err)
				}
			}
		default:
			s.Other = true
		}
	}
	if seen != len(sources) {
		return 0, errors.New("couldn't look at all of the app's data on the server")
	}
	return free, nil
}

// PackScript pauses the app, copies its volumes into one archive in the
// work volume, and lets the app go on (or stops it). The archive is what a
// project's volumes are loaded from (docs/data-loads.md): one tar per
// volume inside a tar. The inner sizes are only known afterwards, so their
// headers are left blank for SendScript, which saves a second copy on disk.
func PackScript(work string, ids []string, copies []Copy, stop bool) string {
	after := "$D unpause $ids >/dev/null 2>&1"
	if stop {
		after += "; [ \"${ok:-}\" = 1 ] && $D stop $ids >/dev/null 2>&1 </dev/null"
	}
	var in strings.Builder
	in.WriteString("set -e\ncd /work\n: > data.tar\n")
	var sources []*Source
	used := map[*Source]bool{}
	for _, c := range copies {
		if !used[c.Source] {
			used[c.Source] = true
			sources = append(sources, c.Source)
		}
		dir := strings.TrimSuffix(c.Source.Path(), "/volume-data")
		// Sockets (mysqld.sock) can't be archived, and mean nothing later.
		fmt.Fprintf(&in, `at=$(stat -c %%s data.tar)
head -c 512 /dev/zero >> data.tar
(cd %s && find volume-data -type s) > /tmp/skip
tar -cf - -X /tmp/skip -C %s volume-data >> data.tar
size=$(($(stat -c %%s data.tar) - at - 512))
[ $((size %% 512)) = 0 ]
echo "%s $at $size"
`, dir, dir, c.Key)
	}
	script := prelude + pullHelper() + "ids=" + quote(strings.Join(ids, " ")) + "\n"
	if len(ids) > 0 {
		script += `resume() { ` + after + `; }
trap 'resume' EXIT
trap 'exit 1' HUP INT TERM
$D pause $ids >/dev/null </dev/null || exit 1
`
	}
	return script + helper("--network none -v "+quote(work+":/work"), sources, in.String()) + "status=$?\n[ $status = 0 ] && ok=1\nexit $status\n"
}

// Packed is one volume's place in the archive.
type Packed struct {
	Key       string
	At, Bytes int64
}

// ParsePack reads PackScript's output.
func ParsePack(out []byte, copies []Copy) ([]Packed, error) {
	var packed []Packed
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		var p Packed
		if n, _ := fmt.Sscanf(line, "%s %d %d", &p.Key, &p.At, &p.Bytes); n == 3 {
			packed = append(packed, p)
		}
	}
	if len(packed) != len(copies) {
		return nil, errors.New("the server didn't copy every volume")
	}
	return packed, nil
}

// ArchiveBytes is the finished archive's size.
func ArchiveBytes(packed []Packed) int64 {
	var end int64
	for _, p := range packed {
		end = p.At + 512 + p.Bytes
	}
	return end + 1024
}

// SendScript finishes the archive and uploads it, straight from the server.
func SendScript(work, url string, packed []Packed) (string, error) {
	var in strings.Builder
	in.WriteString("set -e\ncd /work\n")
	for _, p := range packed {
		var header bytes.Buffer
		if err := tar.NewWriter(&header).WriteHeader(&tar.Header{
			Name: p.Key + ".tar", Mode: 0o600, Size: p.Bytes, Typeflag: tar.TypeReg, Format: tar.FormatGNU,
		}); err != nil {
			return "", err
		}
		if header.Len() != 512 {
			return "", fmt.Errorf("the volume name %s is too long", p.Key)
		}
		fmt.Fprintf(&in, "echo %s | base64 -d | dd of=data.tar bs=512 seek=%d conv=notrunc 2>/dev/null\n",
			base64.StdEncoding.EncodeToString(header.Bytes()), p.At/512)
	}
	in.WriteString("head -c 1024 /dev/zero >> data.tar\n")
	in.WriteString("printf 'url = \"%s\"\\n' " + quote(url) + " > /tmp/to\n")
	in.WriteString("curl -sS --fail --retry 3 -K /tmp/to -T data.tar -o /dev/null 1>&2\n")
	return prelude + pullHelper() + helper("--network host -v "+quote(work+":/work"), nil, in.String()), nil
}

// CleanScript removes what the move left on the server. ids are let go on,
// in case the copy was cut off while they were paused, or started again if
// a move that failed had stopped them.
func CleanScript(work string, ids []string, start bool) string {
	script := prelude
	if len(ids) > 0 {
		script += "$D unpause " + quoteAll(ids) + " >/dev/null 2>&1 </dev/null\n"
		if start {
			script += "$D start " + quoteAll(ids) + " >/dev/null 2>&1 </dev/null\n"
		}
	}
	return script + "$D volume rm -f " + quote(work) + " >/dev/null 2>&1 </dev/null\nexit 0\n"
}

// ContextScript sends a build's folder as a tar.
func ContextScript(dir string) string {
	return "cd " + quote(dir) + " 2>/dev/null || cd_failed=1\n" +
		"[ -z \"${cd_failed:-}\" ] || exit 45\n" +
		"tar -cf - --exclude=./.git . </dev/null\n"
}
