package cli

import (
	"strings"
	"testing"
)

// `cargoforge COMMAND -h` is what the help says to run, so it's never an
// error, and never needs signing in.
func TestEveryCommandHasHelp(t *testing.T) {
	t.Setenv("CARGOFORGE_CONFIG_DIR", t.TempDir())
	t.Setenv("CARGOFORGE_TOKEN", "")
	for _, c := range commands() {
		for _, ask := range []string{"-h", "--help"} {
			r := testApp(t, t.TempDir(), "", c.name, ask)
			said := r.out.String() + r.err.String()
			if r.code != 0 || strings.Contains(said, "Error:") {
				t.Errorf("%s %s exited %d: %s", c.name, ask, r.code, said)
			}
			if c.name != "version" && !strings.Contains(said, "Usage: cargoforge "+c.name) {
				t.Errorf("%s %s doesn't show its usage: %s", c.name, ask, said)
			}
		}
	}
}
