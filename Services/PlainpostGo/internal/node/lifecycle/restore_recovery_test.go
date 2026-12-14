package lifecycle

import (
	"context"
	"errors"
	"testing"
)

func TestRecoveryBeforeReadyFailsClosedBeforeDeletionGate(t *testing.T) {
	recovery := &recoveryBeforeReadyStub{err: errors.New("incomplete restore")}
	gate, err := NewRecoveryBeforeReady(recovery)
	if err != nil {
		t.Fatal(err)
	}
	if err := gate.Check(context.Background()); !errors.Is(err, ErrRecoveryPending) {
		t.Fatalf("Check() = %v", err)
	}
	if recovery.calls != 1 {
		t.Fatalf("recover calls = %d", recovery.calls)
	}
}

type recoveryBeforeReadyStub struct {
	calls int
	err   error
}

func (stub *recoveryBeforeReadyStub) RecoverBeforeReady(context.Context) error {
	stub.calls++
	return stub.err
}
