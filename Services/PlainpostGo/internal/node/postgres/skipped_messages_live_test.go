package postgres

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// A skipped message is committed with its page: the cursor moves past it and
// a durable row says it exists and why it is absent. A later page that keeps
// the message deletes the row.
func TestLiveSkippedMessageIsRecordedAndClearedWhenKept(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	first := testDelta(logical, 1, "kept-1", "thread-1", "1", "one", 0)
	first.Skipped = []mail.SkippedMessage{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "2", ErrorTag: "resource_limit"}}
	if err := repository.CommitProviderDelta(ctx, liveAccount, first); err != nil {
		t.Fatalf("CommitProviderDelta(with skip) = %v", err)
	}
	var tag string
	if err := repository.pool.QueryRow(ctx, "SELECT error_tag FROM node_skipped_messages WHERE account_id=$1 AND raw_id='2'", liveAccount.String()).Scan(&tag); err != nil || tag != "resource_limit" {
		t.Fatalf("skipped row = %q, %v; want resource_limit", tag, err)
	}
	state, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "inbox")
	if err != nil || state.Cursor != first.Cursor {
		t.Fatalf("cursor after skip = %#v, %v; want it advanced", state, err)
	}
	second := testDelta(logical, 1, "kept-2", "thread-2", "2", "two", 1)
	if err := repository.CommitProviderDelta(ctx, liveAccount, second); err != nil {
		t.Fatalf("CommitProviderDelta(kept) = %v", err)
	}
	var remaining int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_skipped_messages WHERE account_id=$1", liveAccount.String()).Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("skipped rows after the message was kept = %d, %v; want 0", remaining, err)
	}
}

// A reconcile reads the whole committed membership, past any page-sized
// sample, in ascending UID order.
func TestLiveKnownRawIDsReadsTheWholeMembership(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	delta := testDelta(logical, 1, "shared", "thread", "1", "body", 0)
	for uid := 2; uid <= 600; uid++ {
		membership := delta.Memberships[0]
		membership.RawID = strconv.Itoa(uid)
		delta.Memberships = append(delta.Memberships, membership)
	}
	if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
		t.Fatalf("CommitProviderDelta(600 members) = %v", err)
	}
	known, err := repository.LoadKnownRawIDs(ctx, liveAccount, logical, mail.ProviderMailbox{ID: "inbox", Epoch: 1}, 1<<21)
	if err != nil || len(known) != 600 || known[0] != "1" || known[9] != "10" || known[599] != "600" {
		t.Fatalf("LoadKnownRawIDs() = %d values, %v", len(known), err)
	}
}

// A view whose mailbox vanished at the provider is deactivated with its role
// row; a stale checkpoint cannot deactivate a newer epoch.
func TestLiveDeactivateProviderMailboxRetiresTheActiveView(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "Old Folder", 1); err != nil {
		t.Fatal(err)
	}
	state, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "Old Folder")
	if err != nil {
		t.Fatal(err)
	}
	stale := state
	stale.Provider.Epoch = 9
	if err := repository.DeactivateProviderMailbox(ctx, liveAccount, stale); !errors.Is(err, mail.ErrRevisionMismatch) {
		t.Fatalf("DeactivateProviderMailbox(stale epoch) = %v, want ErrRevisionMismatch", err)
	}
	if err := repository.DeactivateProviderMailbox(ctx, liveAccount, state); err != nil {
		t.Fatalf("DeactivateProviderMailbox() = %v", err)
	}
	if _, err := repository.LoadProviderSyncState(ctx, liveAccount, logical, "Old Folder"); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("LoadProviderSyncState(after deactivation) = %v, want ErrNotFound", err)
	}
}

// A steady-state flag sweep reports every member it reads; only a member
// whose flags or labels changed is written and published, and an update for
// a member the Node does not hold creates nothing.
func TestLiveMembershipUpdatePublishesOnlyAChange(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	first := testDelta(logical, 1, "flagged-1", "thread-1", "1", "one", 0)
	first.BaselineComplete = true
	if err := repository.CommitProviderDelta(ctx, liveAccount, first); err != nil {
		t.Fatalf("CommitProviderDelta(baseline) = %v", err)
	}
	published := func() int {
		var count int
		if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_projection_changes WHERE account_id=$1 AND change_kind='upsert'", liveAccount.String()).Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := published()
	update := func(revision uint64, rawID string, flags ...mail.MessageFlag) {
		t.Helper()
		delta := mail.ProviderDelta{
			LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
			ExpectedRevision: revision, Revision: revision + 1, ExpectedCursor: cursorFor(revision), Cursor: cursorFor(revision + 1),
			ObservedUIDValidity: 17, BaselineComplete: true,
			MembershipUpdates: []mail.MembershipUpdate{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: rawID, Flags: flags, Labels: []mail.ProviderLabel{{ID: "Work", DisplayName: "Work"}}}},
		}
		if err := repository.CommitProviderDelta(ctx, liveAccount, delta); err != nil {
			t.Fatalf("CommitProviderDelta(update %s) = %v", rawID, err)
		}
	}
	searchRevision := func() uint64 {
		var revision uint64
		if err := repository.pool.QueryRow(ctx, "SELECT revision FROM node_search_revisions WHERE account_id=$1 AND logical_mailbox=$2", liveAccount.String(), logical.Bytes()).Scan(&revision); err != nil {
			t.Fatal(err)
		}
		return revision
	}
	searchBefore := searchRevision()
	update(1, "1", mail.FlagFlagged, mail.FlagSeen)
	// NA-9: the flag change is published to devices, but a search cursor survives it.
	if got := searchRevision(); got != searchBefore {
		t.Fatalf("a flag change moved the search revision from %d to %d", searchBefore, got)
	}
	var flags, labels string
	if err := repository.pool.QueryRow(ctx, "SELECT flags::text,labels::text FROM node_memberships WHERE account_id=$1 AND raw_id='1'", liveAccount.String()).Scan(&flags, &labels); err != nil {
		t.Fatal(err)
	}
	if flags != `["flagged", "seen"]` || labels != `[{"id": "Work", "display_name": "Work"}]` || published() != before+1 {
		t.Fatalf("after a flag change: flags %s labels %s, %d publications (want %d)", flags, labels, published(), before+1)
	}
	// MR-P3: the change says it changed flags alone, so a device reads the message's coordinates and not the
	// message; the upsert that brought the message says no such thing.
	log, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 0, Limit: 10})
	if err != nil || len(log.Changes) != 1 || !log.Changes[0].Change.FlagsOnly ||
		log.Changes[0].Change.Kind != mail.ProjectionUpsert || log.Changes[0].Change.MessageID != "flagged-1" {
		t.Fatalf("the change log after a flag change: %+v %v", log.Changes, err)
	}
	var plain int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_projection_changes WHERE account_id=$1 AND change_kind='upsert' AND NOT flags_only", liveAccount.String()).Scan(&plain); err != nil || plain != before {
		t.Fatalf("%d upserts are not marked flags-only, %v; want the %d that brought mail", plain, err, before)
	}
	update(2, "1", mail.FlagFlagged, mail.FlagSeen)
	update(3, "99", mail.FlagSeen)
	var members int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_memberships WHERE account_id=$1", liveAccount.String()).Scan(&members); err != nil {
		t.Fatal(err)
	}
	if published() != before+1 || members != 1 {
		t.Fatalf("unchanged and unknown updates: %d publications (want %d), %d members", published(), before+1, members)
	}
}
