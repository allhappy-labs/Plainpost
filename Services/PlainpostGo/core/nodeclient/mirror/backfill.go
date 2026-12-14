package mirror

import (
	"context"
	"math"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Backfill (#105): a windowed account's snapshot stops at the device's window (the iPhone's Keep on this device).
// When the window grows later, the mirror fetches the older mail up to the new size from where the snapshot stopped
// (its backfill position, sqlite.NodeMirrorBackfill), in bounded snapshot pages that share the pass's page budget, so
// a large backfill goes on over several passes and resumes after a failure from the last page it committed. It
// neither re-seeds the account nor touches the delta cursor: a change of window is not a change of scope, so the
// account's links, generation and pending sweep stay, and deltas keep flowing between (and during) its pages. What the
// device already holds is never committed again: a page's linked messages are only marked listed. A window that
// shrinks fetches nothing; nothing is removed.
//
// The Node keeps an account snapshot's continuation valid while the account's scope stays (mail-mode.md, the
// account snapshot route); one it answers stale_cursor restarts from the newest message, skipping what the device
// holds.

// backfillJob is a finished bootstrap that owes older mail.
type backfillJob struct {
	row    sqlite.NodeMirrorAccountBootstrap
	cursor string
	limit  int
	cutoff *time.Time
}

// backfillLimit is how many of the account's messages the device keeps when it keeps a window of any account's
// mail: the account's window, or all of them when it keeps this one whole. False on a device that keeps every
// account whole (the Mac): its bootstraps read the whole history already.
func (m *Mirror) backfillLimit(accountID string) (int, *time.Time, bool) {
	if !m.windowed {
		return 0, nil, false
	}
	if cutoff, ok := m.windowCutoff(accountID); ok {
		return math.MaxInt, &cutoff, true
	}
	if limit, ok := m.window(accountID); ok {
		return limit, nil, true
	}
	return math.MaxInt, nil, true
}

// backfillPosition is row's saved backfill position, nil when none was saved for its binding and generation.
func (m *Mirror) backfillPosition(ctx context.Context, row sqlite.NodeMirrorAccountBootstrap) (*sqlite.NodeMirrorBackfill, error) {
	if !m.windowed {
		return nil, nil
	}
	position, err := m.store.NodeMirrorBackfill(ctx, row.AccountID)
	if err != nil || position == nil || !position.Belongs(row) {
		return nil, err
	}
	return position, nil
}

func (m *Mirror) saveBackfill(ctx context.Context, row sqlite.NodeMirrorAccountBootstrap, cursor string, exhausted bool, cutoffReached *float64) (*sqlite.NodeMirrorBackfill, error) {
	position := &sqlite.NodeMirrorBackfill{NodeID: row.NodeID, LogicalMailboxID: row.LogicalMailboxID,
		SnapshotGeneration: row.SnapshotGeneration, Cursor: cursor, Exhausted: exhausted, CutoffReached: cutoffReached}
	if err := m.store.SaveNodeMirrorBackfill(ctx, row.AccountID, position); err != nil {
		return nil, err
	}
	return position, nil
}

// backfillJob says whether row's finished bootstrap owes older mail: the device keeps fewer of the account's
// messages than its window and the Node may hold older ones. A bootstrap without a saved position (one an earlier
// build finished) reads from the newest message.
func (m *Mirror) backfillJob(ctx context.Context, row sqlite.NodeMirrorAccountBootstrap) (backfillJob, bool, error) {
	limit, cutoff, ok := m.backfillLimit(row.AccountID)
	if !ok {
		return backfillJob{}, false, nil
	}
	position, err := m.backfillPosition(ctx, row)
	if err != nil {
		return backfillJob{}, false, err
	}
	if position != nil && position.Exhausted {
		return backfillJob{}, false, nil
	}
	if cutoff != nil {
		cutoffSec := seconds(*cutoff)
		if position != nil && position.CutoffReached != nil && *position.CutoffReached <= cutoffSec {
			return backfillJob{}, false, nil
		}
		paging, err := m.store.NodeMirrorPaging(ctx, row.AccountID)
		if err != nil {
			return backfillJob{}, false, err
		}
		if paging != nil {
			if paging.Floor != nil {
				if at, ok := parseDate(paging.Floor.ReceivedAt); ok && seconds(at) <= cutoffSec {
					return backfillJob{}, false, nil
				}
			}
			if paging.FloorSentAt != nil && *paging.FloorSentAt <= cutoffSec {
				return backfillJob{}, false, nil
			}
		}
	} else {
		held, err := m.store.NodeMirrorListedCount(ctx, row.AccountID)
		if err != nil {
			return backfillJob{}, false, err
		}
		if held >= limit {
			return backfillJob{}, false, nil
		}
	}
	job := backfillJob{row: row, limit: limit, cutoff: cutoff}
	if position != nil {
		job.cursor = position.Cursor
	}
	return job, true, nil
}

// backfill reads job's account's older mail until the window is full, the Node has nothing older, or the pass's page
// budget is spent (stop: the pass ends with hasMore). Each page commits, then its position is saved.
func (m *Mirror) backfill(ctx context.Context, job backfillJob, pages *int, t *tally) (stop bool, err error) {
	row := job.row
	scope := bootstrapScope(row)
	logical, err := mailmode.DecodeLogicalMailboxIDV1(row.LogicalMailboxID)
	if err != nil {
		return false, err
	}
	// Mail older than everything the device holds: the store notifies only a fresh new message, so none of it
	// alerts, while a message that only just arrived (read again after a restart) still may.
	notification := func(message mailmode.Message) sqlite.IncomingNotificationDisposition { return candidate(message) }
	cursor := job.cursor
	restarted := false
	for {
		room := math.MaxInt
		if job.cutoff == nil {
			held, err := m.store.NodeMirrorListedCount(ctx, row.AccountID)
			if err != nil {
				return false, err
			}
			room = job.limit - held
			if room <= 0 {
				return false, nil
			}
		}
		if *pages >= m.limits.MaximumPagesPerPass {
			t.hasMore = true
			return true, nil
		}
		*pages++
		t.snapshotPages++
		page, err := m.client.MailSnapshot(ctx, mailmode.AccountSnapshotRequest{After: cursor,
			Limit: uint16(m.pageSize), LogicalMailboxID: logical})
		switch {
		case IsProblem(err, ProblemStaleCursor):
			if restarted || cursor == "" {
				// Stale again: leave this account to the next pass.
				return false, nil
			}
			// The account's scope moved on the Node: read from the newest message again, skipping what is held.
			restarted, cursor = true, ""
			if _, err := m.saveBackfill(ctx, row, "", false, nil); err != nil {
				return false, err
			}
			continue
		case IsProblem(err, ProblemUnavailable):
			t.skipped++
			return false, nil
		case IsKind(err, ErrorConflict):
			// A message that fits no page: retry slowly, as a snapshot does.
			t.skipped++
			retry := seconds(m.clock.Now()) + m.limits.AuditRetryDelay.Seconds()*m.clampedJitter()
			row.SnapshotRetryAt = &retry
			return false, m.saveBootstrap(ctx, row)
		case err != nil:
			return false, err
		}
		var fresh []mailmode.Message
		listedIDs := make([]string, 0, len(page.Messages))
		for _, message := range page.Messages {
			listedIDs = append(listedIDs, message.ID)
			linked, err := m.store.NodeMirrorLinkedMessage(ctx, row.AccountID, message.ID)
			if err != nil {
				return false, err
			}
			if linked == "" {
				fresh = append(fresh, message)
			}
		}
		var left []mailmode.Message
		hitCutoff := false
		if job.cutoff != nil {
			fresh, left, hitCutoff = splitByCutoff(fresh, *job.cutoff)
		} else if room < len(fresh) {
			fresh, left = fresh[:room], fresh[room:]
		}
		if err := m.commitPage(ctx, scope, t, listedIDs, nil,
			commitGroup{messages: fresh, notification: notification},
			commitGroup{messages: left, adoptOnly: true, notification: notification}); err != nil {
			return false, err
		}
		// The window now reaches down to the message before the first one it left (paging.go's floor).
		window := page.Messages
		if job.cutoff != nil {
			var older []mailmode.Message
			window, older, _ = splitByCutoff(page.Messages, *job.cutoff)
			if len(older) > 0 {
				hitCutoff = true
			}
		} else if len(left) > 0 {
			for index, message := range page.Messages {
				if message.ID == left[0].ID {
					window = page.Messages[:index]
					break
				}
			}
		}
		if err := m.extendWindowFloor(ctx, row.AccountID, window); err != nil {
			return false, err
		}
		next, exhausted := page.NextCursor, page.NextCursor == ""
		var cutoffReached *float64
		if len(left) > 0 || hitCutoff {
			// The window filled part way through the page: the next growth reads it again, and for a time window
			// CutoffReached prevents re-reading the same boundary page until the window widens past it.
			next, exhausted = cursor, false
			if hitCutoff && job.cutoff != nil {
				sec := seconds(*job.cutoff)
				cutoffReached = &sec
			}
		}
		if _, err := m.saveBackfill(ctx, row, next, exhausted, cutoffReached); err != nil {
			return false, err
		}
		if len(left) > 0 || hitCutoff || exhausted {
			return false, nil
		}
		cursor = next
	}
}
