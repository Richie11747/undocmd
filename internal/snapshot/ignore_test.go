//go:build linux || darwin

package snapshot

import "testing"

func TestIgnore(t *testing.T) {
	for _, c := range []struct {
		patterns string
		path     string
		dir      bool
		want     bool
	}{
		{"node_modules/", "node_modules", true, true},
		{"node_modules/", "a/b/node_modules", true, true},
		{"node_modules/", "node_modules", false, false},
		{"node_modules/\n!node_modules/", "node_modules", true, false},
		{"*.log", "a/b.log", false, true},
		{"/x.log", "a/x.log", false, false},
		{"/x.log", "x.log", false, true},
		{"a/*.txt", "a/b.txt", false, true},
		{"a/*.txt", "a/b/c.txt", false, false},
		{"a/**/z", "a/z", false, true},
		{"a/**/z", "a/b/c/z", false, true},
		{"**/foo", "x/foo", false, true},
		{"foo/**", "foo/a/b", false, true},
		{"foo/**", "foo", true, false},
		{"žl?tý *", "žltý kôň", false, false},
		{"žl[tT]ý *", "žltý kôň", false, true},
		{"file[!0-9]", "filex", false, true},
		{"file[!0-9]", "file1", false, false},
		{`\#keep`, "#keep", false, true},
		{"# comment\n\n", "# comment", false, false},
		{"a.c", "abc", false, false},
		{".next/cache/", ".next/cache", true, true},
	} {
		r, err := Compile(ParseIgnore([]byte(c.patterns)))
		if err != nil {
			t.Fatal(err)
		}
		if got := r.Match(c.path, c.dir); got != c.want {
			t.Errorf("%q on %q: got %v", c.patterns, c.path, got)
		}
	}
}
