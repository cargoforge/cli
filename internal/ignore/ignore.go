// Package ignore applies a .dockerignore the way `docker build` does: each
// line is a pattern relative to the build context, `*` and `?` don't cross
// "/", `**` matches any number of folders, a leading "!" re-includes, and
// the last pattern that matches a path decides. Matching a folder excludes
// what's in it.
package ignore

import (
	"bufio"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
)

type pattern struct {
	re     *regexp.Regexp
	negate bool
}

// Matcher answers "is this path excluded" for one build context.
type Matcher struct {
	patterns []pattern
	// HasNegations: a folder can't be skipped wholesale, since something in
	// it may be re-included.
	HasNegations bool
}

// Load reads contextDir/.dockerignore; no file means nothing is excluded.
func Load(contextDir string) (*Matcher, error) {
	data, err := os.ReadFile(filepath.Join(contextDir, ".dockerignore"))
	if os.IsNotExist(err) {
		return &Matcher{}, nil
	}
	if err != nil {
		return nil, err
	}
	return Parse(string(data))
}

// Parse builds a Matcher from .dockerignore text.
func Parse(text string) (*Matcher, error) {
	m := &Matcher{}
	scanner := bufio.NewScanner(strings.NewReader(text))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		negate := strings.HasPrefix(line, "!")
		if negate {
			line = strings.TrimSpace(line[1:])
			m.HasNegations = true
		}
		line = strings.TrimPrefix(path.Clean("/"+line), "/")
		if line == "" || line == "." {
			continue
		}
		re, err := compile(line)
		if err != nil {
			return nil, err
		}
		m.patterns = append(m.patterns, pattern{re: re, negate: negate})
	}
	return m, scanner.Err()
}

func compile(p string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '*' && i+1 < len(p) && p[i+1] == '*':
			i++
			if i+1 < len(p) && p[i+1] == '/' {
				i++
				b.WriteString("(.*/)?") // "**/" : zero or more folders
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '\\' && i+1 < len(p):
			i++
			b.WriteString(regexp.QuoteMeta(string(p[i])))
		case c == '[':
			end := strings.IndexByte(p[i:], ']')
			if end < 0 {
				b.WriteString(regexp.QuoteMeta("["))
				continue
			}
			class := p[i+1 : i+end]
			if strings.HasPrefix(class, "!") {
				class = "^" + class[1:]
			}
			b.WriteString("[" + class + "]")
			i += end
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	// A pattern naming a folder also matches everything in it.
	b.WriteString("(/.*)?$")
	return regexp.Compile(b.String())
}

// Excluded reports whether rel (slash-separated, relative to the context)
// is excluded.
func (m *Matcher) Excluded(rel string) bool {
	excluded := false
	for _, p := range m.patterns {
		if p.re.MatchString(rel) {
			excluded = !p.negate
		}
	}
	return excluded
}
