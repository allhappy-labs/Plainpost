//go:build linux

package tenantkeys

import "golang.org/x/sys/unix"

func init() {
	excludeFromCoreDump = func(mem []byte) error { return unix.Madvise(mem, unix.MADV_DONTDUMP) }
}
