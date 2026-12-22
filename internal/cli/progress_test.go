package cli

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// screen is a terminal both stdout and stderr go to.
type screen struct {
	mu  sync.Mutex
	raw bytes.Buffer
}

func (s *screen) Write(b []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.raw.Write(b)
}

func (s *screen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.raw.String()
}

// shown is what the screen ends up showing: \r goes back to the start of the
// line, and what follows overwrites it.
func (s *screen) shown() string {
	var out []string
	for _, line := range strings.Split(s.String(), "\n") {
		var cells []rune
		col := 0
		for _, r := range line {
			if r == '\r' {
				col = 0
				continue
			}
			if col < len(cells) {
				cells[col] = r
			} else {
				cells = append(cells, r)
			}
			col++
		}
		out = append(out, strings.TrimRight(string(cells), " "))
	}
	return strings.Join(out, "\n")
}

func (s *screen) waitFor(t *testing.T, text string) {
	t.Helper()
	for i := 0; i < 500; i++ {
		if strings.Contains(s.String(), text) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("%q never shown; got %q", text, s.String())
}

func progressApp(on bool, width int) (*App, *screen) {
	s := &screen{}
	return &App{Out: s, Err: s, In: strings.NewReader(""), progress: &progress{
		w: s, width: func() int { return width }, enabled: func() bool { return on },
		delay: time.Millisecond, tick: time.Millisecond,
	}}, s
}

func TestProgressIsErasedAroundOutputAndAtTheEnd(t *testing.T) {
	a, s := progressApp(true, 80)
	done := a.waiting("Deploying shop")
	s.waitFor(t, "Deploying shop (0s)")
	a.printf("  starting\n")
	done()
	a.printf("Deployed.\n")
	if got := s.shown(); got != "  starting\nDeployed.\n" {
		t.Errorf("shown = %q", got)
	}
}

func TestTheOutermostWaitIsShown(t *testing.T) {
	a, s := progressApp(true, 80)
	defer a.waiting("Deploying shop")()
	inner := a.waiting("Waiting for CargoForge")
	s.waitFor(t, "Deploying shop")
	time.Sleep(20 * time.Millisecond)
	inner()
	if strings.Contains(s.String(), "Waiting for CargoForge") {
		t.Errorf("the inner wait was shown: %q", s.String())
	}
}

func TestProgressStaysOffWithoutTheFlagOrWhenTurnedOff(t *testing.T) {
	for _, name := range []string{"feature flag", "--no-progress"} {
		a, s := progressApp(name != "feature flag", 80)
		a.noProgress = name == "--no-progress"
		done := a.waiting("Deploying shop")
		time.Sleep(20 * time.Millisecond)
		done()
		if s.String() != "" {
			t.Errorf("%s: shown %q", name, s.String())
		}
	}
}

func TestAShortWaitShowsNothingAndDoesntAskForTheFlag(t *testing.T) {
	a, s := progressApp(true, 80)
	a.progress.delay = time.Hour
	a.progress.enabled = func() bool { t.Error("asked for the flag"); return true }
	a.waiting("Waiting for CargoForge")()
	if s.String() != "" {
		t.Errorf("shown %q", s.String())
	}
}

func TestProgressFitsTheTerminal(t *testing.T) {
	a, s := progressApp(true, 12)
	done := a.waiting("Deploying a-long-project-name")
	s.waitFor(t, "Deploying")
	done()
	for _, part := range strings.Split(s.String(), "\r") {
		if len(part) > 11 {
			t.Errorf("%q is wider than the terminal", part)
		}
	}
}

func TestNoProgressWorksBeforeAndAfterTheCommand(t *testing.T) {
	f := newFakeAPI(t)
	signedIn(t, f)
	f.on("GET /projects", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		_, _ = w.Write([]byte("[]"))
	})
	for _, c := range []struct {
		args []string
		want bool
	}{
		{[]string{"projects"}, true},
		{[]string{"--no-progress", "projects"}, false},
		{[]string{"projects", "--no-progress"}, false},
	} {
		a, s := progressApp(true, 80)
		if code := a.Run(context.Background(), c.args); code != 0 {
			t.Fatalf("%v: exit %d: %s", c.args, code, s.String())
		}
		if got := strings.Contains(s.String(), "Waiting for CargoForge"); got != c.want {
			t.Errorf("%v: shown = %v, want %v", c.args, got, c.want)
		}
	}
}

func TestTransferLabels(t *testing.T) {
	c := &countedReader{r: strings.NewReader(strings.Repeat("x", 512))}
	_, _ = c.Read(make([]byte, 256))
	if got := c.label("Uploading", 512); got != "Uploading 50% of 512 bytes" {
		t.Error(got)
	}
	if got := c.label("Downloading", -1); got != "Downloading, 256 bytes so far" {
		t.Error(got)
	}
	if got := elapsed(72 * time.Second); got != "1m 12s" {
		t.Error(got)
	}
}
