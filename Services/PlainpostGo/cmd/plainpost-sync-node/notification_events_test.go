package main

import (
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A typed event always carries a badge. When the unread count can't be read, the account's
// last known count stands in, never 0 (which would clear the app badge on every device); with
// none known yet the event is held back for the next drain.
func TestEventBadgeKeepsTheLastKnownCountWhenItCantBeRead(t *testing.T) {
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000901")
	other, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000902")
	unreadable := errors.New("database unavailable")
	var answer uint16
	var answerErr error
	read := func(context.Context, identity.AccountID) (uint16, error) { return answer, answerErr }
	publisher := &nodeNotificationPublisher{}
	ctx := context.Background()

	answerErr = unreadable
	if badge, err := publisher.eventBadge(ctx, account, read); !errors.Is(err, unreadable) || badge != 0 {
		t.Fatalf("no count known yet = %d, %v; want the event held back", badge, err)
	}
	answer, answerErr = 7, nil
	if badge, err := publisher.eventBadge(ctx, account, read); err != nil || badge != 7 {
		t.Fatalf("readable = %d, %v", badge, err)
	}
	answer, answerErr = 0, unreadable
	if badge, err := publisher.eventBadge(ctx, account, read); err != nil || badge != 7 {
		t.Fatalf("unreadable after 7 = %d, %v; want the last known 7", badge, err)
	}
	if _, err := publisher.eventBadge(ctx, other, read); !errors.Is(err, unreadable) {
		t.Fatalf("another account used this one's count: %v", err)
	}
	answer, answerErr = 0, nil
	if badge, err := publisher.eventBadge(ctx, account, read); err != nil || badge != 0 {
		t.Fatalf("a real 0 = %d, %v; want 0 (all read)", badge, err)
	}
}
