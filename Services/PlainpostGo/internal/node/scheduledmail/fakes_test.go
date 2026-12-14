package scheduledmail

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const testAccount = "6f1d3c1e-2b8a-4e5f-9c7d-0a1b2c3d4e5f"

var (
	testLogical = func() identity.LogicalMailboxID {
		var raw [32]byte
		raw[0] = 1
		id, err := identity.ParseLogicalMailboxID(identity.EncodeLogicalMailboxID(identity.LogicalMailboxID(raw)))
		if err != nil {
			panic(err)
		}
		return id
	}()
	testMailbox = identity.EncodeLogicalMailboxID(testLogical)
	testNow     = time.Date(2026, 10, 19, 6, 0, 0, 0, time.UTC)
	errStore    = errors.New("database unavailable")
)

func testAccountID() identity.AccountID {
	id, err := identity.ParseAccountID(testAccount)
	if err != nil {
		panic(err)
	}
	return id
}

func identityEncode(raw [32]byte) string {
	return identity.EncodeLogicalMailboxID(identity.LogicalMailboxID(raw))
}

type inlineTx struct{}

func (inlineTx) Transact(_ context.Context, fn func(pgx.Tx) error) error { return fn(nil) }

type fakeDrafts struct{ drafts map[mail.DraftID]mail.Draft }

func (f *fakeDrafts) ReadDraft(_ context.Context, _ identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	draft, ok := f.drafts[id]
	if !ok {
		return mail.Draft{}, mail.ErrNotFound
	}
	return draft, nil
}

// fakeSends mirrors node_scheduled_sends and its draft transitions (postgres/scheduled_sends.go):
// Begin refuses a draft that is not appended at the given revision or a job that already has a
// row; Finish and Abort change only a "sending" row.
type fakeSends struct {
	drafts  *fakeDrafts
	records map[string]postgres.ScheduledSendRecord
	aborted []string
	begun   []uint64 // the revision each successful Begin was given

	beforeBegin func()  // runs before Begin compares: a save or send landing at that moment
	beginErr    error   // a store failure for Begin
	finishErrs  []error // consumed one per FinishScheduledSend call
	abortErrs   []error // consumed one per AbortScheduledSend call
	recordErr   error   // a store failure for ScheduledSendRecordByJob
}

func (f *fakeSends) ScheduledSendRecordByJob(_ context.Context, _ identity.AccountID, jobID string) (postgres.ScheduledSendRecord, error) {
	if f.recordErr != nil {
		return postgres.ScheduledSendRecord{}, f.recordErr
	}
	record, ok := f.records[jobID]
	if !ok {
		return postgres.ScheduledSendRecord{}, mail.ErrNotFound
	}
	return record, nil
}

func (f *fakeSends) BeginScheduledSend(_ context.Context, _ identity.AccountID, jobID string, draft mail.Draft, now time.Time) (mail.Draft, error) {
	if hook := f.beforeBegin; hook != nil {
		f.beforeBegin = nil
		hook()
	}
	if f.beginErr != nil {
		return mail.Draft{}, f.beginErr
	}
	current, ok := f.drafts.drafts[draft.ID]
	if _, exists := f.records[jobID]; exists || !ok || current.Revision != draft.Revision || current.SyncState != mail.DraftAppended || current.DeletedAt != nil || current.ProviderRef == nil {
		return mail.Draft{}, mail.ErrConflict
	}
	current = current.Clone()
	current.Revision++
	current.SyncState = mail.DraftSendPending
	current.UpdatedAt = now
	f.drafts.drafts[draft.ID] = current
	f.records[jobID] = postgres.ScheduledSendRecord{JobID: jobID, DraftID: draft.ID, SendingRevision: current.Revision, State: postgres.ScheduledSendSending, BeganAt: now}
	f.begun = append(f.begun, draft.Revision)
	return current, nil
}

func (f *fakeSends) FinishScheduledSend(_ context.Context, _ identity.AccountID, jobID string, outcome provider.OperationOutcome, reason string, now time.Time) error {
	if len(f.finishErrs) > 0 {
		err := f.finishErrs[0]
		f.finishErrs = f.finishErrs[1:]
		if err != nil {
			return err
		}
	}
	record, ok := f.records[jobID]
	if !ok || record.State != postgres.ScheduledSendSending {
		return nil
	}
	draft := f.drafts.drafts[record.DraftID]
	if draft.Revision != record.SendingRevision || draft.SyncState != mail.DraftSendPending {
		return mail.ErrConflict
	}
	draft.Revision++
	switch outcome.State {
	case provider.OutcomeApplied:
		deletedAt := now
		draft.SyncState, draft.DeletedAt, record.State = mail.DraftDeletePending, &deletedAt, postgres.ScheduledSendSent
	case provider.OutcomeDeliveryUncertain:
		draft.SyncState, record.State = mail.DraftSendUncertain, postgres.ScheduledSendUncertain
	default:
		draft.SyncState, record.State = mail.DraftAppended, postgres.ScheduledSendFailed
	}
	record.Reason = reason
	f.drafts.drafts[record.DraftID] = draft
	f.records[jobID] = record
	return nil
}

func (f *fakeSends) AbortScheduledSend(_ context.Context, _ identity.AccountID, jobID string, _ time.Time) error {
	if len(f.abortErrs) > 0 {
		err := f.abortErrs[0]
		f.abortErrs = f.abortErrs[1:]
		if err != nil {
			return err
		}
	}
	record, ok := f.records[jobID]
	if !ok || record.State != postgres.ScheduledSendSending {
		return nil
	}
	draft := f.drafts.drafts[record.DraftID]
	draft.Revision++
	draft.SyncState = mail.DraftAppended
	f.drafts.drafts[record.DraftID] = draft
	delete(f.records, jobID)
	f.aborted = append(f.aborted, jobID)
	return nil
}

type fakeRunner struct {
	mu      sync.Mutex
	ops     []provider.Operation
	outcome provider.OperationOutcome
	err     error
	errs    []error // consumed one per Run before err applies: a lane that fails, then works
	during  func()  // runs while the submit is in flight
}

func (f *fakeRunner) Run(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.errs) > 0 {
		err := f.errs[0]
		f.errs = f.errs[1:]
		if err != nil {
			return provider.OperationOutcome{}, err // the lane failed before the submit started
		}
	}
	f.ops = append(f.ops, op)
	if f.during != nil {
		f.during()
	}
	return f.outcome, f.err
}

type fakeCleanup struct{ drafts []mail.DraftID }

func (f *fakeCleanup) EnsureDraftCleanup(_ context.Context, _ identity.AccountID, draft mail.DraftID, _ mutation.DraftCleanupExpectation) error {
	f.drafts = append(f.drafts, draft)
	return nil
}

type fakeHolds struct {
	holder map[mail.DraftID]string
	due    map[mail.DraftID]time.Time // the holding job's due time (zero if unset)
}

func (f *fakeHolds) ScheduledSendHolder(_ context.Context, _ identity.AccountID, draft mail.DraftID) (string, bool, error) {
	jobID, ok := f.holder[draft]
	return jobID, ok, nil
}

func (f *fakeHolds) ScheduledSendHoldDue(_ context.Context, _ identity.AccountID, draft mail.DraftID) (string, time.Time, bool, error) {
	jobID, ok := f.holder[draft]
	return jobID, f.due[draft], ok, nil
}

// fakeEvents mirrors notification.EventPublisher: publishing an event ID again is a no-op.
type fakeEvents struct {
	events []notification.Event
	fail   int // the next fail calls return errStore
}

func (f *fakeEvents) PublishEvent(_ context.Context, _ notification.EventTx, _ string, ev notification.Event) error {
	if f.fail > 0 {
		f.fail--
		return errStore
	}
	for _, existing := range f.events {
		if existing.ID == ev.ID {
			return nil
		}
	}
	f.events = append(f.events, ev)
	return nil
}

type parkedJob struct {
	source  string
	payload []byte
}

type fakeJobs struct {
	cancelled []string
	parked    map[string]parkedJob
}

func newFakeJobs() *fakeJobs { return &fakeJobs{parked: map[string]parkedJob{}} }

func (f *fakeJobs) CancelScheduledJobInTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, jobID string) (bool, error) {
	f.cancelled = append(f.cancelled, jobID)
	return true, nil
}

func (f *fakeJobs) ParkScheduledJobInTx(_ context.Context, _ pgx.Tx, _ identity.AccountID, source, parked string, payload []byte) error {
	f.parked[parked] = parkedJob{source: source, payload: payload}
	return nil
}

type fakeFollowUps struct {
	rows     map[string]postgres.FollowUp // by follow_up_id
	markFail int                          // the next markFail MarkFollowUpsSent calls return errStore

	openChecks, answeredQueries int // calls to OpenFollowUpsExist and FollowUpsAnsweredBy

	jobs       *fakeJobs                    // where DismissFollowUpsOfDraft cancels jobs (optional)
	own        []string                     // FollowUpOwnAddresses
	sentCopies map[string]postgres.SentCopy // IngestedSentCopy, by Message-ID
	answered   map[string]bool              // FollowUpAnsweredInProjection, by follow_up_id
}

func newFakeFollowUps() *fakeFollowUps { return &fakeFollowUps{rows: map[string]postgres.FollowUp{}} }

func (f *fakeFollowUps) UpsertFollowUp(_ context.Context, _ pgx.Tx, row postgres.FollowUp) error {
	if existing, ok := f.rows[row.FollowUpID]; ok && existing.SentAt != nil && row.SentAt == nil {
		row.SentAt = existing.SentAt
	}
	f.rows[row.FollowUpID] = row
	return nil
}

func (f *fakeFollowUps) FollowUpByID(_ context.Context, _ identity.AccountID, id string) (postgres.FollowUp, error) {
	row, ok := f.rows[id]
	if !ok {
		return postgres.FollowUp{}, mail.ErrNotFound
	}
	return row, nil
}

func (f *fakeFollowUps) SetFollowUpJob(_ context.Context, _ pgx.Tx, _ identity.AccountID, id, jobID string, dueAt time.Time, alerts bool) error {
	row := f.rows[id]
	row.JobID, row.DueAt, row.Alerts = jobID, dueAt, alerts
	f.rows[id] = row
	return nil
}

func (f *fakeFollowUps) TransitionFollowUp(_ context.Context, _ pgx.Tx, _ identity.AccountID, id, to string, from ...string) (bool, error) {
	row, ok := f.rows[id]
	if !ok {
		return false, nil
	}
	for _, state := range from {
		if row.State == state {
			row.State = to
			f.rows[id] = row
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeFollowUps) MarkFollowUpsSent(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, draft mail.DraftID, sentAt time.Time) error {
	if f.markFail > 0 {
		f.markFail--
		return errStore
	}
	for id, row := range f.rows {
		if row.DraftID == draft && row.SentAt == nil {
			at := sentAt
			row.SentAt = &at
			f.rows[id] = row
		}
	}
	return nil
}

func (f *fakeFollowUps) PendingFollowUpJobs(_ context.Context, _ pgx.Tx, _ identity.AccountID, draft mail.DraftID) ([]string, error) {
	var jobs []string
	for _, row := range f.rows {
		if row.DraftID == draft && row.State == postgres.FollowUpPending {
			jobs = append(jobs, row.JobID)
		}
	}
	return jobs, nil
}

func (f *fakeFollowUps) DismissFollowUpsOfDraft(_ context.Context, _ pgx.Tx, _ identity.AccountID, draft mail.DraftID) (int, error) {
	dismissed := 0
	for id, row := range f.rows {
		if row.DraftID == draft && row.State == postgres.FollowUpPending && row.SentAt == nil {
			row.State = postgres.FollowUpDismissed
			f.rows[id] = row
			dismissed++
			if f.jobs != nil {
				f.jobs.cancelled = append(f.jobs.cancelled, row.JobID)
			}
		}
	}
	return dismissed, nil
}

func (f *fakeFollowUps) EarliestUnsentFollowUpDue(_ context.Context, _ pgx.Tx, _ identity.AccountID, draft mail.DraftID) (time.Time, bool, error) {
	var earliest time.Time
	found := false
	for _, row := range f.rows {
		if row.DraftID == draft && row.State == postgres.FollowUpPending && row.SentAt == nil && (!found || row.DueAt.Before(earliest)) {
			earliest, found = row.DueAt, true
		}
	}
	return earliest, found, nil
}

func (f *fakeFollowUps) IngestedSentCopy(_ context.Context, _ pgx.Tx, _ identity.AccountID, _ identity.LogicalMailboxID, rfc string) (postgres.SentCopy, bool, error) {
	sent, ok := f.sentCopies[rfc]
	return sent, ok, nil
}

func (f *fakeFollowUps) FollowUpAnsweredInProjection(_ context.Context, _ pgx.Tx, followUp postgres.FollowUp) (bool, error) {
	return followUp.SentAt != nil && f.answered[followUp.FollowUpID], nil
}

func (f *fakeFollowUps) FollowUpOwnAddresses(_ context.Context, _ pgx.Tx, _ identity.AccountID, _ identity.LogicalMailboxID) ([]string, error) {
	return f.own, nil
}

func (f *fakeFollowUps) AttachFollowUpThread(_ context.Context, _ pgx.Tx, _ identity.AccountID, logical identity.LogicalMailboxID, rfcMessageID, threadID, messageID string, receivedAt time.Time) error {
	for id, row := range f.rows {
		if row.LogicalMailbox == logical && row.RFCMessageID == rfcMessageID && row.ThreadID == "" && (row.State == postgres.FollowUpPending || row.State == postgres.FollowUpDue) {
			row.ThreadID, row.SentMessageID = threadID, messageID
			if row.SentAt == nil && !receivedAt.IsZero() {
				at := receivedAt
				row.SentAt = &at
			}
			f.rows[id] = row
		}
	}
	return nil
}

func (f *fakeFollowUps) FollowUpsAnsweredBy(_ context.Context, _ pgx.Tx, _ identity.AccountID, reply postgres.FollowUpReply) ([]postgres.FollowUp, error) {
	f.answeredQueries++
	var matches []postgres.FollowUp
	for _, row := range f.rows {
		if row.LogicalMailbox != reply.LogicalMailbox || (row.State != postgres.FollowUpPending && row.State != postgres.FollowUpDue) || row.RFCMessageID == reply.RFCMessageID {
			continue
		}
		referenced := false
		for _, reference := range reply.References {
			referenced = referenced || reference == row.RFCMessageID
		}
		if referenced || (row.ThreadID != "" && row.ThreadID == reply.ThreadID) {
			matches = append(matches, row)
		}
	}
	return matches, nil
}

func (f *fakeFollowUps) OpenFollowUpsExist(_ context.Context, _ pgx.Tx, _ identity.AccountID, logical identity.LogicalMailboxID) (bool, error) {
	f.openChecks++
	for _, row := range f.rows {
		if row.LogicalMailbox == logical && (row.State == postgres.FollowUpPending || row.State == postgres.FollowUpDue) {
			return true, nil
		}
	}
	return false, nil
}

func job(id, kind string, payload any, due time.Time) scheduler.Job {
	raw, err := json.Marshal(payload)
	if err != nil {
		panic(err)
	}
	return scheduler.Job{ID: id, AccountID: testAccount, Kind: kind, DueAt: due, Payload: raw, Attempts: 1, MailboxID: testMailbox}
}

func appendedDraft(id string) mail.Draft {
	return mail.Draft{
		ID: mail.DraftID(id), Revision: 4, Subject: "Plans", LogicalMailbox: testLogical,
		From:      []mail.Address{{Mailbox: "me@example.test"}},
		To:        []mail.Address{{DisplayName: "Ada Lovelace", Mailbox: "ada@example.test"}},
		BCC:       []mail.Address{{Mailbox: "hidden@example.test"}},
		SyncState: mail.DraftAppended, ProviderRef: &mail.DraftProviderReference{RawID: "7"},
		RFCMessageID: "<" + id + "@plainpost.local>", RFC5322: []byte("Message-ID: <" + id + "@plainpost.local>\r\n\r\nHi"),
	}
}
