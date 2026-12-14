package calendar

import (
	"context"
	"fmt"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// A backlog can remain queued while offline. Reconciliation must still reach a
// later operation whose terminal outbox hook was lost during restart.
type backloggedStore struct {
	Store
	backlog []calendarsqlite.QueuedDelivery
}

func (s backloggedStore) QueuedDeliveries(ctx context.Context, limit int, after calendarsqlite.QueuedDelivery) ([]calendarsqlite.QueuedDelivery, error) {
	tail, err := s.Store.QueuedDeliveries(ctx, limit, calendarsqlite.QueuedDelivery{})
	rows := append(append([]calendarsqlite.QueuedDelivery(nil), s.backlog...), tail...)
	filtered := rows[:0]
	for _, q := range rows {
		if q.Account.String() > after.Account.String() || q.Account == after.Account && q.OperationID > after.OperationID {
			filtered = append(filtered, q)
		}
	}
	rows = filtered
	if len(rows) > limit {
		rows = rows[:limit]
	}
	return rows, err
}
func TestCalendarQueuedReconciliationDoesNotStarveBehindBacklog(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	conn := w.configureCalDAV("setup")
	connections, _ := w.engine.Connections(ctx, testAccountID)
	const id = "zzz-terminal"
	if _, err := w.engine.Command(ctx, testAccountID, createCommand(id, conn, connections[0].Calendars[0].ID, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	w.passUntil(func() bool { return w.journal(id) == "confirmed/queued" })
	a := w.engine.accountID(testAccountID)
	rows, err := w.store.QueuedDeliveries(ctx, 1, calendarsqlite.QueuedDelivery{})
	if err != nil || len(rows) != 1 {
		t.Fatalf("first page: %v %v", rows, err)
	}
	next, err := w.store.QueuedDeliveries(ctx, 1, rows[0])
	if err != nil || len(next) != 0 {
		t.Fatalf("exclusive cursor: %v %v", next, err)
	}
	wrapped := backloggedStore{Store: w.store}
	for i := range 200 {
		key := fmt.Sprintf("aaa-%03d", i)
		wrapped.backlog = append(wrapped.backlog, calendarsqlite.QueuedDelivery{Account: a, OperationID: key, SubmissionID: key})
		w.outbox.rows[key] = &device.PreparedMIMEOutcome{SubmissionID: key, AccountID: testAccountID, State: device.PreparedQueued}
	}
	w.outbox.settle(id, device.PreparedFailed)
	w.engine.current().store = wrapped
	for range 3 {
		w.engine.reconcileQueued(ctx, w.engine.current())
	}
	if got := w.journal(id); got != "confirmed/failed" {
		t.Fatalf("terminal outbox row stranded behind backlog: %s", got)
	}
}
