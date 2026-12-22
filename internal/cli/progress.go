package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/cargoforge/cli/internal/api"
	"github.com/cargoforge/cli/internal/config"
)

// The progress line: one line on stderr saying what the CLI is waiting for
// and for how long, redrawn in place and erased when the wait ends. Only a
// terminal gets it, so piped output, logs and --json never contain any.
// Behind the cli_progress feature flag, which is only asked for once a wait
// is long enough to show something.

const (
	progressFlag     = "cli_progress"
	progressDelay    = 500 * time.Millisecond // a shorter wait shows nothing
	progressInterval = 200 * time.Millisecond
	progressFrames   = `|/-\`
)

type progress struct {
	w       io.Writer
	width   func() int
	enabled func() bool // asked once, off the caller's path
	delay   time.Duration
	tick    time.Duration

	mu sync.Mutex
	// waits are the ones going on, outermost first: that one is shown.
	waits []*wait
	drawn int // width of the line on screen, 0 for none
	frame int
	on    *bool
}

type wait struct {
	p     *progress
	label func() string
	since time.Time
	stop  chan struct{}
	once  sync.Once
}

// newProgress is the progress line for this process, or nil (which shows
// nothing) when stderr isn't a terminal or it's turned off.
func newProgress() *progress {
	fd := int(os.Stderr.Fd())
	if os.Getenv("CARGOFORGE_NO_PROGRESS") != "" || os.Getenv("TERM") == "dumb" || !term.IsTerminal(fd) {
		return nil
	}
	return &progress{
		w: os.Stderr,
		width: func() int {
			if w, _, err := term.GetSize(fd); err == nil && w > 0 {
				return w
			}
			return 80
		},
		enabled: progressEnabled,
		delay:   progressDelay,
		tick:    progressInterval,
	}
}

// progressEnabled: the account has the cli_progress feature flag on.
func progressEnabled() bool {
	apiURL, token, err := config.Resolve()
	if err != nil || token == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var flags struct {
		Flags map[string]bool `json:"flags"`
	}
	return api.New(apiURL, token).Get(ctx, "/feature-flags", &flags) == nil && flags.Flags[progressFlag]
}

// waiting shows label until the returned function is called.
func (a *App) waiting(label string) func() {
	return a.waitingFor(func() string { return label })
}

// waitingFor is waiting with a label that changes, like a percentage.
func (a *App) waitingFor(label func() string) func() {
	p := a.progress
	if p == nil || a.noProgress {
		return func() {}
	}
	w := &wait{p: p, label: label, since: time.Now(), stop: make(chan struct{})}
	p.mu.Lock()
	p.waits = append(p.waits, w)
	p.mu.Unlock()
	go w.run()
	return w.end
}

func (w *wait) run() {
	select {
	case <-w.stop:
		return
	case <-time.After(w.p.delay):
	}
	if !w.p.isOn() {
		return
	}
	t := time.NewTicker(w.p.tick)
	defer t.Stop()
	for {
		w.draw()
		select {
		case <-w.stop:
			return
		case <-t.C:
		}
	}
}

func (w *wait) end() {
	w.once.Do(func() {
		p := w.p
		p.mu.Lock()
		defer p.mu.Unlock()
		close(w.stop)
		for i, other := range p.waits {
			if other == w {
				p.waits = append(p.waits[:i], p.waits[i+1:]...)
				break
			}
		}
		if len(p.waits) == 0 {
			p.erase()
		}
	})
}

func (w *wait) draw() {
	p := w.p
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.waits) == 0 || p.waits[0] != w {
		return
	}
	frame := progressFrames[p.frame%len(progressFrames)]
	p.frame++
	line := []rune(fmt.Sprintf("%c %s (%s)", frame, w.label(), elapsed(time.Since(w.since))))
	// Short of the last column, or some terminals wrap and leave lines behind.
	if limit := p.width() - 1; len(line) > limit {
		line = line[:max(limit, 0)]
	}
	pad := max(p.drawn-len(line), 0)
	fmt.Fprintf(p.w, "\r%s%s", string(line), strings.Repeat(" ", pad))
	p.drawn = len(line) + pad
}

// erase blanks the line with spaces, not an escape code, so it also works on
// a Windows console without VT processing. The caller holds mu.
func (p *progress) erase() {
	if p.drawn > 0 {
		fmt.Fprintf(p.w, "\r%s\r", strings.Repeat(" ", p.drawn))
		p.drawn = 0
	}
}

// print runs write with the progress line out of the way; it comes back
// under the new output on the next tick.
func (p *progress) print(write func()) {
	if p == nil {
		write()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.erase()
	write()
}

func (p *progress) isOn() bool {
	p.mu.Lock()
	on := p.on
	p.mu.Unlock()
	if on != nil {
		return *on
	}
	got := p.enabled()
	p.mu.Lock()
	p.on = &got
	p.mu.Unlock()
	return got
}

func elapsed(d time.Duration) string {
	s := int(d.Seconds())
	if s < 60 {
		return fmt.Sprintf("%ds", s)
	}
	return fmt.Sprintf("%dm %02ds", s/60, s%60)
}

// countedReader counts what's been read, for a transfer's progress line.
type countedReader struct {
	r    io.Reader
	mu   sync.Mutex
	done int64
}

func (c *countedReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.mu.Lock()
	c.done += int64(n)
	c.mu.Unlock()
	return n, err
}

// label is "Uploading 45% of 12.0 MB", or without a known total, how much
// has gone through.
func (c *countedReader) label(verb string, total int64) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if total <= 0 {
		return fmt.Sprintf("%s, %s so far", verb, humanBytes(c.done))
	}
	return fmt.Sprintf("%s %d%% of %s", verb, min(c.done*100/total, 100), humanBytes(total))
}
