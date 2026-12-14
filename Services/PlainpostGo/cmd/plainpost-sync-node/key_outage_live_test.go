package main

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/duework"
	"github.com/allhappy-labs/plainpost/services/internal/node/ingest"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduledmail"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// fakeSMTP is the outage test's provider: it accepts every submission and
// counts each one by its tenant (from the context) and operation ID
// (scheduled_send:<job>).
type fakeSMTP struct {
	mu   sync.Mutex
	sent map[string]int
}

func (s *fakeSMTP) Run(ctx context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, op provider.Operation) (provider.OperationOutcome, error) {
	if op.Kind != provider.OperationSubmit || op.Submit == nil {
		return provider.OperationOutcome{}, fmt.Errorf("fake SMTP: unexpected operation %q", op.Kind)
	}
	id, ok := tenant.IDFrom(ctx)
	if !ok {
		return provider.OperationOutcome{}, fmt.Errorf("fake SMTP: no tenant in the send's context")
	}
	s.mu.Lock()
	s.sent[id.String()+"/"+op.ID]++
	s.mu.Unlock()
	return provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeAccepted, SentCopy: provider.SentCopyProviderManaged}, nil
}

func (s *fakeSMTP) counts() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]int{}
	for id, n := range s.sent {
		out[id] = n
	}
	return out
}

// keptDraftCleanup leaves a sent draft's Drafts copy alone: there is no
// provider mailbox behind the fake SMTP.
type keptDraftCleanup struct{}

func (keptDraftCleanup) EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, mutation.DraftCleanupExpectation) error {
	return nil
}

// useFakeSMTP makes every platform built from now on send scheduled mail
// through smtp.
func useFakeSMTP(t *testing.T, smtp *fakeSMTP) {
	t.Helper()
	previous := scheduledMailDependencies
	scheduledMailDependencies = func(dependencies scheduledmail.Dependencies) scheduledmail.Dependencies {
		dependencies.Runner, dependencies.Cleanup = smtp, keptDraftCleanup{}
		return dependencies
	}
	t.Cleanup(func() { scheduledMailDependencies = previous })
}

// genesis activates the tenant's account through live.
func (live *multiTenantProcessLive) genesis(t *testing.T, tenantCase multiTenantTenant) identity.AccountID {
	t.Helper()
	node := live.waitLocal(t, tenantCase.record.ID)
	body, account := nodeAccountGenesisBodyFor(t, tenantCase.identity, tenantCase.credential.CapabilityID, tenantCase.record.Origin)
	var response *http.Response
	waitForTenant(t, 30*time.Second, "the genesis", func() bool {
		response = live.post(t, tenantCase.host, "/v1/bootstrap/genesis", tenantCase.credential, body)
		if response.StatusCode == http.StatusOK {
			return true
		}
		_ = response.Body.Close()
		return response.StatusCode != http.StatusNotFound
	})
	result, _ := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("genesis for %s = %d %s", tenantCase.host, response.StatusCode, result)
	}
	waitForTenant(t, 30*time.Second, "the activated account", func() bool {
		got, active := node.Account()
		return active && got == account
	})
	return account
}

// outageJobs is one tenant's jobs: a scheduled_send and a follow_up.
type outageJobs struct {
	tenant   tenant.ID
	account  identity.AccountID
	send     string
	followUp string
}

// scheduleOutageJobs saves two filed drafts in the tenant and schedules a
// send of one and a reminder for the other, both due at due, through the
// fixture's repository and the real handlers' schedule checks.
func (f *multiTenantLive) scheduleOutageJobs(t *testing.T, id tenant.ID, account identity.AccountID, seed byte, due time.Time, registry *scheduler.Registry) outageJobs {
	t.Helper()
	ctx := tenant.WithID(context.Background(), id)
	logical, err := identity.NewLogicalMailboxID([]byte(strings.Repeat(string(rune('a'+seed%26)), 32)))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.runtime.EnsureProviderMailbox(ctx, account, logical, "Drafts", 1); err != nil {
		t.Fatal(err)
	}
	for index, draftID := range []string{"outage-send", "outage-remind"} {
		rfc := []byte("Message-ID: <" + draftID + "@plainpost.local>\r\nFrom: me@example.test\r\nTo: Ada <ada@example.test>\r\nSubject: Plans\r\n\r\nsealed body")
		digest := mail.Digest(rfc)
		ref := mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}, RawID: fmt.Sprint(41 + index)}
		draft := mail.Draft{ID: mail.DraftID(draftID), Revision: 1, Subject: "Plans", Body: "sealed body", UpdatedAt: time.Now().UTC().Truncate(time.Second), LogicalMailbox: logical,
			From: []mail.Address{{Mailbox: "me@example.test"}}, To: []mail.Address{{DisplayName: "Ada Lovelace", Mailbox: "ada@example.test"}},
			RFCMessageID: "<" + draftID + "@plainpost.local>", RFC5322: rfc, ContentDigest: digest[:], ProviderRef: &ref, SyncState: mail.DraftAppended}
		if err := f.runtime.SaveDraft(ctx, account, draft, 0); err != nil {
			t.Fatalf("SaveDraft(%s): %v", draftID, err)
		}
	}
	device, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000802")
	if err != nil {
		t.Fatal(err)
	}
	jobs := outageJobs{tenant: id, account: account, send: "outage-send-job", followUp: "outage-follow-up-job"}
	for _, job := range []struct{ id, kind, payload string }{
		{jobs.send, scheduler.KindScheduledSend, `{"draft_id":"outage-send","to":["Ada Lovelace <ada@example.test>"],"subject":"Plans"}`},
		{jobs.followUp, scheduler.KindFollowUp, `{"follow_up_id":"f1","draft_id":"outage-remind","alerts":true,"sent":true,"to":["Ada Lovelace <ada@example.test>"],"subject":"Plans"}`},
	} {
		op := scheduler.SignedOperation{IdempotencyKey: "op-" + job.id, Digest: sha256.Sum256([]byte(job.id)), Device: device, LogicalMailbox: logical, AuthorityEpoch: 1,
			Operation: scheduler.OperationSchedule, JobID: job.id, JobKind: job.kind, DueAt: &due, Payload: []byte(job.payload)}
		if result, err := f.runtime.ApplyScheduledJobOperation(ctx, account, op, registry); err != nil || result.State != scheduler.ResultApplied {
			t.Fatalf("schedule %s = %#v, %v", job.id, result, err)
		}
	}
	return jobs
}

// outageJobRow is a job's row as the owner reads it.
type outageJobRow struct {
	state      string
	attempts   int
	dueAt      time.Time
	executedAt *time.Time
	lateBy     *int64
}

func (f *multiTenantLive) outageJob(t *testing.T, jobs outageJobs, id string) outageJobRow {
	t.Helper()
	var row outageJobRow
	if err := f.base.QueryRow(context.Background(), "SELECT state, attempts, due_at, executed_at, late_by_seconds FROM "+schemaOf(t, f.ownerURL)+".node_scheduled_jobs WHERE tenant_id=$1 AND account_id=$2 AND id=$3",
		jobs.tenant.String(), jobs.account.String(), id).Scan(&row.state, &row.attempts, &row.dueAt, &row.executedAt, &row.lateBy); err != nil {
		t.Fatalf("job %s: %v", id, err)
	}
	return row
}

// §15: OpenBao is unreachable for longer than the key cache. A (active, its
// key cached on p1) stops once its key expires and keeps its lease; B (its
// tenure just moved to p2, whose cache is cold) is not activated and its
// lease is held. Every job due meanwhile waits, without failing or spending
// a second attempt; once Transit answers both tenants activate, every job
// is done after the outage, and each message is sent exactly once.
func TestLiveOpenBaoOutageLongerThanCacheDelaysJobs(t *testing.T) {
	const (
		cacheTTL     = 2 * time.Second
		refreshAfter = time.Second
		outage       = 8 * time.Second // several times the cache
		dueAfter     = 4 * time.Second // into the outage, after A's key expired
	)
	shortenTenantRestart(t)
	smtp := &fakeSMTP{sent: map[string]int{}}
	useFakeSMTP(t, smtp)
	f := newMultiTenantLive(t)
	keys := f.useOpenBaoCache(t, cacheTTL, refreshAfter)
	a := f.createTenant(t, "a-outage-jobs.tail0000.ts.net:443", 0x81)
	b := f.createTenant(t, "b-outage-jobs.tail0000.ts.net:443", 0x91)
	p1 := f.startProcess(t, f.config(t), nil)
	p1.waitReady(t)
	accountA, accountB := p1.genesis(t, a), p1.genesis(t, b)
	p2 := f.startProcess(t, f.config(t), nil)
	p2.waitReady(t)

	// The schedule checks are the real handlers' (they read the drafts).
	registry := scheduler.NewRegistry()
	scheduledmail.Register(registry, ingest.NewRegistry(), scheduledmail.Dependencies{Repository: f.runtime, Runner: smtp, Cleanup: keptDraftCleanup{},
		Events: notification.EventPublisher{Sealer: f.runtime.ContentSealer()}, Now: time.Now})
	down := time.Now().Add(500 * time.Millisecond)
	due := down.Add(dueAfter)
	jobsA := f.scheduleOutageJobs(t, a.record.ID, accountA, 1, due, registry)
	jobsB := f.scheduleOutageJobs(t, b.record.ID, accountB, 2, due, registry)
	all := []struct {
		jobs outageJobs
		id   string
	}{{jobsA, jobsA.send}, {jobsA, jobsA.followUp}, {jobsB, jobsB.send}, {jobsB, jobsB.followUp}}

	// Watch every job and both leases for the whole test (no t.Fatal off the
	// test goroutine: a failed read is a violation too).
	schema := schemaOf(t, f.ownerURL)
	var watchMu sync.Mutex
	var violations []string
	violate := func(format string, args ...any) {
		watchMu.Lock()
		violations = append(violations, fmt.Sprintf(format, args...))
		watchMu.Unlock()
	}
	var transitUp atomic.Bool
	watchCtx, stopWatch := context.WithCancel(context.Background())
	watchDone := make(chan struct{})
	bMoved := make(chan struct{})
	go func() {
		defer close(watchDone)
		for watchCtx.Err() == nil {
			for _, job := range all {
				var state string
				var attempts int
				if err := f.base.QueryRow(watchCtx, "SELECT state, attempts FROM "+schema+".node_scheduled_jobs WHERE tenant_id=$1 AND account_id=$2 AND id=$3",
					job.jobs.tenant.String(), job.jobs.account.String(), job.id).Scan(&state, &attempts); err != nil {
					if watchCtx.Err() == nil {
						violate("read %s: %v", job.id, err)
					}
					continue
				}
				if state == "failed" || attempts > 1 {
					violate("%s/%s: %s, %d attempts", job.jobs.tenant, job.id, state, attempts)
				}
				// Read after the row: a row seen before Transit was asked to
				// come back is still scheduled.
				if state != "scheduled" && !transitUp.Load() {
					violate("%s/%s left scheduled (%s) during the outage", job.jobs.tenant, job.id, state)
				}
			}
			select {
			case <-bMoved:
				// The leaser renews each held tenure every round.
				for _, held := range []struct {
					id     tenant.ID
					holder string
				}{{a.record.ID, p1.process.holder}, {b.record.ID, p2.process.holder}} {
					var holder string
					var live bool
					if err := f.base.QueryRow(watchCtx, "SELECT holder, expires_at > now() FROM "+schema+".node_tenant_runtime_leases WHERE tenant_id = $1", held.id.String()).Scan(&holder, &live); err != nil {
						if watchCtx.Err() == nil {
							violate("read lease: %v", err)
						}
						continue
					}
					if holder != held.holder || !live {
						violate("lease of %s: holder %q live=%t, want %q held", held.id, holder, live, held.holder)
					}
				}
			default:
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	t.Cleanup(func() { stopWatch(); <-watchDone })

	// The outage. B's tenure moves to p2 at the same time, so B is cold.
	time.Sleep(time.Until(down))
	keys.transit.SetDown(true)
	down = time.Now()
	if _, err := f.base.Exec(context.Background(), `UPDATE `+schemaOf(t, f.ownerURL)+`.node_tenant_runtime_leases
SET holder = $1, address = $2, fence = fence + 1, expires_at = now() + interval '3 seconds' WHERE tenant_id = $3`, p2.process.holder, p2.cfg.CellAdvertiseURL, b.record.ID.String()); err != nil {
		t.Fatal(err)
	}
	close(bMoved)
	waitForTenant(t, time.Until(due)-200*time.Millisecond, "A to stop once its cached key expired", func() bool {
		_, local := p1.process.registry.Local(a.record.ID)
		return !local
	})
	waitForTenant(t, time.Until(due), "B to leave p1", func() bool {
		_, local := p1.process.registry.Local(b.record.ID)
		return !local
	})
	time.Sleep(time.Until(due.Add(time.Second)))
	for _, process := range []*multiTenantProcessLive{p1, p2} {
		for _, id := range []tenant.ID{a.record.ID, b.record.ID} {
			if _, local := process.process.registry.Local(id); local {
				t.Fatalf("a tenant runs without its key during the outage")
			}
		}
	}
	// The dispatcher still finds each held tenant's due work every round.
	for _, check := range []struct {
		process *multiTenantProcessLive
		id      tenant.ID
	}{{p1, a.record.ID}, {p2, b.record.ID}} {
		due, err := check.process.process.dispatcher.Tenants(context.Background(), time.Now(), tenant.ID{}, 16)
		if err != nil || !slices.ContainsFunc(due, func(entry duework.Due) bool { return entry.Tenant == check.id && entry.Work&duework.Jobs != 0 }) {
			t.Fatalf("dispatcher due tenants = %v, %v; want the held tenant with due jobs", due, err)
		}
	}
	for _, job := range all {
		if row := f.outageJob(t, job.jobs, job.id); row.state != "scheduled" || row.attempts != 0 {
			t.Fatalf("%s during the outage = %s, %d attempts; want scheduled, none spent", job.id, row.state, row.attempts)
		}
	}
	if len(smtp.counts()) != 0 {
		t.Fatal("a message was sent during the outage")
	}
	time.Sleep(time.Until(down.Add(outage)))

	transitUp.Store(true)
	keys.transit.SetDown(false)
	up := time.Now()
	p1.waitLocal(t, a.record.ID)
	p2.waitLocal(t, b.record.ID)
	waitForTenant(t, 120*time.Second, "every job to be done", func() bool {
		for _, job := range all {
			if f.outageJob(t, job.jobs, job.id).state != "done" {
				return false
			}
		}
		return true
	})
	stopWatch()
	<-watchDone
	watchMu.Lock()
	if len(violations) > 0 {
		t.Errorf("during the test: %q", violations)
	}
	watchMu.Unlock()
	waited := up.Sub(due)
	for _, job := range all {
		row := f.outageJob(t, job.jobs, job.id)
		if row.attempts != 1 || row.executedAt == nil {
			t.Errorf("%s = %d attempts, executed %v; want one run", job.id, row.attempts, row.executedAt)
			continue
		}
		// The database and this process share a clock up to a little skew.
		late := row.executedAt.Sub(row.dueAt)
		if late < waited-time.Second {
			t.Errorf("%s ran %v after its due time, want at least the %v it waited for the key", job.id, late, waited)
		}
		// late_by_seconds is recorded past scheduler.LateThreshold only; when
		// it is, it covers the wait.
		if row.lateBy != nil && time.Duration(*row.lateBy)*time.Second < waited-time.Second {
			t.Errorf("%s late_by_seconds = %d, want at least %v", job.id, *row.lateBy, waited)
		}
	}
	sent := smtp.counts()
	for _, id := range []string{a.record.ID.String() + "/" + scheduler.KindScheduledSend + ":" + jobsA.send, b.record.ID.String() + "/" + scheduler.KindScheduledSend + ":" + jobsB.send} {
		if sent[id] != 1 {
			t.Errorf("fake SMTP submissions = %v; want %s exactly once", sent, id)
		}
	}
	if len(sent) != 2 {
		t.Errorf("fake SMTP submissions = %v; want the two scheduled sends", sent)
	}
}
