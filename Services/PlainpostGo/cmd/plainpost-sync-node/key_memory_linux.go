//go:build linux

package main

import "golang.org/x/sys/unix"

// restrictKeyMemoryDumps keeps unwrapped keys out of core dumps and away
// from same-user ptrace and /proc/<pid>/mem readers: RLIMIT_CORE=0 and
// PR_SET_DUMPABLE=0.
func restrictKeyMemoryDumps() error {
	if err := unix.Setrlimit(unix.RLIMIT_CORE, &unix.Rlimit{Cur: 0, Max: 0}); err != nil {
		return err
	}
	return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0)
}
