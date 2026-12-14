package provider

import (
	"context"
	"testing"
	"time"
)

// An IDLE that reaches its deadline ends with DONE and keeps its connection:
// the next wait and the next sync do not log in again.
func TestIdleDeadlineKeepsTheConnection(t *testing.T) {
	server := newSteadyServer(t, true, true)
	server.add(3, 100)
	session, mailbox := server.open(t)
	cursor, _ := syncToEnd(t, session, SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 100})
	server.reset()
	for range 2 {
		signal, err := session.WaitForChange(context.Background(), ChangeRequest{Mailbox: mailbox, Cursor: cursor, MaximumWait: 300 * time.Millisecond})
		if err != nil || signal.Kind != SignalPollDue {
			t.Fatalf("WaitForChange = %#v, %v; want poll_due at the deadline", signal, err)
		}
	}
	if _, err := session.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncIncremental, Cursor: cursor, PageSize: 100}); err != nil {
		t.Fatal(err)
	}
	commands, _, logins, _, _ := server.stats()
	server.mu.Lock()
	dones := server.dones
	server.mu.Unlock()
	if logins != 0 || dones != 2 {
		t.Fatalf("after two IDLE deadlines: %d LOGIN, %d DONE (commands %q); want no LOGIN and two DONE", logins, dones, commands)
	}
}
