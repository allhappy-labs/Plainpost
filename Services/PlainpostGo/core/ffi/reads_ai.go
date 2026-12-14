package ffi

import (
	"context"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The AI-input requests (phase 5 plan, P5-r6, decision 12): SmartInboxInputs, SmartInboxLabelState,
// ConversationReference, KnowledgeMailboxes, KnowledgeCounts, AutoDraftCandidates, AutoDraftFacts and AutoDraftMarkers,
// plus MessagesQuery's owned, conversation and knowledge filters, over core/store/sqlite's query_ai.go. The Swift
// store's Smart Inbox, Ask Mail and Auto Draft reads call them through its read seam; it drops what its app-DB caches
// already cover, runs the AI, and writes results back through the existing commands.

func init() {
	registerRead(readSpec{
		Kind: api.SmartInboxInputsKind,
		Has:  func(r api.Request) bool { return r.SmartInboxInputs != nil },
		Validate: func(r api.Request) error {
			s := r.SmartInboxInputs
			if s.MessageID != nil && (s.AccountID != nil || s.Since != nil || s.After != nil || s.Limit != nil) {
				return invalidRead("SmartInboxInputs reads messageID alone")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.SmartInboxInputs
			limit := 0
			if s.Limit != nil {
				limit = int(*s.Limit)
			}
			rows, err := db.SmartInboxInputs(ctx, s.AccountID, s.Since, s.MessageID, s.After, limit)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.SmartInboxInput, len(rows))
			for i, row := range rows {
				out[i] = api.SmartInboxInput{Message: listMessage(row.Message), AccountID: row.AccountID,
					ToEmails: row.ToEmails, CcEmails: row.CcEmails, BodyText: row.BodyText,
					BodyTextTruncated: row.BodyTextTruncated, ExcerptHTML: row.ExcerptHTML}
			}
			return api.Result{SmartInboxInputsResult: &api.SmartInboxInputsResult{Inputs: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.SmartInboxLabelStateKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.SmartInboxLabelState.LabelIDs)) },
		Has:         func(r api.Request) bool { return r.SmartInboxLabelState != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.SmartInboxLabelState
			labels, excluded, smart, err := db.SmartInboxLabelState(ctx, s.LabelIDs, s.MessageID)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.SmartInboxLabelScope, len(labels))
			for i, l := range labels {
				out[i] = api.SmartInboxLabelScope{ID: l.ID, ScopeAccountID: l.ScopeAccountID}
			}
			return api.Result{SmartInboxLabelStateResult: &api.SmartInboxLabelStateResult{Labels: out,
				ExcludedLabelIDs: excluded, SmartLabelIDs: smart}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.ConversationReferenceKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.ConversationReference != nil },
		Validate: func(r api.Request) error {
			c := r.ConversationReference
			if (c.MessageID == nil) == (c.ThreadID == nil) {
				return invalidRead("ConversationReference reads exactly one of messageID and threadID")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			c := r.ConversationReference
			thread, found, owner, err := db.ConversationThread(ctx, c.MessageID, c.ThreadID)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{ConversationReferenceResult: &api.ConversationReferenceResult{ThreadID: thread,
				ThreadFound: found, ThreadAccountID: owner}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.KnowledgeMailboxesKind,
		Has:  func(r api.Request) bool { return r.KnowledgeMailboxes != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			inUse, legacy, err := db.KnowledgeMailboxes(ctx, r.KnowledgeMailboxes.AccountID)
			if err != nil {
				return api.Result{}, err
			}
			result := api.KnowledgeMailboxesResult{InUse: make([]api.KnowledgeMailbox, len(inUse)),
				Legacy: make([]api.KnowledgeLegacyMailbox, len(legacy))}
			for i, pair := range inUse {
				result.InUse[i] = api.KnowledgeMailbox{AccountID: deref(pair.AccountID), Path: pair.Path}
			}
			for i, pair := range legacy {
				result.Legacy[i] = api.KnowledgeLegacyMailbox{AccountID: pair.AccountID, Path: pair.Path}
			}
			return api.Result{KnowledgeMailboxesResult: &result}, nil
		},
	})
	registerRead(readSpec{
		Kind:     api.KnowledgeCountsKind,
		Has:      func(r api.Request) bool { return r.KnowledgeCounts != nil },
		Validate: func(r api.Request) error { _, err := knowledgeSelection(r.KnowledgeCounts.Knowledge); return err },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			filter, _ := knowledgeSelection(r.KnowledgeCounts.Knowledge)
			counts, err := db.KnowledgeCounts(ctx, filter, r.KnowledgeCounts.AccountID)
			if err != nil {
				return api.Result{}, err
			}
			result := api.KnowledgeCountsResult{Categories: make([]api.KnowledgeCategoryCount, len(counts))}
			for i, c := range counts {
				result.Categories[i] = api.KnowledgeCategoryCount{Category: c.Category, Count: c.Count}
				result.Total += c.Count
			}
			return api.Result{KnowledgeCountsResult: &result}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.AutoDraftCandidatesKind,
		Has:  func(r api.Request) bool { return r.AutoDraftCandidates != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			ids, err := db.AutoDraftCandidates(ctx, r.AutoDraftCandidates.Since)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{AutoDraftCandidatesResult: &api.AutoDraftCandidatesResult{MessageIDs: ids}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.AutoDraftFactsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.AutoDraftFacts != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			facts, err := db.AutoDraftFacts(ctx, r.AutoDraftFacts.MessageID)
			if err != nil {
				return api.Result{}, err
			}
			result := api.AutoDraftFactsResult{}
			if facts != nil {
				result.Facts = &api.AutoDraftMessageFacts{AccountID: facts.AccountID, FromEmail: facts.FromEmail,
					InInbox: facts.InInbox, RequiresAction: facts.RequiresAction,
					HasListUnsubscribe: facts.HasListUnsubscribe, HasUserReplyDraft: facts.HasUserReplyDraft}
			}
			return api.Result{AutoDraftFactsResult: &result}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.AutoDraftMarkersKind,
		Uncancelled: autoDraftMarkersUncancelled,
		Has:         func(r api.Request) bool { return r.AutoDraftMarkers != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			drafts := make([]sqlite.AutoDraftRow, len(r.AutoDraftMarkers.Drafts))
			for i, d := range r.AutoDraftMarkers.Drafts {
				drafts[i] = sqlite.AutoDraftRow{MessageID: d.MessageID, AccountID: d.AccountID, ThreadKey: d.ThreadKey}
			}
			markers, err := db.AutoDraftMarkers(ctx, drafts)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.AutoDraftMarker, len(markers))
			for i, m := range markers {
				out[i] = api.AutoDraftMarker{MessageID: m.MessageID, RowKey: m.RowKey, Superseded: m.Superseded}
			}
			return api.Result{AutoDraftMarkersResult: &api.AutoDraftMarkersResult{Entries: out}}, nil
		},
	})
}

// bodies is a Messages or MessagesQuery request's bodies member: absent reads them.
func bodies(value *bool) bool { return value == nil || *value }

// aiMessagesFilter checks an AI-input MessagesQuery filter's members against its kind and maps it: owned needs
// accountID; conversation needs conversationKey, accountID optional; knowledge needs knowledge, accountID optional.
func aiMessagesFilter(f api.MessagesFilter) (sqlite.MessagesFilter, error) {
	n := needs{kind: "filter " + string(f.Kind)}
	n.member("threadID", f.ThreadID != nil, false)
	n.member("path", f.Path != nil, false)
	n.member("rfcMessageID", f.RfcMessageID != nil, false)
	n.member("conversationKey", f.ConversationKey != nil, f.Kind == api.MessagesFilterKindConversation)
	n.member("knowledge", f.Knowledge != nil, f.Kind == api.MessagesFilterKindKnowledge)
	if f.Kind == api.MessagesFilterKindOwned {
		n.member("accountID", f.AccountID != nil, true)
	}
	out := sqlite.MessagesFilter{Kind: sqlite.MessagesFilterKind(f.Kind), AccountID: deref(f.AccountID),
		ConversationKey: deref(f.ConversationKey)}
	if f.Knowledge != nil {
		knowledge, err := knowledgeSelection(*f.Knowledge)
		if err != nil {
			n.problems = append(n.problems, err)
		}
		out.Knowledge = knowledge
	}
	return out, n.err()
}

// knowledgeSelection maps Ask Mail's filter; the Trash and Junk mailboxes come with mailbox any and only then.
func knowledgeSelection(k api.KnowledgeSelection) (sqlite.KnowledgeSelection, error) {
	f := k.Filter
	out := sqlite.KnowledgeSelection{Filter: sqlite.KnowledgeFilter{UnreadOnly: f.UnreadOnly, Mailbox: string(f.Mailbox),
		SenderContains: f.SenderContains, SentAfter: f.SentAfter, SentBefore: f.SentBefore, Categories: f.Categories}}
	anyMailbox := f.Mailbox == api.KnowledgeFilterMailboxAny
	excluded := k.ExcludedMailboxes != nil || k.ExcludedLegacyMailboxes != nil
	switch {
	case anyMailbox && (k.ExcludedMailboxes == nil || k.ExcludedLegacyMailboxes == nil):
		return out, invalidRead("knowledge mailbox any needs excludedMailboxes and excludedLegacyMailboxes")
	case !anyMailbox && excluded:
		return out, invalidRead("knowledge mailbox " + string(f.Mailbox) + " doesn't read the excluded mailboxes")
	}
	for _, pair := range k.ExcludedMailboxes {
		account := pair.AccountID
		out.Excluded = append(out.Excluded, sqlite.KnowledgeMailbox{AccountID: &account, Path: pair.Path})
	}
	for _, pair := range k.ExcludedLegacyMailboxes {
		out.ExcludedLegacy = append(out.ExcludedLegacy, sqlite.KnowledgeMailbox{AccountID: pair.AccountID, Path: pair.Path})
	}
	return out, nil
}

// listMessage is a list row on the wire.
func listMessage(m store.MailboxListMessage) api.MailboxListMessage {
	out := api.MailboxListMessage(m)
	out.Labels = nonNil(out.Labels)
	return out
}
