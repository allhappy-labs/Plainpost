//go:build linux || darwin

package tenantkeys

import "golang.org/x/sys/unix"

// excludeFromCoreDump is set on Linux to MADV_DONTDUMP.
var excludeFromCoreDump = func([]byte) error { return nil }

// mapArena returns anonymous private memory outside the Go heap, mlocked and
// excluded from core dumps where the platform allows. locked is false when
// either step failed; the memory is still usable.
func mapArena() (mem []byte, locked bool) {
	mem, err := unix.Mmap(-1, 0, arenaSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return make([]byte, arenaSize), false
	}
	locked = unix.Mlock(mem) == nil
	if excludeFromCoreDump(mem) != nil {
		locked = false
	}
	return mem, locked
}

// unmapArena gives back an arena mapArena returned that will not be used. A
// heap fallback is not a mapping; Munmap refuses it and the GC reclaims it.
func unmapArena(mem []byte) { _ = unix.Munmap(mem) }

// memlockLimitReason describes RLIMIT_MEMLOCK for a skip or warning message.
func memlockLimitReason() string {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit); err != nil {
		return "mlock failed; RLIMIT_MEMLOCK is unreadable"
	}
	return "mlock failed; raise RLIMIT_MEMLOCK (soft limit " + formatLimit(limit.Cur) + " bytes)"
}

func formatLimit(v uint64) string {
	if v == unix.RLIM_INFINITY {
		return "unlimited"
	}
	var buf [20]byte
	i := len(buf)
	for {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
		if v == 0 {
			return string(buf[i:])
		}
	}
}
