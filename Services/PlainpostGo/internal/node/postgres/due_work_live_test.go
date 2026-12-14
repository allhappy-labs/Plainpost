package postgres

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/rules"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/userrecord"
)

// dueWork runs DueWorkTenants for holder at now as the runtime role and
// returns each tenant's kinds.
func (f *tenantIsolationLive) dueWork(t *testing.T, holder string, now time.Time) map[tenant.ID]duework.Work {
	t.Helper()
	due, err := f.runtime.DueWorkTenants(context.Background(), holder, now, tenant.ID{}, 16)
	if err != nil {
		t.Fatalf("DueWorkTenants(%s) = %v", holder, err)
	}
	work := map[tenant.ID]duework.Work{}
	for _, entry := range due {
		if _, seen := work[entry.Tenant]; seen {
			t.Fatalf("DueWorkTenants returned %s twice", entry.Tenant)
		}
		work[entry.Tenant] = entry.Work
	}
	return work
}

func (f *tenantIsolationLive) ownerExec(t *testing.T, statement string, args ...any) {
	t.Helper()
	if _, err := f.owner.raw.Exec(context.Background(), statement, args...); err != nil {
		t.Fatalf("%s: %v", statement, err)
	}
}

func wantDue(t *testing.T, step string, got map[tenant.ID]duework.Work, want map[tenant.ID]duework.Work) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: due %v, want %v", step, got, want)
	}
	for id, work := range want {
		if got[id] != work {
			t.Fatalf("%s: due %v, want %v", step, got, want)
		}
	}
}

// TestLiveDueWorkTenantsReportsEachWorkersClaimPredicate: the dispatcher's
// question returns the held tenants with work due, each with exactly the kinds
// whose claim would find something, and nothing for another holder.
func TestLiveDueWorkTenantsReportsEachWorkersClaimPredicate(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	if claims, err := f.runtime.ClaimTenantRuntimes(ctx, "work-h", "https://work.cell.test:8443", time.Minute, 8, nil); err != nil || len(claims) != 2 {
		t.Fatalf("ClaimTenantRuntimes = %+v, %v; want both tenants", claims, err)
	}
	a, b := f.a, f.b
	now := time.Now().UTC()
	// The seeded jobs are due in an hour: nothing yet.
	wantDue(t, "idle", f.dueWork(t, "work-h", now), nil)
	later := now.Add(2 * time.Hour)
	wantDue(t, "jobs due", f.dueWork(t, "work-h", later), map[tenant.ID]duework.Work{a.record.ID: duework.Jobs, b.record.ID: duework.Jobs})

	past := now.Add(-time.Second)
	// A foreground action at A, a bulk move and an unrelayed event at B.
	f.ownerExec(t, `INSERT INTO node_ingest_actions(tenant_id,account_id,id,logical_mailbox,message_id,kind,seen,source,next_attempt_at) VALUES($1,$2,$3,$4,'m-1','set_seen',true,'rules',$5)`,
		a.record.ID.String(), a.account.String(), uuid.NewString(), a.mailbox.Bytes(), past)
	f.ownerExec(t, `INSERT INTO node_ingest_actions(tenant_id,account_id,id,logical_mailbox,message_id,kind,destination_role,source,next_attempt_at) VALUES($1,$2,$3,$4,'m-2','move','archive','bulk_mail',$5)`,
		b.record.ID.String(), b.account.String(), uuid.NewString(), b.mailbox.Bytes(), past)
	f.ownerExec(t, `INSERT INTO node_notification_events(tenant_id,account_id,event_id,sequence,logical_mailbox,kind,thread_id,message_id,sender,subject) VALUES($1,$2,'e-1',1,$3,'follow_up_due','t','m','s','subject')`,
		b.record.ID.String(), b.account.String(), b.mailbox.Bytes())
	wantDue(t, "actions and events", f.dueWork(t, "work-h", now), map[tenant.ID]duework.Work{a.record.ID: duework.Actions, b.record.ID: duework.BulkActions | duework.Events})
	// Another holder sees none of it.
	wantDue(t, "other holder", f.dueWork(t, "work-nobody", now), nil)

	// An action waiting for its retry is not due; a running one whose lease
	// expired is, and one still leased is not.
	f.ownerExec(t, "UPDATE node_ingest_actions SET next_attempt_at=$2 WHERE tenant_id=$1", a.record.ID.String(), now.Add(time.Hour))
	f.ownerExec(t, "UPDATE node_notification_events SET published_at=$2, outcome='published' WHERE tenant_id=$1", b.record.ID.String(), now)
	f.ownerExec(t, "UPDATE node_ingest_actions SET state='running',lease_owner='w',lease_until=$2 WHERE tenant_id=$1", b.record.ID.String(), now.Add(time.Minute))
	wantDue(t, "retry and lease pending", f.dueWork(t, "work-h", now), nil)
	f.ownerExec(t, "UPDATE node_ingest_actions SET lease_until=$2 WHERE tenant_id=$1", b.record.ID.String(), past)
	wantDue(t, "lease expired", f.dueWork(t, "work-h", now), map[tenant.ID]duework.Work{b.record.ID: duework.BulkActions})
	f.ownerExec(t, "UPDATE node_ingest_actions SET state='done',lease_owner=NULL,lease_until=NULL WHERE tenant_id=$1", b.record.ID.String())

	// Rules: a due rule action.
	f.ownerExec(t, `INSERT INTO node_rule_message_actions(tenant_id,account_id,logical_mailbox,message_id,action,rule_ids,state,available_at) VALUES($1,$2,$3,'m-3','markAsRead','["r"]','pending',$4)`,
		a.record.ID.String(), a.account.String(), a.mailbox.Bytes(), past)
	wantDue(t, "rule action", f.dueWork(t, "work-h", now), map[tenant.ID]duework.Work{a.record.ID: duework.Rules})
	f.ownerExec(t, "UPDATE node_rule_message_actions SET state='done' WHERE tenant_id=$1", a.record.ID.String())

	// Rules: an apply request is due ApplyGrace after it arrived, until its run
	// exists, and never while the tenant is paused.
	if _, err := f.runtime.ApplyUserRecordWrite(a.ctx, a.account, userrecord.Write{OperationID: "op-apply", Kind: userrecord.KindMailRuleApply, RecordID: "run-1", Payload: []byte(`{"v":1}`), Device: userRecordDevice(t)}); err != nil {
		t.Fatal(err)
	}
	wantDue(t, "apply in its grace", f.dueWork(t, "work-h", now), nil)
	afterGrace := time.Now().UTC().Add(rules.ApplyGrace + time.Second)
	wantDue(t, "apply after its grace", f.dueWork(t, "work-h", afterGrace), map[tenant.ID]duework.Work{a.record.ID: duework.Rules})
	f.ownerExec(t, "UPDATE node_tenants SET lifecycle='paused' WHERE tenant_id=$1", a.record.ID.String())
	wantDue(t, "apply while paused", f.dueWork(t, "work-h", afterGrace), nil)
	f.ownerExec(t, "UPDATE node_tenants SET lifecycle='active' WHERE tenant_id=$1", a.record.ID.String())
	f.ownerExec(t, "INSERT INTO node_rule_runs(tenant_id,account_id,run_id,rule_id,matched) VALUES($1,$2,'run-1','r',0)", a.record.ID.String(), a.account.String())
	wantDue(t, "apply that ran", f.dueWork(t, "work-h", afterGrace), nil)

	// Rules: a Junk move skipped for want of a Junk folder is due once its
	// mailbox has an active one.
	f.ownerExec(t, `INSERT INTO node_rule_message_actions(tenant_id,account_id,logical_mailbox,message_id,action,rule_ids,state,last_error) VALUES($1,$2,$3,'m-4','moveToJunk','["r"]','skipped','no_junk_mailbox')`,
		b.record.ID.String(), b.account.String(), b.mailbox.Bytes())
	wantDue(t, "junk move without a junk folder", f.dueWork(t, "work-h", now), nil)
	var providerMailbox any
	var epoch int64
	if err := f.owner.raw.QueryRow(ctx, "SELECT provider_mailbox_id, epoch FROM node_provider_mailboxes WHERE tenant_id=$1 AND logical_mailbox=$2 AND active LIMIT 1", b.record.ID.String(), b.mailbox.Bytes()).Scan(&providerMailbox, &epoch); err != nil {
		t.Fatal(err)
	}
	f.ownerExec(t, "INSERT INTO node_provider_mailbox_roles(tenant_id,account_id,logical_mailbox,provider_mailbox_id,provider_epoch,special_use) VALUES($1,$2,$3,$4,$5,'junk')",
		b.record.ID.String(), b.account.String(), b.mailbox.Bytes(), providerMailbox, epoch)
	wantDue(t, "junk move with a junk folder", f.dueWork(t, "work-h", now), map[tenant.ID]duework.Work{b.record.ID: duework.Rules})
	if requeued, err := f.runtime.RequeueRuleMovesAwaitingJunk(b.ctx, b.account); err != nil || requeued != 1 {
		t.Fatalf("RequeueRuleMovesAwaitingJunk = %d, %v", requeued, err)
	}
	// Requeued, it is a due rule action like any other.
	wantDue(t, "requeued junk move", f.dueWork(t, "work-h", time.Now().UTC().Add(time.Second)), map[tenant.ID]duework.Work{b.record.ID: duework.Rules})
	f.ownerExec(t, "UPDATE node_rule_message_actions SET state='done' WHERE tenant_id=$1", b.record.ID.String())

	// Calendar: a frozen pending operation on an enabled connection of its
	// generation, outside any lease.
	connection := uuid.NewString()
	f.ownerExec(t, `INSERT INTO node_calendar_connections(tenant_id,account_id,id,generation,enabled,provider_kind,endpoint,username,delivery_owner) VALUES($1,$2,$3,1,true,'caldav','https://cal.example.test/','u','caldav_server')`,
		a.record.ID.String(), a.account.String(), connection)
	digest := sha256.Sum256([]byte("intent"))
	f.ownerExec(t, `INSERT INTO node_calendar_operations(tenant_id,account_id,operation_id,connection_id,connection_generation,request_digest,command,request_body,delivery_owner,calendar_state,delivery_state,frozen_operation,intent_digest,event_id) VALUES($1,$2,'op-1',$3,1,$4,'\x00','\x00','caldav_server','pending','not_needed','\x00',$4,'event-1')`,
		a.record.ID.String(), a.account.String(), connection, digest[:])
	wantDue(t, "calendar pending", f.dueWork(t, "work-h", now), map[tenant.ID]duework.Work{a.record.ID: duework.Calendar})
	f.ownerExec(t, "UPDATE node_calendar_operations SET lease_owner='w', lease_until=$2 WHERE tenant_id=$1", a.record.ID.String(), now.Add(time.Minute))
	wantDue(t, "calendar leased", f.dueWork(t, "work-h", now), nil)
	f.ownerExec(t, "UPDATE node_calendar_operations SET lease_owner=NULL, lease_until=NULL, calendar_state='uncertain', reconcile_attempts=12 WHERE tenant_id=$1", a.record.ID.String())
	wantDue(t, "calendar out of reconcile attempts", f.dueWork(t, "work-h", now), nil)
	f.ownerExec(t, "UPDATE node_calendar_operations SET reconcile_attempts=0 WHERE tenant_id=$1", a.record.ID.String())
	f.ownerExec(t, "UPDATE node_calendar_connections SET enabled=false WHERE tenant_id=$1", a.record.ID.String())
	wantDue(t, "calendar connection disabled", f.dueWork(t, "work-h", now), nil)
}

// TestLiveCheckTenancyRefusesWorkDispatchDefinerUnderRLS: like the due-job
// definer, plainpost_due_work_tenants sees the work tables only while its
// owner bypasses RLS, and multi mode refuses any other owner.
func TestLiveCheckTenancyRefusesWorkDispatchDefinerUnderRLS(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	owner := fmt.Sprintf("plainpost_work_definer_%d", time.Now().UnixNano())
	const function = "plainpost_due_work_tenants(text, timestamptz, timestamptz, int, uuid, int)"
	f.ownerExec(t, "CREATE ROLE "+owner+" NOLOGIN NOSUPERUSER NOBYPASSRLS")
	f.ownerExec(t, "GRANT USAGE ON SCHEMA "+pgx.Identifier{f.schema}.Sanitize()+" TO "+owner)
	f.ownerExec(t, "ALTER FUNCTION "+function+" OWNER TO "+owner)
	t.Cleanup(func() {
		_, _ = f.owner.raw.Exec(context.Background(), "ALTER FUNCTION "+function+" OWNER TO current_user")
		_, _ = f.owner.raw.Exec(context.Background(), "DROP OWNED BY "+owner)
		_, _ = f.owner.raw.Exec(context.Background(), "DROP ROLE IF EXISTS "+owner)
	})
	if err := f.runtime.CheckTenancy(ctx); !errors.Is(err, ErrUnsafeDefinerOwner) {
		t.Fatalf("CheckTenancy with a non-bypass work definer owner = %v, want ErrUnsafeDefinerOwner", err)
	}
	f.ownerExec(t, "ALTER FUNCTION "+function+" OWNER TO current_user")
	if err := f.runtime.CheckTenancy(ctx); err != nil {
		t.Fatalf("CheckTenancy after the owner is restored = %v", err)
	}
}

// TestLiveDueWorkTenantsFindsTheWorkThatUsedToPoll: the kinds whose workers
// looked every 30-60 s on their own (snooze folders, invitation jobs,
// lifecycle work, the trust watch's join-offer prune, search rebuilds) are the
// dispatcher's question too, timed work included, each for the held tenant
// only.
func TestLiveDueWorkTenantsFindsTheWorkThatUsedToPoll(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	if claims, err := f.runtime.ClaimTenantRuntimes(ctx, "poll-h", "https://poll.cell.test:8443", time.Minute, 8, nil); err != nil || len(claims) != 2 {
		t.Fatalf("ClaimTenantRuntimes = %+v, %v; want both tenants", claims, err)
	}
	a, b := f.a, f.b
	now := time.Now().UTC()
	wantDue(t, "idle", f.dueWork(t, "poll-h", now), nil)
	snooze := func(tenant isolationTenant, job, state string, updated time.Time) {
		t.Helper()
		f.ownerExec(t, `INSERT INTO node_snoozes(tenant_id,account_id,job_id,logical_mailbox,thread_id,wake_at,message_refs,state,updated_at) VALUES($1,$2,$3,$4,$3,$5,'[{"message_id":"m"}]',$6,$7)`,
			tenant.record.ID.String(), tenant.account.String(), job, tenant.mailbox.Bytes(), now.Add(time.Hour), state, updated)
	}

	// Snoozes: a first snooze waiting for its folder, and one that just
	// ended; not one that ended minutes ago (the worker sweeps it on its
	// own).
	snooze(a, "s-awaiting", "awaiting_folder", now)
	snooze(b, "s-old", "returned", now.Add(-3*time.Minute))
	wantDue(t, "awaiting folder", f.dueWork(t, "poll-h", now), map[tenant.ID]duework.Work{a.record.ID: duework.Snoozes})
	f.ownerExec(t, "UPDATE node_snoozes SET state='active' WHERE tenant_id=$1", a.record.ID.String())
	snooze(b, "s-recent", "cancelled", now.Add(-time.Minute))
	wantDue(t, "just ended", f.dueWork(t, "poll-h", now), map[tenant.ID]duework.Work{b.record.ID: duework.Snoozes})
	f.ownerExec(t, "DELETE FROM node_snoozes WHERE tenant_id=$1", b.record.ID.String())
	wantDue(t, "an active snooze is the scheduler's", f.dueWork(t, "poll-h", now), nil)

	// Lifecycle: a paused tenant's live snooze is returned; a failure notice
	// is owed in any lifecycle (and still wakes the scheduler, as before).
	f.ownerExec(t, "UPDATE node_tenants SET lifecycle='paused' WHERE tenant_id=$1", a.record.ID.String())
	wantDue(t, "paused with a live snooze", f.dueWork(t, "poll-h", now), map[tenant.ID]duework.Work{a.record.ID: duework.Lifecycle})
	f.ownerExec(t, "DELETE FROM node_snoozes WHERE tenant_id=$1", a.record.ID.String())
	wantDue(t, "paused without one", f.dueWork(t, "poll-h", now), nil)
	f.ownerExec(t, "UPDATE node_scheduled_jobs SET failure_notice_pending=true WHERE tenant_id=$1", a.record.ID.String())
	wantDue(t, "failure notice while paused", f.dueWork(t, "poll-h", now), map[tenant.ID]duework.Work{a.record.ID: duework.Jobs | duework.Lifecycle})
	f.ownerExec(t, "UPDATE node_tenants SET lifecycle='active' WHERE tenant_id=$1", a.record.ID.String())
	f.ownerExec(t, "UPDATE node_scheduled_jobs SET failure_notice_pending=false WHERE tenant_id=$1", a.record.ID.String())
	wantDue(t, "notice settled", f.dueWork(t, "poll-h", now), nil)

	// Invitations: a pending job; not a settled one.
	f.ownerExec(t, `INSERT INTO node_calendar_invitations(tenant_id,account_id,message_id,invitation_id,uid,invitation) VALUES($1,$2,'message-1','inv-1','uid-1','\x00')`,
		b.record.ID.String(), b.account.String())
	f.ownerExec(t, `INSERT INTO node_calendar_invitation_jobs(tenant_id,account_id,invitation_id,message_id,state) VALUES($1,$2,'inv-1','message-1','pending')`,
		b.record.ID.String(), b.account.String())
	wantDue(t, "invitation job pending", f.dueWork(t, "poll-h", now), map[tenant.ID]duework.Work{b.record.ID: duework.Invitations})
	f.ownerExec(t, "UPDATE node_calendar_invitation_jobs SET state='done' WHERE tenant_id=$1", b.record.ID.String())
	wantDue(t, "invitation job done", f.dueWork(t, "poll-h", now), nil)

	// Trust: an offer whose MAC key outlived its expiry, and one a day past
	// it; not an unexpired offer, nor a wiped one within its day.
	offer := func(tenant isolationTenant, expires time.Time, mac []byte) {
		t.Helper()
		f.ownerExec(t, `INSERT INTO node_join_offers(tenant_id,offer_id,account_id,creator_device_id,operator,offer_wire,mac_key,expires_at) VALUES($1,$2,$3,$4,false,'\x01',$5,$6)`,
			tenant.record.ID.String(), uuid.NewString(), tenant.account.String(), uuid.NewString(), mac, expires)
	}
	live, wiped := make([]byte, 32), make([]byte, 32)
	live[0] = 1
	offer(a, now.Add(time.Minute), live)
	offer(b, now.Add(-time.Hour), wiped)
	wantDue(t, "offers not due", f.dueWork(t, "poll-h", now), nil)
	wantDue(t, "MAC key past its expiry", f.dueWork(t, "poll-h", now.Add(2*time.Minute)), map[tenant.ID]duework.Work{a.record.ID: duework.Trust})
	offer(b, now.Add(-25*time.Hour), wiped)
	wantDue(t, "a day past the expiry", f.dueWork(t, "poll-h", now.Add(2*time.Minute)), map[tenant.ID]duework.Work{a.record.ID: duework.Trust, b.record.ID: duework.Trust})
	f.ownerExec(t, "DELETE FROM node_join_offers")

	// SearchRebuild: a queued rebuild.
	f.ownerExec(t, "INSERT INTO node_search_rebuilds(tenant_id,account_id,logical_mailbox,target) VALUES($1,$2,$3,3)", a.record.ID.String(), a.account.String(), a.mailbox.Bytes())
	wantDue(t, "rebuild queued", f.dueWork(t, "poll-h", now), map[tenant.ID]duework.Work{a.record.ID: duework.SearchRebuild})
	wantDue(t, "another holder", f.dueWork(t, "poll-nobody", now), nil)
	f.ownerExec(t, "DELETE FROM node_search_rebuilds")
	wantDue(t, "rebuild done", f.dueWork(t, "poll-h", now), nil)
}

// TestLiveDueWorkTenantsReachesNewWorkPastTenantsThatStayDue: 2,000 held
// tenants whose work stays due (a join offer whose MAC key is never wiped)
// fill more than one capped answer; a tenant with new work that sorts after
// all of them is still woken within two rounds, because each round continues
// after the last tenant of a full answer, and every stuck tenant is reached
// too.
func TestLiveDueWorkTenantsReachesNewWorkPastTenantsThatStayDue(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	const holder, stuck = "fair-h", 2000
	f.ownerExec(t, `INSERT INTO node_tenants(tenant_id, origin) SELECT gen_random_uuid(), 'https://stuck-' || i || '.cell.test:8443' FROM generate_series(1, $1) i`, stuck)
	// The fresh tenant sorts after every stuck one: an answer that always
	// started from the lowest ID would never reach it.
	fresh := tenant.ID(uuid.MustParse("ffffffff-ffff-4fff-bfff-ffffffffffff"))
	f.ownerExec(t, `INSERT INTO node_tenants(tenant_id, origin) VALUES($1, 'https://fresh.cell.test:8443')`, fresh.String())
	f.ownerExec(t, `INSERT INTO node_tenant_runtime_leases(tenant_id, holder, address, fence, expires_at)
		SELECT tenant_id, $1, 'https://fair.cell.test', 1, now() + interval '1 hour' FROM node_tenants WHERE origin LIKE 'https://stuck-%' OR tenant_id = $2`, holder, fresh.String())
	offer := `INSERT INTO node_join_offers(tenant_id, offer_id, account_id, creator_device_id, operator, offer_wire, mac_key, expires_at)
		SELECT tenant_id, gen_random_uuid(), gen_random_uuid(), gen_random_uuid(), false, '\x01'::bytea, decode(repeat('11', 32), 'hex'), now() - interval '1 minute' FROM node_tenants WHERE `
	f.ownerExec(t, offer+`origin LIKE 'https://stuck-%'`)

	woken := map[tenant.ID]int{}
	round := 0
	dispatcher := &duework.Dispatcher{
		Tenants: func(ctx context.Context, now time.Time, after tenant.ID, limit int) ([]duework.Due, error) {
			return f.runtime.DueWorkTenants(ctx, holder, now, after, limit)
		},
		Wake: func(id tenant.ID, work duework.Work) bool {
			if _, seen := woken[id]; !seen {
				woken[id] = round
			}
			return true
		},
	}
	runRound := func() time.Duration {
		t.Helper()
		round++
		started := time.Now()
		if err := dispatcher.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
		return time.Since(started)
	}
	runRound()
	// New work arrives at the fresh tenant after the first round.
	f.ownerExec(t, offer+`tenant_id = $1`, fresh.String())
	elapsed := runRound()
	if got, ok := woken[fresh]; !ok || got > 2 {
		t.Fatalf("the fresh tenant's new work was woken in round %d (%v), want within 2 rounds", got, ok)
	}
	if len(woken) != stuck+1 {
		t.Fatalf("two rounds woke %d tenants, want all %d due", len(woken), stuck+1)
	}
	t.Logf("2,001 due: the fresh tenant woken in round %d; a round took %v", woken[fresh], elapsed)
}

// TestLiveDueWorkTenantsFindsAttachmentMaintenanceWork: duework.Attachments
// (4096) is due for a hydrating claim whose lease expired with no publish, a
// publish whose lease expired, and a blob whose delete_after passed, and not
// before.
func TestLiveDueWorkTenantsFindsAttachmentMaintenanceWork(t *testing.T) {
	f := newTenantIsolationLive(t)
	ctx := context.Background()
	const holder = "attach-h"
	a := f.a
	f.ownerExec(t, `INSERT INTO node_tenant_runtime_leases(tenant_id, holder, address, fence, expires_at) VALUES($1, $2, 'https://attach.cell.test', 1, now() + interval '1 hour')`, a.record.ID.String(), holder)
	due := func(step string, want bool) {
		t.Helper()
		got := f.dueWork(t, holder, time.Now().UTC())[a.record.ID]&duework.Attachments != 0
		if got != want {
			t.Fatalf("%s: attachment work due = %v, want %v", step, got, want)
		}
		if other := f.dueWork(t, "attach-nobody", time.Now().UTC()); len(other) != 0 {
			t.Fatalf("%s: another holder sees %v", step, other)
		}
	}
	ownerTx := func(statements ...string) {
		t.Helper()
		tx, err := f.owner.raw.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		for _, statement := range statements {
			if _, err := tx.Exec(ctx, statement, a.record.ID.String(), a.account.String()); err != nil {
				t.Fatalf("%s: %v", statement, err)
			}
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit: %v", err)
		}
	}
	const (
		reserved = 52428800
		stage    = `'\x0102030405060708090a0b0c0d0e0f10'::bytea`
		blob     = `decode(repeat('ab', 32), 'hex')`
	)
	mailbox := fmt.Sprintf(`'\x%x'::bytea`, a.mailbox.Bytes())
	blobColumns := `tenant_id, account_id, blob_id, plaintext_digest, plaintext_size, ciphertext_digest, ciphertext_size, format, chunk_size,
		object_id, nonce_prefix, canonical_wrap_nonce, canonical_wrapped_data_key, backend_kind, backend_version`
	blobValues := `$1, $2, ` + blob + `, decode(repeat('01', 32), 'hex'), 10, decode(repeat('02', 32), 'hex'), 100, 1, 1048576,
		decode(repeat('03', 32), 'hex'), '\x04040404'::bytea, decode(repeat('05', 12), 'hex'), decode(repeat('06',56),'hex'), 'filesystem', ''`

	due("nothing", false)
	// A live hydrating claim.
	ownerTx(
		fmt.Sprintf(`INSERT INTO node_attachment_quota(tenant_id, account_id, limit_bytes, used_bytes, reserved_bytes) VALUES($1, $2, 1073741824, 0, %d)`, reserved),
		fmt.Sprintf(`UPDATE node_attachment_bindings SET state='hydrating', claim_token='\x11111111111111111111111111111111'::bytea, claim_started_at=now(), lease_expires_at=now() + interval '10 minutes',
			reserved_bytes=%d, captured_provider_mailbox_id='inbox', captured_provider_epoch=1, captured_provider_raw_id='raw-1', captured_projection_revision=1
			WHERE tenant_id=$1 AND account_id=$2 AND logical_mailbox=%s AND message_id='message-1'`, reserved, mailbox),
	)
	due("claim leased", false)
	f.ownerExec(t, "UPDATE node_attachment_bindings SET lease_expires_at=now() - interval '1 second' WHERE tenant_id=$1 AND state='hydrating'", a.record.ID.String())
	due("claim lease expired", true)
	// Its publish is in flight: the claim is not released while the publish
	// is leased.
	ownerTx(
		`UPDATE node_attachment_bindings SET stage_id=`+stage+` WHERE tenant_id=$1 AND account_id=$2 AND state='hydrating'`,
		`INSERT INTO node_attachment_blobs(`+blobColumns+`, stage_id, state, publish_token, lease_expires_at, hard_deadline)
			VALUES(`+blobValues+`, `+stage+`, 'publishing', '\x22222222222222222222222222222222'::bytea, now() + interval '5 minutes', now() + interval '1 hour')`,
	)
	due("publish leased", false)
	f.ownerExec(t, "UPDATE node_attachment_blobs SET lease_expires_at=now() - interval '1 second' WHERE tenant_id=$1 AND state='publishing'", a.record.ID.String())
	due("publish lease expired", true)
	// The publish is gone, the claim released; a blob waits for its delete.
	ownerTx(
		`DELETE FROM node_attachment_blobs WHERE tenant_id=$1 AND account_id=$2`,
		`UPDATE node_attachment_bindings SET state='remote', claim_token=NULL, claim_started_at=NULL, lease_expires_at=NULL, reserved_bytes=0, stage_id=NULL,
			captured_provider_mailbox_id=NULL, captured_provider_epoch=NULL, captured_provider_raw_id=NULL, captured_projection_revision=NULL
			WHERE tenant_id=$1 AND account_id=$2 AND state='hydrating'`,
		`UPDATE node_attachment_quota SET used_bytes=10, reserved_bytes=0 WHERE tenant_id=$1 AND account_id=$2`,
		`INSERT INTO node_attachment_blobs(`+blobColumns+`, state, delete_after, hard_deadline)
			VALUES(`+blobValues+`, 'deleting', now() + interval '1 hour', now() + interval '2 hours')`,
	)
	due("delete not due yet", false)
	f.ownerExec(t, "UPDATE node_attachment_blobs SET delete_after=now() - interval '1 second' WHERE tenant_id=$1 AND state='deleting'", a.record.ID.String())
	due("delete due", true)
}
