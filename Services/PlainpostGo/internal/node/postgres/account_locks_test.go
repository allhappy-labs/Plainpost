package postgres

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

func TestAccountLocksTakeTurnsPerAccount(t *testing.T) {
	var locks accountLocks
	first, second := mustAccountID("00000000-0000-4000-8000-000000000101"), mustAccountID("00000000-0000-4000-8000-000000000102")
	release, err := locks.acquire(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	// Another account is not held up.
	other, err := locks.acquire(context.Background(), second)
	if err != nil {
		t.Fatal(err)
	}
	other()
	// The same account waits for its turn.
	acquired := make(chan func(), 1)
	go func() {
		next, err := locks.acquire(context.Background(), first)
		if err != nil {
			t.Error(err)
			return
		}
		acquired <- next
	}()
	select {
	case <-acquired:
		t.Fatal("a second holder of the same account did not wait")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	select {
	case next := <-acquired:
		next()
	case <-time.After(time.Second):
		t.Fatal("the waiter did not get its turn after the release")
	}
	// A waiter whose context ends leaves without a turn.
	release, err = locks.acquire(context.Background(), first)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := locks.acquire(ctx, first); !errors.Is(err, context.Canceled) {
		t.Fatalf("acquire with an ended context = %v, want context.Canceled", err)
	}
	release()
	locks.mu.Lock()
	defer locks.mu.Unlock()
	if len(locks.locks) != 0 {
		t.Fatalf("%d account entries left after every release, want none", len(locks.locks))
	}
}

func TestBulkPublicationsAreLargePagesOnly(t *testing.T) {
	small := mail.ProviderDelta{Messages: make([]mail.Message, 2), Memberships: make([]mail.Membership, 2)}
	if bulkPublication(small) {
		t.Fatal("a new-mail page is bulk; it would queue behind first syncs")
	}
	page := mail.ProviderDelta{Messages: make([]mail.Message, 8), Memberships: make([]mail.Membership, 8)}
	if !bulkPublication(page) {
		t.Fatal("a first sync's page is not bulk")
	}
	if slots := bulkPublicationSlots(nil); slots < 2 {
		t.Fatalf("bulkPublicationSlots(nil) = %d, want at least 2", slots)
	}
}

func TestFirstSyncPageSlotsBoundPagesInFlight(t *testing.T) {
	if slots := firstSyncPageSlots(nil); slots != 4*bulkPublicationSlots(nil) {
		t.Fatalf("firstSyncPageSlots(nil) = %d, want four per bulk commit slot", slots)
	}
	repository := &Repository{firstSyncPages: make(chan struct{}, 1)}
	release, err := repository.AcquireFirstSyncPage(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := repository.AcquireFirstSyncPage(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("second page with one slot = %v, want it to wait", err)
	}
	release()
	again, err := repository.AcquireFirstSyncPage(context.Background())
	if err != nil {
		t.Fatalf("page after a release = %v", err)
	}
	again()
}
