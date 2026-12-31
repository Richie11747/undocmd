//go:build linux || darwin

package clone

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"
)

// A process in the background may swap the folder for a symlink while undocmd
// is writing. The file must still end up in the folder that was opened.
func TestSwappedFolder(t *testing.T) {
	base := t.TempDir()
	stage, moved, outside := filepath.Join(base, "stage"), filepath.Join(base, "moved"), filepath.Join(base, "outside")
	for _, d := range []string{stage, outside} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	from := filepath.Join(base, "src")
	if err := os.WriteFile(from, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(from)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dir, err := unix.Open(stage, unix.O_RDONLY|unix.O_DIRECTORY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(dir)
	if err := os.Rename(stage, moved); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, stage); err != nil {
		t.Fatal(err)
	}
	if _, err := File(src, dir, "0"); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(moved, "0")); err != nil || string(b) != "data" {
		t.Fatalf("%q %v", b, err)
	}
	if left, _ := os.ReadDir(outside); len(left) > 0 {
		t.Fatal("wrote through the symlink")
	}
	// Never write through a link that waits at the destination.
	if err := unix.Symlinkat(filepath.Join(outside, "x"), dir, "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := File(src, dir, "1"); err == nil {
		t.Fatal("wrote to an existing link")
	}
	if left, _ := os.ReadDir(outside); len(left) > 0 {
		t.Fatal("followed the link")
	}
}
