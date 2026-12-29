package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/compose"
)

// `cargoforge dev --remote` (docs/dev-remote.md): the folder's compose file
// in a sandbox, with changed files copied into its containers.

const devRemoteFlag = "dev_remote"

const (
	remoteTTL       = 3600             // seconds a sandbox is kept, each time it's extended
	remoteExtendAt  = 30 * time.Minute // extended when it has less than this left
	remoteMaxFile   = 24 << 20
	remoteBatch     = 8 << 20 // bytes of files in one message, about
	remoteDeletes   = 500     // paths in one message
	remoteSettleMax = 5 * time.Second
)

// How often the files are looked at. Polling sees changes that notifications
// miss on network drives and in shared folders of a VM.
var remoteScanEvery = 500 * time.Millisecond

type fileState struct {
	size     int64
	modified time.Time
	mode     fs.FileMode
}

// remoteDev is one `dev --remote`.
type remoteDev struct {
	app     *App
	client  *api.Client
	names   []string // -f
	project *api.Project
	follow  bool

	parsed *compose.File
	rules  []compose.WatchRule
	// seen is each rule's files, at the last look; own the compose file's.
	seen []map[string]fileState
	own  map[string]fileState
	// sent is what was synced into a service since the start, by path in the
	// container: a new version starts without it.
	sent map[string]map[string]string

	logs   context.CancelFunc
	link   *tunnel
	expiry time.Time
	retry  time.Time // when to ask for more time again
	final  bool      // it can't be extended any more
}

func (a *App) devRemote(ctx context.Context, names []string, projectName string, watch, follow bool) error {
	client, err := a.client()
	if err != nil {
		return err
	}
	if err := requireFlag(ctx, client, devRemoteFlag, "`dev --remote`"); err != nil {
		return err
	}
	// The services' output comes in between the command's own.
	own := *a
	own.Out = &sharedWriter{to: a.Out}
	a = &own
	d := &remoteDev{app: a, client: client, names: names, follow: follow, sent: map[string]map[string]string{}}
	if err := d.read(ctx); err != nil {
		return err
	}
	if d.project, err = a.sandboxForUp(ctx, client, projectName, projectDir(a.Dir, names), remoteTTL); err != nil {
		return err
	}
	if d.project.ExpiresAt != nil {
		d.expiry = *d.project.ExpiresAt
	}
	defer d.close()
	// Looked at before the upload: what changes during it is a change.
	d.look()
	if err := d.deploy(ctx); err != nil {
		var failed *codedError
		if ctx.Err() != nil {
			return d.leave()
		}
		if !watch || !errors.As(err, &failed) || failed.code != exitFailed {
			return err
		}
		fmt.Fprintf(a.Err, "%s\n", err)
	}
	if !watch {
		return d.leave()
	}
	d.sayWatching()
	for {
		if err := sleep(ctx, remoteScanEvery); err != nil {
			return d.leave()
		}
		if err := d.keep(ctx); err != nil {
			if ctx.Err() != nil {
				return d.leave()
			}
			return err
		}
		if err := d.step(ctx); err != nil && ctx.Err() == nil {
			fmt.Fprintf(a.Err, "%s\nWatching for the next change.\n", err)
		}
	}
}

func (d *remoteDev) close() {
	if d.logs != nil {
		d.logs()
	}
	if d.link != nil {
		d.link.close()
	}
}

// leave says what's still there: the sandbox outlives the command.
func (d *remoteDev) leave() error {
	when := "when its time is up"
	if !d.expiry.IsZero() {
		when = expiryText(d.expiry)
	}
	d.app.printf("\n%s keeps running and is deleted %s. `cargoforge end` deletes it now; `cargoforge dev --remote` picks it up again.\n", d.project.Name, when)
	return nil
}

func (d *remoteDev) read(ctx context.Context) error {
	parsed, err := d.app.composeFiles(ctx, d.client, d.names)
	if err != nil {
		return err
	}
	rules, err := parsed.Watch()
	if err != nil {
		return err
	}
	d.parsed, d.rules = parsed, rules
	return nil
}

// look takes stock of every file that counts.
func (d *remoteDev) look() {
	d.seen, d.own = d.scan(), d.scanOwn()
}

func (d *remoteDev) scan() []map[string]fileState {
	all := make([]map[string]fileState, len(d.rules))
	for i := range d.rules {
		all[i] = scanRule(&d.rules[i])
	}
	return all
}

func scanRule(rule *compose.WatchRule) map[string]fileState {
	found := map[string]fileState{}
	_ = filepath.WalkDir(rule.Path, func(p string, entry fs.DirEntry, err error) error {
		if err != nil {
			return nil // gone meanwhile, or not ours to read
		}
		if entry.IsDir() {
			if p != rule.Path && rule.SkipsFolder(p) {
				return filepath.SkipDir
			}
			return nil
		}
		if p != rule.Path && rule.Ignores(p) {
			return nil
		}
		if info, err := entry.Info(); err == nil && (info.Mode().IsRegular() || info.Mode()&fs.ModeSymlink != 0) {
			found[p] = fileState{info.Size(), info.ModTime(), info.Mode()}
		}
		return nil
	})
	return found
}

// scanOwn is the compose files and what they reference.
func (d *remoteDev) scanOwn() map[string]fileState {
	paths, err := compose.FindAll(d.app.Dir, d.names)
	if err != nil {
		return nil
	}
	if d.parsed != nil {
		for _, ref := range d.parsed.Referenced {
			paths = append(paths, filepath.Join(d.parsed.Dir(), filepath.FromSlash(ref.Path)))
		}
	}
	found := map[string]fileState{}
	for _, p := range paths {
		if info, err := os.Stat(p); err == nil {
			found[p] = fileState{info.Size(), info.ModTime(), info.Mode()}
		}
	}
	return found
}

func sameFiles(a, b map[string]fileState) bool {
	if len(a) != len(b) {
		return false
	}
	for p, was := range a {
		is, ok := b[p]
		if !ok || is.size != was.size || is.mode != was.mode || !is.modified.Equal(was.modified) {
			return false
		}
	}
	return true
}

// changedFiles is what's new or different, and what's gone.
func changedFiles(before, after map[string]fileState) (changed, gone []string) {
	for p, is := range after {
		was, ok := before[p]
		if !ok || is.size != was.size || is.mode != was.mode || !is.modified.Equal(was.modified) {
			changed = append(changed, p)
		}
	}
	for p := range before {
		if _, ok := after[p]; !ok {
			gone = append(gone, p)
		}
	}
	sort.Strings(changed)
	sort.Strings(gone)
	return changed, gone
}

// step looks for changes and acts on them.
func (d *remoteDev) step(ctx context.Context) error {
	now, own := d.scan(), d.scanOwn()
	same := func() bool {
		return sameFiles(own, d.own) && slices.EqualFunc(now, d.seen, sameFiles)
	}
	if same() {
		return nil
	}
	// A checkout or a formatter changes many files: wait until it's done.
	for until := time.Now().Add(remoteSettleMax); time.Now().Before(until); {
		if err := sleep(ctx, remoteScanEvery/2); err != nil {
			return err
		}
		next, nextOwn := d.scan(), d.scanOwn()
		done := sameFiles(own, nextOwn) && slices.EqualFunc(now, next, sameFiles)
		now, own = next, nextOwn
		if done {
			break
		}
	}
	if same() {
		return nil // changed and changed back
	}
	before, composeChanged := d.seen, !sameFiles(own, d.own)
	d.seen, d.own = now, own
	if composeChanged {
		d.app.printf("%s changed: deploying it.\n", d.parsed.Name())
		// Its rules may be others now.
		if err := d.read(ctx); err != nil {
			return err
		}
		d.look()
		return d.deploy(ctx)
	}
	type service struct {
		files, gone []string // rule paths, for the messages
		put, remove map[string]string
		restart     bool
		exec        [][]string
	}
	services := map[string]*service{}
	var order, rebuild []string
	for i := range d.rules {
		rule := &d.rules[i]
		changed, gone := changedFiles(before[i], now[i])
		if len(changed)+len(gone) == 0 {
			continue
		}
		if rule.Action == "rebuild" {
			if !slices.Contains(rebuild, rule.Service) {
				rebuild = append(rebuild, rule.Service)
				d.app.printf("%s: %s changed: building it again.\n", rule.Service, d.few(append(changed, gone...)))
			}
			// Still noted below as synced, where another rule copies it.
			continue
		}
		s := services[rule.Service]
		if s == nil {
			s = &service{put: map[string]string{}, remove: map[string]string{}}
			services[rule.Service] = s
			order = append(order, rule.Service)
		}
		s.files, s.gone = append(s.files, changed...), append(s.gone, gone...)
		s.restart = s.restart || strings.HasSuffix(rule.Action, "restart")
		if rule.Exec != nil {
			s.exec = append(s.exec, rule.Exec)
		}
		if rule.Syncs() {
			for _, p := range changed {
				s.put[rule.InContainer(p)] = p
			}
			for _, p := range gone {
				s.remove[rule.InContainer(p)] = p
			}
		}
	}
	for name, s := range services {
		d.note(name, s.put, s.remove)
	}
	if len(rebuild) > 0 {
		return d.deploy(ctx)
	}
	var problems []error
	for _, name := range order {
		s := services[name]
		if err := d.sync(ctx, name, s.put, sortedKeysOf(s.remove), s.restart); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", name, err))
			continue
		}
		done := "synced " + d.few(append(s.files, s.gone...))
		if len(s.put)+len(s.remove) == 0 {
			done = d.few(append(s.files, s.gone...)) + " changed"
		}
		if s.restart {
			done += ", restarted"
		}
		d.app.printf("%s: %s.\n", name, done)
		for _, command := range s.exec {
			args := append([]string{"--project", d.project.ID, name}, command...)
			if err := d.app.execRemote(ctx, args); err != nil {
				problems = append(problems, fmt.Errorf("%s: `%s`: %w", name, strings.Join(command, " "), err))
			}
		}
	}
	return errors.Join(problems...)
}

func (d *remoteDev) note(service string, put, remove map[string]string) {
	if d.sent[service] == nil {
		d.sent[service] = map[string]string{}
	}
	for at, p := range put {
		d.sent[service][at] = p
	}
	for at := range remove {
		d.sent[service][at] = "" // gone
	}
}

func sortedKeysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// few names the first files of a change.
func (d *remoteDev) few(paths []string) string {
	paths = slices.Compact(slices.Sorted(slices.Values(paths)))
	const shown = 3
	var names []string
	for _, p := range paths[:min(shown, len(paths))] {
		names = append(names, relTo(d.app.Dir, p))
	}
	text := strings.Join(names, ", ")
	if len(paths) > shown {
		text += fmt.Sprintf(" and %d more", len(paths)-shown)
	}
	return text
}

func (d *remoteDev) deploy(ctx context.Context) error {
	if d.logs != nil {
		d.logs()
		d.logs = nil
	}
	if d.link != nil {
		// It leads to the version before.
		d.link.close()
		d.link = nil
	}
	files, err := d.parsed.ReadReferenced()
	if err != nil {
		return err
	}
	var deployment api.Deployment
	if len(d.parsed.Builds) == 0 {
		err = d.app.deployImages(ctx, d.client, d.project, d.parsed, files, &deployment)
	} else {
		err = d.app.deployBuild(ctx, d.client, d.project, d.parsed, "", &deployment)
	}
	if err != nil {
		return err
	}
	if err := d.app.waitAndReport(ctx, d.client, d.project, deployment.ID); err != nil {
		return err
	}
	if err := d.fill(ctx); err != nil {
		return err
	}
	if d.follow {
		var logs context.Context
		logs, d.logs = context.WithCancel(ctx)
		for _, name := range d.parsed.Services {
			go d.followService(logs, deployment, name)
		}
	}
	return nil
}

// fill gives a new version the files that its image and the build don't
// have: what a rule syncs from the start, and what was synced before.
func (d *remoteDev) fill(ctx context.Context) error {
	for i := range d.rules {
		rule := &d.rules[i]
		if !rule.Syncs() || !rule.Initial {
			continue
		}
		put := map[string]string{}
		for p := range d.seen[i] {
			put[rule.InContainer(p)] = p
		}
		d.note(rule.Service, put, nil)
	}
	for name, held := range d.sent {
		if !slices.Contains(d.parsed.Services, name) {
			delete(d.sent, name)
			continue
		}
		put, restart := map[string]string{}, false
		var remove []string
		for at, p := range held {
			if p == "" {
				remove = append(remove, at)
			} else {
				put[at] = p
			}
		}
		for i := range d.rules {
			restart = restart || d.rules[i].Service == name && d.rules[i].Action == "sync+restart"
		}
		if len(put)+len(remove) == 0 {
			continue
		}
		sort.Strings(remove)
		if err := d.sync(ctx, name, put, remove, restart); err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if n := len(put) + len(remove); n == 1 {
			d.app.printf("%s: synced 1 file into the new version.\n", name)
		} else {
			d.app.printf("%s: synced %d files into the new version.\n", name, n)
		}
	}
	return nil
}

func (d *remoteDev) sayWatching() {
	said := map[string]bool{}
	for i := range d.rules {
		rule := &d.rules[i]
		does := map[string]string{
			"rebuild": "builds again", "restart": "restarts", "sync": "gets the file",
			"sync+restart": "gets the file and restarts", "sync+exec": "gets the file and runs " + strings.Join(rule.Exec, " "),
		}[rule.Action]
		line := fmt.Sprintf("  %-16s %s when %s changes\n", rule.Service, does, relTo(d.app.Dir, rule.Path))
		if !said[line] {
			d.app.printf("%s", line)
			said[line] = true
		}
	}
	d.app.printf("Watching for changes. Ctrl-C stops watching; the sandbox keeps running.\n")
}

// keep gives the sandbox more time while the command runs.
func (d *remoteDev) keep(ctx context.Context) error {
	if d.expiry.IsZero() {
		return nil
	}
	left := time.Until(d.expiry)
	if left <= 0 {
		forgetSandbox(d.app.Dir, d.project.ID)
		return fmt.Errorf("%s reached its time limit and is being deleted. `cargoforge dev --remote` starts a new one", d.project.Name)
	}
	if d.final || left > remoteExtendAt || time.Now().Before(d.retry) {
		return nil
	}
	var extended api.Project
	err := d.client.Post(ctx, "/projects/"+api.Escape(d.project.ID)+"/extend", map[string]int{"ttl_seconds": remoteTTL}, &extended)
	switch {
	case err == nil:
		if extended.ExpiresAt != nil {
			d.expiry = *extended.ExpiresAt
		}
		// No more than asked for: at its limit, asking again changes nothing.
		d.final = time.Until(d.expiry) <= remoteExtendAt
	case api.IsStatus(err, http.StatusNotFound):
		forgetSandbox(d.app.Dir, d.project.ID)
		return fmt.Errorf("%s is gone. `cargoforge dev --remote` starts a new one", d.project.Name)
	case api.IsCode(err, "sandbox_lifetime_reached"):
		d.final = true
	default:
		d.retry = time.Now().Add(time.Minute) // it has half an hour
		return nil
	}
	if d.final {
		d.app.printf("%s can't be extended any further: it's deleted %s.\n", d.project.Name, expiryText(d.expiry))
	}
	return nil
}

// logs -----------------------------------------------------------------------

// sharedWriter keeps the services' lines whole.
type sharedWriter struct {
	mu sync.Mutex
	to io.Writer
}

func (w *sharedWriter) Write(data []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.to.Write(data)
}

type lineWriter struct {
	to     io.Writer
	prefix string
	rest   []byte
}

func (w *lineWriter) Write(data []byte) (int, error) {
	w.rest = append(w.rest, data...)
	at := bytes.LastIndexByte(w.rest, '\n')
	if at < 0 {
		return len(data), nil
	}
	var out bytes.Buffer
	for _, line := range bytes.SplitAfter(w.rest[:at+1], []byte("\n")) {
		if len(line) > 0 {
			out.WriteString(w.prefix)
			out.Write(line)
		}
	}
	w.rest = append([]byte(nil), w.rest[at+1:]...)
	_, err := w.to.Write(out.Bytes())
	return len(data), err
}

func (d *remoteDev) followService(ctx context.Context, deployment api.Deployment, name string) {
	quiet := *d.app
	quiet.json = false
	quiet.Out = &lineWriter{to: d.app.Out, prefix: name + " | "}
	quiet.Err = quiet.Out
	for ctx.Err() == nil {
		_ = quiet.followLogs(ctx, d.client, d.project, &deployment, name)
		// It ended with the container, for a restart say.
		if sleep(ctx, 5*time.Second) != nil {
			return
		}
	}
}

// syncing --------------------------------------------------------------------

// tunnelFor is the open connection to the sandbox's server, or a new one.
func (d *remoteDev) tunnelFor(ctx context.Context, fresh bool) (*tunnel, error) {
	if d.link != nil && !fresh && d.link.alive() {
		return d.link, nil
	}
	if d.link != nil {
		d.link.close()
		d.link = nil
	}
	var opened struct {
		Token       string `json:"token"`
		ConnectPath string `json:"connect_path"`
	}
	if err := d.client.Post(ctx, "/projects/"+api.Escape(d.project.ID)+"/sync-sessions", nil, &opened); err != nil {
		return nil, err
	}
	url, err := d.client.WebSocketURL(opened.ConnectPath + "?token=" + api.Escape(opened.Token))
	if err != nil {
		return nil, err
	}
	d.link, err = dialTunnel(ctx, url)
	if err != nil {
		d.link = nil
	}
	return d.link, err
}

// sync puts files (by path in the container) into a service, removes others,
// and restarts it if asked.
func (d *remoteDev) sync(ctx context.Context, service string, put map[string]string, remove []string, restart bool) error {
	var batches [][]byte
	var skipped []string
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	flush := func() error {
		if err := tw.Close(); err != nil {
			return err
		}
		batches = append(batches, bytes.Clone(buf.Bytes()))
		buf.Reset()
		tw = tar.NewWriter(&buf)
		return nil
	}
	for _, at := range sortedKeysOf(put) {
		wrote, err := tarFile(tw, put[at], strings.TrimPrefix(at, "/"))
		if errors.Is(err, errTooBig) {
			skipped = append(skipped, put[at])
			continue
		}
		if err != nil {
			return err
		}
		if wrote && buf.Len() >= remoteBatch {
			if err := flush(); err != nil {
				return err
			}
		}
	}
	if buf.Len() > 0 {
		if err := flush(); err != nil {
			return err
		}
	}
	if len(skipped) > 0 {
		fmt.Fprintf(d.app.Err, "%s: not synced, over %s: %s\n", service, humanBytes(remoteMaxFile), d.few(skipped))
	}
	for len(remove) > 0 {
		n := min(len(remove), remoteDeletes)
		if err := d.send(ctx, tunnelMessage{Type: "sync", Service: service, Delete: remove[:n]}, nil); err != nil {
			return err
		}
		remove = remove[n:]
	}
	for _, batch := range batches {
		if err := d.send(ctx, tunnelMessage{Type: "sync", Service: service, Size: len(batch)}, batch); err != nil {
			return err
		}
	}
	if restart {
		return d.send(ctx, tunnelMessage{Type: "sync", Service: service, Restart: true}, nil)
	}
	return nil
}

func (d *remoteDev) send(ctx context.Context, m tunnelMessage, data []byte) error {
	for attempt := 0; ; attempt++ {
		t, err := d.tunnelFor(ctx, attempt > 0)
		if err != nil {
			return err
		}
		err = t.sync(ctx, m, data)
		var refused *refusedError
		if err == nil || ctx.Err() != nil || attempt > 0 ||
			errors.As(err, &refused) && refused.code != "not_running" {
			return err
		}
		// The connection was gone, or led to a version that is.
	}
}

// sync sends one change to a service's containers and waits until it's made.
func (t *tunnel) sync(ctx context.Context, m tunnelMessage, data []byte) error {
	s := t.add()
	defer func() {
		t.mu.Lock()
		delete(t.streams, s.id)
		t.mu.Unlock()
	}()
	m.ID = s.id
	if err := t.send(ctx, m); err != nil {
		return err
	}
	for len(data) > 0 {
		select {
		case err := <-s.answer: // refused already
			return err
		default:
		}
		n := min(t.room(ctx, s), tunnelReadSize, len(data))
		if n <= 0 {
			break
		}
		t.mu.Lock()
		s.credit -= n
		t.mu.Unlock()
		if err := t.ws.Write(ctx, websocket.MessageBinary, append(binary.BigEndian.AppendUint32(nil, s.id), data[:n]...)); err != nil {
			return err
		}
		data = data[n:]
	}
	select {
	case err := <-s.answer:
		return err
	case <-t.done:
		return errors.New(t.reason)
	case <-ctx.Done():
		return ctx.Err()
	}
}

var errTooBig = errors.New("too big")

// tarFile adds a file, unless it's gone meanwhile. It's readable to
// everyone there: it belongs to root, and the service may run as another user.
func tarFile(tw *tar.Writer, p, name string) (bool, error) {
	info, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	header := &tar.Header{Name: name, ModTime: info.ModTime(), Mode: int64(info.Mode().Perm() | 0o644)}
	if info.Mode()&fs.ModeSymlink != 0 {
		header.Typeflag = tar.TypeSymlink
		if header.Linkname, err = os.Readlink(p); err != nil {
			return false, nil
		}
		header.Linkname = filepath.ToSlash(header.Linkname)
		return true, tw.WriteHeader(header)
	}
	if info.Size() > remoteMaxFile {
		return false, errTooBig
	}
	// Whole, so that a file that grows meanwhile still fits its header.
	data, err := os.ReadFile(p)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if len(data) > remoteMaxFile {
		return false, errTooBig
	}
	header.Typeflag, header.Size = tar.TypeReg, int64(len(data))
	if err := tw.WriteHeader(header); err != nil {
		return false, err
	}
	_, err = tw.Write(data)
	return true, err
}
