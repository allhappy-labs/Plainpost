package lifecycle

import (
	"context"
	"errors"
)

// ErrRecoveryPending means restore state was missing, corrupt, incomplete, or
// otherwise uncertain. Startup must not convert it into readiness.
var ErrRecoveryPending = errors.New("sync node restore recovery is pending")

type RestoreRecovery interface{ RecoverBeforeReady(context.Context) error }

// RecoveryBeforeReady is the non-assembled lifecycle seam used by later
// startup composition before it checks Central deletion state or starts work.
type RecoveryBeforeReady struct{ recovery RestoreRecovery }

func NewRecoveryBeforeReady(recovery RestoreRecovery) (*RecoveryBeforeReady, error) {
	if recovery == nil {
		return nil, errors.New("restore recovery is unavailable")
	}
	return &RecoveryBeforeReady{recovery: recovery}, nil
}
func (gate *RecoveryBeforeReady) Check(ctx context.Context) error {
	if gate == nil || gate.recovery == nil || ctx == nil || ctx.Err() != nil {
		return ErrRecoveryPending
	}
	if err := gate.recovery.RecoverBeforeReady(ctx); err != nil {
		return ErrRecoveryPending
	}
	return nil
}
