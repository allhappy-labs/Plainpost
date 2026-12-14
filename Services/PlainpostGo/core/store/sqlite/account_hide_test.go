package sqlite

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The runtime half of the purge's read guard (account_hide.go): with account-0's purge pending, the reads run under
// a trace hook that fails every statement naming a mail table without the hide term (a plan probe passes), and none
// of them shows account-0's mail (even message numbers), by list, by ID, by thread or by search.
func TestReadsHidePurgingAccounts(t *testing.T) {
	writer, reader := seedHeavyReadStore(t, 600)
	ctx := context.Background()
	mmExec(t, writer, `INSERT INTO incoming_message_attachments (message_id, part_path, ordinal, filename, mime_type, byte_count, sha256, payload)
		VALUES ('message-00000002', '2', 0, 'a.png', 'image/png', 3, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', X'010203'),
		       ('message-00000003', '2', 0, 'b.png', 'image/png', 3, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', X'010203'),
		       ('message-00000004', '3', 0, 'c.pdf', 'application/pdf', 3, '', X'')`)
	crashPurgeAt(t, 0)
	if _, err := purge(t, writer, "account-0", nil); err == nil {
		t.Fatal("the gate didn't stop the purge after its hide")
	}

	var mu sync.Mutex
	unhidden := map[string]bool{}
	reader.trace = func(query string, _ []any) {
		if hideLintMailTable.MatchString(query) && !strings.Contains(query, hideTermMarker) && !strings.Contains(query, planProbe) {
			mu.Lock()
			unhidden[strings.Join(strings.Fields(query), " ")] = true
			mu.Unlock()
		}
	}
	leak := func(read string, ids ...string) {
		t.Helper()
		for _, id := range ids {
			if evenMessage(id) {
				t.Errorf("%s shows account-0's %s", read, id)
				return
			}
		}
	}
	must := func(read string, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", read, err)
		}
	}
	summaries := func(rows []store.MessageSummary) []string {
		var ids []string
		for _, m := range rows {
			ids = append(ids, m.ID)
		}
		return ids
	}
	ids := []string{"message-00000002", "message-00000004", "message-00000003"}
	account0, account1 := "account-0", "account-1"
	tc := TriageContext{Now: time.Unix(1_767_225_600, 0), Location: time.UTC,
		Accounts: []TriageAccount{{AccountID: account0, Address: "me0@example.com"}, {AccountID: account1, Address: "me1@example.com"}}}

	// By ID.
	for _, bodies := range []bool{true, false} {
		rows, err := reader.Messages(ctx, ids, bodies)
		must("Messages", err)
		leak("Messages", summaries(rows)...)
		page, _, _, err := reader.MessagesPageByIDs(ctx, ids, bodies, PageBudget{}, "", "")
		must("MessagesPageByIDs", err)
		leak("MessagesPageByIDs", summaries(page)...)
	}
	if text, found, _, err := reader.MessageBodyPart(ctx, "message-00000002", false); err != nil || found {
		t.Errorf("MessageBodyPart = %q %v %v", text, found, err)
	}
	if summary, err := reader.MessageSummary(ctx, "message-00000002"); err != nil || summary != nil {
		t.Errorf("MessageSummary = %v %v", summary, err)
	}
	rows, err := reader.MessageSummaries(ctx, ids)
	must("MessageSummaries", err)
	leak("MessageSummaries", summaries(rows)...)
	states, err := reader.ActionTargetStates(ctx, ids)
	must("ActionTargetStates", err)
	for _, s := range states {
		leak("ActionTargetStates", s.ID)
	}
	targets, err := reader.ApprovalTargets(ctx, ids)
	must("ApprovalTargets", err)
	for _, s := range targets {
		leak("ApprovalTargets", s.MessageID)
	}
	if account, found, err := reader.MessageAccountID(ctx, "message-00000002"); err != nil || found {
		t.Errorf("MessageAccountID = %q %v %v", account, found, err)
	}
	for _, read := range []func(context.Context, string) (string, error){reader.MessageAccount, reader.AccountOfMessage, reader.MessageRFCMessageID} {
		if account, err := read(ctx, "message-00000002"); err != nil || account != "" {
			t.Errorf("an account or Message-ID of a hidden message: %q %v", account, err)
		}
	}
	if _, _, _, found, err := reader.MessageOwner(ctx, "message-00000002"); err != nil || found {
		t.Errorf("MessageOwner found %v %v", found, err)
	}
	for _, pick := range []MembershipPick{PickCopies, PickFirst, PickAction, PickAccount, PickInbox} {
		ms, err := reader.Memberships(ctx, MembershipQuery{Pick: pick, MessageID: "message-00000002", AccountID: account0})
		must("Memberships", err)
		if len(ms) > 0 {
			t.Errorf("Memberships(%s) = %d of a hidden message", pick, len(ms))
		}
	}
	if _, err := reader.ActionMembership(ctx, "message-00000002", "", nil); err == nil {
		t.Error("ActionMembership found a hidden message's copy")
	}
	if _, found, err := reader.SeenMembership(ctx, "message-00000002"); err != nil || found {
		t.Errorf("SeenMembership = %v %v", found, err)
	}
	if _, found, err := reader.InboxMembership(ctx, "message-00000002"); err != nil || found {
		t.Errorf("InboxMembership = %v %v", found, err)
	}
	if copies, err := reader.CanonicalSeenMemberships(ctx, "message-00000002"); err != nil || len(copies) > 0 {
		t.Errorf("CanonicalSeenMemberships = %v %v", copies, err)
	}
	if atts, err := reader.MessageAttachments(ctx, "message-00000002"); err != nil || len(atts) > 0 {
		t.Errorf("MessageAttachments = %d %v", len(atts), err)
	}
	if atts, err := reader.MessageAttachments(ctx, "message-00000003"); err != nil || len(atts) != 1 {
		t.Errorf("account-1's MessageAttachments = %d %v", len(atts), err)
	}
	if data, found, err := reader.AttachmentBytes(ctx, "message-00000002", "2", 0, 3); err != nil || found {
		t.Errorf("AttachmentBytes = %v %v %v", data, found, err)
	}
	if parts, err := reader.InlineImageParts(ctx, "message-00000002", 1<<20); err != nil || len(parts) > 0 {
		t.Errorf("InlineImageParts = %d %v", len(parts), err)
	}
	if pending, err := reader.PendingAttachments(ctx, "message-00000004", []string{"3"}, 0); err != nil || len(pending) > 0 {
		t.Errorf("PendingAttachments = %v %v", pending, err)
	}
	if thread, err := reader.Thread(ctx, "thread-00000002"); err != nil || thread != nil {
		t.Errorf("Thread = %v %v", thread, err)
	}
	threads, err := reader.Threads(ctx)
	must("Threads", err)
	for _, th := range threads {
		if th.AccountID == account0 {
			t.Errorf("Threads shows account-0's %s", th.ID)
			break
		}
	}
	thread, found, owner, err := reader.ConversationThread(ctx, &ids[0], nil)
	if err != nil || thread != nil || found || owner != nil {
		t.Errorf("ConversationThread = %v %v %v %v", thread, found, owner, err)
	}
	arrivals, err := reader.MessageArrivals(ctx, ids)
	must("MessageArrivals", err)
	for _, a := range arrivals {
		leak("MessageArrivals", a.MessageID)
	}
	if facts, err := reader.AutoDraftFacts(ctx, "message-00000002"); err != nil || facts != nil {
		t.Errorf("AutoDraftFacts = %v %v", facts, err)
	}
	if _, found, _, err := reader.ConversationFacts(ctx, "message-00000002", nil); err != nil || found {
		t.Errorf("ConversationFacts found %v %v", found, err)
	}
	inputs, err := reader.SmartInboxInputs(ctx, nil, nil, &ids[0], nil, 0)
	must("SmartInboxInputs", err)
	for _, c := range inputs {
		leak("SmartInboxInputs by ID", c.Message.ID)
	}
	inTrash, err := reader.MessagesInTrashOrSpam(ctx, ids)
	must("MessagesInTrashOrSpam", err)
	leak("MessagesInTrashOrSpam", inTrash...)
	assignments, err := reader.SplitAssignments(ctx, tc, ids)
	must("SplitAssignments", err)
	for _, a := range assignments {
		leak("SplitAssignments", a.MessageID)
	}
	unknown, err := reader.UnknownCategoryMessages(ctx, tc, ids)
	must("UnknownCategoryMessages", err)
	leak("UnknownCategoryMessages", unknown...)
	_, keys, err := reader.AutoDoneConversation(ctx, tc, "label-000", ids)
	must("AutoDoneConversation", err)
	leak("AutoDoneConversation", keys...)
	siblings, err := reader.ConversationSiblings(ctx, ids, SiblingCopies{Kind: "ownMailbox"}, SiblingsLeftOut{})
	must("ConversationSiblings", err)
	for id := range siblings {
		leak("ConversationSiblings", id)
	}
	owners, err := reader.MessageOwners(ctx, MessageOwnersQuery{MessageIDs: ids, ThreadIDs: []string{"thread-00000002"}})
	must("MessageOwners", err)
	for _, m := range owners.Messages {
		leak("MessageOwners", m.ID)
	}
	if len(owners.Threads) > 0 {
		t.Errorf("MessageOwners shows account-0's thread: %+v", owners.Threads)
	}
	calendar, err := reader.CalendarMailMessages(ctx, account0, ids)
	must("CalendarMailMessages", err)
	if len(calendar) > 0 {
		t.Errorf("CalendarMailMessages = %d", len(calendar))
	}
	set, err := reader.ChangeSetSince(ctx, 0, 1000)
	must("ChangeSetSince", err)
	for _, m := range set.Messages {
		if evenMessage(m.MessageID) && !m.Removed {
			t.Errorf("the change set shows hidden %s", m.MessageID)
		}
	}

	// Lists, counts and search.
	for _, kind := range []store.ListKind{store.ListMailbox, store.ListSmartInbox, store.ListFlagged} {
		page, err := reader.MailboxPage(ctx, store.MailboxQuery{Kind: kind, Path: "INBOX", Accounts: store.AllAccounts(), Limit: 200})
		must("MailboxPage", err)
		for _, m := range page {
			leak("MailboxPage", m.ID)
		}
	}
	all := store.AllAccounts()
	for _, filter := range []MessagesFilter{{Kind: FilterAllMessages}, {Kind: FilterAccountMessages, AccountID: account0},
		{Kind: FilterMailboxMessages, Path: "INBOX"}, {Kind: FilterThreadMessages, ThreadID: "thread-00000002"}} {
		rows, err := reader.MessagesQuery(ctx, filter, OrderOldestFirst, 2000, false)
		must("MessagesQuery", err)
		leak("MessagesQuery "+string(filter.Kind), summaries(rows)...)
	}
	notified, err := reader.NotificationMessageIDs(ctx, all, nil, 256)
	must("NotificationMessageIDs", err)
	leak("NotificationMessageIDs", notified...)
	if counts, err := reader.FolderUnreadCounts(ctx, account0); err != nil || len(counts) > 0 {
		t.Errorf("FolderUnreadCounts(account-0) = %v %v", counts, err)
	}
	if paths, err := reader.FolderPaths(ctx, account0); err != nil || len(paths) > 0 {
		t.Errorf("FolderPaths(account-0) = %v %v", paths, err)
	}
	inUse, legacy, err := reader.KnowledgeMailboxes(ctx, &account0)
	if err != nil || len(inUse)+len(legacy) > 0 {
		t.Errorf("KnowledgeMailboxes(account-0) = %v %v %v", inUse, legacy, err)
	}
	inbox := "INBOX"
	mailboxIDs, err := reader.MailboxMessageIDs(ctx, inbox, nil)
	must("MailboxMessageIDs", err)
	leak("MailboxMessageIDs", mailboxIDs...)
	_, err = reader.SplitPage(ctx, SplitQuery{Triage: tc, Accounts: all, SplitID: "important", Limit: 200})
	must("SplitPage", err)
	_, err = reader.SplitCounts(ctx, tc, all, "", SplitCountOverlay{})
	must("SplitCounts", err)
	candidates, err := reader.RuleCandidates(ctx, nil, nil, 1000)
	must("RuleCandidates", err)
	for _, c := range candidates {
		leak("RuleCandidates", c.Message.ID)
	}
	inputs, err = reader.SmartInboxInputs(ctx, nil, nil, nil, nil, 0)
	must("SmartInboxInputs", err)
	for _, c := range inputs {
		leak("SmartInboxInputs", c.Message.ID)
	}
	older, err := reader.InboxOlderThan(ctx, 9e12, false, false, all)
	must("InboxOlderThan", err)
	for _, m := range older {
		leak("InboxOlderThan", m.ID)
	}
	_, err = reader.LabelUsage(ctx, "label-000", true)
	must("LabelUsage", err)
	for _, query := range []string{"project", "is:unread in:inbox", `"quarterly project"`} {
		for _, mode := range []SearchMode{SearchMessages, SearchConversations} {
			found, err := reader.Search(ctx, timingRequest(query, mode, 200))
			must("Search", err)
			for _, hit := range found.Hits {
				if hit.Message != nil {
					leak("Search "+query, hit.Message.MessageID)
				}
			}
		}
	}
	phrase, err := reader.PhraseSearch(ctx, "project", 1000)
	must("PhraseSearch", err)
	leak("PhraseSearch", phrase...)
	knowledge, err := reader.KnowledgeSearch(ctx, KnowledgeQuery{Text: "project milestones", Limit: 50})
	must("KnowledgeSearch", err)
	for _, c := range knowledge {
		leak("KnowledgeSearch", c.MessageID)
	}
	_, err = reader.SearchSuggestions(ctx, SuggestionRequest{Query: "sender"})
	must("SearchSuggestions", err)
	open, err := reader.ConversationOpen(ctx, "message-00000002", all, 4096, NoOpenBudget)
	if err != nil || len(open.Messages) != 0 {
		t.Errorf("ConversationOpen = %d %v", len(open.Messages), err)
	}
	if _, err := reader.ThreadDetail(ctx, "message-00000003", all); err != nil {
		t.Fatal(err)
	}
	if active, perAccount, err := reader.MessageCounts(ctx, []string{account0, account1}); err != nil || perAccount[0] != 0 || active != perAccount[1] {
		t.Errorf("MessageCounts = %d %v %v", active, perAccount, err)
	}

	reader.trace = nil
	for statement := range unhidden {
		t.Errorf("a read named a mail table without the hide term: %s", statement)
	}
}

// The static guard finds a read that doesn't hide, and passes one that does (a clause built in steps too).
func TestHideLintFindsAnUnfilteredRead(t *testing.T) {
	dir := t.TempDir()
	source := "package sqlite\n\n" +
		"func readsAll(d *DB) { _, _ = d.query(nil, `SELECT id FROM messages WHERE id = ?`) }\n\n" +
		"func readsVisible(d *DB) { _, _ = d.query(nil, `SELECT id FROM messages WHERE id = ? AND `+visible(\"\")) }\n\n" +
		"func readsInSteps(d *DB) {\n\twhere := liveRow(\"m\")\n\twhere += ` AND m.id = ?`\n" +
		"\t_, _ = d.query(nil, `SELECT m.id FROM messages m WHERE `+where)\n}\n\n" +
		"func probes(d *DB) { _ = d.queryRow(nil, planProbe+`SELECT EXISTS(SELECT 1 FROM mailbox_messages)`) }\n"
	if err := os.WriteFile(filepath.Join(dir, "reads.go"), []byte(source), 0o644); err != nil {
		t.Fatal(err)
	}
	hide, err := os.ReadFile("account_hide.go")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "account_hide.go"), hide, 0o644); err != nil {
		t.Fatal(err)
	}
	findings := hideLintFindings(t, dir)
	if len(findings) != 1 || findings[0].function != "reads.go:readsAll" {
		t.Fatalf("findings = %+v, want readsAll's only", findings)
	}
}
