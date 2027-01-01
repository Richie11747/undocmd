//go:build linux || darwin

package store

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

// After returns the name and location for the n-th content that a finished run
// left behind.
func (s *Store) After(id, n int) (object, file string, err error) {
	if err := os.MkdirAll(s.path("objects", strconv.Itoa(id)), 0o700); err != nil {
		return "", "", err
	}
	object = fmt.Sprintf("%d/a%d", id, n)
	return object, s.Object(object), nil
}

// AddRefs notes that a record needs more objects.
func (s *Store) AddRefs(id int, objects []string) error {
	name := filepath.Join(s.runDir(id), "refs")
	old, err := os.ReadFile(name)
	if err != nil {
		return err
	}
	return writeFile(name, func(w io.Writer) error {
		if _, err := w.Write(old); err != nil {
			return err
		}
		for _, o := range objects {
			if _, err := fmt.Fprintln(w, o); err != nil {
				return err
			}
		}
		return nil
	})
}
