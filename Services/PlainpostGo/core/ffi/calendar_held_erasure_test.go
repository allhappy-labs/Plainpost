package ffi

import (
	"testing"
	"time"
)

// R7 N1: a purge committed, the process died before the calendar erase, and Reset Mail Storage held the mail file
// aside before the start's sweep read the purge's record. CarryOverHeld brings the record back, and runs the sweep:
// the deleted account's calendar is erased now, not at the next launch.
func TestCarryOverHeldSweepsCalendarErasures(t *testing.T) {
	w, c, _ := syncedDirectInvitation(t)
	f := c.calendarFile()
	f.mu.Lock()
	writer := f.writer
	f.writer, f.resetting = nil, true // the calendar can't erase now
	f.mu.Unlock()
	w.ok(w.submit(`{"kind":"AccountStoreWrite","ops":[{"kind":"PurgeAccountMail","accountID":"acc_me"}]}`))
	w.ok(w.call(`{"kind":"RemoveAccount","accountID":"acc_me"}`))
	// The process "died": only the purge's durable record is left (not the in-memory one).
	d := c.directCalendar()
	d.mu.Lock()
	d.accountErasures = nil
	d.mu.Unlock()
	f.mu.Lock()
	f.writer, f.resetting = writer, false
	f.mu.Unlock()
	if pending := pendingCalendarErasures(t, c); len(pending) != 1 {
		t.Fatalf("the purge recorded %+v", pending)
	}

	w.ok(w.submit(`{"kind":"ResetStore","force":true}`)) // Reset Mail Storage: the record is held aside with the file
	if pending := pendingCalendarErasures(t, c); len(pending) != 0 {
		t.Fatalf("the new file has the record before CarryOverHeld: %+v", pending)
	}
	if carried := w.ok(w.submit(`{"kind":"CarryOverHeld"}`)).CarryOverHeldResult; carried == nil || carried.Carried == 0 {
		t.Fatalf("CarryOverHeld = %+v", carried)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		left := 0
		for _, n := range calendarAccountRows(t, c, "acc_me") {
			left += n
		}
		if left == 0 && len(pendingCalendarErasures(t, c)) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after CarryOverHeld: rows %v, records %+v", calendarAccountRows(t, c, "acc_me"), pendingCalendarErasures(t, c))
		}
		time.Sleep(20 * time.Millisecond)
	}
}
