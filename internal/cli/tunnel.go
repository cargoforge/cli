package cli

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/cargoforge/cli/internal/api"
)

// The caller's side of private access (docs/private-access.md): TCP
// connections to services in the cloud, over one WebSocket. The frames are
// described in worker/agent/shell/tunnel.py.

const (
	tunnelWindow    = 512 * 1024
	tunnelReadSize  = 32 * 1024
	tunnelReadyWait = 75 * time.Second
)

type tunnelMessage struct {
	Type    string `json:"type"`
	ID      uint32 `json:"id,omitempty"`
	Service string `json:"service,omitempty"`
	Port    int    `json:"port,omitempty"`
	Bytes   int    `json:"bytes,omitempty"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	Reason  string `json:"reason,omitempty"`
	// File sync (dev_remote.go).
	Size    int      `json:"size"`
	Delete  []string `json:"delete,omitempty"`
	Restart bool     `json:"restart,omitempty"`
}

// refusedError: the server is there, but this connection can't be made.
type refusedError struct{ code, message string }

func (e *refusedError) Error() string { return e.message }

type tunnelStream struct {
	id     uint32
	answer chan error  // opened (nil), or why not
	data   chan []byte // from the service; closed at its end
	ended  bool        // data is closed (guarded by tunnel.mu)
	credit int         // what may still be sent (guarded by tunnel.mu)
	more   chan struct{}
	gone   chan struct{} // closed by the other side
}

type tunnel struct {
	ws      *websocket.Conn
	cancel  context.CancelFunc
	done    chan struct{}
	opened  time.Time
	mu      sync.Mutex
	streams map[uint32]*tunnelStream
	last    uint32
	reason  string
}

func dialTunnel(ctx context.Context, url string) (*tunnel, error) {
	ctx, cancel := context.WithCancel(ctx)
	ws, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: api.Transport},
		HTTPHeader: http.Header{"User-Agent": {api.UserAgent()}},
	})
	if err != nil {
		cancel()
		return nil, fmt.Errorf("couldn't connect: %w", err)
	}
	ws.SetReadLimit(4 << 20)
	t := &tunnel{ws: ws, cancel: cancel, done: make(chan struct{}), opened: time.Now(), streams: map[uint32]*tunnelStream{}}
	ready := make(chan struct{})
	go t.read(ctx, ready)
	select {
	case <-ready:
		return t, nil
	case <-t.done:
		return nil, errors.New(t.reason)
	case <-time.After(tunnelReadyWait):
		t.close()
		return nil, errors.New("the project's server didn't answer in time")
	}
}

func (t *tunnel) close() {
	t.cancel()
	_ = t.ws.CloseNow()
}

func (t *tunnel) alive() bool {
	select {
	case <-t.done:
		return false
	default:
		return true
	}
}

func (t *tunnel) read(ctx context.Context, ready chan struct{}) {
	reason := "the connection was lost"
	defer func() {
		t.mu.Lock()
		t.reason = reason
		for _, s := range t.streams {
			t.end(s)
			close(s.gone)
		}
		t.streams = map[uint32]*tunnelStream{}
		t.mu.Unlock()
		close(t.done)
		t.close()
	}()
	for {
		kind, frame, err := t.ws.Read(ctx)
		if err != nil {
			var closed websocket.CloseError
			if errors.As(err, &closed) && closed.Reason != "" {
				reason = closed.Reason
			}
			return
		}
		if kind == websocket.MessageBinary {
			if len(frame) < 4 {
				continue
			}
			t.mu.Lock()
			// The other side sends at most tunnelWindow uncredited bytes, so
			// the channel (one place per possible frame) never blocks this.
			if s := t.streams[binary.BigEndian.Uint32(frame)]; s != nil && !s.ended && len(frame) > 4 {
				select {
				case s.data <- frame[4:]:
				default:
					t.mu.Unlock()
					reason = "the server sent more than it may"
					return
				}
			}
			t.mu.Unlock()
			continue
		}
		var m tunnelMessage
		if json.Unmarshal(frame, &m) != nil {
			continue
		}
		switch m.Type {
		case "ready":
			select {
			case <-ready:
			default:
				close(ready)
			}
			continue
		case "error":
			reason = m.Message
			return
		case "closed":
			reason = m.Reason
			return
		}
		t.mu.Lock()
		if s := t.streams[m.ID]; s != nil {
			switch m.Type {
			case "opened", "synced":
				s.answer <- nil
			case "refused":
				delete(t.streams, m.ID)
				s.answer <- &refusedError{m.Code, m.Message}
			case "eof":
				t.end(s)
			case "close":
				delete(t.streams, m.ID)
				t.end(s)
				close(s.gone)
			case "credit":
				s.credit += m.Bytes
				select {
				case s.more <- struct{}{}:
				default:
				}
			}
		}
		t.mu.Unlock()
	}
}

// end says there's nothing more from the service. Called with mu held.
func (t *tunnel) end(s *tunnelStream) {
	if !s.ended {
		s.ended = true
		close(s.data)
	}
}

func (t *tunnel) send(ctx context.Context, m tunnelMessage) error {
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return t.ws.Write(ctx, websocket.MessageText, data)
}

func (t *tunnel) add() *tunnelStream {
	s := &tunnelStream{
		answer: make(chan error, 1), credit: tunnelWindow, more: make(chan struct{}, 1), gone: make(chan struct{}),
		// Frames can be as small as a byte: room for a whole window of them
		// would be too much, so small ones are few by the server's own reads.
		data: make(chan []byte, 8192),
	}
	t.mu.Lock()
	t.last++
	s.id = t.last
	t.streams[s.id] = s
	t.mu.Unlock()
	return s
}

func (t *tunnel) open(ctx context.Context, service string, port int) (*tunnelStream, error) {
	s := t.add()
	if err := t.send(ctx, tunnelMessage{Type: "open", ID: s.id, Service: service, Port: port}); err != nil {
		return nil, err
	}
	select {
	case err := <-s.answer:
		if err != nil {
			return nil, err
		}
		return s, nil
	case <-t.done:
		return nil, errors.New(t.reason)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// join passes everything between a local connection and the service's, until
// both are done or either goes away.
func (t *tunnel) join(ctx context.Context, s *tunnelStream, local net.Conn) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer local.Close()
	go func() {
		select {
		case <-ctx.Done():
		case <-s.gone:
			// The rest of what the service sent is still in data.
		case <-t.done:
			_ = local.Close()
		}
	}()
	sent := make(chan struct{})
	go func() {
		defer close(sent)
		buf := make([]byte, 4+tunnelReadSize)
		binary.BigEndian.PutUint32(buf, s.id)
		for {
			room := t.room(ctx, s)
			if room <= 0 {
				return
			}
			n, err := local.Read(buf[4 : 4+min(room, tunnelReadSize)])
			if n > 0 {
				t.mu.Lock()
				s.credit -= n
				t.mu.Unlock()
				if t.ws.Write(ctx, websocket.MessageBinary, buf[:4+n]) != nil {
					return
				}
			}
			if errors.Is(err, io.EOF) {
				_ = t.send(ctx, tunnelMessage{Type: "eof", ID: s.id})
				return
			}
			if err != nil {
				// Not a clean end: nobody reads the answer any more either.
				cancel()
				return
			}
		}
	}()
	func() {
		for {
			select {
			case data, ok := <-s.data:
				if !ok {
					if half, can := local.(interface{ CloseWrite() error }); can {
						_ = half.CloseWrite()
					}
					return
				}
				if _, err := local.Write(data); err != nil {
					cancel()
					return
				}
				_ = t.send(ctx, tunnelMessage{Type: "credit", ID: s.id, Bytes: len(data)})
			case <-ctx.Done():
				return
			}
		}
	}()
	select {
	case <-sent:
	case <-s.gone:
	case <-ctx.Done():
	}
	t.mu.Lock()
	_, open := t.streams[s.id]
	delete(t.streams, s.id)
	t.mu.Unlock()
	if open {
		_ = t.send(context.WithoutCancel(ctx), tunnelMessage{Type: "close", ID: s.id})
	}
}

// room is how much may be sent now, waiting until there's some.
func (t *tunnel) room(ctx context.Context, s *tunnelStream) int {
	for {
		t.mu.Lock()
		credit := s.credit
		t.mu.Unlock()
		if credit > 0 {
			return credit
		}
		select {
		case <-s.more:
		case <-s.gone:
			return 0
		case err := <-s.answer: // file sync, refused halfway
			s.answer <- err
			return 0
		case <-ctx.Done():
			return 0
		}
	}
}
