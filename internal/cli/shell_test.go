package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// The relay's side of a shell session (docs/web-shell.md): {"type":"ready"},
// then terminal bytes both ways, then {"type":"exit"}.
func TestRunShellSpeaksTheRelayProtocol(t *testing.T) {
	gotResize := make(chan map[string]any, 1)
	gotKeys := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("token") != "tok" {
			t.Errorf("token = %q", r.URL.Query().Get("token"))
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"ready"}`))
		for i := 0; i < 2; i++ {
			kind, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if kind == websocket.MessageText {
				var msg map[string]any
				_ = json.Unmarshal(data, &msg)
				gotResize <- msg
			} else {
				gotKeys <- string(data)
			}
		}
		_ = conn.Write(ctx, websocket.MessageBinary, []byte("root@web:/# "))
		_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exit","code":0}`))
	}))
	defer srv.Close()

	stdinReader, stdinWriter := io.Pipe()
	defer stdinWriter.Close()
	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/shell?token=tok"
	go func() { done <- runShell(context.Background(), url, stdinReader, &stdout, &stderr) }()

	select {
	case msg := <-gotResize:
		if msg["type"] != "resize" || msg["cols"] == nil {
			t.Errorf("resize = %v", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no resize after ready")
	}
	_, _ = stdinWriter.Write([]byte("ls\r"))
	select {
	case keys := <-gotKeys:
		if keys != "ls\r" {
			t.Errorf("keys = %q", keys)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("keystrokes never arrived")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the shell didn't end on exit")
	}
	if stdout.String() != "root@web:/# " || !strings.Contains(stderr.String(), "exited with code 0") {
		t.Errorf("stdout %q, stderr %q", stdout.String(), stderr.String())
	}
}
