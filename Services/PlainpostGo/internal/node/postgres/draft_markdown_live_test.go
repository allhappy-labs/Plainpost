package postgres

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestLiveDraftMarkdownSourceRoundTripsAndStaysWithinTheCap(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	draft := markdownTestDraft(logical, "markdown-draft", "**Hi** Ada")
	if err := repository.SaveDraft(ctx, liveAccount, draft, 0); err != nil {
		t.Fatal(err)
	}
	if back, err := repository.ReadDraft(ctx, liveAccount, draft.ID); err != nil || back.MarkdownBody != "**Hi** Ada" {
		t.Fatalf("read back = %q, %v", back.MarkdownBody, err)
	}

	older := markdownTestDraft(logical, "older-client-draft", "")
	if err := repository.SaveDraft(ctx, liveAccount, older, 0); err != nil {
		t.Fatal(err)
	}
	if back, err := repository.ReadDraft(ctx, liveAccount, older.ID); err != nil || back.MarkdownBody != "" {
		t.Fatalf("an older client's draft = %q, %v", back.MarkdownBody, err)
	}

	// The row is sealed (0077): the cap reads rfc5322_bytes beside plaintext Markdown.
	room := 184320 - len(draft.RFC5322)
	if _, err := repository.pool.Exec(ctx, "UPDATE node_drafts SET markdown_body=$3, markdown_body_sealed=NULL WHERE account_id=$1 AND id=$2", liveAccount.String(), string(draft.ID), strings.Repeat("a", room)); err != nil {
		t.Fatalf("a draft exactly at the cap was refused: %v", err)
	}
	if _, err := repository.pool.Exec(ctx, "UPDATE node_drafts SET markdown_body=$3, markdown_body_sealed=NULL WHERE account_id=$1 AND id=$2", liveAccount.String(), string(draft.ID), strings.Repeat("a", room+1)); err == nil {
		t.Fatal("the database let Markdown push a draft over the cap")
	}
}

func markdownTestDraft(logical identity.LogicalMailboxID, id, markdown string) mail.Draft {
	rfc := []byte("Message-ID: <" + id + "@plainpost.local>\r\nFrom: me@example.test\r\nTo: ada@example.test\r\n\r\nHi Ada")
	digest := mail.Digest(rfc)
	return mail.Draft{ID: mail.DraftID(id), Revision: 1, Body: "Hi Ada", MarkdownBody: markdown, UpdatedAt: time.Now().UTC().Truncate(time.Second),
		LogicalMailbox: logical, From: []mail.Address{{Mailbox: "me@example.test"}}, To: []mail.Address{{Mailbox: "ada@example.test"}},
		RFCMessageID: "<" + id + "@plainpost.local>", RFC5322: rfc, ContentDigest: digest[:], SyncState: mail.DraftLocal}
}
