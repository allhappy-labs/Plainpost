package ffi

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
)

// CR-4 through the ABI: a send request's approval decision as a core job. An approvedDelivery job sends the request
// through the fixture's SMTP and reports JobDone; Jobs reads its payload back; a denySend job denies another request;
// a decision for another account's request is wrong_account.
func TestDeliveryJobsThroughTheABI(t *testing.T) {
	clock := &testClock{now: time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)}
	jobsNow = clock.Now
	t.Cleanup(func() { jobsNow, jobsTestAnchors = time.Now, nil })

	w := newAccountWorld(t, nil)
	fixture := w.ok(w.call(`{"kind":"DebugStartIMAPFixture","username":"me@example.com","password":"pw","messageCount":1}`)).DebugIMAPFixtureStarted
	der, err := base64.StdEncoding.DecodeString(*fixture.CertificateDER)
	if err != nil {
		t.Fatal(err)
	}
	jobsTestAnchors = [][]byte{der}
	w.vault.secrets["acc_me/imapPassword"] = "pw"
	w.vault.secrets["acc_me/smtpPassword"] = "pw"
	w.ok(w.call(fmt.Sprintf(`{"kind":"RegisterAccount","accountID":"acc_me","email":"me@example.com","username":"me@example.com",`+
		`"servers":{"imap":{"host":%q,"port":%d,"security":"ssl"},"smtp":{"host":%q,"port":%d,"security":"startTLS"}},`+
		`"authKind":"password","secretRefs":{"imapPassword":{"accountID":"acc_me","kind":"imapPassword"},"smtpPassword":{"accountID":"acc_me","kind":"smtpPassword"}}}`,
		fixture.Host, fixture.Port, fixture.Host, *fixture.SMTPPort)))
	w.ok(w.submit(`{"kind":"ResetStore","force":true}`)) // a runner that trusts the fixture's roots
	w.ok(w.call(`{"kind":"AccountStoreWrite","ops":[{"kind":"CacheAccountSetup","accountID":"acc_me","directSource":true,
		"inbox":{"id":"mbx_acc_me_inbox","name":"INBOX","path":"INBOX","specialUse":"\\Inbox"}}]}`))

	request := func(draftID string) string {
		t.Helper()
		draft := fmt.Sprintf(`{"id":%q,"accountID":"acc_me","from":"me@example.com","to":["you@example.com"],"subject":"Approve","bodyPlain":"Hi","createdBy":"user","aiGenerated":false}`, draftID)
		w.ok(w.call(`{"kind":"SaveDraft","draft":` + draft + `,"expectedSourceGeneration":1}`))
		return w.ok(w.call(fmt.Sprintf(`{"kind":"RequestSend","draftID":%q,"actor":{"id":"user","kind":"user","requestSend":true}}`, draftID))).
			SendRequested.Request.ID
	}
	status := func(requestID string) string {
		t.Helper()
		rows := readOK(t, w.handle, fmt.Sprintf(`{"kind":"SendRequests","ids":[%q]}`, requestID)).SendRequestsResult.SendRequests
		if len(rows) != 1 {
			t.Fatalf("SendRequests = %+v", rows)
		}
		for _, s := range []string{"sent", "denied", "pending", "sending"} {
			if strings.Contains(rows[0].PayloadJSON, `"status":"`+s+`"`) {
				return s
			}
		}
		return rows[0].PayloadJSON
	}
	now := float64(clock.Now().Unix())

	approved := request("drf_approve")
	scheduled := *w.ok(w.call(fmt.Sprintf(`{"kind":"ScheduleJob","jobID":"job-approve","jobKind":"approvedDelivery","accountID":"acc_me",`+
		`"dueAt":%v,"approvedDelivery":{"requestID":%q,"actorID":"user","sentMailbox":"Sent"}}`, now, approved))).ScheduleJobResult
	if !scheduled.Created || scheduled.Job.ApprovedDelivery == nil || scheduled.Job.ApprovedDelivery.RequestID != approved ||
		scheduled.Job.ApprovedDelivery.SentMailbox == nil || *scheduled.Job.ApprovedDelivery.SentMailbox != "Sent" {
		t.Fatalf("ScheduleJob = %+v", scheduled)
	}
	done := w.events.waitFor(t, "JobDone", func(e api.EventEnvelope) bool { return e.Event.JobDone != nil }).Event.JobDone
	if done.JobID != "job-approve" || done.JobKind != api.CoreJobKindApprovedDelivery || done.AccountID != "acc_me" {
		t.Fatalf("JobDone = %+v", done)
	}
	if got := status(approved); got != "sent" {
		t.Fatalf("the approved request is %s", got)
	}
	jobs := readOK(t, w.handle, `{"kind":"Jobs","accountID":"acc_me"}`).JobsResult.Jobs
	if len(jobs) != 1 || jobs[0].State != api.CoreJobStateDone || jobs[0].ApprovedDelivery == nil {
		t.Fatalf("Jobs = %+v", jobs)
	}

	denied := request("drf_deny")
	w.ok(w.call(fmt.Sprintf(`{"kind":"ScheduleJob","jobID":"job-deny","jobKind":"denySend","accountID":"acc_me","dueAt":%v,`+
		`"denySend":{"requestID":%q,"actorID":"user"}}`, now, denied)))
	w.events.waitFor(t, "JobDone deny", func(e api.EventEnvelope) bool {
		return e.Event.JobDone != nil && e.Event.JobDone.JobID == "job-deny"
	})
	if got := status(denied); got != "denied" {
		t.Fatalf("the denied request is %s", got)
	}

	other := request("drf_other")
	response := w.call(fmt.Sprintf(`{"kind":"ScheduleJob","jobID":"job-other","jobKind":"denySend","accountID":"acc_else",`+
		`"dueAt":%v,"denySend":{"requestID":%q,"actorID":"user"}}`, now, other))
	if response.Ok || response.Error == nil || response.Error.Code != api.CoreErrorCodeWrongAccount {
		t.Fatalf("another account's request = %+v", response)
	}
}
