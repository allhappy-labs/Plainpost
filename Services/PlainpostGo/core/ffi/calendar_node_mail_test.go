package ffi

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/mirror"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
)

// Decision 9's new-calendar-mail trigger for Node-backed accounts (P7-n1 risk c): a mirror commit naming new mail
// with calendar parts reads those messages' invitations again, each under its own account, and refreshes the Node's
// one calendar once, through the representative that holds the subscription. A commit with no calendar mail sends
// nothing.
func TestCalendarNodeMailArrivedFromTheMirror(t *testing.T) {
	w := newCalendarNodeWorld(t)
	const sibling = "22222222-2222-4222-8222-222222222222" // sorts after laneAccount: laneAccount represents the Node
	seed := fmt.Sprintf(`INSERT INTO account_mail_sources (account_id, kind, mode, node_id, logical_mailbox_id, provider_identity, generation, mode_changed_at)
 VALUES ('%s', 'node_backed', 'node', '%s', '%s', 'google:2', 1, 0);`, sibling, nodetest.VectorNode, strings.Repeat("B", 43))
	c := lookup(w.handle)
	// Drive passes explicitly so scripted replies cannot be consumed by a concurrent wake.
	<-c.jobs.loops.Stop()
	if err := c.sync.store.ExecScript(context.Background(), seed); err != nil {
		t.Fatalf("seed: %v", err)
	}
	// Before any calendar engine is open: nothing is cached or subscribed, so nothing is sent.
	if _, ok := coreNodeCalendarLoops.Load(c); ok {
		t.Fatal("a Node calendar engine before any calendar call")
	}
	c.nodeCalendarMailArrived(context.Background(), nodetest.VectorNode, []mirror.CalendarMail{{AccountID: laneAccount, MessageID: "message-001"}})
	if _, ok := coreNodeCalendarLoops.Load(c); ok {
		t.Fatal("calendar mail opened a Node calendar engine")
	}

	w.script(200, calendarFixture(t, "capabilities"))
	w.script(200, calendarFixture(t, "connectionsResult"))
	page := strings.Replace(string(calendarFixture(t, "windowResult")), `"nextCursor":"window-cursor-002"`, `"nextCursor":""`, 1)
	w.script(200, []byte(page))
	mustOK(t, w.submitJSON(`{"kind":"CalendarRefresh","accountIDs":["`+sibling+`","`+laneAccount+`"],"window":`+calendarNodeWindow+`,"subscribe":true}`))
	engine := c.nodeCalendarLoop().engine.Load()
	if !engine.Subscribed(laneAccount) || engine.Subscribed(sibling) {
		t.Fatal("the representative should hold the Node's one subscription")
	}
	windows, invitations := w.node.Count("/v1/calendar/window"), w.node.Count("/v1/calendar/invitations")

	// A commit with no calendar mail.
	c.nodeCalendarMailArrived(context.Background(), nodetest.VectorNode, nil)
	engine.Pass(context.Background())
	if w.node.Count("/v1/calendar/window") != windows || w.node.Count("/v1/calendar/invitations") != invitations {
		t.Fatal("mail without calendar parts reached the Node")
	}

	// New calendar mail on both accounts of the Node.
	w.script(200, calendarFixture(t, "connectionsResult"))
	w.script(200, []byte(page))
	w.script(200, calendarFixture(t, "invitationReadResult"))
	w.script(200, calendarFixture(t, "invitationReadResult"))
	c.nodeCalendarMailArrived(context.Background(), nodetest.VectorNode, []mirror.CalendarMail{
		{AccountID: sibling, MessageID: "message-002"}, {AccountID: laneAccount, MessageID: "message-001"}})
	engine.Pass(context.Background())
	waitUntil(t, "the invitation reads", func() bool {
		return w.node.Count("/v1/calendar/invitations") == invitations+2
	})
	if got := w.node.Count("/v1/calendar/window"); got != windows+1 {
		t.Fatalf("the Node's window refreshed %d times for one commit", got-windows)
	}
	var bodies []string
	for _, a := range w.node.Arrivals() {
		if a.Reached && a.Path == "/v1/calendar/invitations" {
			bodies = append(bodies, string(a.Body))
		}
	}
	bodies = bodies[len(bodies)-2:]
	read := strings.Join(bodies, "\n")
	if !strings.Contains(read, "message-001") || !strings.Contains(read, "message-002") ||
		strings.Contains(bodies[0], "message-001") == strings.Contains(bodies[0], "message-002") {
		t.Fatalf("each account's messages, once, in their own read: %v", bodies)
	}
	if got := w.node.Count("/v1/calendar/invitations"); got != invitations+2 {
		t.Fatalf("invitations read %d times", got-invitations)
	}
}
