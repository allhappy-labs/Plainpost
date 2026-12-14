package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// waitHostedState waits for status to show the tenant's lifecycle.
func waitHostedState(t *testing.T, d *conformanceDevice, want tenant.Lifecycle) {
	t.Helper()
	waitForTenant(t, 30*time.Second, "status "+string(want), func() bool {
		status := decoded(t, clientapi.DecodeStatusResultV1, d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil))
		return status.Hosted != nil && status.Hosted.State == want
	})
}

// A paused hosted tenant, multi mode only: single mode has no lifecycle. They
// share one node because each changes only its own jobs and messages.
func TestConformancePausedTenant(t *testing.T) {
	node := newMultiConformanceNode(t).(*multiConformanceNode)
	d := node.Device(t)

	t.Run("TestConformancePausedTenantServesReadsAndExport", func(t *testing.T) {
		node.SetLifecycle(t, "pause")
		t.Cleanup(func() { node.SetLifecycle(t, "resume") })
		waitHostedState(t, d, tenant.Paused)
		if len(d.snapshot(t, d.logical)) == 0 {
			t.Fatal("a paused tenant's mail list is empty")
		}
		message := d.message(t, "Conformance snooze")
		if response := d.do(t, http.MethodGet, "/v1/messages/"+message.ID, nil); response.Status >= 500 {
			t.Fatalf("read = %d %s", response.Status, response.Body)
		}
		d.expect(t, http.StatusOK, http.MethodPost, "/v1/search", encoded(t, clientapi.EncodeSearchRequestV2, clientapi.SearchRequest{Limit: 5, Query: "conformance", LogicalMailboxIDs: []identity.LogicalMailboxID{}}))
		d.expect(t, http.StatusOK, http.MethodGet, "/v1/account/data-export", nil)
		_ = d.jobs(t, "scheduled_send")
	})

	t.Run("TestConformancePausedTenantStillCancelsAJob", func(t *testing.T) {
		draft := conformanceUnique("paused-cancel")
		d.saveDraft(t, draft, "Paused cancel")
		jobID := d.scheduleHeldSend(t, draft, "Paused cancel")
		node.SetLifecycle(t, "pause")
		t.Cleanup(func() { node.SetLifecycle(t, "resume") })
		waitHostedState(t, d, tenant.Paused)
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "cancel_scheduled_job", JobID: jobID}); state != "applied" {
			t.Fatalf("cancel = %s", state)
		}
		if job, found := d.job(t, "scheduled_send", jobID); found && job.State != "cancelled" {
			t.Fatalf("job = %+v", job)
		}
	})

	t.Run("TestConformanceResumedTenantShowsTheHeldSendFailed", func(t *testing.T) {
		const subject = "Held across a pause"
		draft := conformanceUnique("paused-held")
		d.saveDraft(t, draft, subject)
		due := time.Now().Add(6 * time.Second)
		raw, err := json.Marshal(map[string]any{"draft_id": draft, "to": []string{"Grace"}, "subject": subject})
		if err != nil {
			t.Fatal(err)
		}
		jobID := conformanceUnique("paused-held-job")
		if state := d.mutate(t, clientapi.OperationVariant{Kind: "schedule_job", JobID: jobID, JobKind: "scheduled_send", DueAt: due.UTC().Truncate(time.Second).Format(time.RFC3339), JobPayload: raw}); state != "applied" {
			t.Fatalf("schedule = %s", state)
		}
		node.SetLifecycle(t, "pause")
		waitHostedState(t, d, tenant.Paused)
		// Pausing twice converges.
		node.SetLifecycle(t, "pause")
		time.Sleep(time.Until(due) + 4*time.Second)
		if job, found := d.job(t, "scheduled_send", jobID); !found || job.State != "scheduled" {
			t.Fatalf("while paused = %+v, %t", job, found)
		}
		if fakeHas(d.server, "Sent", "Subject: "+subject) {
			t.Fatal("sent during the pause")
		}
		node.SetLifecycle(t, "resume")
		node.SetLifecycle(t, "resume")
		job, found := d.job(t, "scheduled_send", jobID)
		if !found || job.State != "failed" || job.LastError != postgres.HeldSendReason {
			t.Fatalf("after resume = %+v, %t", job, found)
		}
		// The lifecycle worker owes its push and clears the mark.
		pollFor(t, 45*time.Second, time.Second, "the held send's notice settled", func() bool {
			var pending bool
			err := node.owner.QueryRow(context.Background(), "SELECT failure_notice_pending FROM node_scheduled_jobs WHERE tenant_id=$1 AND id=$2", node.tenant.String(), jobID).Scan(&pending)
			return err == nil && !pending
		})
		var preview int
		if err := node.owner.QueryRow(context.Background(), "SELECT count(*) FROM node_notification_events WHERE tenant_id=$1 AND kind=$2", node.tenant.String(), "scheduled_send_failed").Scan(&preview); err != nil {
			t.Fatal(err)
		}
		if preview == 0 {
			t.Fatal("the held send pushed nothing")
		}
		time.Sleep(3 * time.Second)
		if fakeHas(d.server, "Sent", "Subject: "+subject) {
			t.Fatal("sent after the resume")
		}
	})

	t.Run("TestConformanceEraseWarningRecordsOneEvent", func(t *testing.T) {
		path := "/admin/v1/tenants/" + node.tenant.String() + "/notice"
		body := `{"id":"erase-7d-` + conformanceUnique("n") + `","kind":"node-admin.notice-request.v1","notice":"erase_in_7_days"}`
		for range 2 {
			if response := adminRequest(t, node.admin, http.MethodPost, path, body); response.Code != http.StatusNoContent {
				t.Fatalf("notice = %d %s", response.Code, response.Body)
			}
		}
		var count int
		if err := node.owner.QueryRow(context.Background(), "SELECT count(*) FROM node_notification_events WHERE tenant_id=$1 AND kind='service_notice'", node.tenant.String()).Scan(&count); err != nil || count != 1 {
			t.Fatalf("service notices = %d, %v", count, err)
		}
	})

	t.Run("TestConformancePauseReturnsASnoozedThreadToTheInbox", func(t *testing.T) {
		const subject, folder = "Conformance snooze", "Plainpost/Snoozed"
		message := d.message(t, subject)
		jobID := conformanceUnique("paused-snooze")
		if state := d.scheduleJob(t, jobID, "snooze_return", time.Now().Add(24*time.Hour), map[string]any{"message_id": message.ID, "subject": subject, "sender": "Ada"}); state != "applied" {
			t.Fatalf("snooze = %s", state)
		}
		pollFor(t, 60*time.Second, time.Second, "the message in the Snoozed folder", func() bool {
			d.providerSync(t)
			return fakeHas(d.server, folder, "Subject: "+subject) && !fakeHas(d.server, "INBOX", "Subject: "+subject)
		})
		node.SetLifecycle(t, "pause")
		t.Cleanup(func() { node.SetLifecycle(t, "resume") })
		pollFor(t, 90*time.Second, time.Second, "the message back in the Inbox", func() bool {
			d.providerSync(t)
			return fakeHas(d.server, "INBOX", "Subject: "+subject) && !fakeHas(d.server, folder, "Subject: "+subject)
		})
		node.SetLifecycle(t, "resume")
		time.Sleep(3 * time.Second)
		if fakeHas(d.server, folder, "Subject: "+subject) {
			t.Fatal("a resume snoozed it again")
		}
	})
}

// opScheduleSoon schedules a send due within the test: the Node holds it from the pause on.
func opScheduleSoon(jobID string, payload json.RawMessage) clientapi.OperationVariant {
	return clientapi.OperationVariant{Kind: "schedule_job", JobID: jobID, JobKind: "scheduled_send", DueAt: time.Now().Add(time.Hour).UTC().Truncate(time.Second).Format(time.RFC3339), JobPayload: payload}
}
