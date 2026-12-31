//go:build linux || darwin

package cli

import (
	"math/rand"
	"slices"
	"testing"
)

func TestMyersRebuildsBothSides(t *testing.T) {
	key := func(s string) string { return s }
	for seed := range int64(2000) {
		r := rand.New(rand.NewSource(seed))
		gen := func() []string {
			out := make([]string, r.Intn(12))
			for i := range out {
				out[i] = string(rune('a' + r.Intn(4)))
			}
			return out
		}
		a, b := gen(), gen()
		var left, right []string
		for _, l := range myers(a, b, key) {
			if l.op != '+' {
				left = append(left, l.text)
			}
			if l.op != '-' {
				right = append(right, l.text)
			}
		}
		if !slices.Equal(left, a) || !slices.Equal(right, b) {
			t.Fatalf("seed %d: %v -> %v gave %v / %v", seed, a, b, left, right)
		}
	}
}

func TestShowHidesControlCharacters(t *testing.T) {
	for in, want := range map[string]string{
		"žltý kôň.txt":  "žltý kôň.txt",
		`with "quotes"`: `with "quotes"`,
		"a\x1b[2Jb":     `"a\x1b[2Jb"`,
		"bad\xff":       `"bad\xff"`,
	} {
		if got := show(in); got != want {
			t.Errorf("show(%q) = %s", in, got)
		}
	}
}
