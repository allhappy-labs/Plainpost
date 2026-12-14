package ffi

import (
	"strings"
	"unicode"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// Which calls answer uncancelled (readSpec.Uncancelled; R5, the follow-up to P5-f's B1). A call that answers on a
// context Close doesn't cancel saves a hand-off between OS threads per row, but Close and ResetStore wait for it. So
// a request runs uncancelled only when its own members bound its work small:
//   - a lookup of at most uncancelledItems keys, each an index probe;
//   - a page of at most uncancelledItems rows over an indexed order, with no ranking, sort or text filter before
//     its LIMIT;
//   - and, where the statement reads a list from the request for each row it looks at (a Sent page's accounts, a
//     Done page's archives, a triage context's splits and returns), at most uncancelledFactors entries of it.
//
// Everything else keeps a call Close interrupts. reads_uncancelled_test.go states each kind's choice and reason.

const (
	// uncancelledItems is the most keys a lookup, or rows a page, may name and still answer a call uncancelled. A
	// 1000-row page or 1000 index probes take a few milliseconds.
	uncancelledItems = 1000
	// uncancelledFactors is the most entries of a request list a statement may read per row it looks at.
	uncancelledFactors = 100
)

// always is Uncancelled for a request whose work is bounded whatever its members: one key, or a table of user scale
// (labels, drafts, sources, sync state).
func always(api.Request) bool { return true }

// fewItems: counts (the keys or rows a request names) total at most uncancelledItems.
func fewItems(counts ...int) bool {
	total := 0
	for _, n := range counts {
		total += n
	}
	return total <= uncancelledItems
}

// smallTriage: a triage context whose statement work per message is bounded small, all of it in the request. Overrides are IN lists (SQLite
// indexes each once), so they count as keys; splits, their criteria and the accounts are read per message; the
// returns (one row per Message-ID) are looked up once per statement and then by index.
func smallTriage(t api.TriageContext) bool {
	// A part left out is read from the stored definitions (P6-u2), whose size the request doesn't bound.
	if t.Splits == nil || t.Overrides == nil || t.Returns == nil {
		return false
	}
	rules := len(t.Splits)
	for _, s := range t.Splits {
		rules += len(s.Source.Criteria) + len(s.Source.Categories)
	}
	returns := 0
	for _, r := range t.Returns {
		returns += len(r.RfcMessageIDs)
	}
	return rules <= uncancelledFactors && len(t.Accounts) <= uncancelledFactors &&
		len(t.Overrides) <= uncancelledItems && returns <= uncancelledItems
}

// mailboxPageUncancelled is MailboxPage's choice. The date walks (a folder's, the Starred and Sent lists', a Done
// page with each account once) and the Smart Inbox's id walk stop at the page; a sparse folder or archive sorts at
// most sparseFolderFactor (20) memberships per row asked for. A text query filters every row before the LIMIT. The
// label, muted, contact and split lists rank or scan every candidate before it.
func mailboxPageUncancelled(r api.Request) bool {
	q := r.MailboxPage.Query
	if q.Limit > uncancelledItems || (q.Query != nil && strings.TrimFunc(*q.Query, unicode.IsSpace) != "") {
		return false
	}
	if q.Triage != nil && !smallTriage(*q.Triage) {
		return false
	}
	switch q.List {
	case api.MailboxQueryListMailbox, api.MailboxQueryListFolder, api.MailboxQueryListFlagged,
		api.MailboxQueryListSmartInbox:
		return true
	case api.MailboxQueryListSent:
		return len(q.SentMailboxes) <= uncancelledFactors
	case api.MailboxQueryListDone:
		// An account named twice takes Swift's own statement, which ranks the whole archive.
		accounts := map[string]bool{}
		paths := len(q.Done)
		for _, d := range q.Done {
			if accounts[d.AccountID] {
				return false
			}
			accounts[d.AccountID] = true
			paths += len(d.Excluded)
		}
		return paths <= uncancelledFactors
	default: // label, muted, contact, split
		return false
	}
}

// messageOwnersUncancelled is MessageOwners' choice: each entry is an index probe or two, except a legacy_subject_
// conversation key, which reads every message's subject.
func messageOwnersUncancelled(r api.Request) bool {
	m := r.MessageOwners
	for _, c := range m.Conversations {
		if strings.HasPrefix(c.Key, "legacy_subject_") {
			return false
		}
	}
	return fewItems(len(m.MessageIDs), len(m.ThreadIDs), len(m.LabelIDs), len(m.Conversations))
}

// autoDraftMarkersUncancelled is AutoDraftMarkers' choice: a draft is a key lookup, except one keyed by a legacy
// subject, whose superseded test reads its account's legacy messages.
func autoDraftMarkersUncancelled(r api.Request) bool {
	drafts := r.AutoDraftMarkers.Drafts
	for _, d := range drafts {
		if strings.HasPrefix(d.ThreadKey, "legacy_subject_") {
			return false
		}
	}
	return fewItems(len(drafts))
}

// reminderReturnMessagesUncancelled is ReminderReturnMessages' choice: one index probe per Message-ID.
func reminderReturnMessagesUncancelled(r api.Request) bool {
	ids := 0
	for _, lookup := range r.ReminderReturnMessages.Returns {
		ids += len(lookup.RfcMessageIDs)
	}
	return fewItems(len(r.ReminderReturnMessages.Returns), ids)
}
