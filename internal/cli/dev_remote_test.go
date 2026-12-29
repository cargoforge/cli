package cli

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// syncWorker is a worker that takes files, holding the caller to the window.
type syncWorker struct {
	t       *testing.T
	mu      sync.Mutex
	files   map[string]string // service:path
	restart int
	dials   int
	refuse  string // a code, once
}

func (w *syncWorker) serve(rw http.ResponseWriter, r *http.Request) {
	ws, err := websocket.Accept(rw, r, nil)
	if err != nil {
		w.t.Error(err)
		return
	}
	w.mu.Lock()
	w.dials++
	w.mu.Unlock()
	ws.SetReadLimit(1 << 20)
	defer ws.CloseNow()
	ctx := r.Context()
	say := func(m map[string]any) {
		data, _ := json.Marshal(m)
		_ = ws.Write(ctx, websocket.MessageText, data)
	}
	say(map[string]any{"type": "ready"})
	var now tunnelMessage
	var held []byte
	finish := func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.refuse != "" {
			say(map[string]any{"type": "refused", "id": now.ID, "code": w.refuse, "message": "no: " + w.refuse})
			w.refuse = ""
			return
		}
		for _, p := range now.Delete {
			delete(w.files, now.Service+":"+p)
		}
		for tr := tar.NewReader(bytes.NewReader(held)); len(held) > 0; {
			h, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				w.t.Error(err)
				break
			}
			body, _ := io.ReadAll(tr)
			w.files[now.Service+":/"+h.Name] = string(body)
		}
		if now.Restart {
			w.restart++
		}
		say(map[string]any{"type": "synced", "id": now.ID})
	}
	for {
		kind, data, err := ws.Read(ctx)
		if err != nil {
			return
		}
		if kind == websocket.MessageBinary {
			if binary.BigEndian.Uint32(data) != now.ID || len(data) > 4+tunnelReadSize {
				w.t.Error("not what was announced")
			}
			held = append(held, data[4:]...)
			say(map[string]any{"type": "credit", "id": now.ID, "bytes": len(data) - 4})
		} else {
			now, held = tunnelMessage{}, nil
			_ = json.Unmarshal(data, &now)
		}
		if len(held) == now.Size {
			finish()
		}
	}
}

func (w *syncWorker) has(key, text string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	got, ok := w.files[key]
	return ok && got == text
}

const syncCompose = `services:
  web:
    image: nginx
    develop:
      watch:
        - {action: sync, path: ./src, target: /app}
        - {action: sync+restart, path: ./web.conf, target: /etc/web.conf}
`

func devRemoteAPI(t *testing.T, left time.Duration) (*fakeAPI, *syncWorker, string) {
	f := newFakeAPI(t)
	signedIn(t, f)
	was := remoteScanEvery
	remoteScanEvery = 20 * time.Millisecond
	t.Cleanup(func() { remoteScanEvery = was })
	dir := t.TempDir()
	writeFile(t, dir, "compose.yaml", syncCompose)
	writeFile(t, dir, "src/index.html", "one")
	writeFile(t, dir, "web.conf", "a=1")
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{devRemoteFlag: true}})
	f.json("POST /projects", 201, sandboxJSON("shop-sbx-abcd", left))
	f.sandboxDeploy()
	f.json("POST /projects/"+sandboxID+"/sync-sessions", 201, map[string]any{"id": "s1", "token": "tok", "connect_path": "/shell-sessions/s1/connect"})
	w := &syncWorker{t: t, files: map[string]string{}}
	f.on("GET /shell-sessions/s1/connect", w.serve)
	return f, w, dir
}

func until(t *testing.T, what string, done func() bool) {
	t.Helper()
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if done() {
			return
		}
	}
	t.Errorf("never: %s", what)
}

func TestDevRemoteSyncsWhatChanges(t *testing.T) {
	f, w, dir := devRemoteAPI(t, time.Hour)
	var mu sync.Mutex
	deploys := 0
	f.on("POST /projects/"+sandboxID+"/deployments", func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		deploys++
		mu.Unlock()
		w.mu.Lock()
		w.files = map[string]string{} // a new container has only its image
		w.mu.Unlock()
		rw.WriteHeader(201)
		_, _ = rw.Write([]byte(`{"id": "` + deploymentID + `", "version": 1}`))
	})
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan *run)
	go func() { ended <- testAppContext(t, ctx, dir, "", "dev", "--remote", "--no-logs") }()
	until(t, "deployed", func() bool { mu.Lock(); defer mu.Unlock(); return deploys == 1 })
	time.Sleep(200 * time.Millisecond)

	writeFile(t, dir, "src/index.html", "two")
	big := strings.Repeat("0123456789", 200_000) // more than the window
	writeFile(t, dir, "src/js/app.js", big)
	until(t, "synced", func() bool { return w.has("web:/app/index.html", "two") && w.has("web:/app/js/app.js", big) })
	w.mu.Lock()
	if w.restart != 0 {
		t.Error("restarted for a plain sync")
	}
	w.refuse = "not_running" // the version before: another connection
	w.mu.Unlock()
	writeFile(t, dir, "web.conf", "a=22")
	until(t, "restarted", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.restart == 1 })
	if !w.has("web:/etc/web.conf", "a=22") || w.dials != 2 {
		t.Errorf("%d connections", w.dials)
	}

	_ = os.Remove(filepath.Join(dir, "src/index.html"))
	until(t, "deleted", func() bool { return !w.has("web:/app/index.html", "two") })

	// A new version gets what was synced before.
	writeFile(t, dir, "compose.yaml", strings.Replace(syncCompose, "nginx", "nginx:2", 1))
	until(t, "filled", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return w.has("web:/etc/web.conf", "a=22") && w.has("web:/app/js/app.js", big) && deploys == 2
	})
	time.Sleep(100 * time.Millisecond)
	cancel()
	r := <-ended
	out := r.out.String()
	if r.code != 0 || r.err.Len() > 0 {
		t.Errorf("exit %d: %s", r.code, r.err.String())
	}
	for _, want := range []string{"synced ./src/index.html, ./src/js/app.js.", "restarted", "compose.yaml changed", "keeps running", "cargoforge end"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	if f.called("POST /projects/" + sandboxID + "/end") {
		t.Error("ended the sandbox")
	}
}

func TestDevRemoteSaysWhyASyncFailedAndGoesOn(t *testing.T) {
	_, w, dir := devRemoteAPI(t, time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan *run)
	go func() { ended <- testAppContext(t, ctx, dir, "", "dev", "--remote", "--no-logs") }()
	time.Sleep(300 * time.Millisecond)
	w.mu.Lock()
	w.refuse = "sync_failed"
	w.mu.Unlock()
	writeFile(t, dir, "src/index.html", "two!")
	until(t, "refused", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.refuse == "" })
	time.Sleep(100 * time.Millisecond)
	writeFile(t, dir, "src/index.html", "three")
	until(t, "synced", func() bool { return w.has("web:/app/index.html", "three") })
	cancel()
	if r := <-ended; !strings.Contains(r.err.String(), "web: no: sync_failed") {
		t.Errorf("err: %s", r.err.String())
	}
}

func TestDevRemoteKeepsTheSandbox(t *testing.T) {
	f, _, dir := devRemoteAPI(t, 10*time.Minute)
	f.json("POST /projects/"+sandboxID+"/extend", 200, sandboxJSON("shop-sbx-abcd", 20*time.Minute))
	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	r := testAppContext(t, ctx, dir, "", "dev", "--remote", "--no-logs")
	if got := strings.Count(strings.Join(f.calls, "\n"), "/extend"); got != 1 {
		t.Errorf("extended %d times", got)
	}
	if !strings.Contains(r.out.String(), "can't be extended any further") {
		t.Error(r.out.String())
	}
}

func TestDevRemoteRefusals(t *testing.T) {
	f, _, dir := devRemoteAPI(t, time.Hour)
	for args, want := range map[string]string{
		"dev --remote --detach": "don't go with --remote", "dev down --remote": "goes with plain", "dev --no-logs": "go with --remote",
	} {
		if r := testApp(t, dir, "", strings.Fields(args)...); r.code == 0 || !strings.Contains(r.err.String(), want) {
			t.Errorf("%s: %d %s", args, r.code, r.err.String())
		}
	}
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{}})
	if r := testApp(t, dir, "", "dev", "--remote"); !strings.Contains(r.err.String(), "rolling out") || f.called("POST /projects") {
		t.Error(r.err.String())
	}
}
