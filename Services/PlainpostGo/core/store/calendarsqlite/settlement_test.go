package calendarsqlite

import (
	"context"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// UnsettledInvitationMessages answers from what is stored now: its memo of the last answer (G5: a repeated read of
// the same messages) never outlives a write, on the writer or on a reader over the same file, nor another identity.
func TestUnsettledInvitationMessagesFollowWrites(t *testing.T) {
	ctx := context.Background()
	m := newFakeMail()
	m.aliases = []string{"me@example.test"}
	d, dir := openTestWriter(t, Options{Mail: m})
	r, err := Open(ctx, dir, store.Reader, Options{Epoch: testEpoch, Mail: m})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	ids := []string{"msg-a", "msg-b"}
	for _, id := range ids {
		m.add(testAccount, id, "thr-"+id, "org@example.test", []string{"me@example.test"})
		if err := d.SaveInvitationParts(ctx, testAccount, id, []mail.CalendarPart{{Path: "2", Method: "REQUEST", ContentType: "text/calendar", Bytes: []byte("BEGIN:VCALENDAR")}}); err != nil {
			t.Fatal(err)
		}
	}
	identity, err := d.InvitationIdentity(ctx, testAccount)
	if err != nil {
		t.Fatal(err)
	}
	check := func(stage string, want ...string) {
		t.Helper()
		for name, db := range map[string]*DB{"writer": d, "reader": r} {
			for range 2 { // the second answer is the memo's
				got, err := db.UnsettledInvitationMessages(ctx, testAccount, ids, identity)
				if err != nil || len(got) != len(want) {
					t.Fatalf("%s, %s: %v %v, want %v", stage, name, got, err, want)
				}
				for _, id := range want {
					if !got[id] {
						t.Fatalf("%s, %s: %v, want %v", stage, name, got, want)
					}
				}
			}
		}
	}
	check("never ingested", "msg-a", "msg-b")
	for _, id := range ids {
		if err := d.RecordInvitationIngest(ctx, testAccount, id, identity); err != nil {
			t.Fatal(err)
		}
	}
	check("ingested")
	if err := d.SaveInvitationParts(ctx, testAccount, "msg-b", []mail.CalendarPart{{Path: "3", Method: "REQUEST", ContentType: "text/calendar"}}); err != nil {
		t.Fatal(err)
	}
	check("a leaf without its bytes", "msg-b")
	m.aliases = []string{"me@example.test", "Alias@Example.test"}
	if identity, err = d.InvitationIdentity(ctx, testAccount); err != nil {
		t.Fatal(err)
	}
	check("another identity", "msg-a", "msg-b")
}
