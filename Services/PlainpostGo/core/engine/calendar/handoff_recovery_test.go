package calendar

import (
	"context"
	"errors"
	"testing"
)

func TestCalendarAcceptedHandoffSurvivesConnectionRetirement(t *testing.T) {
	for _, action := range []string{"reconnect", "disconnect"} {
		t.Run(action, func(t *testing.T) {
			w := newWorld(t)
			ctx := context.Background()
			conn := w.configureCalDAV("setup")
			cs, _ := w.engine.Connections(ctx, testAccountID)
			const id = "handoff"
			_, err := w.engine.Command(ctx, testAccountID, createCommand(id, conn, cs[0].Calendars[0].ID, "ada@example.test"))
			if err != nil {
				t.Fatal(err)
			}
			w.engine.current().worker.Checkpoint = func(at string) error {
				if at == "after_enqueue" {
					return errors.New("crash")
				}
				return nil
			}
			w.passUntil(func() bool { return len(w.outbox.enqueues) > 0 })
			w.outbox.run(t, w.engine)
			if action == "reconnect" {
				_, err = w.engine.Configure(ctx, ConfigureRequest{AccountID: testAccountID, OperationID: "reconnect", ConnectionID: conn, ExpectedGeneration: 1, CalDAV: calDAVConfiguration(w.dav.Endpoint())})
			} else {
				_, err = w.engine.Disconnect(ctx, DisconnectRequest{AccountID: testAccountID, OperationID: "disconnect", ConnectionID: conn, ExpectedGeneration: 1})
			}
			if err != nil {
				t.Fatal(err)
			}
			w.restart()
			w.pass()
			if got := w.journal(id); got != "confirmed/confirmed" {
				t.Fatalf("SMTP accepted one REQUEST, but receipt is %s", got)
			}
			if n := len(w.outbox.sentWith("REQUEST")); n != 1 {
				t.Fatalf("%d REQUEST messages", n)
			}
		})
	}
}

func TestCalendarPendingHandoffWaitsForHeldOutbox(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	conn := w.configureCalDAV("setup")
	cs, _ := w.engine.Connections(ctx, testAccountID)
	const id = "held-handoff"
	if _, err := w.engine.Command(ctx, testAccountID, createCommand(id, conn, cs[0].Calendars[0].ID, "ada@example.test")); err != nil {
		t.Fatal(err)
	}
	w.engine.current().worker.Checkpoint = func(at string) error {
		if at == "after_enqueue" {
			return errors.New("crash")
		}
		return nil
	}
	w.passUntil(func() bool { return len(w.outbox.enqueues) > 0 })
	w.outbox.run(t, w.engine)
	held := w.outbox.rows[id]
	delete(w.outbox.rows, id)
	w.restart()
	w.engine.cfg.OutboxHeld = func() bool { return true }
	enqueues := len(w.outbox.enqueues)
	w.pass()
	if len(w.outbox.enqueues) != enqueues {
		t.Fatal("enqueued while the original at-most-once row was held aside")
	}
	if got := w.journal(id); got != "confirmed/pending" {
		t.Fatalf("held handoff %s", got)
	}
	w.outbox.rows[id] = held
	w.engine.cfg.OutboxHeld = func() bool { return false }
	w.passUntil(func() bool { return w.journal(id) == "confirmed/confirmed" })
	if n := len(w.outbox.sentWith("REQUEST")); n != 1 {
		t.Fatalf("%d REQUESTs", n)
	}
}
