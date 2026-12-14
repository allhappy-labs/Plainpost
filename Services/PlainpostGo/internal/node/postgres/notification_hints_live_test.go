package postgres

import (
	"context"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func insertHintImport(t *testing.T, repository *Repository, account identity.AccountID, logical identity.LogicalMailboxID, address string) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), "INSERT INTO node_provider_imports(account_id,logical_mailbox,provider_identity_normalized,provider_kind,credential_digest,generation) VALUES($1,$2,$3,'generic',$4,1)", account.String(), logical.Bytes(), address, make([]byte, 32)); err != nil {
		t.Fatal(err)
	}
}

func TestLiveNotificationContentCarriesClassifierHints(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	logical := seedRuleMailbox(t, repository, false)

	commit := func(messageID string, expected uint64, mutate func(*mail.Message)) mail.ProjectionChange {
		t.Helper()
		delta := testDelta(logical, 1, messageID, "thread-"+messageID, "raw-"+messageID, messageID, expected)
		delta.ObservedUIDValidity = 7
		mutate(&delta.Messages[0])
		committed, err := repository.CommitProjectionDelta(ctx, liveAccount, delta)
		if err != nil {
			t.Fatal(err)
		}
		for _, change := range committed.Changes {
			if string(change.MessageID) == messageID {
				return change
			}
		}
		t.Fatalf("no change for %s", messageID)
		return mail.ProjectionChange{}
	}
	hints := func(change mail.ProjectionChange) notification.ContentHints {
		t.Helper()
		evidence, eligible, err := repository.NotificationContentEvidence(ctx, liveAccount, change)
		if err != nil || !eligible {
			t.Fatalf("eligible=%v err=%v", eligible, err)
		}
		return evidence.Content.Hints
	}

	// Another tenant holds the same logical mailbox ID under its own address.
	other := mustAccountID("00000000-0000-0000-0000-000000000097")
	if _, err := repository.pool.Exec(ctx, "DROP INDEX node_account_singleton"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, "INSERT INTO node_accounts(id) VALUES($1)", other.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, insertLogicalMailboxSQL, other.String(), logical.Bytes()); err != nil {
		t.Fatal(err)
	}
	insertHintImport(t, repository, other, logical, "other-tenant@example.test")

	person := commit("hint-person", 1, func(message *mail.Message) {
		message.From = []mail.Address{{DisplayName: "Ada", Mailbox: "Ada@Example.test"}}
	})
	if got := hints(person); got != (notification.ContentHints{FromAddress: "ada@example.test"}) {
		t.Fatalf("no import of its own: %#v (another tenant's address must never appear)", got)
	}

	insertHintImport(t, repository, liveAccount, logical, "me@example.test")
	if got := hints(person); got != (notification.ContentHints{AccountAddress: "me@example.test", FromAddress: "ada@example.test"}) {
		t.Fatalf("person: %#v", got)
	}

	list := commit("hint-list", 2, func(message *mail.Message) {
		message.From = []mail.Address{{Mailbox: "news@list.example.test"}, {Mailbox: "second@list.example.test"}}
		message.ListUnsubscribe = "<https://list.example.test/u>"
	})
	if got := hints(list); got != (notification.ContentHints{AccountAddress: "me@example.test", FromAddress: "news@list.example.test", ListUnsubscribe: true}) {
		t.Fatalf("list: %#v", got)
	}

	noFrom := commit("hint-no-from", 3, func(*mail.Message) {})
	if got := hints(noFrom); got != (notification.ContentHints{AccountAddress: "me@example.test"}) {
		t.Fatalf("no From: %#v", got)
	}

	longFrom := commit("hint-long-from", 4, func(message *mail.Message) {
		message.From = []mail.Address{{Mailbox: strings.Repeat("a", 300) + "@example.test"}}
	})
	if got := hints(longFrom); got != (notification.ContentHints{AccountAddress: "me@example.test"}) {
		t.Fatalf("an address past the bound is left out: %#v", got)
	}
}
