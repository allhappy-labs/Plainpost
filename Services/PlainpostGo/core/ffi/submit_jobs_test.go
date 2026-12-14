package ffi

import (
	"encoding/base64"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// P6-j through the ABI: an Undo Send job scheduled while the iPhone app runs, the app suspended (the jobs loop
// stops), the device off for hours, then a RunFor window: the window's jobs pass sends it, late, through the fixture's
// SMTP (JobLate), and a second job whose account moved to a Node fails (JobFailed sourceChanged) with its draft kept.
// The runner's clock is the test's.

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestUndoSendJobThroughTheABI(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
	jobsNow = clock.Now
	t.Cleanup(func() { jobsNow, jobsTestAnchors = time.Now, nil })

	w := newAccountWorld(t, nil)
	fixture := w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"pw","messageCount":1}`)).DebugIMAPFixtureStarted
	der, err := base64.StdEncoding.DecodeString(*fixture.CertificateDER)
	if err != nil {
		t.Fatal(err)
	}
	jobsTestAnchors = [][]byte{der} // read by the next runner: ResetStore below makes one
	w.vault.set("acc_me/imapPassword", "pw")
	w.vault.set("acc_me/smtpPassword", "pw")
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		fixture.Host, fixture.Port, fixture.Host, *fixture.SMTPPort)))
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`)) // a runner that trusts the fixture's roots
	w.ok(w.call(`{"kind":"AccountStoreWrite","ops":[{"kind":"CacheAccountSetup","accountID":"acc_me","directSource":true,
		"inbox":{"id":"mbx_acc_me_inbox","name":"INBOX","path":"INBOX","specialUse":"\\Inbox"}}]}`))

	saveDraft := func(id string) string {
		t.Helper()
		draft := fmt.Sprintf(`{"id":%q,"accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Undo","bodyPlain":"Hi","createdBy":"user","aiGenerated":false}`, id)
		return w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `,"expectedSourceGeneration":1}`)).DraftSaved.ContentHash
	}
	schedule := func(jobID, draftID, hash string) api.ScheduleJobResult {
		t.Helper()
		due := float64(clock.Now().Add(10 * time.Second).Unix())
		return *w.ok(w.call(fmt.Sprintf(`{"kind":"ScheduleJob","jobID":%q,"jobKind":"undoSend","accountID":"acc_me","dueAt":%v,`+
			`"expectedSourceGeneration":1,"undoSend":{"draftID":%q,"expectedHash":%q}}`, jobID, due, draftID, hash))).ScheduleJobResult
	}
	hash := saveDraft("drf_undo")
	scheduled := schedule("job-undo", "drf_undo", hash)
	if !scheduled.Created || scheduled.Job.State != api.CoreJobStateScheduled || scheduled.Job.UndoSend == nil || scheduled.Job.UndoSend.ExpectedHash != hash {
		t.Fatalf("ScheduleJob = %+v", scheduled)
	}
	if again := *w.ok(w.call(fmt.Sprintf(`{"kind":"ScheduleJob","jobID":"job-undo","jobKind":"undoSend","accountID":"acc_me","dueAt":%v,`+
		`"expectedSourceGeneration":1,"undoSend":{"draftID":"drf_undo","expectedHash":%q}}`, scheduled.Job.DueAt, hash))).ScheduleJobResult; again.Created {
		t.Fatal("a replayed ScheduleJob created a second job")
	}

	// The app suspends (the loops stop), the device is off for five hours, then a background window runs.
	Lifecycle(w.handle, LifecycleSuspending)
	clock.advance(5 * time.Hour)
	w.ok(w.submit(`{"kind":"RunFor","deadlineMs":20000}`))
	late := w.events.waitFor(t, "JobLate", func(e api.EventEnvelope) bool { return e.Event.JobLate != nil }).Event.JobLate
	if late.JobID != "job-undo" || late.JobKind != api.CoreJobKindUndoSend || late.AccountID != "acc_me" ||
		late.LateSeconds != int64((5*time.Hour-10*time.Second)/time.Second) {
		t.Fatalf("JobLate = %+v", late)
	}
	jobs := readOK(t, w.handle, `{"kind":"Jobs","accountID":"acc_me"}`).JobsResult.Jobs
	if len(jobs) != 1 || jobs[0].State != api.CoreJobStateDone || jobs[0].Attempts != 1 || jobs[0].ClaimedAt == nil {
		t.Fatalf("Jobs = %+v", jobs)
	}
	if drafts := readOK(t, w.handle, `{"kind":"Drafts","ids":["drf_undo"]}`).DraftsResult.Drafts; len(drafts) != 0 {
		t.Fatal("the sent draft stayed")
	}
	if cancelled := w.ok(w.call(`{"kind":"CancelJob","jobID":"job-undo"}`)).CancelJobResult; cancelled.Cancelled ||
		cancelled.State == nil || *cancelled.State != api.CoreJobStateDone {
		t.Fatalf("CancelJob after the send = %+v", cancelled)
	}

	// Back in the foreground: a job whose account moves to its Node during the window fails, its draft kept.
	Lifecycle(w.handle, LifecycleForeground)
	moved := saveDraft("drf_moved")
	schedule("job-moved", "drf_moved", moved)
	w.ok(w.call(`{"kind":"JournalIntent","ops":[{"kind":"ReplaceMailSource","expectedGeneration":1,"deliveryJobsUnresolved":false,
		"jobsUnresolved":false,"deletionPending":false,"source":{"accountID":"acc_me","kind":"node_backed","mode":"node",
		"nodeID":"6f1c2a8e-4b7d-4c1e-9a3f-2d5e8b9c0a1f","logicalMailboxID":"AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA",
		"providerIdentity":"imap:me@example.com","generation":2}}]}`))
	clock.advance(10 * time.Second)
	Lifecycle(w.handle, LifecycleSuspending)
	w.ok(w.submit(`{"kind":"RunFor","deadlineMs":20000}`))
	failed := w.events.waitFor(t, "JobFailed", func(e api.EventEnvelope) bool { return e.Event.JobFailed != nil }).Event.JobFailed
	if failed.JobID != "job-moved" || failed.Failure != api.CoreJobFailureSourceChanged {
		t.Fatalf("JobFailed = %+v", failed)
	}
	if drafts := readOK(t, w.handle, `{"kind":"Drafts","ids":["drf_moved"]}`).DraftsResult.Drafts; len(drafts) != 1 {
		t.Fatal("the failed job lost its draft")
	}
}
