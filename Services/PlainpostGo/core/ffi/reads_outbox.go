package ffi

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The outbox and ownership requests (P5-r4): drafts, send requests and Direct send intents, the facts audit,
// operation and artifact ownership and the change log's follow-ups decide by (MessageOwners), and what account
// deletion's plan reads (AccountDeletionFacts). Each answers on the read connections, on a reader or a writer, by
// call or submit. A request names exactly one selector where the schema offers several; Validate refuses any other.

func init() {
	registerRead(readSpec{
		Kind:        api.DraftsKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.Drafts.Ids)) },
		Has:         func(r api.Request) bool { return r.Drafts != nil },
		Validate: func(r api.Request) error {
			d := r.Drafts
			if countSet(d.Ids != nil, d.Scope != nil, d.OwnedBy != nil) != 1 {
				return errors.New("Drafts names exactly one of ids, scope and ownedBy")
			}
			if d.Answers != nil && *d.Answers && d.Ids == nil {
				return errors.New("Drafts answers only with ids")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			d := r.Drafts
			var rows []sqlite.OutboxRow
			var err error
			switch {
			case d.Ids != nil:
				rows, err = db.DraftsByID(ctx, d.Ids, d.Answers != nil && *d.Answers)
			case d.Scope != nil:
				rows, err = db.DraftsInScope(ctx, sqlite.DraftScope{IDPrefix: d.Scope.IDPrefix, CreatedBy: d.Scope.CreatedBy,
					AccountID: d.Scope.AccountID, Limit: int(d.Scope.Limit)})
			default:
				rows, err = db.DraftsOwnedBy(ctx, *d.OwnedBy)
			}
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{DraftsResult: &api.DraftsResult{Drafts: outboxRows(rows)}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.ReplyDraftThreadsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.ReplyDraftThreads != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			threads, err := db.ReplyDraftThreads(ctx, r.ReplyDraftThreads.IDPrefix, r.ReplyDraftThreads.CreatedBy)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.ReplyDraftThread, len(threads))
			for i, t := range threads {
				out[i] = api.ReplyDraftThread(t)
			}
			return api.Result{ReplyDraftThreadsResult: &api.ReplyDraftThreadsResult{Threads: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.SendRequestsKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.SendRequests.Ids)) },
		Has:         func(r api.Request) bool { return r.SendRequests != nil },
		Validate: func(r api.Request) error {
			s := r.SendRequests
			if countSet(s.Ids != nil, s.OwnedBy != nil, s.All != nil && *s.All) != 1 {
				return errors.New("SendRequests names exactly one of ids, ownedBy and all (true)")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.SendRequests
			var rows []sqlite.OutboxRow
			var err error
			switch {
			case s.Ids != nil:
				rows, err = db.SendRequestsByID(ctx, s.Ids)
			case s.OwnedBy != nil:
				rows, err = db.SendRequestsOwnedBy(ctx, *s.OwnedBy)
			default:
				rows, err = db.AllSendRequests(ctx)
			}
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{SendRequestsResult: &api.SendRequestsResult{SendRequests: outboxRows(rows)}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.DirectSendIntentsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.DirectSendIntents != nil },
		Validate: func(r api.Request) error {
			d := r.DirectSendIntents
			revision := d.DraftID != nil || d.ContentHash != nil
			if revision && (d.DraftID == nil || d.ContentHash == nil) {
				return errors.New("DirectSendIntents names draftID and contentHash together")
			}
			if revision == (d.UnsettledAccountID != nil) {
				return errors.New("DirectSendIntents names exactly one of draftID with contentHash, and unsettledAccountID")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			d := r.DirectSendIntents
			var intents []sqlite.DirectSendIntentRow
			var err error
			if d.UnsettledAccountID != nil {
				intents, err = db.UnsettledDirectSendIntents(ctx, *d.UnsettledAccountID)
			} else {
				intents, err = db.DirectSendIntent(ctx, *d.DraftID, *d.ContentHash)
			}
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.DirectSendIntentRow, len(intents))
			for i, intent := range intents {
				out[i] = api.DirectSendIntentRow(intent)
			}
			return api.Result{DirectSendIntentsResult: &api.DirectSendIntentsResult{Intents: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.MessageOwnersKind,
		Uncancelled: messageOwnersUncancelled,
		Has:         func(r api.Request) bool { return r.MessageOwners != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			m := r.MessageOwners
			query := sqlite.MessageOwnersQuery{MessageIDs: m.MessageIDs, ThreadIDs: m.ThreadIDs, LabelIDs: m.LabelIDs}
			for _, c := range m.Conversations {
				query.Conversations = append(query.Conversations, sqlite.ConversationQuery(c))
			}
			owners, err := db.MessageOwners(ctx, query)
			if err != nil {
				return api.Result{}, err
			}
			out := &api.MessageOwnersResult{
				Messages:      messageOwners(owners.Messages),
				Threads:       make([]api.ThreadOwner, len(owners.Threads)),
				Labels:        make([]api.LabelOwner, len(owners.Labels)),
				Conversations: make([]api.ConversationOwners, len(owners.Conversations)),
			}
			for i, t := range owners.Threads {
				out.Threads[i] = api.ThreadOwner(t)
			}
			for i, l := range owners.Labels {
				out.Labels[i] = api.LabelOwner(l)
			}
			for i, c := range owners.Conversations {
				out.Conversations[i] = api.ConversationOwners(c)
			}
			return api.Result{MessageOwnersResult: out}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.AccountDeletionFactsKind,
		Has:  func(r api.Request) bool { return r.AccountDeletionFacts != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			facts, err := db.AccountDeletionFacts(ctx, r.AccountDeletionFacts.AccountID)
			if err != nil {
				return api.Result{}, err
			}
			out := &api.AccountDeletionFactsResult{
				DescriptorIssues:  make([]api.DescriptorIssue, len(facts.DescriptorIssues)),
				MailboxIDs:        facts.MailboxIDs,
				ThreadIDs:         facts.ThreadIDs,
				LabelIDs:          facts.LabelIDs,
				Drafts:            outboxRows(facts.Drafts),
				SendRequests:      outboxRows(facts.SendRequests),
				OrphanMembership:  facts.OrphanMembership,
				Messages:          messageOwners(facts.Messages),
				RetainedMailboxes: make([]api.RetainedMailboxes, len(facts.RetainedMailboxes)),
				RuleRunItems:      make([]api.RuleRunItemRow, len(facts.RuleRunItems)),
			}
			for i, issue := range facts.DescriptorIssues {
				out.DescriptorIssues[i] = api.DescriptorIssue(issue)
			}
			for i, retained := range facts.RetainedMailboxes {
				mailboxes := make([]api.MailboxPathRow, len(retained.Mailboxes))
				for j, m := range retained.Mailboxes {
					mailboxes[j] = api.MailboxPathRow(m)
				}
				out.RetainedMailboxes[i] = api.RetainedMailboxes{AccountID: retained.AccountID, Mailboxes: mailboxes}
			}
			for i, item := range facts.RuleRunItems {
				out.RuleRunItems[i] = api.RuleRunItemRow(item)
			}
			return api.Result{AccountDeletionFactsResult: out}, nil
		},
	})
}

func outboxRows(rows []sqlite.OutboxRow) []api.DraftRow {
	out := make([]api.DraftRow, len(rows))
	for i, r := range rows {
		out[i] = api.DraftRow(r)
	}
	return out
}

func messageOwners(messages []sqlite.MessageOwner) []api.MessageOwner {
	out := make([]api.MessageOwner, len(messages))
	for i, m := range messages {
		memberships := make([]api.MessageMembershipRow, len(m.Memberships))
		for j, membership := range m.Memberships {
			memberships[j] = api.MessageMembershipRow(membership)
		}
		out[i] = api.MessageOwner{ID: m.ID, AccountID: m.AccountID, ThreadID: m.ThreadID, ThreadAccountID: m.ThreadAccountID,
			MailboxPath: m.MailboxPath, Subject: m.Subject, RfcMessageID: m.RfcMessageID, SentAt: m.SentAt,
			IsDeleted: m.IsDeleted, Memberships: memberships}
	}
	return out
}
