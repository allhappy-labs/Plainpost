package ffi

import (
	"context"
	"encoding/base64"
	"errors"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Node reads (P6-q; phase 6 plan decision 6): the Swift reads of the Node tables the apps' UI, service and
// operation runtime made over the attach (SQLiteMailStore+NodeClientReads): the client's status (NodeClientStatus,
// over node_client_status, P6-fb's), the mirror's message links, the intent journal's rows, the Node bulk jobs, the
// unresolved Node sends and the approved-send lookups. Each answers on the read connections, on a reader or a
// writer, by call or submit. A request names exactly one selector where the schema offers several; Validate refuses
// any other.

func init() {
	registerRead(readSpec{
		Kind: api.NodeClientStatusKind,
		Has:  func(r api.Request) bool { return r.NodeClientStatus != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			if of := r.NodeClientStatus.MirrorPassOf; of != nil {
				passes, err := db.NodeMirrorPassOf(ctx, *of)
				if err != nil {
					return api.Result{}, err
				}
				out := &api.NodeClientStatusResult{MirrorPasses: make([]api.NodeMirrorPass, len(passes))}
				for i, p := range passes {
					out.MirrorPasses[i] = api.NodeMirrorPass(p)
				}
				return api.Result{NodeClientStatusResult: out}, nil
			}
			rows, err := db.NodeClientStatus(ctx)
			if err != nil {
				return api.Result{}, err
			}
			accounts, err := db.NodeAccountStatuses(ctx)
			if err != nil {
				return api.Result{}, err
			}
			passes, err := db.NodeMirrorPasses(ctx)
			if err != nil {
				return api.Result{}, err
			}
			state, nodes := sqlite.NodeClientDeviceStatus(rows, accounts, time.Now())
			deviceState := api.NodeClientStatusResultState(state)
			out := &api.NodeClientStatusResult{
				State:        &deviceState,
				Nodes:        make([]api.NodeClientStatusRow, len(nodes)),
				Accounts:     make([]api.NodeAccountStatus, len(accounts)),
				MirrorPasses: make([]api.NodeMirrorPass, len(passes)),
			}
			for i, n := range nodes {
				node := api.NodeClientStatusRow{NodeID: n.NodeID, State: api.NodeClientStatusRowState(n.State),
					NodeBackedAccountCount: int64(n.NodeBackedAccountCount)}
				if row := n.Row; row != nil {
					probe, probeAt := api.NodeClientStatusRowLastProbe(row.LastProbe), sqlite.TimeSeconds(row.LastProbeAt)
					node.LastProbe, node.LastProbeAt = &probe, &probeAt
					if n.State != sqlite.NodeClientUnknown {
						since := sqlite.TimeSeconds(row.Since)
						node.Since = &since
					}
				}
				out.Nodes[i] = node
			}
			for i, a := range accounts {
				out.Accounts[i] = api.NodeAccountStatus{AccountID: a.AccountID, Mode: api.NodeAccountStatusMode(a.Mode),
					NodeID: a.NodeID, Generation: a.Generation, WaitingIntentCount: a.WaitingIntentCount,
					DeferredIntentCount: a.DeferredIntentCount, UnreportedSendOutcomeCount: a.UnreportedSendOutcomeCount}
			}
			for i, p := range passes {
				out.MirrorPasses[i] = api.NodeMirrorPass(p)
			}
			return api.Result{NodeClientStatusResult: out}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.NodeMessageLinksKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.NodeMessageLinks != nil },
		Validate: func(r api.Request) error {
			l := r.NodeMessageLinks
			if countSet(l.NodeMessages != nil, l.MessageIDs != nil, l.Page != nil) != 1 {
				return errors.New("NodeMessageLinks names exactly one of nodeMessages, messageIDs and page")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			l := r.NodeMessageLinks
			var links []sqlite.NodeMessageLink
			var err error
			switch {
			case l.NodeMessages != nil:
				links, err = db.NodeMessageLinksByNode(ctx, l.NodeMessages.AccountID, l.NodeMessages.NodeMessageIDs)
			case l.MessageIDs != nil:
				links, err = db.NodeMessageLinksByMessage(ctx, l.MessageIDs)
			default:
				links, err = db.NodeMessageLinkPage(ctx, l.Page.AccountID, l.Page.After, int(l.Page.Limit))
			}
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.NodeMessageLink, len(links))
			for i, link := range links {
				out[i] = api.NodeMessageLink(link)
			}
			return api.Result{NodeMessageLinksResult: &api.NodeMessageLinksResult{Links: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.MailIntentsKind,
		Uncancelled: mailIntentsUncancelled,
		Has:         func(r api.Request) bool { return r.MailIntents != nil },
		Validate: func(r api.Request) error {
			m := r.MailIntents
			if countSet(m.OperationIDs != nil, m.WaitingForNode != nil, m.UnreportedSends != nil, m.LatestSendsOf != nil,
				m.Sends != nil, m.DeferredInFallback != nil && *m.DeferredInFallback) != 1 {
				return errors.New("MailIntents names exactly one of operationIDs, waitingForNode, unreportedSends, " +
					"latestSendsOf, sends and deferredInFallback (true)")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			m := r.MailIntents
			var records []sqlite.MailIntentRecord
			var err error
			switch {
			case m.OperationIDs != nil:
				records, err = db.MailIntentsByOperation(ctx, m.OperationIDs)
			case m.WaitingForNode != nil:
				records, err = db.MailIntentsWaitingForNode(ctx, m.WaitingForNode)
			case m.UnreportedSends != nil:
				w := m.UnreportedSends
				records, err = db.UnreportedSendOutcomes(ctx, w.After, w.AfterOperationID, int(w.Limit))
			case m.LatestSendsOf != nil:
				records, err = db.LatestSendIntents(ctx, *m.LatestSendsOf)
			case m.Sends != nil:
				states := make([]string, len(m.Sends.States))
				for i, s := range m.Sends.States {
					states[i] = string(s)
				}
				records, err = db.SendIntentsIn(ctx, states, m.Sends.UpdatedAfter)
			default:
				records, err = db.DeferredInFallback(ctx)
			}
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.MailIntentRecord, len(records))
			for i, record := range records {
				out[i] = apiMailIntentRecord(record)
			}
			return api.Result{MailIntentsResult: &api.MailIntentsResult{Intents: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.NodeBulkJobsKind,
		Has:  func(r api.Request) bool { return r.NodeBulkJobs != nil },
		Validate: func(r api.Request) error {
			j := r.NodeBulkJobs
			if countSet(j.Pending != nil && *j.Pending, j.StillInMailbox != nil) != 1 {
				return errors.New("NodeBulkJobs names exactly one of pending (true) and stillInMailbox")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			j := r.NodeBulkJobs
			var jobs []sqlite.NodeBulkJob
			var err error
			if j.StillInMailbox != nil {
				jobs, err = db.NodeBulkJobStillInMailbox(ctx, *j.StillInMailbox)
			} else {
				jobs, err = db.PendingNodeBulkJobs(ctx)
			}
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.NodeBulkHiddenJob, len(jobs))
			for i, job := range jobs {
				rows := make([]api.NodeBulkHiddenRow, len(job.Rows))
				for k, row := range job.Rows {
					rows[k] = api.NodeBulkHiddenRow(row)
				}
				out[i] = api.NodeBulkHiddenJob{JobID: job.JobID, AccountID: job.AccountID, MailboxPath: job.MailboxPath,
					Payload: base64.StdEncoding.EncodeToString(job.Payload), DueAt: job.DueAt, CreatedAt: job.CreatedAt,
					Scheduled: job.Scheduled, Rows: rows}
			}
			return api.Result{NodeBulkJobsResult: &api.NodeBulkJobsResult{Jobs: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.NodeSendIntentsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.NodeSendIntents != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			intents, err := db.UnresolvedNodeSends(ctx, r.NodeSendIntents.AccountID)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.NodeSendIntentRow, len(intents))
			for i, intent := range intents {
				row := api.NodeSendIntentRow{IdempotencyKey: intent.IdempotencyKey,
					CanonicalOperationSha256: base64.StdEncoding.EncodeToString(intent.CanonicalOperationSHA256),
					State:                    intent.State, SourceGeneration: intent.SourceGeneration, CreatedAt: intent.CreatedAt}
				if intent.CanonicalOperation != nil {
					operation := base64.StdEncoding.EncodeToString(intent.CanonicalOperation)
					row.CanonicalOperation = &operation
				}
				out[i] = row
			}
			return api.Result{NodeSendIntentsResult: &api.NodeSendIntentsResult{Intents: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.SendRequestIDsKind,
		Has:  func(r api.Request) bool { return r.SendRequestIDs != nil },
		Validate: func(r api.Request) error {
			s := r.SendRequestIDs
			if countSet(s.DeliveryOperationID != nil, s.Status != nil) != 1 {
				return errors.New("SendRequestIDs names exactly one of deliveryOperationID and status")
			}
			return nil
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			s := r.SendRequestIDs
			var ids []string
			var err error
			if s.DeliveryOperationID != nil {
				ids, err = db.SendRequestIDsByDeliveryOperation(ctx, *s.DeliveryOperationID)
			} else {
				ids, err = db.SendRequestIDsByStatus(ctx, *s.Status)
			}
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{SendRequestIDsResult: &api.SendRequestIDsResult{Ids: ids}}, nil
		},
	})
}

// mailIntentsUncancelled is MailIntents' choice: a key lookup (operation IDs, waiting messages; at most 1000 by
// the schema) or the unreported-outcome page (limit ≤ 1000, over its partial index) answers uncancelled; an
// account's sends, the sends written since a time and the fallback deferrals grow with the journal.
func mailIntentsUncancelled(r api.Request) bool {
	m := r.MailIntents
	switch {
	case m.OperationIDs != nil:
		return fewItems(len(m.OperationIDs))
	case m.WaitingForNode != nil:
		return fewItems(len(m.WaitingForNode))
	case m.UnreportedSends != nil:
		return fewItems(int(m.UnreportedSends.Limit))
	}
	return false
}

// apiMailIntentRecord is the store's record on the wire (the same members).
func apiMailIntentRecord(r sqlite.MailIntentRecord) api.MailIntentRecord {
	out := api.MailIntentRecord{OperationID: r.OperationID, AccountID: r.AccountID, Kind: api.MailIntentKind(r.Kind),
		State: api.MailIntentState(r.State), MessageID: r.MessageID, DraftID: r.DraftID, CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt, IdempotencyKey: r.IdempotencyKey, ContentHash: r.ContentHash,
		ArchiveMailbox: r.ArchiveMailbox, SendRevision: r.SendRevision, DeferralCount: r.DeferralCount,
		FirstDeferredAt: r.FirstDeferredAt, DeferralDueAt: r.DeferralDueAt, NextAttemptAt: r.NextAttemptAt,
		SendLaterBaseRevision: r.SendLaterBaseRevision, SendLaterCarriesMarkdown: r.SendLaterCarriesMarkdown}
	if r.Route != nil {
		route := api.MailIntentRoute(*r.Route)
		out.Route = &route
	}
	if r.DeferralReason != nil {
		reason := api.DirectDeferralReason(*r.DeferralReason)
		out.DeferralReason = &reason
	}
	// Client-runtime A2's core-only columns (A4 puts them on the wire): the undo window and how a row was withdrawn.
	out.NotBefore = r.NotBefore
	if r.Withdrawal != nil {
		withdrawal := api.MailIntentRecordWithdrawal(*r.Withdrawal)
		out.Withdrawal = &withdrawal
	}
	return out
}
