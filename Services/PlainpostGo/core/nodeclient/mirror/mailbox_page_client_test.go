package mirror

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient/nodetest"
	"github.com/allhappy-labs/plainpost/services/core/nodeclient/wire/mailmode"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// foreignLogical is a logical mailbox the Node's account does not have.
func foreignLogical(t *testing.T) identity.LogicalMailboxID {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x77}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return logical
}

func mailboxPageIDs(page mailmode.SnapshotPage) string {
	ids := make([]string, 0, len(page.Messages))
	for _, message := range page.Messages {
		ids = append(ids, message.ID)
	}
	return strings.Join(ids, ",")
}

// The core's client reads one folder's pages from a Node that serves POST /v1/mail/mailbox-page (scroll past the
// window, phase 1; the paging step that calls it is phase 2): newest first, below an edge, after a cursor. A Node
// without the route doesn't list the capability, and a read there is not found.
func TestTheClientReadsAFoldersPagesFromTheNode(t *testing.T) {
	s := newScenario(t, scenarioOptions{})
	client := NewClient(s.session)
	ctx := context.Background()
	start := time.Unix(1_800_000_000, 0).UTC()
	for index, id := range []string{"a0", "a1", "a2", "a3", "a4"} {
		s.addSpec(nodetest.MessageSpec{ID: id, Memberships: []nodetest.Membership{mb("Archive", 3, uint32(index+1))}, ReceivedAt: start.Add(time.Duration(-index) * time.Hour)})
	}
	s.addSpec(nodetest.MessageSpec{ID: "i0", Memberships: []nodetest.Membership{mb("INBOX", 7, 1)}, ReceivedAt: start.Add(time.Hour)})
	request := mailmode.MailboxPageRequest{Limit: 2, LogicalMailboxID: nodetest.AccountA, MailboxPath: "Archive"}

	if supported, err := client.SupportsMailboxPages(ctx); err != nil || supported {
		t.Fatalf("an older Node supports mailbox pages = %v, %v", supported, err)
	}
	if _, err := client.MailboxPage(ctx, request); !IsKind(err, ErrorNotFound) {
		t.Fatalf("an older Node's mailbox page = %v; want not found", err)
	}

	s.node.SetMailboxPages(true)
	if supported, err := client.SupportsMailboxPages(ctx); err != nil || !supported {
		t.Fatalf("supports mailbox pages = %v, %v", supported, err)
	}
	var pages []string
	for {
		page, err := client.MailboxPage(ctx, request)
		if err != nil {
			t.Fatal(err)
		}
		pages = append(pages, mailboxPageIDs(page))
		if page.NextCursor == "" {
			break
		}
		request.After = page.NextCursor
	}
	if got := strings.Join(pages, " / "); got != "a0,a1 / a2,a3 / a4" {
		t.Fatalf("Archive pages = %s", got)
	}
	below, err := client.MailboxPage(ctx, mailmode.MailboxPageRequest{Before: &mailmode.MailboxPageBoundary{MessageID: "a1", ReceivedAt: start.Add(-time.Hour).Format(time.RFC3339)},
		Limit: 50, LogicalMailboxID: nodetest.AccountA, MailboxPath: "Archive"})
	if err != nil || mailboxPageIDs(below) != "a2,a3,a4" || below.NextCursor != "" {
		t.Fatalf("below a1 = %s, %v", mailboxPageIDs(below), err)
	}
	if _, err := client.MailboxPage(ctx, mailmode.MailboxPageRequest{Limit: 2, LogicalMailboxID: foreignLogical(t), MailboxPath: "Archive"}); !IsProblem(err, ProblemUnauthorized) {
		t.Fatalf("another account's folder = %v; want unauthorized", err)
	}
	// The client refuses to send what the wire can't carry, without asking the Node.
	calls := s.node.MailboxPageCalls()
	if _, err := client.MailboxPage(ctx, mailmode.MailboxPageRequest{After: "cursor", Before: &mailmode.MailboxPageBoundary{MessageID: "a1", ReceivedAt: "2027-01-15T08:00:00Z"},
		Limit: 2, LogicalMailboxID: nodetest.AccountA, MailboxPath: "Archive"}); err == nil || s.node.MailboxPageCalls() != calls {
		t.Fatalf("after and before together = %v, %d calls; want refused before sending", err, s.node.MailboxPageCalls()-calls)
	}
}
