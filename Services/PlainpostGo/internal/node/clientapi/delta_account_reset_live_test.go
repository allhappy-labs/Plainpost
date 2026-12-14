package clientapi

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The per-account delta cursor (issue #84, NA-1), against a migrated schema and the durable projection writer.

// readsResets is a request context whose client names delta_account_reset.v1, as the Go core's does.
func readsResets(ctx context.Context) context.Context {
	return WithHandshake(ctx, Admitted{Client: handshake.Client{Platform: "macos", Version: "1", Level: handshake.Level,
		Features: []string{handshake.DeltaAccountReset, handshake.MutationRecorded}}, Level: handshake.Level, Minimum: handshake.Level})
}

// olderClient is a request context whose client doesn't name it: today's apps.
func olderClient(ctx context.Context) context.Context {
	return WithHandshake(ctx, Admitted{Client: handshake.Client{Platform: "ios", Version: "1", Level: handshake.Level,
		Features: []string{handshake.MutationRecorded}}, Level: handshake.Level, Minimum: handshake.Level})
}

type liveDeltaReader struct {
	t       *testing.T
	service *Service
	ctx     context.Context
}

// drain reads every page after cursor: the messages its upserts name, the accounts it was told to reset, and the
// cursor it ends at.
func (reader liveDeltaReader) drain(cursor string) (upserts map[string]identity.LogicalMailboxID, reset []identity.LogicalMailboxID, next string) {
	reader.t.Helper()
	upserts = map[string]identity.LogicalMailboxID{}
	principal := mutationVerifierPrincipal(reader.t)
	for range 50 {
		page, err := reader.service.AllAccountDeltas(reader.ctx, principal, DeltaRequest{After: cursor, Limit: 3})
		if err != nil {
			reader.t.Fatalf("deltas after %q = %v", cursor, err)
		}
		for _, change := range page.Changes {
			if change.Kind == "upsert" && change.MessageID != nil {
				upserts[*change.MessageID] = change.LogicalMailboxID
			}
		}
		reset = append(reset, page.ResetAccounts...)
		done := len(page.Changes) == 0 && len(page.ResetAccounts) == 0
		cursor = page.NextCursor
		if done {
			return upserts, reset, cursor
		}
	}
	reader.t.Fatal("deltas never caught up")
	return nil, nil, ""
}

func (reader liveDeltaReader) bootstrap() MailDeltaPage {
	reader.t.Helper()
	page, err := reader.service.AllAccountDeltas(reader.ctx, mutationVerifierPrincipal(reader.t), DeltaRequest{Limit: 3})
	if err != nil {
		reader.t.Fatal(err)
	}
	return page
}

func liveAccountResetService(t *testing.T) (*Service, func(identity.LogicalMailboxID, string), identity.LogicalMailboxID, identity.LogicalMailboxID, func() error) {
	t.Helper()
	repository, account, primary := liveClientMutationRepository(t)
	ctx := context.Background()
	secondary := clientMailbox(t, 92)
	if err := repository.EnsureGenericProviderSession(ctx, account, primary, "DRAFTS", 1, liveMailModeGenericConfig(account, primary, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureGenericProviderSession(ctx, account, secondary, "DRAFTS", 1, liveMailModeGenericConfig(account, secondary, "grace@example.test")); err != nil {
		t.Fatal(err)
	}
	minute := 0
	commit := func(logical identity.LogicalMailboxID, id string) {
		t.Helper()
		minute++
		commitLiveMailModeMessage(t, repository, account, logical, id, time.Date(2026, 9, 16, 10, minute, 0, 0, time.UTC))
	}
	service := newServiceWithSearches(postgresProjectionStore{repository: repository}, &clientProjectionSecretStore{key: cursorKey(96)}, &clientAttachmentIssuer{}, nil)
	service.accounts = repository
	remove := func() error {
		if _, err := repository.DisableProviderImport(ctx, account, secondary, "grace@example.test"); err != nil {
			return err
		}
		_, err := repository.RemoveProviderImport(ctx, account, secondary, "grace@example.test")
		return err
	}
	return service, commit, primary, secondary, remove
}

func TestLiveAccountAddedResetsOnlyThatAccountAndKeepsTheOthersCursor(t *testing.T) {
	service, commit, primary, secondary, _ := liveAccountResetService(t)
	ctx := context.Background()
	commit(primary, "primary-before")
	current := liveDeltaReader{t: t, service: service, ctx: readsResets(ctx)}
	older := liveDeltaReader{t: t, service: service, ctx: olderClient(ctx)}

	// Both devices are caught up while the secondary is still importing.
	tail := current.bootstrap()
	if !slices.Equal(tail.WaitingAccounts, []identity.LogicalMailboxID{secondary}) {
		t.Fatalf("waiting = %v, want the secondary", tail.WaitingAccounts)
	}
	olderTail := older.bootstrap()
	if _, err := decodeAccountDeltaCursor(liveClientCursorKey(t, cursorKey(96)), tail.NextCursor); err != nil {
		t.Fatalf("a client that reads resets got a whole-scope cursor: %v", err)
	}
	if _, err := decodeDeltaCursor(liveClientCursorKey(t, cursorKey(96)), olderTail.NextCursor); err != nil {
		t.Fatalf("an older client got another cursor than the whole-scope one: %v", err)
	}

	commit(primary, "primary-r1")
	commit(primary, "primary-r2")
	commit(primary, "primary-r3")
	// Its first import completes: the secondary joins the scope.
	commit(secondary, "secondary-baseline")

	// The current client keeps its place for the primary: every one of its changes arrives through the old cursor,
	// nothing is downloaded again, and only the secondary is to be snapshotted.
	upserts, reset, next := current.drain(tail.NextCursor)
	if !slices.Equal(reset, []identity.LogicalMailboxID{secondary}) {
		t.Fatalf("reset = %v, want only the secondary", reset)
	}
	for _, id := range []string{"primary-r1", "primary-r2", "primary-r3"} {
		if upserts[id] != primary {
			t.Fatalf("%s did not arrive through the kept cursor: %v", id, upserts)
		}
	}
	if _, ok := upserts["secondary-baseline"]; ok || len(upserts) != 3 {
		t.Fatalf("upserts = %v, want the primary's three and none of the reset account's", upserts)
	}
	// After the reset the secondary flows like any account, and no reset repeats.
	commit(secondary, "secondary-live")
	commit(primary, "primary-r4")
	upserts, reset, _ = current.drain(next)
	if len(reset) != 0 || upserts["secondary-live"] != secondary || upserts["primary-r4"] != primary || len(upserts) != 2 {
		t.Fatalf("after the reset: upserts %v, reset %v", upserts, reset)
	}

	// The older client still resets everything, as before.
	if _, err := service.AllAccountDeltas(older.ctx, mutationVerifierPrincipal(t), DeltaRequest{After: olderTail.NextCursor, Limit: 3}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("older client after the scope change = %v, want stale cursor", err)
	}
}

func TestLiveAccountRemovedKeepsTheOthersCursor(t *testing.T) {
	service, commit, primary, secondary, remove := liveAccountResetService(t)
	ctx := context.Background()
	commit(primary, "primary-before")
	commit(secondary, "secondary-before")
	current := liveDeltaReader{t: t, service: service, ctx: readsResets(ctx)}
	older := liveDeltaReader{t: t, service: service, ctx: olderClient(ctx)}
	tail := current.bootstrap()
	olderTail := older.bootstrap()
	if len(tail.WaitingAccounts) != 0 {
		t.Fatalf("waiting = %v", tail.WaitingAccounts)
	}

	commit(primary, "primary-r1")
	commit(secondary, "secondary-r1")
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	commit(primary, "primary-r2")

	// The removed account's changes went with it; the primary's arrive; nothing is reset (the catalog lists the
	// removal).
	upserts, reset, _ := current.drain(tail.NextCursor)
	if len(reset) != 0 || upserts["primary-r1"] != primary || upserts["primary-r2"] != primary || len(upserts) != 2 {
		t.Fatalf("after the removal: upserts %v, reset %v", upserts, reset)
	}
	if _, err := service.AllAccountDeltas(older.ctx, mutationVerifierPrincipal(t), DeltaRequest{After: olderTail.NextCursor, Limit: 3}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("older client after the removal = %v, want stale cursor", err)
	}
}

// A folder that joins an account after its first import (the Snoozed or Archive folder the Node creates, a new
// UIDVALIDITY) resets that account alone: every device used to mirror all its accounts again (NA-1).
func TestLiveFolderJoiningAnAccountResetsOnlyThatAccount(t *testing.T) {
	repository, account, primary := liveClientMutationRepository(t)
	ctx := context.Background()
	secondary := clientMailbox(t, 92)
	for logical, identityText := range map[identity.LogicalMailboxID]string{primary: "ada@example.test", secondary: "grace@example.test"} {
		if err := repository.EnsureGenericProviderSession(ctx, account, logical, "DRAFTS", 1, liveMailModeGenericConfig(account, logical, identityText)); err != nil {
			t.Fatal(err)
		}
	}
	commitLiveMailModeMessage(t, repository, account, primary, "primary-before", time.Date(2026, 9, 16, 9, 0, 0, 0, time.UTC))
	commitLiveMailModeMessage(t, repository, account, secondary, "secondary-before", time.Date(2026, 9, 16, 9, 1, 0, 0, time.UTC))
	service := newServiceWithSearches(postgresProjectionStore{repository: repository}, &clientProjectionSecretStore{key: cursorKey(97)}, &clientAttachmentIssuer{}, nil)
	service.accounts = repository
	current := liveDeltaReader{t: t, service: service, ctx: readsResets(ctx)}
	tail := current.bootstrap()

	// A second folder of the secondary completes its baseline.
	if err := repository.EnsureProviderMailbox(ctx, account, secondary, "ARCHIVE", 1); err != nil {
		t.Fatal(err)
	}
	delta := liveClientProjectionDelta(secondary, "secondary-archived", "thread-archived", "raw-archived", "archived", 0)
	delta.Provider = mail.ProviderMailbox{ID: "ARCHIVE", Epoch: 1}
	delta.Memberships[0].Provider = delta.Provider
	delta.BaselineComplete = true
	if _, err := repository.CommitProjectionDelta(ctx, account, delta); err != nil {
		t.Fatal(err)
	}
	commitLiveMailModeMessage(t, repository, account, primary, "primary-r1", time.Date(2026, 9, 16, 10, 0, 0, 0, time.UTC))

	upserts, reset, _ := current.drain(tail.NextCursor)
	if !slices.Equal(reset, []identity.LogicalMailboxID{secondary}) || upserts["primary-r1"] != primary || len(upserts) != 1 {
		t.Fatalf("after the folder joined: upserts %v, reset %v; want only the secondary reset", upserts, reset)
	}
}

// A device updated to a core that reads resets still holds a whole-scope cursor: it is read as before (nothing is
// reset at the update) and answered with a per-account one.
func TestLiveAWholeScopeCursorIsReadAsBeforeAndAnsweredPerAccount(t *testing.T) {
	service, commit, primary, _, _ := liveAccountResetService(t)
	ctx := context.Background()
	commit(primary, "primary-before")
	older := liveDeltaReader{t: t, service: service, ctx: olderClient(ctx)}
	tail := older.bootstrap()
	commit(primary, "primary-r1")
	page, err := service.AllAccountDeltas(readsResets(ctx), mutationVerifierPrincipal(t), DeltaRequest{After: tail.NextCursor, Limit: 3})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].MessageID == nil || *page.Changes[0].MessageID != "primary-r1" || len(page.ResetAccounts) != 0 {
		t.Fatalf("whole-scope cursor read by a client that reads resets = %#v, %v", page, err)
	}
	if _, err := decodeAccountDeltaCursor(liveClientCursorKey(t, cursorKey(96)), page.NextCursor); err != nil {
		t.Fatalf("answered with another cursor than a per-account one: %v", err)
	}
	// The other way (an app downgraded), a per-account cursor is stale: the client can't read resets.
	if _, err := service.AllAccountDeltas(older.ctx, mutationVerifierPrincipal(t), DeltaRequest{After: page.NextCursor, Limit: 3}); ProblemCategory(err) != ProblemStaleCursor {
		t.Fatalf("per-account cursor from a client that doesn't read resets = %v, want stale cursor", err)
	}
}
