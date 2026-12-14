package changefeed

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func testAccount(t *testing.T, value string) identity.AccountID {
	t.Helper()
	account, err := identity.ParseAccountID(value)
	if err != nil {
		t.Fatal(err)
	}
	return account
}

func closed(channel <-chan struct{}) bool {
	select {
	case <-channel:
		return true
	default:
		return false
	}
}

func TestNotifyWakesOnlyThatAccountsWaiters(t *testing.T) {
	feed := New()
	first := testAccount(t, "10000000-0000-4000-8000-000000000001")
	second := testAccount(t, "10000000-0000-4000-8000-000000000002")
	firstChanged, secondChanged := feed.Changed(first), feed.Changed(second)
	if closed(firstChanged) || closed(secondChanged) {
		t.Fatal("a fresh change signal fired before any commit")
	}
	feed.Notify(first)
	if !closed(firstChanged) {
		t.Fatal("Notify did not wake the account's waiter")
	}
	if closed(secondChanged) {
		t.Fatal("Notify woke another account's waiter")
	}
	if closed(feed.Changed(first)) {
		t.Fatal("a signal taken after Notify fired for the earlier commit")
	}
}

func TestNotifyWithoutWaitersAndZeroAccountAreHarmless(t *testing.T) {
	feed := New()
	feed.Notify(testAccount(t, "10000000-0000-4000-8000-000000000003"))
	feed.Notify(identity.AccountID{})
	var none *Feed
	none.Notify(testAccount(t, "10000000-0000-4000-8000-000000000003"))
	none.Close()
	if !closed(none.Changed(identity.AccountID{})) || !closed(none.Done()) {
		t.Fatal("a nil feed must never hold a waiter")
	}
}

func TestCloseReleasesEveryWaiterAndLaterWaits(t *testing.T) {
	feed := New()
	account := testAccount(t, "10000000-0000-4000-8000-000000000004")
	changed := feed.Changed(account)
	feed.Close()
	feed.Close()
	select {
	case <-feed.Done():
	case <-time.After(time.Second):
		t.Fatal("Close did not signal Done")
	}
	if closed(changed) {
		t.Fatal("Close must signal through Done, not as a commit")
	}
	if !closed(feed.Done()) {
		t.Fatal("Done reopened")
	}
	feed.Notify(account)
}
