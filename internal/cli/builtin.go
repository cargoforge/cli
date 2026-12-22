package cli

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// The built-in runtime: when no container engine is running, `cargoforge
// dev` runs the app in a small Linux VM it manages itself, with Docker
// inside. Containers need a Linux kernel, so on macOS (and for this, on
// Linux too) something has to boot one; the CLI uses Lima
// (https://lima-vm.io), downloaded once at a pinned version and checked
// against the hashes below. Everything lives in ~/.cargoforge
// (CARGOFORGE_HOME): Lima itself, and LIMA_HOME with the VM's disk.
//
// The VM mounts the home folder at the same path, so a project's compose
// file and build contexts are where Compose expects them, and Lima forwards
// every port a container publishes to localhost on the host.

const (
	limaVersion  = "2.2.0"
	limaInstance = "cargoforge"
)

// limaSHA256 are the release's SHA256SUMS for the archives the CLI uses.
var limaSHA256 = map[string]string{
	"lima-2.2.0-Darwin-arm64.tar.gz":  "bbdef91774885a0d05f7b048c4eb89ae2bcf3a0c252ae7ca7934e63df76d93c3",
	"lima-2.2.0-Darwin-x86_64.tar.gz": "0d6f99c19f6e4bc3c92730c4c29d929e6927f0cb0a0ba1a84383367135a8ff31",
	"lima-2.2.0-Linux-aarch64.tar.gz": "7c6a09c6844f55f811e9b7b2b60a6070a512c696c8ec752dfdb3c8ed50ed0364",
	"lima-2.2.0-Linux-x86_64.tar.gz":  "a0ea1ccf6b7335a900adb5f8d2b8384457965fecb1ba72f09b4e3e46d12f424a",
}

// limaTemplate is the VM: Lima's own Docker template, with the home folder
// writable (the template mounts it read-only) and file change events passed
// through, so Compose's watch sees a save on the host.
//
// Docker runs as root in the VM (docker-rootful), not rootless. The home
// folder is shared over 9p (QEMU) or virtiofs (macOS), served by a process
// running as you, so a file there can only belong to you. Lima gives the VM's
// user your uid, so with rootful Docker a container's uid 1000 is your uid
// 1000 and `chown 1000:1000 ./data` works, as it does with Docker on Linux.
// Rootless Docker maps container uids into a subuid range, and chown to any
// of them is refused. The VM is the isolation boundary either way.
//
// It has %d CPUs and %s GiB of memory: vmSize, for this machine.
const limaTemplate = `# CargoForge's built-in runtime for ` + "`cargoforge dev`" + `. Written by the CLI.
minimumLimaVersion: 2.0.0
base: template:docker-rootful
cpus: %d
memory: "%sGiB"
mounts:
- location: "~"
  writable: true
mountInotify: true
`

// cargoforgeHome is ~/.cargoforge, or CARGOFORGE_HOME. Kept short on
// purpose: Lima puts sockets under it, and a Unix socket's path is limited
// to about 100 bytes.
func cargoforgeHome() (string, error) {
	if dir := os.Getenv("CARGOFORGE_HOME"); dir != "" {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".cargoforge"), nil
}

// limaArchive is the release archive for this machine, or why there's none.
func limaArchive() (string, error) {
	var osName, arch string
	switch runtime.GOOS {
	case "darwin":
		osName = "Darwin"
	case "linux":
		osName = "Linux"
	default:
		return "", errors.New("the built-in runtime runs on macOS and Linux; on Windows, install Docker Desktop, Rancher Desktop or Podman Desktop")
	}
	switch runtime.GOARCH {
	case "arm64":
		arch = "arm64"
		if osName == "Linux" {
			arch = "aarch64"
		}
	case "amd64":
		arch = "x86_64"
	default:
		return "", fmt.Errorf("the built-in runtime doesn't run on %s", runtime.GOARCH)
	}
	return fmt.Sprintf("lima-%s-%s-%s.tar.gz", limaVersion, osName, arch), nil
}

// builtinSupported says whether this machine can run the built-in runtime
// at all (no download needed to tell).
func builtinSupported() error {
	_, err := limaArchive()
	return err
}

// limaDownloadURL is where the release archives are; CARGOFORGE_LIMA_URL
// replaces it (a mirror, or tests).
func limaDownloadURL(name string) string {
	base := os.Getenv("CARGOFORGE_LIMA_URL")
	if base == "" {
		base = "https://github.com/lima-vm/lima/releases/download/v" + limaVersion
	}
	return strings.TrimSuffix(base, "/") + "/" + name
}

type limaPaths struct {
	limactl string
	home    string // LIMA_HOME
	env     []string
}

func builtinPaths() (*limaPaths, error) {
	home, err := cargoforgeHome()
	if err != nil {
		return nil, err
	}
	p := &limaPaths{
		limactl: filepath.Join(home, "lima-"+limaVersion, "bin", "limactl"),
		home:    filepath.Join(home, "lima"),
	}
	p.env = []string{"LIMA_HOME=" + p.home}
	return p, nil
}

// installLima downloads and unpacks Lima into ~/.cargoforge/lima-VERSION,
// unless it's there already.
func (a *App) installLima(ctx context.Context, p *limaPaths) error {
	if fileExists(p.limactl) {
		return nil
	}
	name, err := limaArchive()
	if err != nil {
		return err
	}
	want, ok := limaSHA256[name]
	if !ok {
		return fmt.Errorf("no checksum for %s", name)
	}
	a.printf("Downloading the built-in runtime (Lima %s, about 25 MB)...\n", limaVersion)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, limaDownloadURL(name), nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("couldn't download Lima: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("couldn't download Lima: %s", resp.Status)
	}
	tmp, err := os.CreateTemp("", "cargoforge-lima-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	sum := sha256.New()
	body := &countedReader{r: resp.Body}
	defer a.waitingFor(func() string { return body.label("Downloading", resp.ContentLength) })()
	if _, err := io.Copy(io.MultiWriter(tmp, sum), body); err != nil {
		return fmt.Errorf("couldn't download Lima: %w", err)
	}
	if got := hex.EncodeToString(sum.Sum(nil)); got != want {
		return fmt.Errorf("the Lima download doesn't match its checksum (got %s); not using it", got)
	}
	if _, err := tmp.Seek(0, io.SeekStart); err != nil {
		return err
	}
	dest := filepath.Dir(filepath.Dir(p.limactl))
	staging := dest + ".partial"
	_ = os.RemoveAll(staging)
	if err := untarGz(tmp, staging); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("couldn't unpack Lima: %w", err)
	}
	if err := os.Rename(staging, dest); err != nil {
		_ = os.RemoveAll(staging)
		return err
	}
	return nil
}

// untarGz unpacks a .tar.gz into dest, refusing anything that would land
// outside it. Symlinks are kept only when they point inside.
func untarGz(r io.Reader, dest string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		target, err := safeJoin(dest, h.Name)
		if err != nil {
			return err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if err := writeFileFrom(target, tr, os.FileMode(h.Mode).Perm()|0o600); err != nil {
				return err
			}
		case tar.TypeSymlink:
			if filepath.IsAbs(h.Linkname) {
				continue
			}
			if _, err := safeJoin(dest, filepath.Join(filepath.Dir(h.Name), h.Linkname)); err != nil {
				continue
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			_ = os.Symlink(h.Linkname, target)
		}
	}
}

// safeJoin is dest/name, or an error when name would leave dest.
func safeJoin(dest, name string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(name))
	if filepath.IsAbs(clean) || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("archive entry %q is outside the folder", name)
	}
	return filepath.Join(dest, clean), nil
}

func writeFileFrom(target string, r io.Reader, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

type limaInstanceInfo struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	CPUs   int    `json:"cpus"`
	Memory int64  `json:"memory"` // bytes
}

// limaStatus is the VM's status ("Running", "Stopped"...), or "" if it
// doesn't exist yet.
func (a *App) limaStatus(ctx context.Context, p *limaPaths) (string, error) {
	info, err := a.limaInfo(ctx, p)
	return info.Status, err
}

// limaInfo is the VM as `limactl list` reports it; Status is "" if it
// doesn't exist yet.
func (a *App) limaInfo(ctx context.Context, p *limaPaths) (limaInstanceInfo, error) {
	out, err := a.probeEnv(ctx, "", p.env, p.limactl, "list", "--json")
	if err != nil {
		return limaInstanceInfo{}, fmt.Errorf("the built-in runtime didn't answer (limactl list): %w", err)
	}
	// One JSON object per line, one per instance.
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var info limaInstanceInfo
		if json.Unmarshal([]byte(line), &info) == nil && info.Name == limaInstance {
			return info, nil
		}
	}
	return limaInstanceInfo{}, nil
}

// The VM's size. Lima's own default is min(4 GiB, half the machine's
// memory) and min(4, its cores), which is a lot to hold on a laptop for an
// app or two: QEMU and Apple's hypervisor rarely give memory back once the
// VM's Linux has used it (for its page cache, mostly). So the default is
// an eighth of the machine's memory, between 2 and 4 GiB, and half its
// cores, between 1 and 4. CARGOFORGE_VM_MEMORY (GiB) and CARGOFORGE_VM_CPUS
// replace them, and `cargoforge dev runtime resize` changes an existing VM.
const (
	minVMMemoryGiB = 2.0
	maxVMMemoryGiB = 4.0
	maxVMCPUs      = 4
)

// defaultVMSize is the size for a machine with this much memory (bytes, 0
// if unknown) and this many cores.
func defaultVMSize(totalMemory uint64, cores int) (cpus int, memGiB float64) {
	cpus = cores / 2
	if cpus < 1 {
		cpus = 1
	}
	if cpus > maxVMCPUs {
		cpus = maxVMCPUs
	}
	memGiB = maxVMMemoryGiB
	if totalMemory > 0 {
		// An eighth, rounded down to half a GiB.
		memGiB = float64(int(float64(totalMemory)/(1<<30)/8*2)) / 2
	}
	if memGiB < minVMMemoryGiB {
		memGiB = minVMMemoryGiB
	}
	if memGiB > maxVMMemoryGiB {
		memGiB = maxVMMemoryGiB
	}
	return cpus, memGiB
}

// vmSize is the size a new VM gets: CARGOFORGE_VM_CPUS and
// CARGOFORGE_VM_MEMORY, else the default for this machine.
func (a *App) vmSize(ctx context.Context) (int, float64, error) {
	cpus, mem := defaultVMSize(a.totalMemory(ctx), runtime.NumCPU())
	if v := os.Getenv("CARGOFORGE_VM_CPUS"); v != "" {
		n, err := parseVMCPUs(v)
		if err != nil {
			return 0, 0, fmt.Errorf("CARGOFORGE_VM_CPUS: %w", err)
		}
		cpus = n
	}
	if v := os.Getenv("CARGOFORGE_VM_MEMORY"); v != "" {
		m, err := parseVMMemory(v)
		if err != nil {
			return 0, 0, fmt.Errorf("CARGOFORGE_VM_MEMORY: %w", err)
		}
		mem = m
	}
	return cpus, mem, nil
}

func parseVMCPUs(v string) (int, error) {
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < 1 || n > runtime.NumCPU() {
		return 0, fmt.Errorf("%q isn't a number of CPUs between 1 and %d", v, runtime.NumCPU())
	}
	return n, nil
}

// parseVMMemory reads a size in GiB: "3", "2.5", "3G", "3GiB" or "3072M".
func parseVMMemory(v string) (float64, error) {
	s := strings.ToLower(strings.TrimSpace(v))
	div := 1.0
	switch {
	case strings.HasSuffix(s, "gib"):
		s = strings.TrimSuffix(s, "gib")
	case strings.HasSuffix(s, "gb"), strings.HasSuffix(s, "g"):
		s = strings.TrimRight(s, "gb")
	case strings.HasSuffix(s, "mib"):
		s, div = strings.TrimSuffix(s, "mib"), 1024
	case strings.HasSuffix(s, "mb"), strings.HasSuffix(s, "m"):
		s, div = strings.TrimRight(s, "mb"), 1024
	}
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	if err != nil || f/div < 1 || f/div > 1024 {
		return 0, fmt.Errorf("%q isn't a memory size between 1 GiB and 1024 GiB (like 3, 2.5G or 3072M)", v)
	}
	return f / div, nil
}

func formatGiB(f float64) string {
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// totalMemory is the machine's memory in bytes, or 0 if it can't tell.
func (a *App) totalMemory(ctx context.Context) uint64 {
	switch runtime.GOOS {
	case "linux":
		data, err := os.ReadFile("/proc/meminfo")
		if err != nil {
			return 0
		}
		return parseMemTotal(string(data))
	case "darwin":
		out, err := a.probe(ctx, "", "sysctl", "-n", "hw.memsize")
		if err != nil {
			return 0
		}
		n, _ := strconv.ParseUint(strings.TrimSpace(out), 10, 64)
		return n
	}
	return 0
}

// parseMemTotal reads MemTotal (in kB) from /proc/meminfo.
func parseMemTotal(meminfo string) uint64 {
	for _, line := range strings.Split(meminfo, "\n") {
		if rest, ok := strings.CutPrefix(line, "MemTotal:"); ok {
			fields := strings.Fields(rest)
			if len(fields) > 0 {
				kb, err := strconv.ParseUint(fields[0], 10, 64)
				if err == nil {
					return kb * 1024
				}
			}
		}
	}
	return 0
}

// startBuiltin installs Lima if needed, creates or starts the VM, and
// returns an engine that runs Compose inside it.
func (a *App) startBuiltin(ctx context.Context, dir string) (*engine, error) {
	if err := builtinSupported(); err != nil {
		return nil, err
	}
	if err := checkUnderHome(dir); err != nil {
		return nil, err
	}
	if runtime.GOOS == "linux" {
		if !a.lookPath(qemuBinary()) || !a.lookPath("qemu-img") {
			return nil, fmt.Errorf("the built-in runtime needs QEMU on Linux: install it (Debian/Ubuntu: `sudo apt install qemu-system qemu-utils`), or use Docker or Podman")
		}
	}
	p, err := builtinPaths()
	if err != nil {
		return nil, err
	}
	if err := a.installLima(ctx, p); err != nil {
		return nil, err
	}
	status, err := a.limaStatus(ctx, p)
	if err != nil {
		return nil, err
	}
	run := func(args ...string) error {
		return a.execute(ctx, ExecRequest{Name: p.limactl, Args: args, Env: p.env, Stdout: a.Out, Stderr: a.Err})
	}
	if status != "" && builtinOutdated(p) {
		if a.Interactive && strings.EqualFold(a.readLine(
			"The built-in runtime's VM runs Docker rootless, from an earlier cargoforge, so containers can't chown files in your folders.\n"+
				"Recreate it with Docker running as root in the VM? This deletes its containers and volumes. [y/N] "), "y") {
			if err := run("delete", "--force", limaInstance); err != nil {
				return nil, errors.New("couldn't delete the built-in runtime's VM (see above)")
			}
			status = ""
		} else {
			a.printf("Note: the built-in runtime's VM is from an earlier cargoforge (rootless Docker), so containers can't chown files in your folders.\n" +
				"`cargoforge dev runtime delete` removes it, with its containers and volumes, and the next `cargoforge dev` creates the new one.\n")
		}
	}
	switch status {
	case "Running":
	case "":
		cpus, mem, err := a.vmSize(ctx)
		if err != nil {
			return nil, err
		}
		a.printf("Creating the built-in runtime's VM (%d CPUs, up to %s GiB of memory; `cargoforge dev runtime resize` changes that).\n", cpus, formatGiB(mem))
		a.printf("The first time takes a few minutes: it downloads Linux and installs Docker.\n")
		template := filepath.Join(filepath.Dir(p.home), "cargoforge.yaml")
		if err := os.MkdirAll(p.home, 0o755); err != nil {
			return nil, err
		}
		if err := os.WriteFile(template, []byte(fmt.Sprintf(limaTemplate, cpus, formatGiB(mem))), 0o644); err != nil {
			return nil, err
		}
		if err := run("--tty=false", "start", "--name="+limaInstance, template); err != nil {
			return nil, errors.New("the built-in runtime's VM didn't start (see above); `cargoforge dev runtime delete` removes it so the next run starts over")
		}
	default:
		a.printf("Starting the built-in runtime's VM...\n")
		if err := run("--tty=false", "start", limaInstance); err != nil {
			return nil, errors.New("the built-in runtime's VM didn't start (see above)")
		}
	}
	e := &engine{
		Name:    "CargoForge's built-in runtime",
		CLI:     []string{p.limactl, "shell", "--workdir", dir, limaInstance, "docker"},
		Compose: []string{p.limactl, "shell", "--workdir", dir, limaInstance, "docker", "compose"},
		Env:     p.env,
		Builtin: true,
	}
	help, _ := a.probeEnv(ctx, dir, e.Env, e.Compose[0], append(e.Compose[1:], "up", "--help")...)
	e.Watch = strings.Contains(help, "--watch")
	return e, nil
}

// builtinOutdated says whether the VM was created from the rootless-Docker
// template that cargoforge used before. Lima keeps the VM's config as
// lima.yaml; Lima 2 embeds the base template in it when it creates the VM,
// so the rootless template shows as its setup script rather than a `base:`
// line.
func builtinOutdated(p *limaPaths) bool {
	data, err := os.ReadFile(filepath.Join(p.home, limaInstance, "lima.yaml"))
	if err != nil {
		return false
	}
	text := string(data)
	if strings.Contains(text, "dockerd-rootless") || strings.Contains(text, "/run/user/{{.UID}}/docker.sock") {
		return true
	}
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) == "base: template:docker" {
			return true
		}
	}
	return false
}

// checkUnderHome: the VM sees only the home folder, so a project elsewhere
// can't run in it.
func checkUnderHome(dir string) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(home, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("the built-in runtime can only run projects inside your home folder (%s); move %s there", home, abs)
	}
	return nil
}

func qemuBinary() string {
	if runtime.GOARCH == "arm64" {
		return "qemu-system-aarch64"
	}
	return "qemu-system-x86_64"
}

// devRuntime is `cargoforge dev runtime [status|stop|delete|resize]`.
// resize takes cpus and memGiB (0 for this machine's default).
func (a *App) devRuntime(ctx context.Context, action string, cpus int, memGiB float64) error {
	p, err := builtinPaths()
	if err != nil {
		return err
	}
	if !fileExists(p.limactl) {
		a.printf("The built-in runtime isn't set up. `cargoforge dev` sets it up when no other engine is running.\n")
		return nil
	}
	info, err := a.limaInfo(ctx, p)
	if err != nil {
		return err
	}
	status := info.Status
	run := func(args ...string) error {
		return a.execute(ctx, ExecRequest{Name: p.limactl, Args: args, Env: p.env, Stdout: a.Out, Stderr: a.Err})
	}
	switch action {
	case "", "status":
		home, _ := cargoforgeHome()
		if status == "" {
			a.printf("Built-in runtime (Lima %s): not created. Files: %s\n", limaVersion, home)
			return nil
		}
		a.printf("Built-in runtime (Lima %s): %s, %d CPUs, up to %s GiB of memory. Files: %s\n",
			limaVersion, strings.ToLower(status), info.CPUs, formatGiB(float64(info.Memory)/(1<<30)), home)
		return nil
	case "stop":
		if status != "Running" {
			a.printf("The built-in runtime isn't running.\n")
			return nil
		}
		return run("stop", limaInstance)
	case "delete":
		if status == "" {
			a.printf("The built-in runtime has no VM.\n")
			return nil
		}
		a.printf("Deleting the built-in runtime's VM, with every app's containers and volumes in it.\n")
		return run("delete", "--force", limaInstance)
	case "resize":
		if status == "" {
			a.printf("The built-in runtime has no VM yet. CARGOFORGE_VM_CPUS and CARGOFORGE_VM_MEMORY set the size the next `cargoforge dev` creates it with.\n")
			return nil
		}
		if cpus == 0 || memGiB == 0 {
			defCPUs, defMem, err := a.vmSize(ctx)
			if err != nil {
				return err
			}
			if cpus == 0 {
				cpus = defCPUs
			}
			if memGiB == 0 {
				memGiB = defMem
			}
		}
		if info.CPUs == cpus && float64(info.Memory) == memGiB*(1<<30) {
			a.printf("The built-in runtime already has %d CPUs and %s GiB of memory.\n", cpus, formatGiB(memGiB))
			return nil
		}
		if status == "Running" {
			a.printf("Restarting the built-in runtime's VM with %d CPUs and up to %s GiB of memory. Apps in it stop meanwhile.\n", cpus, formatGiB(memGiB))
			if err := run("stop", limaInstance); err != nil {
				return errors.New("couldn't stop the built-in runtime's VM (see above)")
			}
		}
		editArgs := []string{"--tty=false", "edit", "--cpus=" + strconv.Itoa(cpus), "--memory=" + formatGiB(memGiB), limaInstance}
		if err := run(editArgs...); err != nil {
			return errors.New("couldn't resize the built-in runtime's VM (see above)")
		}
		if status == "Running" {
			if err := run("--tty=false", "start", limaInstance); err != nil {
				return errors.New("the built-in runtime's VM didn't start again (see above)")
			}
			a.printf("Done. Run `cargoforge dev` to start your app in it again.\n")
		} else {
			a.printf("Resized: %d CPUs, up to %s GiB of memory, from its next start.\n", cpus, formatGiB(memGiB))
		}
		return nil
	}
	return fmt.Errorf("unknown `dev runtime` command %q: use status, stop, delete or resize", action)
}
