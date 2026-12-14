package postgres

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestLiveNotificationPolicyFirstWriteCASHasOneWinner proves that concurrent
// updates against an absent default row still observe one serialized
// expected-version transition. A row lock on the absent policy row alone
// cannot provide this guarantee.
func TestLiveNotificationPolicyFirstWriteCASHasOneWinner(t *testing.T) {
	repository, _ := liveRepository(t)
	account := liveAccount
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	const workers = 8
	start := make(chan struct{})
	results := make(chan error, workers)
	var group sync.WaitGroup
	for index := 0; index < workers; index++ {
		index := index
		group.Add(1)
		go func() {
			defer group.Done()
			<-start
			device, err := identity.ParseDeviceID("20000000-0000-4000-8000-00000000000" + string(rune('2'+index)))
			if err != nil {
				results <- err
				return
			}
			_, err = repository.ApplyNotificationPolicy(ctx, account, notification.PolicyUpdate{
				Mode:           notification.PolicyMode([]notification.PolicyMode{notification.PolicyRich, notification.PolicySenderSubject}[index%2]),
				Expected:       1,
				IdempotencyKey: "first-write-cas-" + string(rune('a'+index)),
				Device:         device,
				Epoch:          1,
			})
			results <- err
		}()
	}
	close(start)
	group.Wait()
	close(results)

	winners := 0
	conflicts := 0
	for err := range results {
		switch {
		case err == nil:
			winners++
		case errors.Is(err, notification.ErrConflict):
			conflicts++
		default:
			t.Fatalf("first-write CAS unexpected error: %v", err)
		}
	}
	if winners != 1 || conflicts != workers-1 {
		t.Fatalf("first-write CAS winners/conflicts=%d/%d, want 1/%d", winners, conflicts, workers-1)
	}
	var mode string
	var version int
	if err := repository.pool.QueryRow(ctx, `SELECT mode,policy_version FROM node_notification_policy_defaults WHERE account_id=$1`, account.String()).Scan(&mode, &version); err != nil {
		t.Fatal(err)
	}
	if version != 2 || (mode != string(notification.PolicyRich) && mode != string(notification.PolicySenderSubject)) {
		t.Fatalf("first-write CAS final policy=%q/%d, want one mode at version 2", mode, version)
	}
}
