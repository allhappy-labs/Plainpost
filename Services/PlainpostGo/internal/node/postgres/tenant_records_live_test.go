package postgres

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
)

// liveTableCount counts the context tenant's rows of table.
func liveTableCount(t *testing.T, r *Repository, table string) int {
	t.Helper()
	var count int
	if err := r.pool.QueryRow(context.Background(), "SELECT count(*) FROM "+table).Scan(&count); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return count
}

func revision(v uint64) *uint64 { return &v }

// writeExpecting is a write with an expected revision (nil: last arrival wins) in scope.
func writeExpecting(t *testing.T, r *Repository, op, scope, id string, payload []byte, expected *uint64) (userrecord.Record, error) {
	t.Helper()
	return r.ApplyUserRecordWrite(context.Background(), liveAccount, userrecord.Write{OperationID: op, Kind: userrecord.KindTemplate, RecordID: id,
		Payload: payload, Device: userRecordDevice(t), Scope: scope, ExpectedRevision: expected})
}

// The compare-and-set in both scopes: an expected revision that is the record's writes, one that isn't changes
// nothing and answers the stored record (a tombstone included, none for a record never written), and the refused
// operation ID stays free; a write without one is last arrival wins.
func TestLiveUserRecordCompareAndSetInEveryScope(t *testing.T) {
	for _, scope := range []string{userrecord.ScopeMember, userrecord.ScopeTenant} {
		t.Run(scope, func(t *testing.T) {
			repository, _ := liveRepository(t)
			ctx := context.Background()
			_, err := writeExpecting(t, repository, "op-stale-create", scope, "t", []byte(`{"v":0}`), revision(3))
			var stale *userrecord.RevisionConflict
			if !errors.As(err, &stale) || stale.Current != nil {
				t.Fatalf("a create expecting 3 = %v; want a conflict naming no record", err)
			}
			created, err := writeExpecting(t, repository, "op-create", scope, "t", []byte(`{"v":1}`), revision(0))
			if err != nil || created.Revision != 1 {
				t.Fatalf("create = %+v, %v", created, err)
			}
			if _, err := writeExpecting(t, repository, "op-create-again", scope, "t", []byte(`{"v":9}`), revision(0)); !errors.As(err, &stale) ||
				stale.Current == nil || stale.Current.Revision != 1 || !bytes.Equal(stale.Current.Payload, []byte(`{"v":1}`)) {
				t.Fatalf("a second create = %v; want the stored record", err)
			}
			edited, err := writeExpecting(t, repository, "op-edit", scope, "t", []byte(`{"v":2}`), revision(1))
			if err != nil || edited.Revision != 2 {
				t.Fatalf("edit = %+v, %v", edited, err)
			}
			// An exact retry of an accepted write replays its result although the record has moved on.
			if replay, err := writeExpecting(t, repository, "op-create", scope, "t", []byte(`{"v":1}`), revision(0)); err != nil || replay.Revision != 1 {
				t.Fatalf("replay = %+v, %v", replay, err)
			}
			// The same operation ID with another expected revision is another request.
			if _, err := writeExpecting(t, repository, "op-edit", scope, "t", []byte(`{"v":2}`), revision(5)); !errors.Is(err, userrecord.ErrConflict) {
				t.Fatalf("a reused operation ID = %v", err)
			}
			deleted, err := writeExpecting(t, repository, "op-delete", scope, "t", nil, revision(2))
			if err != nil || !deleted.Deleted || deleted.Revision != 3 {
				t.Fatalf("delete = %+v, %v", deleted, err)
			}
			if _, err := writeExpecting(t, repository, "op-stale-edit", scope, "t", []byte(`{"v":3}`), revision(2)); !errors.As(err, &stale) ||
				stale.Current == nil || !stale.Current.Deleted || stale.Current.Revision != 3 || stale.Current.Payload != nil {
				t.Fatalf("an edit over a tombstone = %v; want the tombstone", err)
			}
			// The refused operation ID was not used up.
			if again, err := writeExpecting(t, repository, "op-stale-edit", scope, "t", []byte(`{"v":3}`), revision(3)); err != nil || again.Revision != 4 {
				t.Fatalf("the refused ID, now current = %+v, %v", again, err)
			}
			if last, err := writeExpecting(t, repository, "op-last", scope, "t", []byte(`{"v":4}`), nil); err != nil || last.Revision != 5 {
				t.Fatalf("last arrival = %+v, %v", last, err)
			}
			var page userrecord.Page
			if scope == userrecord.ScopeTenant {
				page, err = repository.TenantRecordChanges(ctx, 0, 10)
			} else {
				page, err = repository.UserRecordChanges(ctx, liveAccount, 0, 10)
			}
			if err != nil || page.Revision != 5 || len(page.Records) != 1 || !bytes.Equal(page.Records[0].Payload, []byte(`{"v":4}`)) {
				t.Fatalf("changes = %+v, %v", page, err)
			}
		})
	}
}

// Tenant records keep their own revision sequence and table: neither scope's writes show in the other's changes,
// and the tenant payload is sealed.
func TestLiveTenantRecordsAreTheirOwnSequence(t *testing.T) {
	repository, _ := liveRepository(t)
	ctx := context.Background()
	if _, err := writeExpecting(t, repository, "op-m1", userrecord.ScopeMember, "m", []byte(`{"m":1}`), nil); err != nil {
		t.Fatal(err)
	}
	if _, err := writeExpecting(t, repository, "op-m2", "", "m", []byte(`{"m":2}`), nil); err != nil {
		t.Fatal(err)
	}
	tenantRecord, err := writeExpecting(t, repository, "op-t1", userrecord.ScopeTenant, "team", []byte(`{"name":"CANARY-TEAM"}`), nil)
	if err != nil || tenantRecord.Revision != 1 {
		t.Fatalf("tenant write = %+v, %v", tenantRecord, err)
	}
	// One operation ID in each scope: they never answer each other.
	if _, err := writeExpecting(t, repository, "op-m1", userrecord.ScopeTenant, "m", []byte(`{"m":1}`), nil); err != nil {
		t.Fatalf("a member operation ID reused in the tenant scope = %v", err)
	}
	members, err := repository.UserRecordChanges(ctx, liveAccount, 0, 10)
	if err != nil || members.Revision != 2 || len(members.Records) != 1 || members.Records[0].RecordID != "m" {
		t.Fatalf("member changes = %+v, %v", members, err)
	}
	tenantPage, err := repository.TenantRecordChanges(ctx, 0, 1)
	if err != nil || tenantPage.Revision != 1 || !tenantPage.More || len(tenantPage.Records) != 1 || tenantPage.Records[0].RecordID != "team" {
		t.Fatalf("tenant changes = %+v, %v", tenantPage, err)
	}
	if _, err := repository.TenantRecordChanges(ctx, 3, 10); !errors.Is(err, userrecord.ErrStaleCursor) {
		t.Fatalf("a cursor ahead of the tenant head = %v", err)
	}
	var plain, sealed []byte
	var author string
	if err := repository.pool.QueryRow(ctx, "SELECT payload,payload_sealed,updated_by_account::text FROM node_tenant_records WHERE record_id='team'").Scan(&plain, &sealed, &author); err != nil {
		t.Fatal(err)
	}
	if plain != nil || sealed == nil || bytes.Contains(sealed, []byte("CANARY")) || author != liveAccount.String() {
		t.Fatalf("stored plain=%q sealed=%d bytes author=%s", plain, len(sealed), author)
	}
	if count := liveTableCount(t, repository, "node_tenant_record_operations"); count != 2 {
		t.Fatalf("%d tenant operations", count)
	}
}
