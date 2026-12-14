//go:build !darwin

package nosigpipe

import "syscall"

func control(_, _ string, _ syscall.RawConn) error { return nil }
