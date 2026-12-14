package postgres

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
)

func TestLiveLiveUserRecordsOpensSealedPayloadsAndSkipsDeleted(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	put(t, repository, "op-1", userrecord.KindTemplate, "tpl-b", `{"n":"b"}`)
	put(t, repository, "op-2", userrecord.KindMailRule, "rule-1", `{"n":"r"}`)
	put(t, repository, "op-3", userrecord.KindTemplate, "tpl-a", `{"n":"a"}`)
	if _, err := repository.ApplyUserRecordWrite(ctx, liveAccount, userrecord.Write{OperationID: "op-4", Kind: userrecord.KindTemplate, RecordID: "tpl-b", Device: userRecordDevice(t)}); err != nil {
		t.Fatal(err)
	}
	records, err := repository.LiveUserRecords(ctx, liveAccount, 1<<20)
	if err != nil || len(records) != 2 {
		t.Fatalf("LiveUserRecords = %#v, %v", records, err)
	}
	// Order is kind then record ID.
	first, second := records[0], records[1]
	if first.Kind > second.Kind || first.Deleted || second.Deleted {
		t.Fatalf("order/deleted: %#v", records)
	}
	want := map[string]string{"rule-1": `{"n":"r"}`, "tpl-a": `{"n":"a"}`}
	for _, record := range records {
		if !bytes.Equal(record.Payload, []byte(want[record.RecordID])) {
			t.Fatalf("payload of %s = %s", record.RecordID, record.Payload)
		}
	}
	var sealedCount int
	if err := repository.pool.QueryRow(ctx, "SELECT count(*) FROM node_user_records WHERE account_id=$1 AND payload_sealed IS NOT NULL AND NOT deleted", liveAccount.String()).Scan(&sealedCount); err != nil || sealedCount != 2 {
		t.Fatalf("sealed rows = %d, %v", sealedCount, err)
	}
	empty, err := repository.LiveUserRecords(ctx, liveAccount, 0)
	if !errors.Is(err, ErrDataExportTooLarge) || empty != nil {
		t.Fatalf("bound 0 = %v, %v", empty, err)
	}
}

func TestLiveLiveUserRecordsStopsAtTheBound(t *testing.T) {
	repository, _ := liveRepository(t)
	pad := `{"p":"` + strings.Repeat("x", 40<<10) + `"}`
	put(t, repository, "op-1", userrecord.KindTemplate, "tpl-1", pad)
	put(t, repository, "op-2", userrecord.KindTemplate, "tpl-2", pad)
	_, err := repository.LiveUserRecords(context.Background(), liveAccount, 64<<10)
	if !errors.Is(err, ErrDataExportTooLarge) {
		t.Fatalf("two 40 KiB payloads under a 64 KiB bound = %v", err)
	}
	records, err := repository.LiveUserRecords(context.Background(), liveAccount, 2*len(pad))
	if err != nil || len(records) != 2 {
		t.Fatalf("at the bound = %d records, %v", len(records), err)
	}
}

func TestLiveActiveScheduledJobsListsEveryKindNotFinished(t *testing.T) {
	repository, logical, _ := schedulerFixture(t)
	ctx := context.Background()
	due := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	for _, job := range []struct{ id, kind, state string }{
		{"j-send", scheduler.KindScheduledSend, "scheduled"},
		{"j-follow", scheduler.KindFollowUp, "running"},
		{"j-snooze", scheduler.KindSnoozeReturn, "done"},
	} {
		if _, err := repository.pool.Exec(ctx, `INSERT INTO node_scheduled_jobs(account_id,id,logical_mailbox,kind,due_at,payload,state,lease_owner,lease_until)
			VALUES($1,$2,$3,$4,$5,'{}'::bytea,$6,CASE WHEN $6='running' THEN 'w' END,CASE WHEN $6='running' THEN clock_timestamp()+interval '1 minute' END)`,
			liveAccount.String(), job.id, logical.Bytes(), job.kind, due, job.state); err != nil {
			t.Fatal(err)
		}
	}
	jobs, err := repository.ActiveScheduledJobs(ctx, liveAccount)
	if err != nil || len(jobs) != 2 {
		t.Fatalf("ActiveScheduledJobs = %#v, %v", jobs, err)
	}
	if jobs[0].ID != "j-follow" || jobs[0].Kind != scheduler.KindFollowUp || jobs[0].State != "running" ||
		jobs[1].ID != "j-send" || jobs[1].Kind != scheduler.KindScheduledSend || jobs[1].State != "scheduled" ||
		jobs[0].LogicalMailbox != logical || jobs[1].LogicalMailbox != logical || !jobs[1].DueAt.Equal(due) {
		t.Fatalf("jobs = %#v", jobs)
	}
}

func TestLiveOpenFollowUpsListsPendingAndDue(t *testing.T) {
	repository, logical := liveRepository(t)
	ctx := context.Background()
	if err := repository.EnsureProviderMailbox(ctx, liveAccount, logical, "INBOX", 1); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 10, 20, 6, 0, 0, 0, time.UTC)
	for i, state := range []string{FollowUpPending, FollowUpDue, FollowUpSatisfied, FollowUpDismissed} {
		row := FollowUp{
			AccountID: liveAccount, FollowUpID: "f-" + state, LogicalMailbox: logical, DraftID: mail.DraftID("drf_" + state),
			RFCMessageID: "<f" + state + "@plainpost.local>", FromAddress: "me@example.test",
			Recipient: "Ada", Subject: "Plans", DueAt: base.Add(time.Duration(3-i) * time.Hour), State: state, JobID: "fjob-" + state,
		}
		if err := repository.Transact(ctx, func(tx pgx.Tx) error { return repository.UpsertFollowUp(ctx, tx, row) }); err != nil {
			t.Fatal(err)
		}
		if _, err := repository.pool.Exec(ctx, "UPDATE node_follow_ups SET state=$3 WHERE account_id=$1 AND follow_up_id=$2", liveAccount.String(), row.FollowUpID, state); err != nil {
			t.Fatal(err)
		}
	}
	got, err := repository.OpenFollowUps(ctx, liveAccount)
	if err != nil || len(got) != 2 {
		t.Fatalf("OpenFollowUps = %#v, %v", got, err)
	}
	// due_at ascending: the due one was given the earlier time.
	if got[0].FollowUpID != "f-due" || got[1].FollowUpID != "f-pending" || got[0].LogicalMailbox != logical {
		t.Fatalf("OpenFollowUps = %#v", got)
	}
}

func TestLiveDataExportReadsAreTenantScoped(t *testing.T) {
	f := newTenantIsolationLive(t)
	repository := f.runtime
	if _, err := repository.ApplyUserRecordWrite(f.a.ctx, f.a.account, userrecord.Write{OperationID: "op-a-only", Kind: userrecord.KindTemplate, RecordID: "a-only", Payload: []byte(`{"v":"a"}`), Device: userRecordDevice(t)}); err != nil {
		t.Fatal(err)
	}
	records, err := repository.LiveUserRecords(f.a.ctx, f.a.account, 1<<20)
	if err != nil || len(records) != 2 {
		t.Fatalf("tenant A records = %#v, %v", records, err)
	}
	records, err = repository.LiveUserRecords(f.b.ctx, f.b.account, 1<<20)
	if err != nil || len(records) != 1 || records[0].RecordID != "template-1" {
		t.Fatalf("tenant B records = %#v, %v", records, err)
	}
	// A cannot read B's account even by naming it.
	if records, err = repository.LiveUserRecords(f.a.ctx, f.b.account, 1<<20); err != nil || len(records) != 0 {
		t.Fatalf("A reading B's account = %#v, %v", records, err)
	}
	jobsA, err := repository.ActiveScheduledJobs(f.a.ctx, f.a.account)
	if err != nil || len(jobsA) != 1 || jobsA[0].LogicalMailbox != f.a.imported {
		t.Fatalf("tenant A jobs = %#v, %v", jobsA, err)
	}
	if jobs, err := repository.ActiveScheduledJobs(f.a.ctx, f.b.account); err != nil || len(jobs) != 0 {
		t.Fatalf("A reading B's jobs = %#v, %v", jobs, err)
	}
	if ups, err := repository.OpenFollowUps(f.a.ctx, f.b.account); err != nil || len(ups) != 0 {
		t.Fatalf("A reading B's follow-ups = %#v, %v", ups, err)
	}
}

// countingRows yields the same small unsealed row forever, counting how many were read.
type countingRows struct {
	pgx.Rows
	read int
}

func (rows *countingRows) Next() bool { rows.read++; return true }
func (rows *countingRows) Close()     {}
func (rows *countingRows) Err() error { return nil }
func (rows *countingRows) Scan(dest ...any) error {
	*(dest[0].(*string)) = userrecord.KindTemplate
	*(dest[1].(*string)) = "r"
	*(dest[2].(*int64)) = 1
	*(dest[3].(*[]byte)) = []byte(`{"v":1}`)
	return nil
}

// The scan stops at the bound: it does not read the rest of the rows (or open any) first.
func TestScanUserRecordsStopsReadingAtTheBound(t *testing.T) {
	rows := &countingRows{}
	_, err := (&Repository{}).scanUserRecordsBounded(context.Background(), liveAccount, rows, 7*10)
	if !errors.Is(err, ErrDataExportTooLarge) || rows.read != 11 {
		t.Fatalf("scan = %v after %d rows; want ErrDataExportTooLarge after 11", err, rows.read)
	}
}
