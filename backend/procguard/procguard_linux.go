// File overview: Keeps this process's memory and environment out of reach of
// the programs it starts.

// Package procguard hides the server from its own helper programs.
package procguard

import "syscall"

const (
	prGetDumpable = 3
	prSetDumpable = 4
)

// Protect marks the process as not dumpable. The attachment readers run as the
// same user as the server, and Linux lets processes of one user read each
// other's /proc/<pid>/environ and memory -- which is where the master key is --
// unless the process being read has opted out. A program started from here is
// dumpable again by itself, so nothing else changes.
func Protect() error {
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetDumpable, 0, 0); errno != 0 {
		return errno
	}
	return nil
}

func dumpable() (int, error) {
	value, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prGetDumpable, 0, 0)
	if errno != 0 {
		return 0, errno
	}
	return int(value), nil
}
