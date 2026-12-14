package clientapi

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestLiveClientProjectionDeltasTailCursorCausallyFollowsCommittedLedger is
// the live owner for delta tail authentication. It uses a fully migrated,
// disposable schema and the durable projection writer: no hand-built ledger
// row can make a cursor path look correct accidentally.
func TestLiveClientProjectionDeltasTailCursorCausallyFollowsCommittedLedger(t *testing.T) {
	repository, account, logical := liveClientMutationRepository(t)
	ctx := context.Background()
	principal := clientPrincipal(t, account.String())

	baseline := liveClientProjectionDelta(logical, "baseline-message", "baseline-thread", "baseline-raw", "baseline", 0)
	baseline.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, account, baseline); err != nil {
		t.Fatal(err)
	}

	key := cursorKey(91)
	store := &countingLiveProjectionStore{postgresProjectionStore: postgresProjectionStore{repository: repository}}
	bootstrapService := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	bootstrap, err := bootstrapService.Deltas(ctx, principal, DeltaRequest{Limit: 1})
	if err != nil || bootstrap.Revision != "1" || len(bootstrap.Changes) != 0 || bootstrap.NextCursor == "" {
		t.Fatalf("bootstrap Deltas() = %#v, %v; want opaque current tail", bootstrap, err)
	}
	stableKey := liveClientCursorKey(t, key)
	checkpoint, err := decodeDeltaCursor(stableKey, bootstrap.NextCursor)
	if err != nil || checkpoint.target != 0 || checkpoint.base != 1 || checkpoint.afterRevision != 1 || checkpoint.afterOrdinal != -1 {
		t.Fatalf("bootstrap tail = %#v, %v; want authenticated moving checkpoint", checkpoint, err)
	}

	// Commit after bootstrap. Reconstructing the service with the retained
	// account key must make its opaque tail pick up this actual publication.
	if _, err := repository.CommitProjectionDelta(ctx, account, liveClientProjectionDelta(logical, "post-bootstrap", "post-bootstrap-thread", "post-bootstrap-raw", "post-bootstrap", 1)); err != nil {
		t.Fatal(err)
	}
	restarted := newService(store, &clientProjectionSecretStore{key: key}, &clientAttachmentIssuer{})
	before := store.deltaCalls
	for _, test := range []struct {
		name      string
		principal sessionauth.Principal
		after     string
	}{
		{name: "raw decimal", principal: principal, after: "1"},
		{name: "foreign account", principal: clientPrincipal(t, "10000000-0000-4000-8000-000000000092"), after: bootstrap.NextCursor},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := restarted.Deltas(ctx, test.principal, DeltaRequest{After: test.after, Limit: 1}); ProblemCategory(err) != ProblemStaleCursor {
				t.Fatalf("Deltas(%q) = %v, want stale cursor", test.after, err)
			}
			if store.deltaCalls != before {
				t.Fatalf("invalid cursor reached live delta store %d times", store.deltaCalls-before)
			}
		})
	}

	page, err := restarted.Deltas(ctx, principal, DeltaRequest{After: bootstrap.NextCursor, Limit: 1})
	if err != nil || page.Revision != "2" || len(page.Changes) != 1 || page.Changes[0].Kind != "upsert" || page.Changes[0].MessageID == nil || *page.Changes[0].MessageID != "post-bootstrap" || page.NextCursor == "" {
		t.Fatalf("tail after committed publication = %#v, %v; want exact publication and refreshed tail", page, err)
	}
	postPublicationTail, err := decodeDeltaCursor(stableKey, page.NextCursor)
	if err != nil || postPublicationTail.target != 0 || postPublicationTail.base != 2 || postPublicationTail.afterRevision != 2 || postPublicationTail.afterOrdinal != -1 {
		t.Fatalf("post-publication tail = %#v, %v; want refreshed moving checkpoint", postPublicationTail, err)
	}

	if _, err := repository.CommitProjectionDelta(ctx, account, liveClientProjectionDelta(logical, "frozen-first", "frozen-thread-1", "frozen-raw-1", "frozen first", 2)); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.CommitProjectionDelta(ctx, account, liveClientProjectionDelta(logical, "frozen-second", "frozen-thread-2", "frozen-raw-2", "frozen second", 3)); err != nil {
		t.Fatal(err)
	}
	first, err := restarted.Deltas(ctx, principal, DeltaRequest{After: page.NextCursor, Limit: 1})
	if err != nil || first.Revision != "4" || len(first.Changes) != 1 || first.Changes[0].MessageID == nil || *first.Changes[0].MessageID != "frozen-first" || first.NextCursor == "" {
		t.Fatalf("first frozen page = %#v, %v; want target revision 4", first, err)
	}
	frozenCursor, err := decodeDeltaCursor(stableKey, first.NextCursor)
	if err != nil || frozenCursor.base != 2 || frozenCursor.target != 4 || frozenCursor.afterRevision != 3 || frozenCursor.afterOrdinal != 0 {
		t.Fatalf("frozen continuation = %#v, %v; want target=4", frozenCursor, err)
	}

	if _, err := repository.CommitProjectionDelta(ctx, account, liveClientProjectionDelta(logical, "after-frozen", "after-frozen-thread", "after-frozen-raw", "after frozen", 4)); err != nil {
		t.Fatal(err)
	}
	second, err := restarted.Deltas(ctx, principal, DeltaRequest{After: first.NextCursor, Limit: 1})
	if err != nil || second.Revision != "4" || len(second.Changes) != 1 || second.Changes[0].MessageID == nil || *second.Changes[0].MessageID != "frozen-second" || second.NextCursor == "" {
		t.Fatalf("frozen continuation after newer commit = %#v, %v; want only target=4 remainder", second, err)
	}
	refreshedTail, err := decodeDeltaCursor(stableKey, second.NextCursor)
	if err != nil || refreshedTail.target != 0 || refreshedTail.base != 4 || refreshedTail.afterRevision != 4 || refreshedTail.afterOrdinal != -1 {
		t.Fatalf("frozen terminal tail = %#v, %v; want target=0 at revision 4", refreshedTail, err)
	}

	advanced, err := restarted.Deltas(ctx, principal, DeltaRequest{After: second.NextCursor, Limit: 1})
	if err != nil || advanced.Revision != "5" || len(advanced.Changes) != 1 || advanced.Changes[0].MessageID == nil || *advanced.Changes[0].MessageID != "after-frozen" || advanced.NextCursor == "" {
		t.Fatalf("refreshed tail after frozen continuation = %#v, %v; want later publication", advanced, err)
	}
}

type countingLiveProjectionStore struct {
	postgresProjectionStore
	deltaCalls int
}

func (store *countingLiveProjectionStore) Deltas(ctx context.Context, account identity.AccountID, request projectionDeltaRequest) (projectionDeltaPage, error) {
	store.deltaCalls++
	return store.postgresProjectionStore.Deltas(ctx, account, request)
}

func liveClientCursorKey(t *testing.T, key []byte) [32]byte {
	t.Helper()
	if len(key) != 32 {
		t.Fatalf("cursor key length = %d, want 32", len(key))
	}
	var stable [32]byte
	copy(stable[:], key)
	return stable
}

func liveClientProjectionDelta(logical identity.LogicalMailboxID, messageID, threadID, rawID, body string, expectedRevision uint64) mail.ProviderDelta {
	return mail.ProviderDelta{
		LogicalMailbox:   logical,
		Provider:         mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1},
		ExpectedRevision: expectedRevision,
		Revision:         expectedRevision + 1,
		ExpectedCursor:   liveClientProjectionCursor(expectedRevision),
		Cursor:           liveClientProjectionCursor(expectedRevision + 1),
		Messages: []mail.Message{{
			ID:          mail.MessageID(messageID),
			ThreadID:    mail.ThreadID(threadID),
			Sender:      "sender@example.test",
			Recipients:  []string{"recipient@example.test"},
			Subject:     "subject " + body,
			Body:        body,
			ReceivedAt:  time.Now().UTC(),
			Attachments: []mail.Attachment{{PartID: "part-" + messageID, Filename: "attachment-" + messageID, MIME: "text/plain", Size: 4}},
		}},
		Memberships: []mail.Membership{{
			LogicalMailbox: logical,
			Provider:       mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1},
			RawID:          rawID,
			MessageID:      mail.MessageID(messageID),
		}},
	}
}

func liveClientProjectionCursor(revision uint64) string {
	if revision == 0 {
		return ""
	}
	return "cursor-" + strconv.FormatUint(revision, 10)
}
