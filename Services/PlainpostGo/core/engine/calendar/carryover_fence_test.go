package calendar

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// A queued invitation whose calendar file's carry-over fails once isn't cancelled by the outbox's fence while the
// store runs on empty durable tables (the fence answers a retry): it is sent once the carry-over succeeds.
func TestCalendarPendingCarryOverKeepsQueuedInvitations(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	conn := w.configureCalDAV("setup")
	cs, _ := w.engine.Connections(ctx, testAccountID)
	const id = "queued-invite"
	if _, err := w.engine.Command(ctx, testAccountID, createCommand(id, conn, cs[0].Calendars[0].ID, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	w.passUntil(func() bool { return w.journal(id) == "confirmed/queued" })

	// The calendar file goes aside (a reset) and its carry-over fails on this open (an unreadable aside).
	w.engine.Detach(ctx)
	_ = w.store.Close()
	path := filepath.Join(w.dir, store.CalendarFileName)
	aside := path + ".reset-1"
	for _, s := range []string{"", "-wal", "-shm"} {
		_ = os.Rename(path+s, aside+s)
	}
	if err := os.Chmod(aside, 0); err != nil {
		t.Fatal(err)
	}
	w.engine = w.newEngine()
	w.open("epoch-1", false)
	if pending, err := w.store.CarryOverPending(); !pending {
		t.Fatalf("carry-over should be pending (err %v)", err)
	}
	// The fence's answer is "not ready": the outbox doesn't spend a send attempt on it.
	if err := w.engine.Fence(context.Background(), id, testAccountID); !errors.Is(err, device.ErrCalendarNotReady) {
		t.Fatalf("fence while the carry-over is pending: %v", err)
	}
	// The outbox lane runs meanwhile (it is the mail file's, untouched by the calendar's carry-over).
	w.outbox.run(t, w.engine)
	if state := w.outbox.rows[id].State; state == device.PreparedCancelled {
		t.Fatalf("the fence cancelled the queued invitation while the carry-over was pending (%s)", state)
	}

	// Next launch: the aside is readable again, the carry-over succeeds.
	if err := os.Chmod(aside, 0o600); err != nil {
		t.Fatal(err)
	}
	w.restart()
	if pending, _ := w.store.CarryOverPending(); pending {
		t.Fatal("carry-over still pending")
	}
	w.pass()
	w.outbox.run(t, w.engine)
	op, err := w.store.Operation(ctx, w.engine.accountID(testAccountID), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("journal after the carry-over: %s/%s code=%s", op.Receipt.Calendar, op.Receipt.Delivery, op.Receipt.Code)
	if n := len(w.outbox.sentWith("REQUEST")); n != 1 {
		t.Fatalf("the invitation the user sent was never delivered: %d REQUESTs sent", n)
	}
}
