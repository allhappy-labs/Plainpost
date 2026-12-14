package postgres

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// commitPruneRevisions commits count one-message deltas after revision from,
// as the provider's revisions from+1 … from+count.
func commitPruneRevisions(t *testing.T, repository *Repository, logical identity.LogicalMailboxID, from, count uint64) {
	t.Helper()
	for revision := from; revision < from+count; revision++ {
		id := fmt.Sprintf("prune-%d", revision+1)
		delta := testDelta(logical, 1, id+"-message", id+"-thread", id+"-raw", id, revision)
		if revision == 0 {
			delta.BaselineComplete = true
		}
		if _, err := repository.CommitProjectionDelta(context.Background(), liveAccount, delta); err != nil {
			t.Fatalf("commit revision %d: %v", revision+1, err)
		}
	}
}

// projectionRetention is the head's stored earliest_retained_revision and the
// oldest change row actually left.
func projectionRetention(t *testing.T, repository *Repository) (head, earliest, oldest uint64) {
	t.Helper()
	if err := repository.pool.QueryRow(context.Background(), `SELECT head.revision, head.earliest_retained_revision,
		COALESCE((SELECT min(revision) FROM node_projection_changes WHERE account_id=$1), 0)
		FROM node_projection_heads AS head WHERE head.account_id=$1`, liveAccount.String()).Scan(&head, &earliest, &oldest); err != nil {
		t.Fatal(err)
	}
	return head, earliest, oldest
}

func publishProjectionOutbox(t *testing.T, repository *Repository) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), "UPDATE node_projection_outbox SET published_at=clock_timestamp() WHERE account_id=$1 AND published_at IS NULL", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
}

func backdateProjectionChanges(t *testing.T, repository *Repository, through uint64) {
	t.Helper()
	if _, err := repository.pool.Exec(context.Background(), "UPDATE node_projection_changes SET created_at=created_at-interval '31 days' WHERE account_id=$1 AND revision <= $2", liveAccount.String(), int64(through)); err != nil {
		t.Fatal(err)
	}
}

func requireStaleDelta(t *testing.T, repository *Repository, base uint64) {
	t.Helper()
	if page, err := repository.ClientProjectionDeltas(context.Background(), liveAccount, ClientProjectionDeltaRequest{Base: base, AfterRevision: base, AfterOrdinal: -1, Limit: 100}); !errors.Is(err, ErrProjectionStale) {
		t.Fatalf("delta from base %d = %+v, %v; want ErrProjectionStale", base, page, err)
	}
}

func requireDeltaRevisions(t *testing.T, repository *Repository, base uint64, want ...uint64) {
	t.Helper()
	page, err := repository.ClientProjectionDeltas(context.Background(), liveAccount, ClientProjectionDeltaRequest{Base: base, AfterRevision: base, AfterOrdinal: -1, Limit: 100})
	if err != nil {
		t.Fatalf("delta from base %d: %v", base, err)
	}
	var got []uint64
	for _, change := range page.Changes {
		got = append(got, change.Revision)
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("delta from base %d revisions = %v, want %v", base, got, want)
	}
}

// The publication that prunes aged revisions writes the head's earliest
// after the prune, so a cursor in the pruned range reads ErrProjectionStale
// instead of a delta with the pruned revisions silently missing (PG-1).
func TestLiveProjectionPruneByAgeMakesPrunedCursorsStale(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	commitPruneRevisions(t, repository, logical, 0, 2)
	backdateProjectionChanges(t, repository, 2)
	publishProjectionOutbox(t, repository)
	commitPruneRevisions(t, repository, logical, 2, 1)

	head, earliest, oldest := projectionRetention(t, repository)
	if head != 3 || earliest != 3 || oldest != 3 {
		t.Fatalf("head=%d earliest=%d oldest=%d; want 3/3/3 after the age prune", head, earliest, oldest)
	}
	requireStaleDelta(t, repository, 1)
	requireStaleDelta(t, repository, 0)
	requireDeltaRevisions(t, repository, 2, 3)
	if committed, err := repository.LoadCommittedProjection(ctx, liveAccount, 2); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("pruned committed projection = %+v, %v; want ErrNotFound", committed, err)
	}
}

// A revision the publisher has not handed off yet is never pruned, and
// neither is anything after it: the log stays a prefix-pruned, hole-free run.
func TestLiveProjectionPruneKeepsUnpublishedRevisions(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	commitPruneRevisions(t, repository, logical, 0, 3)
	// Revision 1 is the silent baseline (published at commit); 2 and 3 wait.
	backdateProjectionChanges(t, repository, 3)
	if _, err := repository.pool.Exec(ctx, "UPDATE node_projection_outbox SET published_at=clock_timestamp() WHERE account_id=$1 AND revision=3", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	commitPruneRevisions(t, repository, logical, 3, 1)
	if head, earliest, oldest := projectionRetention(t, repository); head != 4 || earliest != 2 || oldest != 2 {
		t.Fatalf("head=%d earliest=%d oldest=%d; want 4/2/2 (revision 2 still waits for the publisher)", head, earliest, oldest)
	}
	requireStaleDelta(t, repository, 0)
	requireDeltaRevisions(t, repository, 1, 2, 3, 4)
}

// The row cap prunes whole revisions, oldest first, once more than the cap's
// rows follow them; the head's earliest follows (PG-1, PG-6).
func TestLiveProjectionPruneByRowCapMakesPrunedCursorsStale(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	savedCap, savedInterval := projectionChangeRowCap, projectionRowCapInterval
	projectionChangeRowCap, projectionRowCapInterval = 3, 1
	t.Cleanup(func() { projectionChangeRowCap, projectionRowCapInterval = savedCap, savedInterval })

	commitPruneRevisions(t, repository, logical, 0, 4)
	publishProjectionOutbox(t, repository)
	commitPruneRevisions(t, repository, logical, 4, 1)
	head, earliest, oldest := projectionRetention(t, repository)
	var rows int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_projection_changes WHERE account_id=$1", liveAccount.String()).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if head != 5 || earliest != oldest || rows > 3 || oldest != head-uint64(rows)+1 {
		t.Fatalf("head=%d earliest=%d oldest=%d rows=%d; want at most 3 rows ending at head, earliest at the oldest", head, earliest, oldest, rows)
	}
	requireStaleDelta(t, repository, oldest-2)
	revisions := []uint64{}
	for revision := oldest; revision <= head; revision++ {
		revisions = append(revisions, revision)
	}
	requireDeltaRevisions(t, repository, oldest-1, revisions...)
}

// The row cap is checked only every projectionRowCapInterval revisions: in
// between, a publication runs no count.
func TestLiveProjectionPruneChecksRowCapOnlyAtItsInterval(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	savedCap, savedInterval := projectionChangeRowCap, projectionRowCapInterval
	projectionChangeRowCap, projectionRowCapInterval = 1, 4
	t.Cleanup(func() { projectionChangeRowCap, projectionRowCapInterval = savedCap, savedInterval })

	commitPruneRevisions(t, repository, logical, 0, 3)
	publishProjectionOutbox(t, repository)
	if _, earliest, oldest := projectionRetention(t, repository); earliest != 1 || oldest != 1 {
		t.Fatalf("earliest=%d oldest=%d before the interval; want nothing pruned", earliest, oldest)
	}
	commitPruneRevisions(t, repository, logical, 3, 1)
	if head, earliest, oldest := projectionRetention(t, repository); head != 4 || earliest != 4 || oldest != 4 {
		t.Fatalf("head=%d earliest=%d oldest=%d at the interval; want only revision 4 left", head, earliest, oldest)
	}
	requireStaleDelta(t, repository, 2)
}

// A head whose stored earliest is older than the log (written before its
// prune, as binaries before PG-1 did) still reads a pruned cursor as stale.
func TestLiveProjectionDeltasReadEarliestFromTheLogWhenTheHeadLags(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	commitPruneRevisions(t, repository, logical, 0, 3)
	publishProjectionOutbox(t, repository)
	if _, err := repository.pool.Exec(ctx, "DELETE FROM node_projection_changes WHERE account_id=$1 AND revision < 3", liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	if _, earliest, oldest := projectionRetention(t, repository); earliest != 1 || oldest != 3 {
		t.Fatalf("earliest=%d oldest=%d; want the lagging head 1 over a log from 3", earliest, oldest)
	}
	requireStaleDelta(t, repository, 1)
	requireDeltaRevisions(t, repository, 2, 3)
	if _, err := repository.LoadCommittedProjection(ctx, liveAccount, 2); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("pruned committed projection = %v; want ErrNotFound", err)
	}
}

// NA-5: the age probe runs in every publication. Its cutoff must be an index
// condition; as a filter it read every retained change row of the account.
func TestLiveProjectionAgeProbeUsesTheCreatedAtIndex(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	commitPruneRevisions(t, repository, logical, 0, 3)
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	// A three-row table would be read sequentially; the question is how the index is used once it is.
	if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan=off; SET LOCAL enable_sort=off; SET LOCAL enable_bitmapscan=off"); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, "EXPLAIN "+projectionAgedRevisionSQL, liveAccount.String(), maxProjectionChangeHistory.Seconds())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	text := strings.Join(plan, "\n")
	for _, line := range plan {
		if strings.Contains(line, "Filter:") && strings.Contains(line, "created_at") {
			t.Fatalf("the cutoff is a filter, not an index condition:\n%s", text)
		}
	}
	if !strings.Contains(text, "node_projection_changes_created_at") || !strings.Contains(text, "Index Cond") || !strings.Contains(text, "created_at <") {
		t.Fatalf("the cutoff does not bound the created_at index:\n%s", text)
	}
}

// NA-3: after a database restore the projection head is behind the cursors devices hold. A base past the head is a
// stale cursor, which a device recovers from; it was a conflict, which failed the device's pass for good, and once
// new commits pushed the head past the base the read succeeded and skipped the revisions in between.
func TestLiveADeltaBasePastTheHeadIsStale(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	commitPruneRevisions(t, repository, logical, 0, 3)
	requireDeltaRevisions(t, repository, 3)
	// The restore's effect on the projection: the head and its changes are an older timeline's.
	for _, statement := range []string{
		"DELETE FROM node_projection_changes WHERE account_id=$1 AND revision > 1",
		"DELETE FROM node_projection_outbox WHERE account_id=$1 AND revision > 1",
		"UPDATE node_projection_heads SET revision=1 WHERE account_id=$1",
	} {
		if _, err := repository.pool.Exec(ctx, statement, liveAccount.String()); err != nil {
			t.Fatalf("%s: %v", statement, err)
		}
	}
	requireStaleDelta(t, repository, 3)
	requireStaleDelta(t, repository, 2)
	requireDeltaRevisions(t, repository, 1)
}

// NA-6: a device's first sync reads the account's messages newest first, a
// page at a time. Each page must walk the by-date index and stop at its
// limit; without it every page sorted the whole account.
func TestLiveBootstrapPagesWalkTheMessagesByDateIndex(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	commitPruneRevisions(t, repository, logical, 0, 3)
	var valid bool
	if err := repository.pool.QueryRow(ctx, "SELECT indisvalid FROM pg_index WHERE indexrelid = to_regclass('node_messages_account_received')").Scan(&valid); err != nil || !valid {
		t.Fatalf("the by-date index is not there, or not valid: valid=%v err=%v", valid, err)
	}
	for name, page := range map[string]struct {
		sql  string
		args []any
	}{
		"first": {clientProjectionSnapshotFirstSQL, []any{liveAccount.String(), 50, [][]byte{}}},
		"after": {clientProjectionSnapshotAfterSQL, []any{liveAccount.String(), time.Now(), "message", 50, [][]byte{}}},
	} {
		tx, err := repository.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// A three-row table would be read sequentially and sorted; the question is what a large one can do.
		if _, err := tx.Exec(ctx, "SET LOCAL enable_seqscan=off; SET LOCAL enable_sort=off; SET LOCAL enable_bitmapscan=off"); err != nil {
			t.Fatal(err)
		}
		// The test's role bypasses the tenant policy; a runtime read is under it. Its test of the tenant is
		// written in here, as the policy adds it, so the plan is the one a runtime read gets.
		const own = "WHERE message.account_id=$1"
		if strings.Count(page.sql, own) != 1 {
			t.Fatalf("%s page's query changed shape", name)
		}
		underPolicy := strings.Replace(page.sql, own, "WHERE message.tenant_id=plainpost_tenant_default() AND message.account_id=$1", 1)
		rows, err := tx.Query(ctx, "EXPLAIN "+underPolicy, page.args...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, line)
		}
		rows.Close()
		_ = tx.Rollback(ctx)
		text := strings.Join(plan, "\n")
		if !strings.Contains(text, "node_messages_account_received") || strings.Contains(text, "Sort") {
			t.Errorf("%s page does not walk the by-date index in order:\n%s", name, text)
		}
	}
}

// NA-4: a removal names the message that left the mailbox, so a device re-coordinates that one message. It used
// to name none, and every device audited every message it had linked. A removal that removes nothing publishes
// nothing: the provider reporting one a second time (a reconcile after an incremental page) is old news.
func TestLiveARemovalThatRemovesNothingIsNotPublished(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	first := testDelta(logical, 1, "m1", "t1", "r1", "one", 0)
	first.ObservedUIDValidity, first.BaselineComplete = 7, true
	if _, err := repository.CommitProjectionDelta(ctx, liveAccount, first); err != nil {
		t.Fatal(err)
	}
	removal := func(expected uint64) mail.ProviderDelta {
		return mail.ProviderDelta{
			LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedCursor: cursorFor(expected), ExpectedRevision: expected,
			Cursor: cursorFor(expected + 1), Revision: expected + 1,
			MembershipRemovals: []mail.MembershipRemoval{{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "r1"}},
		}
	}
	removed, err := repository.CommitProjectionDelta(ctx, liveAccount, removal(1))
	if err != nil || len(removed.Changes) != 1 || removed.Changes[0].Kind != mail.ProjectionMembershipRemoved || removed.Changes[0].MessageID != "m1" {
		t.Fatalf("the removal that removed the copy: %+v %v; want one removal that names m1", removed.Changes, err)
	}
	// A device reads the same name from the change log.
	log, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 0, Limit: 10})
	if err != nil || len(log.Changes) == 0 || log.Changes[len(log.Changes)-1].Change.Kind != mail.ProjectionMembershipRemoved || log.Changes[len(log.Changes)-1].Change.MessageID != "m1" {
		t.Fatalf("the change log after the removal: %+v %v", log.Changes, err)
	}
	head := func() uint64 {
		page, err := repository.ClientProjectionDeltas(ctx, liveAccount, ClientProjectionDeltaRequest{Base: 0, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return page.Head
	}
	before := head()
	again, err := repository.CommitProjectionDelta(ctx, liveAccount, removal(2))
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Changes) != 0 || head() != before {
		t.Fatalf("the same removal again published %+v (head %d, was %d)", again.Changes, head(), before)
	}
}
