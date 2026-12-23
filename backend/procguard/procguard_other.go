//go:build !linux

// Package procguard hides the server from its own helper programs.
package procguard

// Protect has nothing to do where there is no /proc.
func Protect() error { return nil }
