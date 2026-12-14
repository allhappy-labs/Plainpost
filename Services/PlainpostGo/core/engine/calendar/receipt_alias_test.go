package calendar

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
	"github.com/allhappy-labs/plainpost/services/core/engine/device"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/store/calendarsqlite"
)

// A second operation ID the store dedupes onto an earlier one (the same intent) reads back under the ID asked for,
// after a restart too, as the Node's operation read does (clientapi keeps the requested alias on the wire).
func TestCalendarReceiptKeepsTheRequestedAlias(t *testing.T) {
	w := newWorld(t)
	ctx := context.Background()
	connection := w.configureCalDAV("setup-1")
	if _, err := w.engine.Refresh(ctx, testAccountID, ptr(week()), true); err != nil {
		t.Fatal(err)
	}
	w.mail.messages["msg-invite"] = calendarsqlite.MailMessage{Ref: device.MessageRef(testAccountID, "INBOX", 1, 7), ThreadID: "thr-1",
		From: []string{"organizer@example.test"}, Recipients: []string{testEmail}}
	a := w.engine.accountID(testAccountID)
	if err := w.store.SaveInvitationParts(ctx, a, "msg-invite", []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar", Bytes: []byte(invitationRequest)}}); err != nil {
		t.Fatal(err)
	}
	invitations, err := w.engine.Invitations(ctx, testAccountID, []string{"msg-invite"})
	if err != nil || len(invitations) != 1 {
		t.Fatalf("invitations %+v %v", invitations, err)
	}
	accepted := calendar.Participation("accepted")
	rsvp := calendar.Command{OperationID: "rsvp-1", Connection: calendar.ConnectionID(connection), Generation: 1, Scope: "occurrence",
		Event: invitations[0].Event, Invitation: invitations[0].ID, Revision: invitations[0].Revision, Response: &accepted}
	if _, err := w.engine.Command(ctx, testAccountID, rsvp); err != nil {
		t.Fatalf("rsvp: %v", err)
	}
	second := rsvp
	second.OperationID = "rsvp-second-click"
	if _, err := w.engine.Command(ctx, testAccountID, second); err != nil {
		t.Fatalf("second click: %v", err)
	}
	if op, err := w.store.Operation(ctx, a, "rsvp-second-click"); err != nil || op.Receipt.OperationID != "rsvp-1" {
		t.Fatalf("the second click wasn't deduped onto rsvp-1: %+v %v", op.Receipt.OperationID, err)
	}
	w.restart()
	receipts, unknown, _, err := w.engine.Receipts(ctx, testAccountID, []string{"rsvp-second-click", "rsvp-1"})
	if err != nil || len(unknown) != 0 || len(receipts) != 2 {
		t.Fatalf("receipts %+v unknown %v %v", receipts, unknown, err)
	}
	if receipts[0].OperationID != "rsvp-second-click" || receipts[1].OperationID != "rsvp-1" {
		t.Fatalf("receipt IDs %q %q, want the requested ones", receipts[0].OperationID, receipts[1].OperationID)
	}
}
