package ignore

import "testing"

func TestDockerignoreSemantics(t *testing.T) {
	m, err := Parse(`
# comment
node_modules
*.log
**/secret.txt
build/
!build/keep.txt
docs/*.md
/abs-ish
`)
	if err != nil {
		t.Fatal(err)
	}
	cases := map[string]bool{
		"node_modules":            true,
		"node_modules/x/index.js": true,
		"src/node_modules":        false, // a bare name matches at the context root only
		"app.log":                 true,
		"logs/app.log":            false, // * doesn't cross "/"
		"secret.txt":              true,
		"a/b/c/secret.txt":        true,
		"build/out.bin":           true,
		"build/keep.txt":          false, // re-included by "!"
		"docs/readme.md":          true,
		"docs/sub/readme.md":      false,
		"abs-ish":                 true,
		"src/main.go":             false,
	}
	for path, want := range cases {
		if got := m.Excluded(path); got != want {
			t.Errorf("Excluded(%q) = %v, want %v", path, got, want)
		}
	}
	if !m.HasNegations {
		t.Error("HasNegations should be true")
	}
}

func TestNoFileExcludesNothing(t *testing.T) {
	m, err := Load(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if m.Excluded("anything") {
		t.Error("nothing should be excluded without a .dockerignore")
	}
}
