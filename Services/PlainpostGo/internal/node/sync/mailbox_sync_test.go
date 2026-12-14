package sync

import (
	"bytes"
	"slices"
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// NS-P2: a fence for one mailbox's folders waits on those views only, not on every folder of every mailbox
// of the account.
func TestMailboxViewsAreTheNamedFoldersOfOneMailbox(t *testing.T) {
	first, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{1}, 32))
	if err != nil {
		t.Fatal(err)
	}
	second, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{2}, 32))
	if err != nil {
		t.Fatal(err)
	}
	views := map[workerKey]string{
		{logical: first, mailbox: "INBOX", epoch: 1}:              "first/INBOX",
		{logical: first, mailbox: "Plainpost/Snoozed", epoch: 1}:  "first/Snoozed",
		{logical: first, mailbox: "Archive", epoch: 1}:            "first/Archive",
		{logical: first, mailbox: "Sent", epoch: 1}:               "first/Sent",
		{logical: second, mailbox: "INBOX", epoch: 1}:             "second/INBOX",
		{logical: second, mailbox: "Plainpost/Snoozed", epoch: 1}: "second/Snoozed",
	}
	sorted := func(list []string) []string { slices.Sort(list); return list }
	if got := sorted(mailboxViews(views, first, []string{"Plainpost/Snoozed", "INBOX"})); !slices.Equal(got, []string{"first/INBOX", "first/Snoozed"}) {
		t.Fatalf("the snooze fence waits on %v", got)
	}
	// No folder named: the mailbox's views, and none of the account's other mailbox.
	if got := sorted(mailboxViews(views, second, nil)); !slices.Equal(got, []string{"second/INBOX", "second/Snoozed"}) {
		t.Fatalf("the mailbox fence waits on %v", got)
	}
	// A folder the Node does not sync is no reason to wait on nothing.
	if got := sorted(mailboxViews(views, first, []string{"No such folder"})); len(got) != 4 {
		t.Fatalf("a fence naming an unsynced folder waits on %v", got)
	}
}
