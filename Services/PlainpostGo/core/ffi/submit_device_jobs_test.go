package ffi

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// CR-11 through the ABI on the Mac's writer (Config.deviceJobs declares both kinds): a routed Send Later whose
// process dies right after its claim (the job running and its send intent reserved, the core gone) sends once when a
// new core opens the same data directory, and never again on a later open; a routed follow-up of that message ends
// with JobDue reply, no alert, when SyncNow brings the reply in. The SMTP and IMAP fixture outlives both cores.
func TestRoutedSendLaterSendsOnceAcrossAKillAndAReplyEndsItsFollowUp(t *testing.T) {
	// The fixture stamps a delivery with the wall clock: the jobs' clock starts before it.
	clock := &testClock{now: time.Now().UTC().Add(-time.Hour).Truncate(time.Second)}
	jobsNow = clock.Now
	server, err := providertest.Serve(providertest.Options{User: "me@example.com", Password: "pw",
		Mailboxes: providertest.SpikeMailboxes(1), Condstore: true},
		providertest.ServeConfig{IMAPAddress: "127.0.0.1:0", SMTPAddress: "127.0.0.1:0"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = server.Close() })
	jobsTestAnchors = [][]byte{server.CertificateDER()} // read by each core's runner at Open
	t.Cleanup(func() { jobsNow, jobsTestAnchors = time.Now, nil })

	dir := t.TempDir()
	config := map[string]any{"dataDir": dir, "deviceJobs": []string{"sendLater", "followUp"}}
	// The Mac's service: its host, and the vault with the account's passwords, are there from Open, when the runner
	// first passes (a core opened without a host would ask before it could answer).
	open := func() *accountWorld {
		full := map[string]any{"debugHooks": true, "allowTestAnchors": true}
		for key, value := range config {
			full[key] = value
		}
		events := newRecorder()
		t.Cleanup(events.joinHost)
		vault := &vaultHost{secrets: map[string]string{"acc_me/imapPassword": "pw", "acc_me/smtpPassword": "pw"}}
		ready := make(chan struct{})
		events.onHost = func(request []byte, token uint64) { <-ready; vault.answer(request, token) }
		handle, _ := openCore(t, full, events.host())
		vault.handle = handle
		close(ready)
		return &accountWorld{t: t, handle: handle, events: events, vault: vault}
	}

	imap, smtp := server.Endpoints()
	register := func(w *accountWorld) {
		t.Helper()
		w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
			`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}},`+
			`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
			imap.Host, imap.Port, smtp.Host, smtp.Port)))
	}
	w := open()
	register(w)
	w.ok(w.call(`{"kind":"AccountStoreWrite","ops":[{"kind":"CacheAccountSetup","accountID":"acc_me","directSource":true,
		"inbox":{"id":"mbx_acc_me_inbox","name":"INBOX","path":"INBOX","specialUse":"\\Inbox"}}]}`))
	draft := `{"id":"drf_later","accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Later","bodyPlain":"Hi","createdBy":"user","aiGenerated":false}`
	w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `,"expectedSourceGeneration":1}`))
	due := clock.Now().Add(time.Minute)
	sent := w.ok(w.submit(fmt.Sprintf(`{"kind":"ScheduleMail","accountID":"acc_me","scheduleKind":"sendLater","jobID":"sl-kill","dueAt":%d,`+
		`"target":{"send":{"draftID":"drf_later"}}}`, due.Unix()))).ScheduleMailResult
	if sent.Outcome != api.MailScheduleOutcomeApplied || sent.Job == nil || sent.Job.JobKind != api.CoreJobKindDirectSendLater {
		t.Fatalf("ScheduleMail sendLater = %+v", sent)
	}
	reminder := w.ok(w.submit(fmt.Sprintf(`{"kind":"ScheduleMail","accountID":"acc_me","scheduleKind":"followUp","jobID":"fu-kill","dueAt":%d,`+
		`"target":{"followUp":{"draftID":"drf_later","alerts":true,"to":["you@example.com"],"subject":"Later","from":"me@example.com"}}}`,
		due.Add(72*time.Hour).Unix()))).ScheduleMailResult
	if reminder.Outcome != api.MailScheduleOutcomeApplied || reminder.Job == nil || reminder.Job.JobKind != api.CoreJobKindDirectFollowUp {
		t.Fatalf("ScheduleMail followUp = %+v", reminder)
	}
	Close(w.handle)

	// The killed process: its claim committed (running, the intent reserved), nothing sent.
	clock.advance(time.Minute)
	func() {
		db, err := sqlite.Open(context.Background(), dir, store.Writer)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if claim, err := db.ClaimUndoSend(context.Background(), "sl-kill", clock.Now()); err != nil || !claim.Claimed {
			t.Fatalf("claim = %+v, %v", claim, err)
		}
	}()
	if got := len(server.Submissions()); got != 0 {
		t.Fatalf("%d submissions before the restart", got)
	}

	// The restart (KeepAlive, or the next login): the writer loads its accounts from its store at Open (CR-3), so the
	// interrupted claim runs again at once, with no host registration, and sends the message once. (A send due before
	// its account is served waits for it, unclaimed: core/engine/jobs, Config.AccountReady, CR-11.)
	clock.advance(30 * time.Second)
	w = open()
	sendLater := func() api.CoreJob {
		t.Helper()
		for _, job := range readOK(t, w.handle, `{"kind":"Jobs","accountID":"acc_me"}`).JobsResult.Jobs {
			if job.JobID == "sl-kill" {
				return job
			}
		}
		t.Fatal("no Send Later job")
		return api.CoreJob{}
	}
	waitUntil(t, "the Send Later done", func() bool { s := sendLater().State; return s == api.CoreJobStateDone || s == api.CoreJobStateFailed })
	if job := sendLater(); job.State != api.CoreJobStateDone || job.Attempts != 2 {
		t.Fatalf("Send Later after the restart = %s, %d attempts (%v)", job.State, job.Attempts, deref(job.FailureMessage))
	}
	if got := len(server.Submissions()); got != 1 {
		t.Fatalf("%d submissions after the restart, want 1", got)
	}
	if drafts := readOK(t, w.handle, `{"kind":"Drafts","ids":["drf_later"]}`).DraftsResult.Drafts; len(drafts) != 0 {
		t.Fatal("the sent draft stayed")
	}

	// A reply to the sent message comes in with a sync: the follow-up ends, no alert.
	reply := "Message-ID: <reply-kill@example.com>\r\nFrom: You <you@example.com>\r\nTo: me@example.com\r\nSubject: Re: Later\r\n" +
		"Date: Mon, 1 Jan 2035 10:00:00 +0000\r\nIn-Reply-To: " + sqlite.SentRFCMessageID("drf_later") + "\r\nReferences: " +
		sqlite.SentRFCMessageID("drf_later") + "\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nSure.\r\n"
	server.Deliver("INBOX", []byte(reply))
	w.ok(w.submit(`{"kind":"SyncNow","accountID":"acc_me"}`))
	ended := w.events.waitFor(t, "JobDue for the follow-up", func(e api.EventEnvelope) bool {
		return e.Event.JobDue != nil && e.Event.JobDue.JobID == "fu-kill"
	}).Event.JobDue
	if ended.End != api.CoreJobDueEndReply || ended.Notify || ended.JobKind != api.CoreJobKindDirectFollowUp {
		t.Fatalf("JobDue = %+v, want reply without an alert", ended)
	}
	Close(w.handle)

	// A later open sends nothing more.
	clock.advance(time.Hour)
	w = open()
	register(w)
	w.ok(w.submit(`{"kind":"RunFor","deadlineMs":5000}`))
	if got := len(server.Submissions()); got != 1 {
		t.Fatalf("%d submissions after a second restart, want 1", got)
	}
}
