//go:build !linux

package oomscore

// Raise does nothing where the kernel has no such score: a native job on
// macOS never lends or borrows memory (SPEC §6.3).
func Raise(pid, score int) error { return nil }
