//go:build !linux && !darwin

package main

import (
	"fmt"
	"os"
)

func main() {
	fmt.Fprintln(os.Stderr, "undocmd supports macOS and Linux. On Windows, use it inside WSL.")
	os.Exit(1)
}
