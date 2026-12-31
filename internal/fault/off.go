//go:build !undocmdtest

// Package fault lets the test build kill undocmd at chosen points. In normal
// builds it does nothing.
package fault

// At marks a point where the test build can kill the process.
func At(string) {}
