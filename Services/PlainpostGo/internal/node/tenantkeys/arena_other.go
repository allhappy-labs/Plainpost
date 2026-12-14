//go:build !linux && !darwin

package tenantkeys

// mapArena falls back to heap memory, which is neither locked nor excluded
// from core dumps.
func mapArena() (mem []byte, locked bool) { return make([]byte, arenaSize), false }

// unmapArena has nothing to give back: the fallback arena is heap memory.
func unmapArena([]byte) {}

func memlockLimitReason() string { return "key memory locking is not supported on this platform" }
