package postgres

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func userRecordDevice(t *testing.T) identity.DeviceID {
	t.Helper()
	id, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func put(t *testing.T, r *Repository, op, kind, id, payload string) userrecord.Record {
	t.Helper()
	record, err := r.ApplyUserRecordWrite(context.Background(), liveAccount, userrecord.Write{OperationID: op, Kind: kind, RecordID: id, Payload: []byte(payload), Device: userRecordDevice(t)})
	if err != nil {
		t.Fatalf("put %s: %v", op, err)
	}
	return record
}

func TestLiveUserRecordsRevisionOrderingAndTombstones(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	first := put(t, repository, "op-1", userrecord.KindMailRule, "rule-1", `{"v":1}`)
	second := put(t, repository, "op-2", userrecord.KindTemplate, "tpl-1", `{"v":1}`)
	third := put(t, repository, "op-3", userrecord.KindMailRule, "rule-1", `{"v":2}`)
	if first.Revision != 1 || second.Revision != 2 || third.Revision != 3 {
		t.Fatalf("revisions = %d %d %d", first.Revision, second.Revision, third.Revision)
	}
	deleted, err := repository.ApplyUserRecordWrite(ctx, liveAccount, userrecord.Write{OperationID: "op-4", Kind: userrecord.KindTemplate, RecordID: "tpl-1", Device: userRecordDevice(t)})
	if err != nil || !deleted.Deleted || deleted.Revision != 4 {
		t.Fatalf("delete = %#v, %v", deleted, err)
	}
	page, err := repository.UserRecordChanges(ctx, liveAccount, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	if page.Revision != 4 || page.More || len(page.Records) != 2 {
		t.Fatalf("page = %#v", page)
	}
	if page.Records[0].RecordID != "rule-1" || page.Records[0].Revision != 3 || !bytes.Equal(page.Records[0].Payload, []byte(`{"v":2}`)) {
		t.Fatalf("rule = %#v", page.Records[0])
	}
	if page.Records[1].RecordID != "tpl-1" || !page.Records[1].Deleted || page.Records[1].Payload != nil {
		t.Fatalf("tombstone = %#v", page.Records[1])
	}
	since, err := repository.UserRecordChanges(ctx, liveAccount, 3, 200)
	if err != nil || len(since.Records) != 1 || since.Records[0].RecordID != "tpl-1" {
		t.Fatalf("since 3 = %#v, %v", since, err)
	}
	paged, err := repository.UserRecordChanges(ctx, liveAccount, 0, 1)
	if err != nil || !paged.More || paged.Revision != 3 || len(paged.Records) != 1 {
		t.Fatalf("paged = %#v, %v", paged, err)
	}
}

func TestLiveUserRecordWriteReplaysAndRejectsAReusedOperationID(t *testing.T) {
	repository, _ := liveRepository(t)
	first := put(t, repository, "op-1", userrecord.KindMailRule, "rule-1", `{"v":1}`)
	replay := put(t, repository, "op-1", userrecord.KindMailRule, "rule-1", `{"v":1}`)
	if replay.Revision != first.Revision {
		t.Fatalf("replay spent a revision: %d != %d", replay.Revision, first.Revision)
	}
	_, err := repository.ApplyUserRecordWrite(context.Background(), liveAccount, userrecord.Write{OperationID: "op-1", Kind: userrecord.KindMailRule, RecordID: "rule-1", Payload: []byte(`{"v":9}`), Device: userRecordDevice(t)})
	if !errors.Is(err, userrecord.ErrConflict) {
		t.Fatalf("reused operation ID = %v", err)
	}
}

func TestLiveUnknownKindsAreStoredAndReturnedByteForByte(t *testing.T) {
	repository, _ := liveRepository(t)
	payload := `{"z":1,  "a":[true]}`
	put(t, repository, "op-1", "future_thing.v3", "x", payload)
	page, err := repository.UserRecordChanges(context.Background(), liveAccount, 0, 200)
	if err != nil || len(page.Records) != 1 || string(page.Records[0].Payload) != payload {
		t.Fatalf("page = %#v, %v", page, err)
	}
}

func TestLiveUserRecordChangesRejectsACursorAheadOfTheHead(t *testing.T) {
	repository, _ := liveRepository(t)
	put(t, repository, "op-1", userrecord.KindMailRule, "rule-1", `{}`)
	if _, err := repository.UserRecordChanges(context.Background(), liveAccount, 5, 200); !errors.Is(err, userrecord.ErrStaleCursor) {
		t.Fatalf("cursor ahead of head = %v", err)
	}
}

func TestLiveUserRecordsOfKindReadsLiveRecordsOnly(t *testing.T) {
	repository, _ := liveRepository(t)
	put(t, repository, "op-1", userrecord.KindMailRule, "rule-1", `{"a":1}`)
	put(t, repository, "op-2", userrecord.KindMailRule, "rule-2", `{"a":2}`)
	put(t, repository, "op-3", userrecord.KindTemplate, "tpl", `{}`)
	if _, err := repository.ApplyUserRecordWrite(context.Background(), liveAccount, userrecord.Write{OperationID: "op-4", Kind: userrecord.KindMailRule, RecordID: "rule-2", Device: userRecordDevice(t)}); err != nil {
		t.Fatal(err)
	}
	records, err := repository.UserRecordsOfKind(context.Background(), liveAccount, userrecord.KindMailRule)
	if err != nil || len(records) != 1 || records[0].RecordID != "rule-1" {
		t.Fatalf("rules = %#v, %v", records, err)
	}
}

func TestLiveNodeInternalWriteOfNodeAuthoredKindStillWorks(t *testing.T) {
	repository, _ := liveRepository(t)
	record := put(t, repository, "op-status", userrecord.KindMailRuleStatus, "rule-1", `{"state":"applied"}`)
	if record.Kind != userrecord.KindMailRuleStatus || record.Revision == 0 {
		t.Fatalf("status record = %#v", record)
	}
	stored, err := repository.UserRecordsOfKind(context.Background(), liveAccount, userrecord.KindMailRuleStatus)
	if err != nil || len(stored) != 1 || string(stored[0].Payload) != `{"state":"applied"}` {
		t.Fatalf("stored status records = %#v, %v", stored, err)
	}
}

// A record that no longer opens fails the page: skipping it would move the
// device's cursor past that record for good.
func TestUserRecordChangesFailsOnACorruptRow(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	put(t, repository, "op-1", userrecord.KindMailRule, "rule-1", `{"v":1}`)
	put(t, repository, "op-2", userrecord.KindTemplate, "tpl-1", `{"v":2}`)
	if _, err := repository.pool.Exec(ctx, `UPDATE node_user_records SET payload_sealed=(SELECT payload_sealed FROM node_user_records WHERE account_id=$1 AND record_id='tpl-1')
		WHERE account_id=$1 AND record_id='rule-1'`, liveAccount.String()); err != nil {
		t.Fatal(err)
	}
	page, err := repository.UserRecordChanges(ctx, liveAccount, 0, 10)
	if err == nil {
		t.Fatalf("UserRecordChanges = %+v, want the page to fail", page)
	}
	if page.Revision != 0 || len(page.Records) != 0 {
		t.Fatalf("failed page = %+v; want no records and no cursor", page)
	}
}

// Issue #84: a changes page carries the restore generation it was read under, and a restore's generation is new even
// when the restored backup is older than the last restore (its own generation lower than one already seen).
func TestLiveUserRecordChangesCarryAGenerationNoRestoreRepeats(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	put(t, repository, "op-1", userrecord.KindMailRule, "rule-1", `{"v":1}`)
	page, err := repository.UserRecordChanges(ctx, liveAccount, 0, 200)
	if err != nil || page.Generation != 0 {
		t.Fatalf("before any restore: generation %d, %v", page.Generation, err)
	}
	tenant, err := repository.TenantRecordChanges(ctx, 0, 200)
	if err != nil || tenant.Generation != 0 {
		t.Fatalf("tenant page before any restore: generation %d, %v", tenant.Generation, err)
	}
	// What backup activation runs (backup.restoreGenerationStatement).
	const restore = "UPDATE node_restore_generation SET generation = GREATEST(generation + 1, (extract(epoch FROM clock_timestamp()) * 1000)::bigint)"
	if _, err := repository.pool.Exec(ctx, restore); err != nil {
		t.Fatal(err)
	}
	first, err := repository.UserRecordChanges(ctx, liveAccount, 0, 200)
	if err != nil || first.Generation == 0 {
		t.Fatalf("after a restore: generation %d, %v", first.Generation, err)
	}
	// A backup taken before that restore comes back: its stored generation is the old 0.
	if _, err := repository.pool.Exec(ctx, "UPDATE node_restore_generation SET generation = 0"); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(ctx, restore); err != nil {
		t.Fatal(err)
	}
	second, err := repository.UserRecordChanges(ctx, liveAccount, 0, 200)
	if err != nil || second.Generation == first.Generation || second.Generation == 0 {
		t.Fatalf("a second restore of an older backup: generation %d after %d, %v; want a new one", second.Generation, first.Generation, err)
	}
}
