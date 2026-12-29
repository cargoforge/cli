package compose

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

// A service that is a WASI HTTP component (docs/wasm-services.md), for `dev`:
// the same Dockerfile as the servers' (worker/agent/build/wasm.py) and the
// same command (backend app/services/compose/wasm.py). The files in testdata
// hold both sides to that.

const (
	wasmtimeVersion = "48.0.12"
	wasmtimeAMD64   = "50fc09d7356bd368635c4a07d709ff2fa74f0d8bae941c1cd5ef1a15005b71f4"
	wasmtimeARM64   = "108963c89c36b3a96909d08b6b04f987c36b58230d9cce4110cf3c6a1470f1cd"
	wasmBase        = "public.ecr.aws/docker/library/alpine:3.22"
	wasmDefaultPort = 8080
	// What a component gets when the file sets no limit.
	wasmCPUs   = "0.25"
	wasmMemory = "128M"
)

var (
	wasmPath    = regexp.MustCompile(`^/?[A-Za-z0-9_@+][A-Za-z0-9._@+-]*(/[A-Za-z0-9_@+][A-Za-z0-9._@+-]*)*$`)
	heredocMark = regexp.MustCompile(`<<-?\s*["']?([A-Za-z_][A-Za-z0-9_]*)`)
)

const wasmTemplate = `FROM {base} AS cargoforge-wasmtime
RUN apk add --no-cache libgcc
RUN set -e; \
    case "$(uname -m)" in \
      x86_64) sum={x86_64} ;; \
      aarch64) sum={aarch64} ;; \
      *) echo "no Wasmtime for $(uname -m)"; exit 1 ;; \
    esac; \
    name="wasmtime-v{version}-$(uname -m)-musl"; \
    wget -q -O /tmp/wasmtime.tar.xz \
      "https://github.com/bytecodealliance/wasmtime/releases/download/v{version}/$name.tar.xz"; \
    echo "$sum  /tmp/wasmtime.tar.xz" | sha256sum -c -; \
    tar -xJf /tmp/wasmtime.tar.xz -C /tmp; \
    mv "/tmp/$name/wasmtime" /usr/local/bin/wasmtime
COPY {copy_from}{component} /tmp/component.wasm
RUN set -e; \
    if [ "$(od -An -tx1 -N8 /tmp/component.wasm | tr -d ' \n')" != 0061736d0d000100 ]; then \
      echo "{component} isn't a WebAssembly component: build it for wasm32-wasip2"; exit 1; \
    fi; \
    wasmtime compile -W epoch-interruption=y --target "$(uname -m)-unknown-linux-musl" \
      -o /component.cwasm /tmp/component.wasm

FROM {base}
COPY --from=cargoforge-wasmtime /usr/lib/libgcc_s.so.1 /usr/lib/
COPY --from=cargoforge-wasmtime /usr/local/bin/wasmtime /usr/local/bin/
COPY --from=cargoforge-wasmtime /component.cwasm /
STOPSIGNAL SIGINT
ENTRYPOINT ["/usr/local/bin/wasmtime"]
`

// WasmDockerfile is the Dockerfile for a component: in the build's folder,
// or (a path from the root) in the image own makes.
func WasmDockerfile(component, own string) (string, error) {
	if !wasmPath.MatchString(component) {
		return "", fmt.Errorf("x-cargoforge.wasm: %q isn't a path to a .wasm file", component)
	}
	before, from := "", ""
	if strings.HasPrefix(component, "/") {
		stages := countStages(own)
		if stages == 0 {
			return "", fmt.Errorf("x-cargoforge.wasm: %s is a path in the image a Dockerfile makes, and there's no Dockerfile. For a file in the folder, write it without the first '/'", component)
		}
		before = strings.TrimRight(own, "\n") + "\n\n"
		from = fmt.Sprintf("--from=%d ", stages-1)
	}
	return before + strings.NewReplacer(
		"{base}", wasmBase, "{version}", wasmtimeVersion, "{x86_64}", wasmtimeAMD64,
		"{aarch64}", wasmtimeARM64, "{copy_from}", from, "{component}", component,
	).Replace(wasmTemplate), nil
}

// countStages counts a Dockerfile's FROM instructions, not the lines that
// look like one inside another instruction or a here-document.
func countStages(dockerfile string) int {
	stages := 0
	var ends []string
	continued := false
	for _, line := range strings.Split(dockerfile, "\n") {
		text := strings.TrimSpace(line)
		if len(ends) > 0 {
			if text == ends[0] {
				ends = ends[1:]
			}
			continue
		}
		if !continued && (text == "" || strings.HasPrefix(text, "#")) {
			continue
		}
		if word, _, _ := strings.Cut(text, " "); !continued && strings.EqualFold(word, "FROM") {
			stages++
		}
		continued = strings.HasSuffix(text, `\`)
		if !strings.HasPrefix(text, "#") {
			for _, mark := range heredocMark.FindAllStringSubmatch(text, -1) {
				ends = append(ends, mark[1])
			}
		}
	}
	return stages
}

// WasmCommand is what the container runs: Wasmtime, on the port the service
// publishes, with the folders it may see.
func WasmCommand(port int, folders []string) []string {
	command := []string{
		"serve", "--allow-precompiled", "--no-logging-prefix",
		"--addr", "0.0.0.0:" + strconv.Itoa(port),
		"-W", "timeout=120s",
		"-S", "cli=y,inherit-env=y,inherit-network=y,allow-ip-name-lookup=y",
	}
	for _, folder := range folders {
		command = append(command, "--dir", folder+"::"+folder)
	}
	return append(command, "/component.cwasm")
}

// wasmOverride is what `dev` adds to a service with x-cargoforge.wasm. The
// Dockerfile goes into folder.
func wasmOverride(name string, svc map[string]any, component, composeDir, folder string) (map[string]any, error) {
	context, ok := buildContext(svc["build"])
	if !ok {
		return nil, fmt.Errorf("%s: x-cargoforge.wasm needs a build: with the folder the component is in", name)
	}
	if svc["command"] != nil || svc["entrypoint"] != nil {
		return nil, fmt.Errorf("%s: a service with x-cargoforge.wasm can't have a command or an entrypoint", name)
	}
	if !filepath.IsAbs(context) {
		context = filepath.Join(composeDir, context)
	}
	own := ""
	if strings.HasPrefix(component, "/") {
		dockerfile, _ := mapping(svc["build"])["dockerfile"].(string)
		if dockerfile == "" {
			dockerfile = "Dockerfile"
		}
		data, err := os.ReadFile(filepath.Join(context, filepath.FromSlash(dockerfile)))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		own = string(data)
	}
	text, err := WasmDockerfile(component, own)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return nil, err
	}
	file, err := filepath.Abs(filepath.Join(folder, name+".Dockerfile"))
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(file, []byte(text), 0o644); err != nil {
		return nil, err
	}
	return map[string]any{
		"build":   map[string]any{"context": context, "dockerfile": file},
		"command": WasmCommand(firstPort(svc["ports"]), mountTargets(svc["volumes"])),
	}, nil
}

// firstPort is the container's side of the first published port.
func firstPort(ports any) int {
	list, _ := ports.([]any)
	if len(list) == 0 {
		return wasmDefaultPort
	}
	text := fmt.Sprint(list[0])
	if long := mapping(list[0]); long != nil {
		text = fmt.Sprint(long["target"])
	}
	text, _, _ = strings.Cut(text, "/")
	if port, err := strconv.Atoi(text[strings.LastIndex(text, ":")+1:]); err == nil {
		return port
	}
	return wasmDefaultPort
}

func mountTargets(volumes any) []string {
	var folders []string
	list, _ := volumes.([]any)
	for _, v := range list {
		if long := mapping(v); long != nil {
			if target, ok := long["target"].(string); ok {
				folders = append(folders, target)
			}
			continue
		}
		parts := strings.Split(fmt.Sprint(v), ":")
		target := parts[0]
		if len(parts) > 1 {
			target = parts[1]
		}
		folders = append(folders, target)
	}
	return folders
}
