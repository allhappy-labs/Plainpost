// Package limit is a cap read at the moment it is applied rather than once at
// assembly, so a hosted tenant's limits (node-admin.tenant-limits.v1) change
// without a restart.
package limit

import "context"

// Cap reports one cap; zero is off. A nil Cap is off.
type Cap func(context.Context) int

// Fixed is a cap that never changes.
func Fixed(n int) Cap {
	if n <= 0 {
		return nil
	}
	return func(context.Context) int { return n }
}

// At is the cap now; zero (off) for a nil Cap or a negative answer.
func (c Cap) At(ctx context.Context) int {
	if c == nil {
		return 0
	}
	return max(c(ctx), 0)
}
