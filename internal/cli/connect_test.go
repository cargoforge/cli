package cli

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestParseTarget(t *testing.T) {
	got, err := parseTarget("15432:db:5432")
	if err != nil || got.Service != "db" || got.Port != 5432 || got.wanted != 15432 {
		t.Fatalf("%+v %v", got, err)
	}
	for _, wrong := range []string{"db", "db:", ":5432", "db:0", "db:65536", "x:db:5432", "0:db:5432", "1:2:3:4"} {
		if _, err := parseTarget(wrong); err == nil {
			t.Errorf("took %q", wrong)
		}
	}
	if got := connectVariable("my-db.1"); got != "CARGOFORGE_CONNECT_MY_DB_1" {
		t.Error(got)
	}
}

// echoWorker is a worker whose service sends back what it gets, and ends
// after the caller does. It holds the caller to the window.
func echoWorker(t *testing.T, refuse func(session int) string) http.HandlerFunc {
	var mu sync.Mutex
	sessions := 0
	return func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sessions++
		session := sessions
		mu.Unlock()
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		ws.SetReadLimit(1 << 20)
		defer ws.CloseNow()
		ctx := r.Context()
		say := func(m map[string]any) {
			data, _ := json.Marshal(m)
			_ = ws.Write(ctx, websocket.MessageText, data)
		}
		say(map[string]any{"type": "ready"})
		held, credit := map[uint32][]byte{}, map[uint32]int{}
		ended := map[uint32]bool{}
		flush := func(id uint32) {
			for len(held[id]) > 0 && credit[id] > 0 {
				n := min(len(held[id]), credit[id], tunnelReadSize)
				frame := binary.BigEndian.AppendUint32(nil, id)
				_ = ws.Write(ctx, websocket.MessageBinary, append(frame, held[id][:n]...))
				held[id], credit[id] = held[id][n:], credit[id]-n
				say(map[string]any{"type": "credit", "id": id, "bytes": n})
			}
			if ended[id] && len(held[id]) == 0 {
				say(map[string]any{"type": "eof", "id": id})
				say(map[string]any{"type": "close", "id": id})
			}
		}
		for {
			kind, data, err := ws.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageBinary {
				id := binary.BigEndian.Uint32(data)
				held[id] = append(held[id], data[4:]...)
				if len(held[id]) > tunnelWindow {
					t.Error("sent more than the window")
				}
				flush(id)
				continue
			}
			var m tunnelMessage
			_ = json.Unmarshal(data, &m)
			switch m.Type {
			case "open":
				if why := refuse(session); why != "" {
					say(map[string]any{"type": "refused", "id": m.ID, "code": why, "message": "no: " + why})
					continue
				}
				credit[m.ID] = tunnelWindow
				say(map[string]any{"type": "opened", "id": m.ID})
			case "credit":
				credit[m.ID] += m.Bytes
				flush(m.ID)
			case "eof":
				ended[m.ID] = true
				flush(m.ID)
			}
		}
	}
}

func connectAPI(t *testing.T, refuse func(session int) string) string {
	f := newFakeAPI(t)
	signedIn(t, f)
	dir := t.TempDir()
	linked(t, dir)
	f.project()
	f.json("GET /feature-flags", 200, map[string]any{"flags": map[string]bool{privateAccessFlag: true}})
	f.json("POST /projects/"+projectID+"/tunnels", 201, map[string]any{"id": "s1", "token": "tok", "connect_path": "/shell-sessions/s1/connect"})
	f.on("GET /shell-sessions/s1/connect", echoWorker(t, refuse))
	return dir
}

func freePort(t *testing.T) string {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, port, _ := net.SplitHostPort(l.Addr().String())
	return port
}

func dialLocal(t *testing.T, port string) *net.TCPConn {
	for range 100 {
		if c, err := net.Dial("tcp", "127.0.0.1:"+port); err == nil {
			return c.(*net.TCPConn)
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("nothing listens on the port")
	return nil
}

func echo(t *testing.T, port string, size int) []byte {
	c := dialLocal(t, port)
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	want := make([]byte, size)
	_, _ = rand.Read(want)
	go func() { _, _ = c.Write(want); _ = c.CloseWrite() }()
	got, err := io.ReadAll(c)
	if err != nil {
		t.Error(err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("got %d bytes back of %d, or others", len(got), len(want))
	}
	return got
}

func TestConnectCarriesConnections(t *testing.T) {
	dir := connectAPI(t, func(int) string { return "" })
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan *run, 1)
	go func() { done <- testAppContext(t, ctx, dir, "", "connect", port+":db:5432") }()
	var all sync.WaitGroup
	for _, size := range []int{10, 3 << 20, 1 << 20, 100_000} {
		all.Add(1)
		go func() { defer all.Done(); echo(t, port, size) }()
	}
	// One that never reads doesn't hold up the others.
	stuck := dialLocal(t, port)
	defer stuck.Close()
	go func() { _, _ = stuck.Write(make([]byte, 8<<20)) }()
	all.Wait()
	cancel()
	if r := <-done; r.code != 0 || !strings.Contains(r.err.String(), "db:5432 is at 127.0.0.1:"+port) {
		t.Fatalf("exit %d: %s", r.code, r.err.String())
	}
}

func TestConnectFollowsADeploy(t *testing.T) {
	dir := connectAPI(t, func(session int) string {
		if session == 1 {
			return "not_running"
		}
		return ""
	})
	port := freePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go testAppContext(t, ctx, dir, "", "connect", port+":db:5432")
	c := dialLocal(t, port)
	// Refused soon after it opened: it really isn't running.
	if got, _ := io.ReadAll(c); len(got) != 0 {
		t.Fatalf("got %q", got)
	}
	time.Sleep(5100 * time.Millisecond)
	echo(t, port, 100)
}

func TestConnectRunsACommand(t *testing.T) {
	dir := connectAPI(t, func(int) string { return "" })
	port := freePort(t)
	r := testApp(t, dir, "", "connect", port+":my-db:5432", "--", "sh", "-c", "echo at $CARGOFORGE_CONNECT_MY_DB; exit 7")
	if r.code != 7 || !strings.Contains(r.out.String(), "at 127.0.0.1:"+port) {
		t.Fatalf("exit %d: %s %s", r.code, r.out.String(), r.err.String())
	}
	for _, args := range [][]string{{"connect"}, {"connect", "db"}, {"connect", "db:1", "--"}} {
		if r := testApp(t, dir, "", args...); r.code == 0 {
			t.Errorf("took %v", args)
		}
	}
}
