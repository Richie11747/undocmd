//go:build linux || darwin

package snapshot

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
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
	for _, line := range strings.Split(strings.TrimPrefix(string(b), "\ufeff"), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if trimmed := strings.TrimRight(line, " "); escaped(trimmed) && trimmed != line {
			line = trimmed + " "
		} else {
			line = trimmed
		}
		if line != "" && !strings.HasPrefix(line, "#") {
			out = append(out, line)
		}
	}
	return out
}

// escaped reports whether the character after s is preceded by a backslash that
// is not itself escaped.
func escaped(s string) bool {
	return (len(s)-len(strings.TrimRight(s, `\`)))%2 == 1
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
			ru.dirOnly, p = true, strings.TrimSuffix(p, "/")
		}
		anchored := strings.Contains(p, "/")
		p = strings.TrimPrefix(p, "/")
		if p == "" {
			continue
		}
		expr, ok := translate(p, anchored)
		if !ok {
			continue // like Git, which never matches a broken pattern
		}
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

// translate turns a pattern into a regular expression. "**" crosses folders
// only in patterns with a slash.
func translate(p string, slashes bool) (expr string, ok bool) {
	var b strings.Builder
	for i := 0; i < len(p); {
		switch p[i] {
		case '*':
			start := i
			for i < len(p) && p[i] == '*' {
				i++
			}
			rest := p[i:]
			whole := slashes && i-start > 1 && (start == 0 || p[start-1] == '/')
			switch {
			case whole && strings.HasPrefix(rest, "/"):
				b.WriteString(`(?:.*/)?`)
				i++
			case whole && (rest == "" || strings.HasPrefix(rest, `\/`)):
				b.WriteString(`.*`)
			default:
				b.WriteString(`[^/]*`)
			}
		case '?':
			b.WriteString(`[^/]`)
			i++
		case '[':
			set, n := class(p[i:])
			if n == 0 {
				return "", false
			}
			b.WriteString(set)
			i += n
		case '\\':
			if i++; i == len(p) {
				return "", false
			}
			fallthrough
		default:
			// Quote a whole run of plain bytes so that multi-byte characters
			// stay together.
			n := strings.IndexAny(p[i+1:], `*?[\`)
			if n < 0 {
				n = len(p) - i - 1
			}
			b.WriteString(regexp.QuoteMeta(p[i : i+1+n]))
			i += 1 + n
		}
	}
	return b.String(), true
}

// class translates a set such as [a-z] at the start of p and returns its
// length, or 0 if it is broken. A set never matches a slash.
func class(p string) (expr string, n int) {
	i := 1
	not := i < len(p) && (p[i] == '!' || p[i] == '^')
	if not {
		i++
	}
	// one reads a single, possibly escaped character.
	one := func() (rune, bool) {
		if i < len(p) && p[i] == '\\' {
			i++
		}
		if i >= len(p) {
			return 0, false
		}
		r, size := utf8.DecodeRuneInString(p[i:])
		i += size
		return r, true
	}
	var b strings.Builder
	add := func(lo, hi rune) {
		if lo <= hi {
			fmt.Fprintf(&b, `\x{%x}-\x{%x}`, lo, hi)
		}
	}
	for first := true; ; first = false {
		if i >= len(p) {
			return "", 0
		}
		if p[i] == ']' && !first {
			i++
			break
		}
		if strings.HasPrefix(p[i:], "[:") {
			if end := strings.IndexByte(p[i:], ']'); end < 0 {
				return "", 0
			} else if name := p[i+2 : i+end]; strings.HasSuffix(name, ":") {
				i += end + 1
				if name = strings.TrimSuffix(name, ":"); name == "graph" || name == "print" || name == "punct" {
					// These contain the slash.
					for r := rune(' '); r < 0x7f; r++ {
						punct := !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != ' '
						if r != '/' && (punct || name == "print" || (name == "graph" && r != ' ')) {
							add(r, r)
						}
					}
				} else if strings.Contains(" alnum alpha blank cntrl digit lower space upper xdigit ", " "+name+" ") {
					b.WriteString("[:" + name + ":]")
				} else {
					return "", 0
				}
				continue
			}
		}
		lo, ok := one()
		if !ok {
			return "", 0
		}
		hi := lo
		if i+1 < len(p) && p[i] == '-' && p[i+1] != ']' {
			i++
			if hi, ok = one(); !ok {
				return "", 0
			}
		}
		if lo <= '/' && '/' <= hi && !not {
			add(lo, '/'-1)
			lo = '/' + 1
		}
		add(lo, hi)
	}
	switch {
	case not:
		return "[^/" + b.String() + "]", i
	case b.Len() == 0:
		return `[^\x{0}-\x{10ffff}]`, i // for example [z-a]
	}
	return "[" + b.String() + "]", i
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
