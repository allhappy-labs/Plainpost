//go:build darwin

package erasefs

// Darwin has no equivalent stable mount-ID syscall in this owner. Refuse the
// Linux-specific private-mount assertion rather than accepting a string claim.
func privateMountRoot(string) bool { return false }
