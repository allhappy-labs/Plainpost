package ffi

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// CR-7 through the ABI on a core whose config declares deviceJobs (the Mac): a Direct account's Send Later and
// follow-up are routed to this device's job runner (directSendLater holding the stored draft's hash, fenced by the
// account's source generation; directFollowUp with its payload), read back by Jobs, ScheduledMail and
// FeatureAvailability, moved and cancelled through the routed requests. The routing table itself is router-v1's.
func TestRoutedSendLaterOnTheMacThroughTheABI(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
	jobsNow = clock.Now
	t.Cleanup(func() { jobsNow = time.Now })

	w := newAccountWorld(t, map[string]any{"deviceJobs": []string{"sendLater", "followUp", "laterKind"}})
	w.ok(w.call(`{"kind":"AccountStoreWrite","ops":[{"kind":"CacheAccountSetup","accountID":"acc_me","directSource":true,
		"inbox":{"id":"mbx_acc_me_inbox","name":"INBOX","path":"INBOX","specialUse":"\\Inbox"}}]}`))
	draft := `{"id":"drf_later","accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Later","bodyPlain":"Hi","createdBy":"user","aiGenerated":false}`
	hash := w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `,"expectedSourceGeneration":1}`)).DraftSaved.ContentHash

	due := clock.Now().Add(time.Hour).Unix()
	sent := w.ok(w.submit(fmt.Sprintf(`{"kind":"ScheduleMail","accountID":"acc_me","scheduleKind":"sendLater","jobID":"sl-1","dueAt":%d,`+
		`"target":{"send":{"draftID":"drf_later"}}}`, due))).ScheduleMailResult
	if sent.Outcome != api.MailScheduleOutcomeApplied || sent.Route == nil || *sent.Route != api.MailScheduleRouteDevice || sent.Job == nil ||
		sent.Job.JobKind != api.CoreJobKindDirectSendLater || sent.Job.UndoSend == nil || sent.Job.UndoSend.ExpectedHash != hash ||
		sent.Job.ExpectedSourceGeneration == nil || *sent.Job.ExpectedSourceGeneration != 1 || sent.Created == nil || !*sent.Created {
		t.Fatalf("ScheduleMail sendLater = %+v", sent)
	}
	reminder := w.ok(w.submit(fmt.Sprintf(`{"kind":"ScheduleMail","accountID":"acc_me","scheduleKind":"followUp","jobID":"fu-1","dueAt":%d,`+
		`"target":{"followUp":{"draftID":"drf_later","alerts":true,"to":["you@example.com"],"subject":"Later","from":"me@example.com"}}}`, due+3600))).ScheduleMailResult
	if reminder.Outcome != api.MailScheduleOutcomeApplied || reminder.Job == nil || reminder.Job.JobKind != api.CoreJobKindDirectFollowUp ||
		reminder.Job.FollowUp == nil || !reminder.Job.FollowUp.Alerts || reminder.Job.FollowUp.From == nil || *reminder.Job.FollowUp.From != "me@example.com" {
		t.Fatalf("ScheduleMail followUp = %+v", reminder)
	}

	listed := w.ok(w.submit(`{"kind":"ScheduledMail","accountID":"acc_me","scheduleKind":"sendLater"}`)).ScheduledMailResult
	if listed.Outcome != api.MailScheduleOutcomeApplied || len(listed.Jobs) != 1 || listed.Jobs[0].JobID != "sl-1" || listed.Jobs[0].Target.Send == nil ||
		listed.Jobs[0].Target.Send.DraftID != "drf_later" || listed.Jobs[0].Target.Send.ExpectedHash == nil || *listed.Jobs[0].Target.Send.ExpectedHash != hash {
		t.Fatalf("ScheduledMail = %+v", listed)
	}
	jobs := readOK(t, w.handle, `{"kind":"Jobs","accountID":"acc_me"}`).JobsResult.Jobs
	if len(jobs) != 2 || jobs[0].JobKind != api.CoreJobKindDirectSendLater || jobs[1].JobKind != api.CoreJobKindDirectFollowUp {
		t.Fatalf("Jobs = %+v", jobs)
	}
	availability := readOK(t, w.handle, `{"kind":"FeatureAvailability","accountIDs":["acc_me"],"features":["sendLater","followUp"]}`).FeatureAvailabilityResult
	for _, answer := range availability.Answers {
		if answer.State != api.FeatureStateAvailableOnDevice {
			t.Fatalf("FeatureAvailability = %+v", availability)
		}
	}

	// The send can't move past its reminder; it can move before it.
	late := w.ok(w.submit(fmt.Sprintf(`{"kind":"UpdateScheduledMail","accountID":"acc_me","scheduleKind":"sendLater","jobID":"sl-1","dueAt":%d}`, due+7200))).ScheduleMailResult
	if late.Outcome != api.MailScheduleOutcomeRefused || late.Message == nil || *late.Message != "Pick a send time before its reminder." {
		t.Fatalf("UpdateScheduledMail past the reminder = %+v", late)
	}
	moved := w.ok(w.submit(fmt.Sprintf(`{"kind":"UpdateScheduledMail","accountID":"acc_me","scheduleKind":"sendLater","jobID":"sl-1","dueAt":%d}`, due+60))).ScheduleMailResult
	if moved.Outcome != api.MailScheduleOutcomeApplied || moved.Job == nil || int64(moved.Job.DueAt) != due+60 || moved.Created != nil {
		t.Fatalf("UpdateScheduledMail = %+v", moved)
	}
	cancelled := w.ok(w.submit(`{"kind":"CancelScheduledMail","accountID":"acc_me","scheduleKind":"followUp","jobID":"fu-1"}`)).ScheduleMailResult
	if cancelled.Outcome != api.MailScheduleOutcomeApplied {
		t.Fatalf("CancelScheduledMail = %+v", cancelled)
	}
	// Another account can't cancel this account's job: no such job of its own, nothing cancelled.
	w.ok(w.submit(`{"kind":"CancelScheduledMail","accountID":"acc_other","scheduleKind":"sendLater","jobID":"sl-1"}`))
	if jobs := readOK(t, w.handle, `{"kind":"Jobs","accountID":"acc_me","states":["scheduled"]}`).JobsResult.Jobs; len(jobs) != 1 || jobs[0].JobID != "sl-1" {
		t.Fatalf("Jobs after the cancels = %+v", jobs)
	}
}

// #96 through the ABI on the Mac: an edit in place of a device Send Later's draft (SaveDraft's sendLaterJobID) keeps
// the job and moves its pin, also while it waits to retry (#106), and Change Time moves a send waiting to retry
// (#110); once a claim took it the edit is refused with the copy. A device follow-up's listing
// says whether its message went out and, once it came due, that it is parked (due), and Remind Again un-parks it.
func TestDeviceSendLaterEditAndFollowUpListingThroughTheABI(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
	jobsNow = clock.Now
	t.Cleanup(func() { jobsNow = time.Now })

	w := newAccountWorld(t, map[string]any{"deviceJobs": []string{"sendLater", "followUp"}})
	w.ok(w.call(`{"kind":"AccountStoreWrite","ops":[{"kind":"CacheAccountSetup","accountID":"acc_me","directSource":true,
		"inbox":{"id":"mbx_acc_me_inbox","name":"INBOX","path":"INBOX","specialUse":"\\Inbox"}}]}`))
	draft := func(body string) string {
		return `{"id":"drf_later","accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Later","bodyPlain":"` +
			body + `","createdBy":"user","aiGenerated":false}`
	}
	w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft("Hi") + `,"expectedSourceGeneration":1}`))
	due := clock.Now().Add(time.Hour).Unix()
	w.ok(w.submit(fmt.Sprintf(`{"kind":"ScheduleMail","accountID":"acc_me","scheduleKind":"sendLater","jobID":"sl-1","dueAt":%d,`+
		`"target":{"send":{"draftID":"drf_later"}}}`, due)))

	edited := w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft("Hi, edited") + `,"expectedSourceGeneration":1,"sendLaterJobID":"sl-1"}`)).DraftSaved
	listed := w.ok(w.submit(`{"kind":"ScheduledMail","accountID":"acc_me","scheduleKind":"sendLater"}`)).ScheduledMailResult
	if len(listed.Jobs) != 1 || listed.Jobs[0].JobID != "sl-1" || int64(listed.Jobs[0].DueAt) != due || listed.Jobs[0].Target.Send.ExpectedHash == nil ||
		*listed.Jobs[0].Target.Send.ExpectedHash != edited.ContentHash {
		t.Fatalf("after the edit ScheduledMail = %+v, want sl-1 at %d pinned to %s", listed, due, edited.ContentHash)
	}
	// Another job ID, or none of this draft's: refused, nothing written.
	other := w.call(`{"kind":"SaveDraft","draft":` + draft("Other") + `,"sendLaterJobID":"nope"}`)
	if other.Error == nil || other.Error.Code != api.CoreErrorCodeMailRefused || other.Error.Message != "This message is no longer scheduled." {
		t.Fatalf("an edit naming no held send = %+v", other)
	}
	c := lookup(w.handle)
	// A switch moved the account on (the job's fence): the send is no longer this draft's here.
	if err := c.sync.store.ExecForTest(c.ctx, `UPDATE account_mail_sources SET generation = generation + 1 WHERE account_id = 'acc_me'`); err != nil {
		t.Fatal(err)
	}
	moved := w.call(`{"kind":"SaveDraft","draft":` + draft("Moved") + `,"sendLaterJobID":"sl-1"}`)
	if moved.Error == nil || moved.Error.Code != api.CoreErrorCodeMailRefused || moved.Error.Message != "This message is no longer scheduled." {
		t.Fatalf("an edit after the source moved = %+v", moved)
	}
	if err := c.sync.store.ExecForTest(c.ctx, `UPDATE account_mail_sources SET generation = generation - 1 WHERE account_id = 'acc_me'`); err != nil {
		t.Fatal(err)
	}
	// #106: its first attempt failed before the server took it (the claim's reservation left) and it waits to retry:
	// listed scheduled, and an edit is saved as for an unclaimed one, its retry time and attempts kept.
	retryAt := clock.Now().Add(2 * time.Hour)
	if err := c.sync.store.ExecForTest(c.ctx, `UPDATE core_jobs SET attempts = 1, run_at = ?, claimed_at = ? WHERE id = 'sl-1'`,
		float64(retryAt.Unix()), float64(clock.Now().Unix())); err != nil {
		t.Fatal(err)
	}
	if err := c.sync.store.ExecForTest(c.ctx, `INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at, source_generation)
        VALUES ('drf_later', ?, 'acc_me', 'reserved', ?, ?, 1)`, edited.ContentHash, float64(clock.Now().Unix()), float64(clock.Now().Unix())); err != nil {
		t.Fatal(err)
	}
	if listed := w.ok(w.submit(`{"kind":"ScheduledMail","accountID":"acc_me","scheduleKind":"sendLater"}`)).ScheduledMailResult; len(listed.Jobs) != 1 ||
		listed.Jobs[0].State != "scheduled" {
		t.Fatalf("a send waiting to retry is listed %+v, want scheduled", listed)
	}
	retried := w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft("Hi, edited again") + `,"expectedSourceGeneration":1,"sendLaterJobID":"sl-1"}`)).DraftSaved
	job, _, err := c.sync.store.LoadJob(c.ctx, "sl-1")
	if err != nil || job.State != sqlite.JobScheduled || job.Attempts != 1 || !job.RunAt.Equal(time.Unix(retryAt.Unix(), 0)) ||
		!strings.Contains(string(job.Payload), retried.ContentHash) {
		t.Fatalf("after editing a send waiting to retry: job %+v %v, want it pinned to %s with its retry kept", job, err, retried.ContentHash)
	}
	if state, err := c.sync.store.SendIntentState(c.ctx, "drf_later", edited.ContentHash); err != nil || state != "" {
		t.Fatalf("the failed attempt's reservation = %q %v after the edit, want none", state, err)
	}
	// #110: Change Time on it while it waits to retry: applied, the new time replacing its backoff (due and run time),
	// its attempt count kept. Once its content may have gone out (an intent past reserved) Change Time is rejected.
	newDue := clock.Now().Add(5 * time.Hour).Unix()
	update := fmt.Sprintf(`{"kind":"UpdateScheduledMail","accountID":"acc_me","scheduleKind":"sendLater","jobID":"sl-1","dueAt":%d}`, newDue)
	if movedRetry := w.ok(w.submit(update)).ScheduleMailResult; movedRetry.Outcome != api.MailScheduleOutcomeApplied || movedRetry.Job == nil ||
		int64(movedRetry.Job.DueAt) != newDue {
		t.Fatalf("Change Time on a send waiting to retry = %+v, want applied at %d", movedRetry, newDue)
	}
	if job, _, err := c.sync.store.LoadJob(c.ctx, "sl-1"); err != nil || job.State != sqlite.JobScheduled || job.Attempts != 1 ||
		job.DueAt.Unix() != newDue || job.RunAt.Unix() != newDue {
		t.Fatalf("after Change Time on a send waiting to retry: job %+v %v, want due and run time %d, attempts 1", job, err, newDue)
	}
	if err := c.sync.store.ExecForTest(c.ctx, `INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at, source_generation)
        VALUES ('drf_later', ?, 'acc_me', 'uncertain', ?, ?, 1)`, retried.ContentHash, float64(clock.Now().Unix()), float64(clock.Now().Unix())); err != nil {
		t.Fatal(err)
	}
	later := fmt.Sprintf(`{"kind":"UpdateScheduledMail","accountID":"acc_me","scheduleKind":"sendLater","jobID":"sl-1","dueAt":%d}`, newDue+600)
	if maybeSent := w.ok(w.submit(later)).ScheduleMailResult; maybeSent.Outcome != api.MailScheduleOutcomeRejected {
		t.Fatalf("Change Time on a send that may have gone out = %+v, want rejected", maybeSent)
	}
	if job, _, err := c.sync.store.LoadJob(c.ctx, "sl-1"); err != nil || job.DueAt.Unix() != newDue {
		t.Fatalf("a rejected Change Time moved the job: %+v %v", job, err)
	}
	if err := c.sync.store.ExecForTest(c.ctx, `UPDATE core_jobs SET state = 'running', attempts = 2 WHERE id = 'sl-1'`); err != nil {
		t.Fatal(err)
	}
	claimed := w.call(`{"kind":"SaveDraft","draft":` + draft("Too late") + `,"sendLaterJobID":"sl-1"}`)
	if claimed.Error == nil || claimed.Error.Code != api.CoreErrorCodeMailRefused || claimed.Error.Message != "This message is already sending, so it can't be changed." {
		t.Fatalf("an edit of a claimed send = %+v", claimed)
	}

	// A follow-up on a message that went out: listed sent; parked once due; Remind Again makes it pending.
	if err := c.sync.store.ExecForTest(c.ctx, `INSERT INTO direct_send_intents (draft_id, content_hash, account_id, state, created_at, updated_at)
        VALUES ('drf_sent', 'h', 'acc_me', 'sent', ?, ?)`, float64(clock.Now().Unix()-60), float64(clock.Now().Unix()-60)); err != nil {
		t.Fatal(err)
	}
	w.ok(w.submit(fmt.Sprintf(`{"kind":"ScheduleMail","accountID":"acc_me","scheduleKind":"followUp","jobID":"fu-1","dueAt":%d,`+
		`"target":{"followUp":{"draftID":"drf_sent","alerts":true,"to":["you@example.com"],"subject":"Sent","from":"me@example.com"}}}`, due)))
	followUps := func() []api.ScheduledMailJob {
		return w.ok(w.submit(`{"kind":"ScheduledMail","accountID":"acc_me","scheduleKind":"followUp"}`)).ScheduledMailResult.Jobs
	}
	if jobs := followUps(); len(jobs) != 1 || jobs[0].Target.FollowUp.Sent == nil || !*jobs[0].Target.FollowUp.Sent || jobs[0].Target.FollowUp.Due != nil {
		t.Fatalf("pending follow-up = %+v", jobs)
	}
	if err := c.sync.store.ExecForTest(c.ctx, `UPDATE core_jobs SET payload_json = json_set(payload_json, '$.due', json('true')), run_at = ? WHERE id = 'fu-1'`,
		float64(time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC).Unix())); err != nil {
		t.Fatal(err)
	}
	if jobs := followUps(); len(jobs) != 1 || jobs[0].Target.FollowUp.Due == nil || !*jobs[0].Target.FollowUp.Due || int64(jobs[0].DueAt) != due {
		t.Fatalf("parked follow-up = %+v", jobs)
	}
	var parked *api.CoreJob
	for _, job := range readOK(t, w.handle, `{"kind":"Jobs","accountID":"acc_me","states":["scheduled"]}`).JobsResult.Jobs {
		if job.JobID == "fu-1" {
			parked = &job
		}
	}
	if parked == nil || parked.FollowUp == nil || parked.FollowUp.Due == nil || !*parked.FollowUp.Due {
		t.Fatalf("Jobs' parked follow-up = %+v", parked)
	}
	again := w.ok(w.submit(fmt.Sprintf(`{"kind":"UpdateScheduledMail","accountID":"acc_me","scheduleKind":"followUp","jobID":"fu-1","dueAt":%d}`, due+86400))).ScheduleMailResult
	if again.Outcome != api.MailScheduleOutcomeApplied || again.Job == nil || again.Job.FollowUp.Due != nil {
		t.Fatalf("Remind Again = %+v", again)
	}
}
