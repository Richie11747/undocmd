//go:build linux || darwin

package snapshot

import (
	"bufio"
	"bytes"
	"fmt"
	"regexp"
	"strings"
)

// IgnoreFile is read from the top of every watched folder.
const IgnoreFile = ".undocmdignore"

// DefaultIgnore is left out unless a later "!pattern" brings it back. It lists
// only folders that tools can rebuild on their own.
var DefaultIgnore = []string{
	"node_modules/",
	"__pycache__/",
	".cache/",
	".pytest_cache/",
	".mypy_cache/",
	".ruff_cache/",
	".parcel-cache/",
	".turbo/",
	".gradle/",
	".next/cache/",
}

type rule struct {
	re      *regexp.Regexp
	keep    bool
	dirOnly bool
}

// Rules decides which paths are left out. The syntax is that of .gitignore.
type Rules struct{ list []rule }

// ParseIgnore returns the patterns in the contents of an ignore file.
func ParseIgnore(b []byte) []string {
	var out []string
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSuffix(sc.Text(), "\r")
		if trimmed := strings.TrimRight(line, " \t"); !strings.HasSuffix(trimmed, `\`) {
			line = trimmed
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// Compile builds rules. The last matching pattern wins.
func Compile(patterns []string) (*Rules, error) {
	r := &Rules{}
	for _, p := range patterns {
		orig := p
		var ru rule
		if strings.HasPrefix(p, "!") {
			ru.keep, p = true, p[1:]
		}
		if strings.HasSuffix(p, "/") {
			ru.dirOnly, p = true, strings.TrimRight(p, "/")
		}
		anchored := strings.Contains(p, "/")
		p = strings.TrimPrefix(p, "/")
		if p == "" {
			continue
		}
		expr := translate(p)
		if !anchored {
			expr = `(?:.*/)?` + expr
		}
		re, err := regexp.Compile(`(?s)\A` + expr + `\z`)
		if err != nil {
			return nil, fmt.Errorf("bad ignore pattern %q", orig)
		}
		ru.re = re
		r.list = append(r.list, ru)
	}
	return r, nil
}

func translate(p string) string {
	var b strings.Builder
	for i := 0; i < len(p); {
		rest := p[i:]
		switch {
		case strings.HasPrefix(rest, "**/") && (i == 0 || p[i-1] == '/'):
			b.WriteString(`(?:.*/)?`)
			i += 3
		case rest == "**" && i > 0 && p[i-1] == '/':
			b.WriteString(`.+`)
			i += 2
		case rest[0] == '*':
			b.WriteString(`[^/]*`)
			for i < len(p) && p[i] == '*' {
				i++
			}
		case rest[0] == '?':
			b.WriteString(`[^/]`)
			i++
		case rest[0] == '[':
			end := strings.IndexByte(rest[1:], ']')
			if end < 1 {
				b.WriteString(`\[`)
				i++
				continue
			}
			set := strings.ReplaceAll(rest[1:end+1], `\`, `\\`)
			if set[0] == '!' {
				set = "^/" + set[1:]
			}
			b.WriteString("[" + set + "]")
			i += end + 2
		case rest[0] == '\\' && len(rest) > 1:
			b.WriteString(regexp.QuoteMeta(rest[1:2]))
			i += 2
		default:
			// Quote a whole run of plain bytes so multi-byte characters stay
			// together.
			n := strings.IndexAny(rest[1:], `*?[\`)
			if n < 0 {
				n = len(rest) - 1
			}
			if s := strings.Index(rest[1:n+1], "/"); s >= 0 {
				n = s + 1
			}
			b.WriteString(regexp.QuoteMeta(rest[:n+1]))
			i += n + 1
		}
	}
	return b.String()
}

// Match reports whether rel itself is left out.
func (r *Rules) Match(rel string, dir bool) bool {
	out := false
	for _, ru := range r.list {
		if (!ru.dirOnly || dir) && ru.keep == out && ru.re.MatchString(rel) {
			out = !ru.keep
		}
	}
	return out
}

// MatchTree reports whether rel or one of its parents is left out.
func (r *Rules) MatchTree(rel string) bool {
	for i := 0; i < len(rel); i++ {
		if rel[i] == '/' && r.Match(rel[:i], true) {
			return true
		}
	}
	return r.Match(rel, true)
}
