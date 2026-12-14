package clientapi

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
)

type orderedSaga struct {
	steps   *[]string
	stopErr error
}

func (s orderedSaga) Stop(context.Context) error {
	*s.steps = append(*s.steps, "stop")
	return s.stopErr
}

func (s orderedSaga) Purge(context.Context) ([32]byte, error) {
	*s.steps = append(*s.steps, "purge")
	return [32]byte{1}, nil
}

func (s orderedSaga) EraseStatus(context.Context) (lifecycle.EraseStatus, error) {
	return lifecycle.EraseStatus{Phase: lifecycle.ErasePhaseAcknowledged}, nil
}

// The Central link goes only once the erase can't be undone: after the
// request and the stop, right before the purge. An erase that fails before
// then leaves the link (and push) as it was.
func TestEraseDeletesTheCentralLinkOnlyBeforeThePurge(t *testing.T) {
	account := operationsPrincipal(t).AccountID
	var steps []string
	operations := CoordinatorOperations{AccountID: account, EraseSaga: orderedSaga{steps: &steps},
		RequestErase: func(context.Context) error { steps = append(steps, "request"); return nil },
		BeforePurge:  func(context.Context) []byte { steps = append(steps, "link"); return []byte("order") },
	}
	result, err := operations.Erase(context.Background(), account)
	if err != nil || !reflect.DeepEqual(steps, []string{"request", "stop", "link", "purge"}) || string(result.CentralLinkDeletionOrder) != "order" {
		t.Fatalf("erase = %v %q %q", err, steps, result.CentralLinkDeletionOrder)
	}
	for name, operations := range map[string]CoordinatorOperations{
		"request fails": {AccountID: account, EraseSaga: orderedSaga{steps: &steps}, RequestErase: func(context.Context) error { return errors.New("no") }},
		"stop fails":    {AccountID: account, EraseSaga: orderedSaga{steps: &steps, stopErr: errors.New("no")}},
	} {
		steps = nil
		linked := false
		operations.BeforePurge = func(context.Context) []byte { linked = true; return nil }
		if _, err := operations.Erase(context.Background(), account); err == nil {
			t.Fatalf("%s: erase succeeded", name)
		}
		if linked {
			t.Fatalf("%s: the link went although the erase failed", name)
		}
	}
}
