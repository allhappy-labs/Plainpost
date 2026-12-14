package scheduledmail

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/limit"
	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	protocolnotification "github.com/allhappy-labs/plainpost/services/protocol/notification"
)

var acceptedOutcome = provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}

type sendFixture struct {
	handler   *ScheduledSendHandler
	drafts    *fakeDrafts
	sends     *fakeSends
	runner    *fakeRunner
	events    *fakeEvents
	followUps *fakeFollowUps
	jobs      *fakeJobs
	cleanup   *fakeCleanup
}

func newSendFixture(drafts ...mail.Draft) sendFixture {
	store := &fakeDrafts{drafts: map[mail.DraftID]mail.Draft{}}
	for _, draft := range drafts {
		store.drafts[draft.ID] = draft
	}
	f := sendFixture{
		drafts: store, sends: &fakeSends{drafts: store, records: map[string]postgres.ScheduledSendRecord{}},
		runner: &fakeRunner{outcome: acceptedOutcome},
		events: &fakeEvents{}, followUps: newFakeFollowUps(), jobs: newFakeJobs(), cleanup: &fakeCleanup{},
	}
	f.followUps.jobs = f.jobs
	f.handler = &ScheduledSendHandler{
		Drafts: store, Sends: f.sends, Runner: f.runner, Cleanup: f.cleanup,
		Holds: &fakeHolds{holder: map[mail.DraftID]string{}}, FollowUps: f.followUps,
		Jobs: f.jobs, Tx: inlineTx{}, Events: f.events, Now: func() time.Time { return testNow },
	}
	return f
}

func (f sendFixture) run(t *testing.T, outcome scheduler.Outcome) error {
	t.Helper()
	return f.handler.Run(context.Background(), sendJob("drf_a"), outcome)
}

// fail is what the platform does after a permanent error: OnFailed in the failing transaction.
func (f sendFixture) fail(t *testing.T, err error) {
	t.Helper()
	if err := f.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), err.Error()); err != nil {
		t.Fatalf("OnFailed = %v", err)
	}
}

func sendJob(draftID string) scheduler.Job {
	return job("job-1", scheduler.KindScheduledSend, map[string]any{"draft_id": draftID, "to": []string{"Ada <ada@example.test>"}, "subject": "Plans"}, testNow)
}

func isRetryable(err error) bool {
	var retry *scheduler.RetryableError
	return errors.As(err, &retry)
}

func TestScheduledSendHandlerSendsTheLatestRevisionOnce(t *testing.T) {
	draft := appendedDraft("drf_a")
	draft.Revision = 9 // edited in place after it was scheduled: the run reads the latest
	draft.RFC5322 = []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi, edited")
	f := newSendFixture(draft)
	if err := f.run(t, scheduler.Outcome{}); err != nil {
		t.Fatalf("Run() = %v", err)
	}
	if len(f.runner.ops) != 1 {
		t.Fatalf("ops = %#v", f.runner.ops)
	}
	op := f.runner.ops[0]
	if op.Kind != provider.OperationSubmit || op.ID != "scheduled_send:job-1" || op.Submit.EnvelopeFrom != "me@example.test" ||
		len(op.Submit.Recipients) != 1 || op.Submit.Recipients[0] != "ada@example.test" || len(op.Submit.BCC) != 1 ||
		op.Submit.MessageID != "<drf_a@plainpost.local>" || string(op.Submit.Message) != string(draft.RFC5322) {
		t.Fatalf("submit = %#v", op.Submit)
	}
	if len(f.sends.begun) != 1 || f.sends.begun[0] != 9 {
		t.Fatalf("begun at revisions %v, want the latest (9)", f.sends.begun)
	}
	if f.drafts.drafts["drf_a"].SyncState != mail.DraftDeletePending || len(f.cleanup.drafts) != 1 {
		t.Fatalf("draft %s, cleanup %v", f.drafts.drafts["drf_a"].SyncState, f.cleanup.drafts)
	}
	ev := f.events.events
	if len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendSent || ev[0].Preview != "Sent to Ada" || ev[0].Subject != "Plans" ||
		ev[0].Sender != "Ada" || ev[0].MailboxID != testMailbox || ev[0].ThreadID == "" || ev[0].MessageID == "" {
		t.Fatalf("events = %#v", ev)
	}
	// A rerun after success (the lease expired before the job was marked done) sends nothing
	// and pushes nothing new.
	if err := f.run(t, scheduler.Outcome{}); err != nil || len(f.runner.ops) != 1 || len(f.events.events) != 1 {
		t.Fatalf("rerun: err=%v ops=%d events=%d", err, len(f.runner.ops), len(f.events.events))
	}
}

func TestScheduledSendHandlerNeverResendsAfterAnInterruptedSubmit(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	// An earlier run began the send and the Node stopped before the outcome was recorded.
	if _, err := f.sends.BeginScheduledSend(context.Background(), testAccountID(), "job-1", appendedDraft("drf_a"), testNow); err != nil {
		t.Fatal(err)
	}
	err := f.run(t, scheduler.Outcome{})
	if err == nil || err.Error() != uncertainReason || isRetryable(err) || len(f.runner.ops) != 0 {
		t.Fatalf("err=%v ops=%d", err, len(f.runner.ops))
	}
	if f.drafts.drafts["drf_a"].SyncState != mail.DraftSendUncertain || f.sends.records["job-1"].State != postgres.ScheduledSendUncertain {
		t.Fatalf("draft = %s, record = %s", f.drafts.drafts["drf_a"].SyncState, f.sends.records["job-1"].State)
	}
	f.fail(t, err)
	if ev := f.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendFailed || ev[0].Preview != uncertainPreview {
		t.Fatalf("events = %#v", ev)
	}
}

func TestScheduledSendHandlerNeverResendsWhenTheProviderAcceptedButTheJournalDidNotFinish(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.sends.finishErrs = []error{errStore} // the provider accepted; recording that failed
	err := f.run(t, scheduler.Outcome{})
	if !isRetryable(err) || len(f.runner.ops) != 1 || len(f.events.events) != 0 {
		t.Fatalf("first run: err=%v ops=%d events=%v", err, len(f.runner.ops), f.events.events)
	}
	if f.sends.records["job-1"].State != postgres.ScheduledSendSending || f.drafts.drafts["drf_a"].SyncState != mail.DraftSendPending {
		t.Fatalf("after the failed record: %s / %s", f.sends.records["job-1"].State, f.drafts.drafts["drf_a"].SyncState)
	}
	// The retry (or a rerun after the lease expired) must not submit again.
	err = f.run(t, scheduler.Outcome{})
	if err == nil || err.Error() != uncertainReason || isRetryable(err) || len(f.runner.ops) != 1 {
		t.Fatalf("rerun: err=%v ops=%d", err, len(f.runner.ops))
	}
	if f.drafts.drafts["drf_a"].SyncState != mail.DraftSendUncertain {
		t.Fatalf("draft = %s", f.drafts.drafts["drf_a"].SyncState)
	}
	f.fail(t, err)
	if ev := f.events.events; len(ev) != 1 || ev[0].Preview != uncertainPreview {
		t.Fatalf("the user is told it may have been sent: %#v", ev)
	}
}

func TestScheduledSendHandlerEndsQuietlyForADraftSentOrDeletedElsewhere(t *testing.T) {
	deletedAt := testNow.Add(-time.Hour)
	for name, mutate := range map[string]func(*mail.Draft){
		"sending from a device": func(d *mail.Draft) { d.SyncState = mail.DraftSendPending },
		"sent, uncertain":       func(d *mail.Draft) { d.SyncState = mail.DraftSendUncertain },
		"sent, cleaning up":     func(d *mail.Draft) { d.SyncState, d.DeletedAt = mail.DraftDeletePending, &deletedAt },
		"deleting":              func(d *mail.Draft) { d.SyncState = mail.DraftDeletePending },
		"deleted":               func(d *mail.Draft) { d.SyncState, d.DeletedAt = mail.DraftDeleted, &deletedAt },
	} {
		draft := appendedDraft("drf_a")
		mutate(&draft)
		f := newSendFixture(draft)
		if err := f.run(t, scheduler.Outcome{}); err != nil || len(f.runner.ops) != 0 || len(f.events.events) != 0 {
			t.Fatalf("%s: err=%v ops=%v events=%v", name, err, f.runner.ops, f.events.events)
		}
	}
	gone := newSendFixture()
	if err := gone.run(t, scheduler.Outcome{}); err != nil || len(gone.runner.ops) != 0 || len(gone.events.events) != 0 {
		t.Fatalf("no draft at all: err=%v ops=%v events=%v", err, gone.runner.ops, gone.events.events)
	}
}

func TestScheduledSendHandlerEndsQuietlyWhenTheDraftIsSentOrDeletedJustBeforeBegin(t *testing.T) {
	// The CARRY case: the Node still accepts a device's ordinary send or delete of a held
	// draft, so Begin can lose to one. That is terminal and quiet, never a "Not sent".
	for name, state := range map[string]mail.DraftSyncState{"sent": mail.DraftSendPending, "deleted": mail.DraftDeletePending} {
		f := newSendFixture(appendedDraft("drf_a"))
		f.followUps.rows["f1"] = postgres.FollowUp{FollowUpID: "f1", DraftID: "drf_a", JobID: "fjob-1", State: postgres.FollowUpPending}
		f.sends.beforeBegin = func() {
			draft := f.drafts.drafts["drf_a"]
			draft.Revision++
			draft.SyncState = state
			f.drafts.drafts["drf_a"] = draft
		}
		if err := f.run(t, scheduler.Outcome{}); err != nil || len(f.runner.ops) != 0 || len(f.events.events) != 0 || len(f.sends.records) != 0 {
			t.Fatalf("%s: err=%v ops=%v events=%v records=%v", name, err, f.runner.ops, f.events.events, f.sends.records)
		}
		if len(f.jobs.cancelled) != 1 || f.jobs.cancelled[0] != "fjob-1" {
			t.Fatalf("%s: follow-up jobs cancelled = %v", name, f.jobs.cancelled)
		}
	}
}

func TestScheduledSendHandlerSendsAnEditSavedJustBeforeBegin(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	edited := []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nHi, edited at the last moment")
	f.sends.beforeBegin = func() {
		draft := f.drafts.drafts["drf_a"]
		draft.Revision, draft.RFC5322 = 6, edited // a device's save (taken at +1, filed at +2)
		f.drafts.drafts["drf_a"] = draft
	}
	if err := f.run(t, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if len(f.runner.ops) != 1 || string(f.runner.ops[0].Submit.Message) != string(edited) || len(f.sends.begun) != 1 || f.sends.begun[0] != 6 {
		t.Fatalf("ops=%d begun=%v; the edit must be what is sent", len(f.runner.ops), f.sends.begun)
	}
	if len(f.events.events) != 1 || f.events.events[0].Kind != protocolnotification.KindScheduledSendSent {
		t.Fatalf("events = %#v", f.events.events)
	}
}

func TestScheduledSendHandlerSendsTheBeginRevisionWhenAnEditArrivesDuringTheSubmit(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	original := string(appendedDraft("drf_a").RFC5322)
	// A device's save based on the revision it read (4) arrives while the submit runs. The
	// draft is send_pending at 5, so the save's compare-and-set refuses it.
	f.runner.during = func() {
		current := f.drafts.drafts["drf_a"]
		if current.Revision == 4 && current.SyncState == mail.DraftAppended {
			t.Fatal("the draft was still editable during the submit")
		}
	}
	if err := f.run(t, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if string(f.runner.ops[0].Submit.Message) != original || f.drafts.drafts["drf_a"].SyncState != mail.DraftDeletePending {
		t.Fatalf("sent %q, draft %s", f.runner.ops[0].Submit.Message, f.drafts.drafts["drf_a"].SyncState)
	}
}

// A draft the Node is still filing (a large save's APPEND, its reconciliation, a
// replacement's old copy going) is waited for without spending attempts, up to
// maxFilingDeferral past the send's time; then, and for a draft that is not being filed
// at all, the ordinary retries apply.
func TestScheduledSendHandlerWaitsWhileTheDraftIsSaving(t *testing.T) {
	filingStates := []func(*mail.Draft){
		func(d *mail.Draft) { d.SyncState, d.ProviderRef = mail.DraftAppendPending, nil },
		func(d *mail.Draft) {
			d.SyncState, d.PreviousProviderRef = mail.DraftDeletePending, &mail.DraftProviderReference{RawID: "6"}
		},
		func(d *mail.Draft) { d.SyncState = mail.DraftReconciling },
	}
	notFiling := []func(*mail.Draft){
		func(d *mail.Draft) { d.SyncState = mail.DraftLocal },
		func(d *mail.Draft) { d.ProviderRef = nil },
	}
	for _, mutate := range filingStates {
		for _, late := range []time.Duration{0, maxFilingDeferral - time.Second, maxFilingDeferral} {
			draft := appendedDraft("drf_a")
			mutate(&draft)
			f := newSendFixture(draft)
			f.handler.Now = func() time.Time { return testNow.Add(late) }
			err := f.run(t, scheduler.Outcome{})
			var deferred *scheduler.DeferredError
			if wantDeferred := late < maxFilingDeferral; errors.As(err, &deferred) != wantDeferred || (wantDeferred && deferred.After != filingPoll) || (!wantDeferred && !isRetryable(err)) {
				t.Fatalf("%s %v late: err=%#v", draft.SyncState, late, err)
			}
			if err.Error() != savingReason || len(f.runner.ops) != 0 || len(f.sends.records) != 0 {
				t.Fatalf("%s: err=%v ops=%v", draft.SyncState, err, f.runner.ops)
			}
		}
	}
	for _, mutate := range notFiling {
		draft := appendedDraft("drf_a")
		mutate(&draft)
		f := newSendFixture(draft)
		err := f.run(t, scheduler.Outcome{})
		if !isRetryable(err) || err.Error() != savingReason || len(f.runner.ops) != 0 || len(f.sends.records) != 0 {
			t.Fatalf("%s: err=%v ops=%v", draft.SyncState, err, f.runner.ops)
		}
	}
}

func TestScheduledSendHandlerRetriesADraftThatKeepsChangingUnderIt(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.handler.Drafts = &bumpingDrafts{f.drafts}
	err := f.run(t, scheduler.Outcome{})
	if !isRetryable(err) || err.Error() != savingReason || len(f.runner.ops) != 0 {
		t.Fatalf("err=%v ops=%d", err, len(f.runner.ops))
	}
}

// bumpingDrafts returns each read at a revision a save has already replaced.
type bumpingDrafts struct{ *fakeDrafts }

func (b *bumpingDrafts) ReadDraft(ctx context.Context, account identity.AccountID, id mail.DraftID) (mail.Draft, error) {
	draft, err := b.fakeDrafts.ReadDraft(ctx, account, id)
	if err == nil {
		current := b.drafts[id]
		current.Revision++
		b.drafts[id] = current
	}
	return draft, err
}

func TestScheduledSendHandlerPushesLateOnceInsteadOfSent(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.handler.Now = func() time.Time { return testNow.Add(2 * time.Hour) } // the Node was down at the due time
	if err := f.run(t, scheduler.Outcome{LateBy: 2 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if len(f.events.events) != 1 || f.events.events[0].Kind != protocolnotification.KindScheduledSendLate || f.events.events[0].Preview != "Sent 2 h late to Ada" {
		t.Fatalf("events = %#v", f.events.events)
	}
}

func TestScheduledSendHandlerPushIsRetriedWhenItCouldNotBeRecorded(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.followUps.rows["f1"] = postgres.FollowUp{FollowUpID: "f1", DraftID: "drf_a", JobID: "fjob-1", State: postgres.FollowUpPending}
	f.events.fail = 1
	if err := f.run(t, scheduler.Outcome{}); !isRetryable(err) || len(f.events.events) != 0 {
		t.Fatalf("first run: err=%v events=%v", err, f.events.events)
	}
	if err := f.run(t, scheduler.Outcome{}); err != nil || len(f.runner.ops) != 1 || len(f.events.events) != 1 || f.events.events[0].Kind != protocolnotification.KindScheduledSendSent {
		t.Fatalf("rerun: err=%v ops=%d events=%#v", err, len(f.runner.ops), f.events.events)
	}
	if f.followUps.rows["f1"].SentAt == nil {
		t.Fatal("the follow-up clock starts on the rerun")
	}
}

func TestScheduledSendHandlerOutcomes(t *testing.T) {
	for _, test := range []struct {
		name    string
		outcome provider.OperationOutcome
		err     error
		ctxDone bool
		reason  string // the permanent error's text; "" = quiet retry
		draft   mail.DraftSyncState
	}{
		{name: "recipient refused", outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected, SentCopy: provider.SentCopyNotApplicable},
			reason: recipientReason, draft: mail.DraftAppended},
		{name: "provider refused", outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeProviderRejected, SentCopy: provider.SentCopyNotApplicable},
			reason: refusedReason, draft: mail.DraftAppended},
		{name: "conflicted", outcome: provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable},
			reason: genericReason, draft: mail.DraftAppended},
		{name: "uncertain", outcome: uncertainOutcome, reason: uncertainReason, draft: mail.DraftSendUncertain},
		{name: "an answer that proves nothing", outcome: provider.OperationOutcome{State: provider.OutcomeApplied}, reason: uncertainReason, draft: mail.DraftSendUncertain},
		{name: "sign-in failed", err: provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil),
			reason: signInReason, draft: mail.DraftAppended},
		{name: "ambiguous transport error", err: provider.NewError(provider.TagUnavailable, provider.RetryReconcileFirst, 0, nil),
			reason: uncertainReason, draft: mail.DraftSendUncertain},
		// The lane reports ErrMailboxUnavailable exactly when the submit never started, so any
		// other error means the submit started and may have reached the provider.
		{name: "an error after the submit started", err: errors.New("connection reset"), reason: uncertainReason, draft: mail.DraftSendUncertain},
		{name: "the lane never started (runtime stopping)", err: fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, errors.New("sync runtime client API is unavailable")), draft: mail.DraftAppended},
		{name: "the lane never started (wait for it ended)", err: fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, context.DeadlineExceeded), ctxDone: true, draft: mail.DraftAppended},
		{name: "safe error after the run's time ran out", err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil), ctxDone: true,
			reason: uncertainReason, draft: mail.DraftSendUncertain},
		{name: "outage before start", err: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil), draft: mail.DraftAppended},
		{name: "no mailbox lane", err: ingest.ErrMailboxUnavailable, draft: mail.DraftAppended},
	} {
		f := newSendFixture(appendedDraft("drf_a"))
		f.runner.outcome, f.runner.err = test.outcome, test.err
		ctx, cancel := context.WithCancel(context.Background())
		if test.ctxDone {
			f.runner.during = cancel
		}
		err := f.handler.Run(ctx, sendJob("drf_a"), scheduler.Outcome{})
		cancel()
		if test.reason == "" {
			if !isRetryable(err) || err.Error() != unreachableReason || len(f.sends.aborted) != 1 {
				t.Fatalf("%s: err=%v aborted=%v", test.name, err, f.sends.aborted)
			}
		} else if err == nil || isRetryable(err) || err.Error() != test.reason {
			t.Fatalf("%s: err = %v; want permanent %q", test.name, err, test.reason)
		}
		if len(f.events.events) != 0 {
			t.Fatalf("%s: failures push from OnFailed, not Run: %#v", test.name, f.events.events)
		}
		if f.drafts.drafts["drf_a"].SyncState != test.draft {
			t.Fatalf("%s: draft = %s, want %s", test.name, f.drafts.drafts["drf_a"].SyncState, test.draft)
		}
		if test.reason != "" {
			f.fail(t, err)
			if ev := f.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendFailed || ev[0].Preview != failurePreview(test.reason) {
				t.Fatalf("%s: push = %#v", test.name, ev)
			}
		}
	}
}

func TestScheduledSendHandlerFailsOnARunThatCannotBegin(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.sends.beginErr = errStore
	if err := f.run(t, scheduler.Outcome{}); !isRetryable(err) || len(f.runner.ops) != 0 {
		t.Fatalf("err=%v ops=%d", err, len(f.runner.ops))
	}
	g := newSendFixture(appendedDraft("drf_a"))
	g.sends.recordErr = errStore
	if err := g.run(t, scheduler.Outcome{}); !isRetryable(err) || len(g.runner.ops) != 0 {
		t.Fatalf("journal unreadable: err=%v ops=%d", err, len(g.runner.ops))
	}
	noRecipients := appendedDraft("drf_a")
	noRecipients.To = nil
	h := newSendFixture(noRecipients)
	if err := h.run(t, scheduler.Outcome{}); err == nil || isRetryable(err) || err.Error() != noRecipientsReason || len(h.runner.ops) != 0 {
		t.Fatalf("no recipients: err=%v", err)
	}
	otherMailbox := appendedDraft("drf_a")
	otherMailbox.LogicalMailbox[0] = 2
	k := newSendFixture(otherMailbox)
	if err := k.run(t, scheduler.Outcome{}); err == nil || isRetryable(err) || len(k.runner.ops) != 0 {
		t.Fatalf("a draft of another mailbox: err=%v", err)
	}
}

func TestScheduledSendHandlerOnFailedPushesTheReason(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	if err := f.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), recipientReason); err != nil {
		t.Fatal(err)
	}
	ev := f.events.events
	if len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendFailed || ev[0].Preview != "Not sent: A recipient's address was refused." || ev[0].Subject != "Plans" || ev[0].Sender != "Ada" {
		t.Fatalf("events = %#v", ev)
	}
	// A draft gone by then still gets a push with the payload's display data.
	g := newSendFixture()
	if err := g.handler.OnFailed(context.Background(), nil, sendJob("drf_gone"), savingReason); err != nil || len(g.events.events) != 1 || g.events.events[0].Subject != "Plans" || g.events.events[0].Sender != "Ada" {
		t.Fatalf("gone: %v %#v", err, g.events.events)
	}
	// Internal text (the scheduler's own, a database error) never reaches the user.
	h := newSendFixture(appendedDraft("drf_a"))
	if err := h.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), "lease expired after the last attempt"); err != nil || len(h.events.events) != 1 || h.events.events[0].Preview != "Not sent: "+genericReason {
		t.Fatalf("internal reason: %v %#v", err, h.events.events)
	}
}

func TestScheduledSendHandlerOnFailedPushesAHeldSendAsNotSent(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	if err := f.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), HeldSendReason); err != nil {
		t.Fatal(err)
	}
	ev := f.events.events
	if len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendFailed || ev[0].Preview != "Not sent: Plainpost Sync was paused." {
		t.Fatalf("events = %#v", ev)
	}
}

func TestScheduledSendHandlerOnFailedTellsTheTruthTheJournalRecords(t *testing.T) {
	// The Node stopped after the provider accepted and the journal recorded it, on the last
	// attempt: the job fails with "lease expired", but the message went.
	f := newSendFixture(appendedDraft("drf_a"))
	f.events.fail = 1
	if err := f.run(t, scheduler.Outcome{}); !isRetryable(err) {
		t.Fatalf("Run = %v", err)
	}
	if err := f.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), "lease expired after the last attempt"); err != nil {
		t.Fatal(err)
	}
	if ev := f.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendSent || ev[0].Preview != "Sent to Ada" {
		t.Fatalf("a sent message must not push \"Not sent\": %#v", ev)
	}

	// It stopped mid-submit: the row is settled as possibly sent, and the push says so.
	g := newSendFixture(appendedDraft("drf_a"))
	if _, err := g.sends.BeginScheduledSend(context.Background(), testAccountID(), "job-1", appendedDraft("drf_a"), testNow); err != nil {
		t.Fatal(err)
	}
	if err := g.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), "lease expired after the last attempt"); err != nil {
		t.Fatal(err)
	}
	if ev := g.events.events; len(ev) != 1 || ev[0].Preview != uncertainPreview || g.drafts.drafts["drf_a"].SyncState != mail.DraftSendUncertain {
		t.Fatalf("mid-submit: %#v, draft %s", ev, g.drafts.drafts["drf_a"].SyncState)
	}

	// The draft was deleted or sent another way before anything began: no false "Not sent".
	sent := appendedDraft("drf_a")
	sent.SyncState = mail.DraftSendPending
	h := newSendFixture(sent)
	if err := h.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), savingReason); err != nil || len(h.events.events) != 0 {
		t.Fatalf("sent elsewhere: %v %#v", err, h.events.events)
	}

	// Without the journal the push could be wrong: the failure is kept for another try.
	k := newSendFixture(appendedDraft("drf_a"))
	k.sends.recordErr = errStore
	if err := k.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), savingReason); err == nil || len(k.events.events) != 0 {
		t.Fatalf("journal unreadable: %v %#v", err, k.events.events)
	}
}

func TestScheduledSendHandlerMarksFollowUpsSentAndCancelsThemWhenTheDraftIsGone(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.followUps.rows["f1"] = postgres.FollowUp{FollowUpID: "f1", DraftID: "drf_a", JobID: "fjob-1", State: postgres.FollowUpPending}
	if err := f.run(t, scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if f.followUps.rows["f1"].SentAt == nil {
		t.Fatal("a sent scheduled message starts its follow-up clock")
	}
	g := newSendFixture()
	g.followUps.rows["f2"] = postgres.FollowUp{FollowUpID: "f2", DraftID: "drf_gone", JobID: "fjob-2", State: postgres.FollowUpPending}
	if err := g.handler.Run(context.Background(), sendJob("drf_gone"), scheduler.Outcome{}); err != nil || len(g.events.events) != 0 {
		t.Fatalf("deleted draft: err=%v events=%v", err, g.events.events)
	}
	if len(g.jobs.cancelled) != 1 || g.jobs.cancelled[0] != "fjob-2" {
		t.Fatalf("follow-up jobs cancelled = %v", g.jobs.cancelled)
	}
}

func TestScheduledSendHandlerOnScheduledRefusesWhatTheNodeCantHonor(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	future := sendJob("drf_a")
	future.DueAt = testNow.Add(time.Hour)
	if err := f.handler.OnScheduled(context.Background(), nil, future); err != nil {
		t.Fatalf("OnScheduled(future) = %v", err)
	}
	past := sendJob("drf_a")
	past.DueAt = testNow.Add(-time.Minute)
	missing := sendJob("drf_missing")
	missing.DueAt = testNow.Add(time.Hour)
	otherMailbox := sendJob("drf_a")
	otherMailbox.DueAt, otherMailbox.MailboxID = testNow.Add(time.Hour), identity2()
	badPayload := future
	badPayload.Payload = []byte(`{"draft_id":""}`)
	for name, j := range map[string]scheduler.Job{"past": past, "missing": missing, "other mailbox": otherMailbox, "bad payload": badPayload} {
		if err := f.handler.OnScheduled(context.Background(), nil, j); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	f.handler.Holds = &fakeHolds{holder: map[mail.DraftID]string{"drf_a": "job-0"}}
	if err := f.handler.OnScheduled(context.Background(), nil, future); err == nil {
		t.Fatal("a second hold was accepted")
	}
	if err := f.handler.OnUpdated(context.Background(), nil, future); err == nil {
		t.Fatal("an update moving the job onto a draft another job holds was accepted")
	}
	f.handler.Holds = &fakeHolds{holder: map[mail.DraftID]string{"drf_a": "job-1"}}
	retrying := sendJob("drf_a")
	retrying.DueAt = testNow.Add(-time.Hour) // past due, waiting to retry
	if err := f.handler.OnUpdated(context.Background(), nil, retrying); err != nil {
		t.Fatalf("an update of the job's own hold = %v", err)
	}
}

func TestScheduledSendHandlerCancelCancelsItsPendingFollowUps(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.followUps.rows["f1"] = postgres.FollowUp{FollowUpID: "f1", DraftID: "drf_a", JobID: "fjob-1", State: postgres.FollowUpPending}
	f.followUps.rows["f2"] = postgres.FollowUp{FollowUpID: "f2", DraftID: "drf_a", JobID: "fjob-2", State: postgres.FollowUpDue}
	if err := f.handler.OnCancelled(context.Background(), nil, sendJob("drf_a")); err != nil {
		t.Fatal(err)
	}
	if len(f.jobs.cancelled) != 1 || f.jobs.cancelled[0] != "fjob-1" {
		t.Fatalf("cancelled = %v", f.jobs.cancelled)
	}
}

// identity2 is another mailbox's encoded ID.
func identity2() string {
	var raw [32]byte
	raw[0] = 2
	return identityEncode(raw)
}

func TestScheduledSendHandlerSendsOnceAfterALaneThatNeverStarted(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.runner.errs = []error{fmt.Errorf("%w: %w", ingest.ErrMailboxUnavailable, errors.New("sync runtime client API is unavailable"))}
	err := f.run(t, scheduler.Outcome{})
	if !isRetryable(err) || err.Error() != unreachableReason || len(f.runner.ops) != 0 || len(f.events.events) != 0 {
		t.Fatalf("first run: err=%v ops=%d events=%v", err, len(f.runner.ops), f.events.events)
	}
	if f.drafts.drafts["drf_a"].SyncState != mail.DraftAppended || len(f.sends.records) != 0 {
		t.Fatalf("the draft is handed back: %s, records %v", f.drafts.drafts["drf_a"].SyncState, f.sends.records)
	}
	if err := f.run(t, scheduler.Outcome{}); err != nil {
		t.Fatalf("the retry = %v", err)
	}
	if len(f.runner.ops) != 1 || len(f.events.events) != 1 || f.events.events[0].Preview != "Sent to Ada" {
		t.Fatalf("ops=%d events=%#v", len(f.runner.ops), f.events.events)
	}
}

func TestScheduledSendHandlerRetriesHandingTheDraftBackInPlace(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.runner.err = ingest.ErrMailboxUnavailable
	f.sends.abortErrs = []error{errStore}
	if err := f.run(t, scheduler.Outcome{}); !isRetryable(err) || err.Error() != unreachableReason || len(f.sends.aborted) != 1 {
		t.Fatalf("err=%v aborted=%v", err, f.sends.aborted)
	}
	g := newSendFixture(appendedDraft("drf_a"))
	g.runner.err = ingest.ErrMailboxUnavailable
	g.sends.abortErrs = []error{errStore, errStore, errStore}
	if err := g.run(t, scheduler.Outcome{}); !isRetryable(err) || errors.Is(err, ingest.ErrMailboxUnavailable) || g.sends.records["job-1"].State != postgres.ScheduledSendSending {
		t.Fatalf("abort never worked: err=%v records=%v", err, g.sends.records)
	}
}

func TestScheduledSendHandlerLatenessComesFromWhenTheSendBegan(t *testing.T) {
	// Sent on time, but the push could not be recorded; the retry runs 3 h later.
	f := newSendFixture(appendedDraft("drf_a"))
	f.events.fail = 1
	if err := f.run(t, scheduler.Outcome{}); !isRetryable(err) {
		t.Fatalf("first run = %v", err)
	}
	f.handler.Now = func() time.Time { return testNow.Add(3 * time.Hour) }
	if err := f.run(t, scheduler.Outcome{LateBy: 3 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if ev := f.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendSent || ev[0].Preview != "Sent to Ada" {
		t.Fatalf("an on-time send pushes as on time: %#v", ev)
	}
	// Begun 2 h late, and failed on the last attempt before the push: OnFailed says late.
	g := newSendFixture(appendedDraft("drf_a"))
	g.handler.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
	g.events.fail = 1
	if err := g.run(t, scheduler.Outcome{}); !isRetryable(err) {
		t.Fatalf("Run = %v", err)
	}
	g.handler.Now = func() time.Time { return testNow.Add(5 * time.Hour) }
	if err := g.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), "lease expired after the last attempt"); err != nil {
		t.Fatal(err)
	}
	if ev := g.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendLate || ev[0].Preview != "Sent 2 h late to Ada" {
		t.Fatalf("OnFailed's sent push = %#v", ev)
	}
}

func TestScheduledSendHandlerOnFailedRetriesWhenTheFollowUpClockCannotStart(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.events.fail = 1
	if err := f.run(t, scheduler.Outcome{}); !isRetryable(err) {
		t.Fatalf("Run = %v", err)
	}
	f.followUps.markFail = 1
	if err := f.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), "lease expired after the last attempt"); err == nil || len(f.events.events) != 0 {
		t.Fatalf("OnFailed = %v, events %#v; the fail must roll back", err, f.events.events)
	}
}

func TestScheduledSendHandlerRerunKeepsTheRefusalReason(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.runner.outcome = provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected, SentCopy: provider.SentCopyNotApplicable}
	if err := f.run(t, scheduler.Outcome{}); err == nil || err.Error() != recipientReason {
		t.Fatalf("Run = %v", err)
	}
	// The job's fail was not recorded and its lease expired: the rerun reports the same refusal.
	if err := f.run(t, scheduler.Outcome{}); err == nil || err.Error() != recipientReason || len(f.runner.ops) != 1 {
		t.Fatalf("rerun = %v, ops %d", err, len(f.runner.ops))
	}
	if err := f.handler.OnFailed(context.Background(), nil, sendJob("drf_a"), "lease expired after the last attempt"); err != nil {
		t.Fatal(err)
	}
	if ev := f.events.events; len(ev) != 1 || ev[0].Preview != "Not sent: "+recipientReason {
		t.Fatalf("push = %#v", ev)
	}
}

// A send time at or after a reminder waiting for it is refused: the reminder would come due
// before the message went out. The reminder is not moved.
func TestScheduledSendHandlerRefusesASendTimeAtOrAfterItsReminder(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	reminderDue := testNow.Add(2 * time.Hour)
	f.followUps.rows["f1"] = postgres.FollowUp{FollowUpID: "f1", LogicalMailbox: testLogical, DraftID: "drf_a", State: postgres.FollowUpPending, DueAt: reminderDue, JobID: "fjob-1"}
	for _, due := range []time.Time{reminderDue, reminderDue.Add(time.Minute)} {
		j := job("job-1", scheduler.KindScheduledSend, map[string]any{"draft_id": "drf_a"}, due)
		if err := f.handler.OnUpdated(context.Background(), nil, j); err == nil || err.Error() != beforeReminderReason {
			t.Fatalf("update to %v: err = %v", due, err)
		}
		if err := f.handler.OnScheduled(context.Background(), nil, j); err == nil || err.Error() != beforeReminderReason {
			t.Fatalf("schedule at %v: err = %v", due, err)
		}
	}
	earlier := job("job-1", scheduler.KindScheduledSend, map[string]any{"draft_id": "drf_a"}, reminderDue.Add(-time.Minute))
	if err := f.handler.OnUpdated(context.Background(), nil, earlier); err != nil {
		t.Fatalf("a time before the reminder: %v", err)
	}
	if !f.followUps.rows["f1"].DueAt.Equal(reminderDue) {
		t.Fatal("the reminder moved")
	}
}

// A definite "Not sent" ends the reminders waiting for the send, so rescheduling the draft
// is not held to their times; a send that may have gone keeps them for its Sent copy.
func TestScheduledSendHandlerDefiniteFailureEndsItsWaitingReminders(t *testing.T) {
	for name, tc := range map[string]struct {
		outcome provider.OperationOutcome
		err     error
		keep    bool
	}{
		"refused":       {outcome: provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodeRecipientRejected, SentCopy: provider.SentCopyNotApplicable}},
		"may have gone": {outcome: acceptedOutcome, err: errors.New("connection reset after DATA"), keep: true},
	} {
		f := newSendFixture(appendedDraft("drf_a"))
		f.followUps.rows["f1"] = postgres.FollowUp{FollowUpID: "f1", LogicalMailbox: testLogical, DraftID: "drf_a", State: postgres.FollowUpPending, DueAt: testNow.Add(time.Hour), JobID: "fjob-1"}
		f.runner.outcome, f.runner.err = tc.outcome, tc.err
		err := f.run(t, scheduler.Outcome{})
		if err == nil || isRetryable(err) {
			t.Fatalf("%s: Run = %v, want a permanent failure", name, err)
		}
		f.fail(t, err)
		if kept := f.followUps.rows["f1"].State == postgres.FollowUpPending; kept != tc.keep {
			t.Fatalf("%s: reminder %s, cancelled jobs %v", name, f.followUps.rows["f1"].State, f.jobs.cancelled)
		}
		if !tc.keep && (len(f.jobs.cancelled) != 1 || f.jobs.cancelled[0] != "fjob-1") {
			t.Fatalf("%s: cancelled = %v", name, f.jobs.cancelled)
		}
	}
}

func undoSendJob(draftID string) scheduler.Job {
	return job("job-1", scheduler.KindScheduledSend, map[string]any{"draft_id": draftID, "to": []string{"Ada <ada@example.test>"}, "subject": "Plans", "undo_send": true}, testNow)
}

// An ordinary Send handed to the Node for its Undo window: the person just tapped Send, so a
// "sent" push would only repeat it. A late send and a failure still push (the app may be
// closed by then).
func TestScheduledSendHandlerUndoSendPushesOnlyLateAndFailed(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	if err := f.handler.Run(context.Background(), undoSendJob("drf_a"), scheduler.Outcome{}); err != nil {
		t.Fatal(err)
	}
	if len(f.runner.ops) != 1 || len(f.events.events) != 0 {
		t.Fatalf("sent on time: ops=%d events=%#v", len(f.runner.ops), f.events.events)
	}
	if len(f.cleanup.drafts) != 1 {
		t.Fatalf("the Drafts copy goes as for any sent message: %#v", f.cleanup.drafts)
	}
	// The journal recorded it sent; a later OnFailed (the lease ran out after) tells the
	// truth, which for an on-time Undo Send is no push at all.
	if err := f.handler.OnFailed(context.Background(), nil, undoSendJob("drf_a"), "lease expired after the last attempt"); err != nil {
		t.Fatal(err)
	}
	if len(f.events.events) != 0 {
		t.Fatalf("recorded sent: events = %#v", f.events.events)
	}

	late := newSendFixture(appendedDraft("drf_a"))
	late.handler.Now = func() time.Time { return testNow.Add(2 * time.Hour) }
	if err := late.handler.Run(context.Background(), undoSendJob("drf_a"), scheduler.Outcome{LateBy: 2 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	if ev := late.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendLate {
		t.Fatalf("late: events = %#v", ev)
	}

	failed := newSendFixture(appendedDraft("drf_a"))
	if err := failed.handler.OnFailed(context.Background(), nil, undoSendJob("drf_a"), recipientReason); err != nil {
		t.Fatal(err)
	}
	if ev := failed.events.events; len(ev) != 1 || ev[0].Kind != protocolnotification.KindScheduledSendFailed {
		t.Fatalf("failed: events = %#v", ev)
	}
}

// A scheduled send of the largest draft has time to wait out a large Drafts filing on its
// lane and then submit under the provider's own windows, Sent copy included.
func TestScheduledSendRunLimitCoversALargeSubmission(t *testing.T) {
	need := provider.AppendCallWindow(provider.MaxMessageBytes) + provider.SubmitCallWindow(provider.MaxMessageBytes)
	if limit := (&ScheduledSendHandler{}).RunLimit(); limit < need {
		t.Fatalf("run limit %v < %v", limit, need)
	}
}

func pinnedSendJob(draftID, revision string) scheduler.Job {
	return job("job-1", scheduler.KindScheduledSend, map[string]any{"draft_id": draftID, "to": []string{"Ada <ada@example.test>"}, "subject": "Plans", "draft_revision": revision}, testNow)
}

// A revision alone is no content pin (the Node moves revisions by itself); a malformed one
// is still refused, and the changed reason reaches the push.
func TestScheduledSendHandlerRevisionAloneIsNoPin(t *testing.T) {
	draft := appendedDraft("drf_a")
	draft.Revision = 9
	f := newSendFixture(draft)
	bad := pinnedSendJob("drf_a", "04")
	bad.DueAt = testNow.Add(time.Hour)
	if err := f.handler.OnScheduled(context.Background(), nil, bad); err == nil {
		t.Fatal("a malformed pin was accepted")
	}
	if err := f.handler.Run(context.Background(), pinnedSendJob("drf_a", "4"), scheduler.Outcome{}); err != nil || len(f.runner.ops) != 1 {
		t.Fatalf("Run(revision only) = %v, ops %d", err, len(f.runner.ops))
	}
	if userReason(changedReason) != changedReason {
		t.Fatal("the changed reason must reach the push")
	}
}

func contentPinnedSendJob(draftID, revision string, content []byte) scheduler.Job {
	digest := mail.Digest(content)
	return job("job-1", scheduler.KindScheduledSend, map[string]any{"draft_id": draftID, "to": []string{"Ada <ada@example.test>"}, "subject": "Plans", "draft_revision": revision, "draft_digest": base64.RawURLEncoding.EncodeToString(digest[:])}, testNow)
}

// A save that replaced a draft already in Drafts finalizes at expected+2 still removing the
// old copy, and the Node's own cleanup moves it to expected+3 (a scheduled send's abort, or
// a restart's recovery, moves it further). None of that is another device's edit: a job
// pinned to the content its device saved still sends it. Another device's content is still
// refused, and a save not yet on the row is waited for, not refused.
func TestScheduledSendHandlerPinsContentNotTheNodesOwnRevisionBumps(t *testing.T) {
	draft := appendedDraft("drf_a")
	draft.Revision = 7 // saved at expected 4: 5 filing, 6 old copy removing, 7 cleaned up
	f := newSendFixture(draft)
	scheduled := contentPinnedSendJob("drf_a", "6", draft.RFC5322)
	scheduled.DueAt = testNow.Add(time.Hour)
	if err := f.handler.OnScheduled(context.Background(), nil, scheduled); err != nil {
		t.Fatalf("OnScheduled(same content after the Node's cleanup) = %v", err)
	}
	if err := f.handler.Run(context.Background(), contentPinnedSendJob("drf_a", "6", draft.RFC5322), scheduler.Outcome{}); err != nil || len(f.runner.ops) != 1 {
		t.Fatalf("Run(same content after the Node's cleanup) = %v, ops %d; want sent", err, len(f.runner.ops))
	}

	other := newSendFixture(draft)
	elsewhere := contentPinnedSendJob("drf_a", "6", []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nMine"))
	elsewhere.DueAt = testNow.Add(time.Hour)
	if err := other.handler.OnScheduled(context.Background(), nil, elsewhere); err == nil || err.Error() != changedReason {
		t.Fatalf("OnScheduled(another device's content) = %v, want %q", err, changedReason)
	}
	if err := other.handler.Run(context.Background(), contentPinnedSendJob("drf_a", "6", []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nMine")), scheduler.Outcome{}); err == nil || err.Error() != changedReason || len(other.runner.ops) != 0 {
		t.Fatalf("Run(another device's content) = %v, ops %d; want %q and nothing sent", err, len(other.runner.ops), changedReason)
	}

	// This device's save (expected 7) is recorded but not on the row yet.
	waiting := newSendFixture(draft)
	mine := []byte("Message-ID: <drf_a@plainpost.local>\r\n\r\nMine")
	ahead := contentPinnedSendJob("drf_a", "9", mine)
	ahead.DueAt = testNow.Add(time.Hour)
	if err := waiting.handler.OnScheduled(context.Background(), nil, ahead); err != nil {
		t.Fatalf("OnScheduled(its save still to land) = %v", err)
	}
	err := waiting.handler.Run(context.Background(), contentPinnedSendJob("drf_a", "9", mine), scheduler.Outcome{})
	var deferred *scheduler.DeferredError
	if !errors.As(err, &deferred) || len(waiting.runner.ops) != 0 {
		t.Fatalf("Run(its save still to land) = %v, ops %d; want deferred, nothing sent", err, len(waiting.runner.ops))
	}

	bad := contentPinnedSendJob("drf_a", "6", draft.RFC5322)
	bad.Payload = json.RawMessage(`{"draft_id":"drf_a","to":[],"subject":"","draft_digest":"not-a-digest"}`)
	bad.DueAt = testNow.Add(time.Hour)
	if err := f.handler.OnScheduled(context.Background(), nil, bad); err == nil {
		t.Fatal("a malformed content pin was accepted")
	}
}

func TestScheduledSendOverTheRecipientLimitFails(t *testing.T) {
	over := appendedDraft("drf_a")
	for index := 0; index < 101; index++ {
		over.BCC = append(over.BCC, mail.Address{Mailbox: fmt.Sprintf("bcc%d@example.test", index)})
	}
	f := newSendFixture(over)
	f.handler.RecipientLimit = limit.Fixed(100)
	if err := f.run(t, scheduler.Outcome{}); err == nil || isRetryable(err) || err.Error() != "This message has more than 100 recipients." || len(f.runner.ops) != 0 {
		t.Fatalf("over the limit: err=%v ops=%d", err, len(f.runner.ops))
	}
	over.BCC = over.BCC[:99]
	g := newSendFixture(over)
	g.handler.RecipientLimit = limit.Fixed(100)
	if err := g.run(t, scheduler.Outcome{}); err != nil || len(g.runner.ops) != 1 {
		t.Fatalf("within the limit: err=%v ops=%d", err, len(g.runner.ops))
	}
}

func TestScheduledSendHandlerHandsBackASendAPauseStoppedAtBegin(t *testing.T) {
	f := newSendFixture(appendedDraft("drf_a"))
	f.sends.beginErr = postgres.ErrScheduledSendHeld
	err := f.run(t, scheduler.Outcome{})
	var deferred *scheduler.DeferredError
	if !errors.As(err, &deferred) || len(f.runner.ops) != 0 {
		t.Fatalf("Run = %v, ops %d", err, len(f.runner.ops))
	}
}
