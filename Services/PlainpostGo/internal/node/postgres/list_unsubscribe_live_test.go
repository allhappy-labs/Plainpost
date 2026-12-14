package postgres

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// The projection seals a message's List-Unsubscribe headers (0082) and the
// message read opens them; a later copy without them keeps what was stored,
// and one with them replaces both.
func TestMailModeLiveProjectionSealsListUnsubscribe(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	commit := func(id, rawID, header, post string) {
		t.Helper()
		checkpoint, err := repository.LoadMailboxCheckpoint(ctx, liveAccount, logical, "INBOX")
		if errors.Is(err, mail.ErrNotFound) {
			if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
				t.Fatal(err)
			}
			checkpoint, err = repository.LoadMailboxCheckpoint(ctx, liveAccount, logical, "INBOX")
		}
		if err != nil {
			t.Fatal(err)
		}
		delta := testDelta(logical, checkpoint.Provider.Epoch, id, "thread-"+id, rawID, "news "+rawID, checkpoint.Revision)
		delta.Provider.ID, delta.Memberships[0].Provider.ID = "INBOX", "INBOX"
		delta.ExpectedCursor, delta.Cursor = checkpoint.Cursor, checkpoint.Cursor+"+"+rawID
		delta.BaselineComplete, delta.ObservedUIDValidity = true, 7
		delta.Messages[0].ReceivedAt = time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC)
		delta.Messages[0].ListUnsubscribe, delta.Messages[0].ListUnsubscribePost = header, post
		if _, err := repository.CommitProjectionDelta(ctx, liveAccount, delta); err != nil {
			t.Fatal(err)
		}
	}
	read := func(id string) (string, string) {
		t.Helper()
		message, err := repository.ReadMessage(ctx, liveAccount, mail.MessageID(id))
		if err != nil {
			t.Fatal(err)
		}
		return message.ListUnsubscribe, message.ListUnsubscribePost
	}

	const header, post = "<https://lists.example.com/u?id=42>", "List-Unsubscribe=One-Click"
	commit("news-1", "1", header, post)
	if got, gotPost := read("news-1"); got != header || gotPost != post {
		t.Fatalf("stored = %q %q", got, gotPost)
	}
	var plain, plainPost *string
	var sealed, sealedPost []byte
	if err := repository.pool.QueryRow(ctx, "SELECT list_unsubscribe, list_unsubscribe_sealed, list_unsubscribe_post, list_unsubscribe_post_sealed FROM node_message_bodies WHERE account_id=$1 AND message_id='news-1'", liveAccount.String()).Scan(&plain, &sealed, &plainPost, &sealedPost); err != nil {
		t.Fatal(err)
	}
	if plain != nil || plainPost != nil || len(sealed) == 0 || len(sealedPost) == 0 || strings.Contains(string(sealed), "lists.example.com") || strings.Contains(string(sealedPost), "One-Click") {
		t.Fatalf("stored plaintext %v %v, envelopes %d %d bytes; want only envelopes", plain, plainPost, len(sealed), len(sealedPost))
	}

	// A later copy of the same message without the headers (another
	// mailbox's membership, a minimal re-sync) keeps them.
	commit("news-1", "2", "", "")
	if got, gotPost := read("news-1"); got != header || gotPost != post {
		t.Fatalf("after a copy without the headers = %q %q; want them kept", got, gotPost)
	}
	// A copy that carries them replaces both.
	commit("news-1", "3", "<mailto:leave@lists.example.com>", "")
	if got, gotPost := read("news-1"); got != "<mailto:leave@lists.example.com>" || gotPost != "" {
		t.Fatalf("after a new copy = %q %q; want the new pair", got, gotPost)
	}

	commit("plain-1", "4", "", "")
	if got, gotPost := read("plain-1"); got != "" || gotPost != "" {
		t.Fatalf("without headers = %q %q", got, gotPost)
	}
}
