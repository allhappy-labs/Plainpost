package postgres

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// What the projection says of a move whose answer was lost (NS-2). The Node notes the move's message while the
// source membership still names it; afterwards the source membership and the message's membership in the
// destination decide: applied, not applied, or neither (left to its window, as every such move used to be).
func TestLiveTheProjectionSaysWhetherAMoveHappened(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	message := seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{Mailbox: "INBOX", UIDValidity: 17, UID: 7, RFCMessageID: "<moved@example.test>"})
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Archive", 1); err != nil {
		t.Fatal(err)
	}
	source := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, RawID: "7"}
	archive := mail.ProviderMailbox{ID: "Archive", Epoch: 1}
	observe := func(operation string) MoveObservation {
		t.Helper()
		observation, err := repository.ObserveMove(ctx, liveAccount, logical, operation, source, archive)
		if err != nil {
			t.Fatal(err)
		}
		return observation
	}

	// A move the Node noted nothing for says only what the source holds.
	if got := observe("move-1"); !got.InSource || got.MessageKnown || got.Applied() || got.NotApplied() {
		t.Fatalf("before the note = %+v; want in the source and nothing more", got)
	}
	// A source membership that does not exist notes nothing.
	gone := mail.DraftProviderReference{Mailbox: source.Mailbox, RawID: "999"}
	if err := repository.RememberMoveMessage(ctx, liveAccount, logical, "move-of-nothing", gone); err != nil {
		t.Fatal(err)
	}
	if got, err := repository.ObserveMove(ctx, liveAccount, logical, "move-of-nothing", gone, archive); err != nil || got.MessageKnown || got.InSource {
		t.Fatalf("a move of no membership = %+v, %v", got, err)
	}

	for range 2 { // a second note changes nothing
		if err := repository.RememberMoveMessage(ctx, liveAccount, logical, "move-1", source); err != nil {
			t.Fatal(err)
		}
	}
	if got := observe("move-1"); !got.NotApplied() || got.Applied() {
		t.Fatalf("still in the source, not in the destination = %+v; want not applied", got)
	}

	// The copy reached the destination and the source still holds the message (a copy without its removal, or a
	// second copy): neither.
	seedLiveProjectedMessage(t, repository, liveAccount, logical, liveProjectedMessage{MessageID: message, Mailbox: "Archive", UIDValidity: 18, UID: 3, RFCMessageID: "<moved@example.test>"})
	if got := observe("move-1"); got.Applied() || got.NotApplied() || !got.InSource || !got.InDestination {
		t.Fatalf("in both = %+v; want neither applied nor not applied", got)
	}

	// The source's reconcile removed the membership: the move was applied.
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_memberships WHERE account_id=$1 AND logical_mailbox=$2 AND provider_mailbox_id='INBOX' AND raw_id='7'", liveAccount.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	if got := observe("move-1"); !got.Applied() || got.NotApplied() {
		t.Fatalf("gone from the source, in the destination = %+v; want applied", got)
	}
}
