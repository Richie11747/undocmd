//go:build linux || darwin

package store

import (
	"encoding/json"
	"testing"
)

func TestRawKeepsEveryByte(t *testing.T) {
	for _, s := range []string{"", "a", "žltý kôň", "\xff\xfe", "b64:x", "a\nb", "<&>", "\uFFFD"} {
		b, err := json.Marshal(Entry{Path: Raw(s)})
		if err != nil {
			t.Fatal(err)
		}
		var e Entry
		if err := json.Unmarshal(b, &e); err != nil || string(e.Path) != s {
			t.Errorf("%q came back as %q (%v)", s, e.Path, err)
		}
	}
}
