package mirror

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/internal/safego"
)

// guardedCycle is one cycle under a guard (FFI-1): a panic in it (a Node answer that trips a decoder) fails that
// cycle alone, reported to the Fault the loop's context carries, and the loop backs off as after any failed pass
// (settle), so a poison answer never spins the loop nor ends the process.
func (l *Loop) guardedCycle(ctx context.Context, urgent bool) (outcome Outcome) {
	err := safego.Guard("node mirror: cycle", safego.FaultFrom(ctx), func() error {
		outcome = l.cycle(ctx, urgent)
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return OutcomeStopped
		}
		return OutcomeFailed
	}
	return outcome
}
