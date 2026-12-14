package postgres

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

var _ notification.Outbox = (*NotificationOutbox)(nil)

// TestNotificationOutboxMigrationIsOpaque prevents the Node durable retry
// queue from quietly retaining projection content, provider identities, or
// routing endpoints outside the authenticated ciphertext envelope.
func TestNotificationOutboxMigrationIsOpaque(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	if len(migrations) < 22 || migrations[19].name != "0020_notification_outbox.sql" {
		got := ""
		if len(migrations) > 0 {
			got = migrations[len(migrations)-1].name
		}
		t.Fatalf("notification migration = %d/%q, want 22/0020_notification_outbox.sql", len(migrations), got)
	}
	contents := strings.ToLower(string(migrations[19].contents))
	for _, required := range []string{
		"create table node_notification_publications",
		"create table node_notification_envelopes",
		"recipient_set_digest bytea not null check (octet_length(recipient_set_digest) = 32)",
		"envelope bytea not null check (octet_length(envelope) between 1 and 4096)",
		"envelope_digest bytea not null check (octet_length(envelope_digest) = 32)",
		"outcome text",
	} {
		if !strings.Contains(contents, required) {
			t.Fatalf("notification outbox migration omits %q", required)
		}
	}
	for _, forbidden := range []string{"sender", "subject", "preview", "body", "provider_mailbox", "message_id", "endpoint", "token", "credential", "raw_error"} {
		if strings.Contains(contents, forbidden) {
			t.Fatalf("notification outbox migration retains forbidden %q", forbidden)
		}
	}
}

func TestProducerNeutralNotificationEnvelopeMigrationIsCleanBreak(t *testing.T) {
	migrations, err := loadNodeMigrations(embeddedNodeMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	var found string
	for _, migration := range migrations {
		if migration.name == "0026_producer_neutral_notification_envelopes.sql" {
			found = strings.ToLower(string(migration.contents))
			break
		}
	}
	if found == "" {
		t.Fatal("producer-neutral notification migration is missing")
	}
	for _, required := range []string{
		"delete from node_notification_envelopes",
		"rename column node_id to producer_device_id",
		"add column logical_mailbox_id bytea not null",
		"add column producer_generation bigint not null",
		"octet_length(logical_mailbox_id) = 32",
		"producer_generation > 0",
	} {
		if !strings.Contains(found, required) {
			t.Fatalf("producer-neutral migration omits %q", required)
		}
	}
	if strings.Contains(found, "node_id uuid") {
		t.Fatal("producer-neutral migration recreates node_id storage")
	}
}

// TestLiveNotificationOutboxClaimsAndFencesExactCiphertext proves the Node
// adapter writes before I/O, replays exact ciphertext after a restart-sized
// claim, and rejects an obsolete lease generation.
func TestLiveNotificationOutboxClaimsAndFencesExactCiphertext(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 7001}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	prepared, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) {
		return livePrepared(key, item), nil
	})
	if err != nil || len(prepared.Envelopes) != 1 || string(prepared.Envelopes[0].Envelope) != string(item.Envelope) {
		t.Fatalf("Prepare err=%v envelopes=%d", err, len(prepared.Envelopes))
	}
	var firstLease, staleLease [16]byte
	firstLease[0], staleLease[0] = 1, 2
	claimed, err := outbox.Claim(context.Background(), key, firstLease, 1)
	if err != nil || len(claimed.Envelopes) != 1 || string(claimed.Envelopes[0].Envelope) != string(item.Envelope) || claimed.Envelopes[0].Lease != firstLease {
		t.Fatalf("Claim err=%v envelopes=%d", err, len(claimed.Envelopes))
	}
	if _, err := outbox.Mark(context.Background(), notification.DeliveryUpdate{Key: key, Digest: item.Digest, Lease: staleLease, Outcome: notification.OutcomeAccepted}); err == nil {
		t.Fatal("stale lease Mark succeeded")
	}
	effective, err := outbox.Mark(context.Background(), notification.DeliveryUpdate{Key: key, Digest: item.Digest, Lease: firstLease, Outcome: notification.OutcomeAccepted})
	if err != nil || effective != notification.OutcomeAccepted {
		t.Fatalf("Mark = %q, %v", effective, err)
	}
	terminal, err := outbox.Claim(context.Background(), key, staleLease, 1)
	if err != nil || !terminal.Terminal || len(terminal.Envelopes) != 0 {
		t.Fatalf("terminal Claim err=%v terminal=%t envelopes=%d", err, terminal.Terminal, len(terminal.Envelopes))
	}
}

func TestLiveNotificationOutboxRejectsTamperedTerminalPublication(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 7002}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	if _, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) {
		return livePrepared(key, item), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(context.Background(), "UPDATE node_notification_publications SET terminal=true WHERE account_id=$1 AND revision=$2", key.Account.String(), int64(key.Revision)); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) {
		return notification.PreparedBatch{}, nil
	}); err == nil {
		t.Fatal("tampered terminal publication replay succeeded")
	}
	var lease notification.Lease
	lease[0] = 3
	claimed, err := outbox.Claim(context.Background(), key, lease, 1)
	if err != nil || claimed.Terminal || len(claimed.Envelopes) != 1 {
		t.Fatalf("tampered terminal claim terminal=%t envelopes=%d err=%v", claimed.Terminal, len(claimed.Envelopes), err)
	}
}

// TestLiveNotificationOutboxLeaseExpiryAndAttemptExhaustion covers the two
// restart boundaries the worker relies on: a stale completion cannot win a
// newer lease, and the twenty-fourth retry is terminalized without I/O.
func TestLiveNotificationOutboxLeaseExpiryAndAttemptExhaustion(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 7003}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	if _, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) {
		return livePrepared(key, item), nil
	}); err != nil {
		t.Fatal(err)
	}
	var firstLease, laterLease notification.Lease
	firstLease[0], laterLease[0] = 4, 5
	claimed, err := outbox.Claim(context.Background(), key, firstLease, 1)
	if err != nil || len(claimed.Envelopes) != 1 {
		t.Fatalf("initial claim err=%v envelopes=%d", err, len(claimed.Envelopes))
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET lease_until=clock_timestamp()-interval '1 second' WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.Mark(context.Background(), notification.DeliveryUpdate{Key: key, Digest: item.Digest, Lease: firstLease, Outcome: notification.OutcomeAccepted}); err == nil {
		t.Fatal("expired lease Mark succeeded")
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET outcome='retryable',attempts=24,available_at=clock_timestamp(),lease_generation=NULL,lease_until=NULL,completed_at=NULL WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)); err != nil {
		t.Fatal(err)
	}
	terminal, err := outbox.Claim(context.Background(), key, laterLease, 1)
	if err != nil || !terminal.Terminal || len(terminal.Envelopes) != 0 {
		t.Fatalf("exhausted claim terminal=%t envelopes=%d err=%v", terminal.Terminal, len(terminal.Envelopes), err)
	}
}

// TestLiveNotificationOutboxClaimUsesDatabaseLeaseClock proves an individual
// worker clock cannot steal a current PostgreSQL lease or suppress due work.
func TestLiveNotificationOutboxClaimUsesDatabaseLeaseClock(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	activeKey := notification.PublicationKey{Account: liveAccount, Revision: 7008}
	activeItem := liveNotificationStoredEnvelopeWithLabel(t, liveAccount, "db-clock-active")
	if _, err := outbox.Prepare(context.Background(), activeKey, func() (notification.PreparedBatch, error) { return livePrepared(activeKey, activeItem), nil }); err != nil {
		t.Fatal(err)
	}
	var firstLease, stolenLease notification.Lease
	firstLease[0], stolenLease[0] = 41, 42
	if batch, err := outbox.Claim(context.Background(), activeKey, firstLease, 1); err != nil || len(batch.Envelopes) != 1 {
		t.Fatalf("initial active claim rows=%d err=%v", len(batch.Envelopes), err)
	}
	if batch, err := outbox.Claim(context.Background(), activeKey, stolenLease, 1); err != nil || batch.Terminal || len(batch.Envelopes) != 0 {
		t.Fatalf("future clock stole active lease terminal=%t rows=%d err=%v", batch.Terminal, len(batch.Envelopes), err)
	}
	var activeGeneration []byte
	if err := repository.pool.QueryRow(context.Background(), `SELECT lease_generation FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2 AND envelope_digest=$3`, activeKey.Account.String(), int64(activeKey.Revision), activeItem.Digest[:]).Scan(&activeGeneration); err != nil || string(activeGeneration) != string(firstLease[:]) {
		t.Fatalf("active lease generation changed match=%t err=%v", string(activeGeneration) == string(firstLease[:]), err)
	}
	dueKey := notification.PublicationKey{Account: liveAccount, Revision: 7009}
	dueItem := liveNotificationStoredEnvelopeWithLabel(t, liveAccount, "db-clock-due")
	if _, err := outbox.Prepare(context.Background(), dueKey, func() (notification.PreparedBatch, error) { return livePrepared(dueKey, dueItem), nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET available_at=clock_timestamp()-interval '1 second' WHERE account_id=$1 AND revision=$2`, dueKey.Account.String(), int64(dueKey.Revision)); err != nil {
		t.Fatal(err)
	}
	var dueLease notification.Lease
	dueLease[0] = 43
	if batch, err := outbox.Claim(context.Background(), dueKey, dueLease, 1); err != nil || len(batch.Envelopes) != 1 || batch.Envelopes[0].Digest != dueItem.Digest || batch.Envelopes[0].Lease != dueLease {
		t.Fatalf("past clock suppressed due work rows=%d exact=%t err=%v", len(batch.Envelopes), len(batch.Envelopes) == 1 && batch.Envelopes[0].Digest == dueItem.Digest && batch.Envelopes[0].Lease == dueLease, err)
	}
}

func TestLiveNotificationOutboxSuppressesStableReplayAcrossRevisions(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	first := notification.PublicationKey{Account: liveAccount, Revision: 7004}
	second := notification.PublicationKey{Account: liveAccount, Revision: 7005}
	for _, key := range []notification.PublicationKey{first, second} {
		stored, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) {
			return livePrepared(key, item), nil
		})
		if err != nil {
			t.Fatalf("revision %d prepare: %v", key.Revision, err)
		}
		if key == first && (stored.Terminal || len(stored.Envelopes) != 1) {
			t.Fatalf("first replay row terminal=%t envelopes=%d", stored.Terminal, len(stored.Envelopes))
		}
		if key == second && (!stored.Terminal || len(stored.Envelopes) != 0) {
			t.Fatalf("duplicate replay row terminal=%t envelopes=%d", stored.Terminal, len(stored.Envelopes))
		}
	}
}

func TestLiveNotificationOutboxConcurrentPrepareBuildsOnce(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 7006}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	start := make(chan struct{})
	results := make(chan notification.StoredBatch, 2)
	errs := make(chan error, 2)
	var builds int32
	for range 2 {
		go func() {
			<-start
			stored, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) {
				atomic.AddInt32(&builds, 1)
				return livePrepared(key, item), nil
			})
			results <- stored
			errs <- err
		}()
	}
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Prepare: %v", err)
		}
	}
	first, second := <-results, <-results
	if builds != 1 || len(first.Envelopes) != 1 || len(second.Envelopes) != 1 || string(first.Envelopes[0].Envelope) != string(second.Envelopes[0].Envelope) {
		t.Fatalf("concurrent prepare builds=%d exact=%t", builds, len(first.Envelopes) == 1 && len(second.Envelopes) == 1 && string(first.Envelopes[0].Envelope) == string(second.Envelopes[0].Envelope))
	}
}

func TestLiveNotificationOutboxExhaustionWaitsForActiveLease(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 7007}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	if _, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) {
		return livePrepared(key, item), nil
	}); err != nil {
		t.Fatal(err)
	}
	var active, later notification.Lease
	active[0], later[0] = 30, 31
	if _, err := outbox.Claim(context.Background(), key, active, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET attempts=24,outcome='retryable',available_at=clock_timestamp(),lease_until=clock_timestamp()+interval '1 minute' WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)); err != nil {
		t.Fatal(err)
	}
	busy, err := outbox.Claim(context.Background(), key, later, 1)
	if err != nil || busy.Terminal || len(busy.Envelopes) != 0 {
		t.Fatalf("active exhaustion terminal=%t rows=%d err=%v", busy.Terminal, len(busy.Envelopes), err)
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET lease_until=clock_timestamp()-interval '1 second' WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)); err != nil {
		t.Fatal(err)
	}
	terminal, err := outbox.Claim(context.Background(), key, later, 1)
	if err != nil || !terminal.Terminal {
		t.Fatalf("expired exhaustion terminal=%t err=%v", terminal.Terminal, err)
	}
}

func TestLiveNotificationOutboxRejectsTamperedReplayID(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 7009}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	if _, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) { return livePrepared(key, item), nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET replay_id=decode(repeat('00',32),'hex') WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)); err != nil {
		t.Fatal(err)
	}
	var lease notification.Lease
	lease[0] = 42
	if _, err := outbox.Claim(context.Background(), key, lease, 1); err == nil {
		t.Fatal("tampered replay_id claim succeeded")
	}
}

func TestLiveNotificationOutboxAttempt24LeaseMatrix(t *testing.T) {
	revision := uint64(7200)
	for _, outcome := range []string{"NULL", "'retryable'"} {
		for _, leaseState := range []string{"active", "expired", "absent"} {
			revision++
			caseRevision := revision
			t.Run(outcome+"/"+leaseState, func(t *testing.T) {
				repository, _ := liveRepository(t)
				outbox, err := repository.NewNotificationOutbox()
				if err != nil {
					t.Fatal(err)
				}
				key := notification.PublicationKey{Account: liveAccount, Revision: caseRevision}
				item := liveNotificationStoredEnvelope(t, liveAccount)
				if _, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) { return livePrepared(key, item), nil }); err != nil {
					t.Fatal(err)
				}
				leaseSQL := "NULL"
				if leaseState == "active" {
					leaseSQL = "decode(repeat('01',16),'hex')"
				}
				if leaseState == "expired" {
					leaseSQL = "decode(repeat('01',16),'hex')"
				}
				untilSQL := "NULL"
				if leaseState == "active" {
					untilSQL = "clock_timestamp()+interval '1 minute'"
				}
				if leaseState == "expired" {
					untilSQL = "clock_timestamp()-interval '1 second'"
				}
				if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET attempts=24,outcome=`+outcome+`,lease_generation=`+leaseSQL+`,lease_until=`+untilSQL+` WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)); err != nil {
					t.Fatal(err)
				}
				var lease notification.Lease
				lease[0] = 9
				batch, err := outbox.Claim(context.Background(), key, lease, 1)
				if err != nil {
					t.Fatal(err)
				}
				if leaseState == "active" {
					if batch.Terminal || len(batch.Envelopes) != 0 {
						t.Fatal("active attempt terminalized")
					}
					var got *string
					var generation []byte
					var leaseUntil, completedAt *time.Time
					var terminal bool
					if err := repository.pool.QueryRow(context.Background(), `SELECT outcome,lease_generation,lease_until,completed_at,(SELECT terminal FROM node_notification_publications WHERE account_id=$1 AND revision=$2) FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)).Scan(&got, &generation, &leaseUntil, &completedAt, &terminal); err != nil || terminal || (outcome == "NULL" && got != nil) || (outcome == "'retryable'" && (got == nil || *got != "retryable")) || string(generation) != string([]byte{1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1}) || leaseUntil == nil || !leaseUntil.After(time.Now().UTC()) || completedAt != nil {
						t.Fatalf("active state err=%v", err)
					}
					return
				}
				if !batch.Terminal || len(batch.Envelopes) != 0 {
					t.Fatal("expired/absent attempt not terminal")
				}
				var got string
				var completed bool
				var generation []byte
				var until *time.Time
				var terminal bool
				if err := repository.pool.QueryRow(context.Background(), `SELECT outcome,completed_at IS NOT NULL,lease_generation,lease_until,(SELECT terminal FROM node_notification_publications WHERE account_id=$1 AND revision=$2) FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)).Scan(&got, &completed, &generation, &until, &terminal); err != nil || got != "rejected" || !completed || generation != nil || until != nil || !terminal {
					t.Fatalf("terminal state err=%v", err)
				}
			})
		}
	}
}

func TestLiveNotificationOutboxMarkTwentyFourthRetryRejects(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	key := notification.PublicationKey{Account: liveAccount, Revision: 7301}
	item := liveNotificationStoredEnvelope(t, liveAccount)
	if _, err := outbox.Prepare(context.Background(), key, func() (notification.PreparedBatch, error) { return livePrepared(key, item), nil }); err != nil {
		t.Fatal(err)
	}
	var lease notification.Lease
	for i := range lease {
		lease[i] = 1
	}
	if _, err := repository.pool.Exec(context.Background(), `UPDATE node_notification_envelopes SET attempts=24,outcome='retryable',lease_generation=$3,lease_until=clock_timestamp()+interval '1 minute' WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision), lease[:]); err != nil {
		t.Fatal(err)
	}
	effective, err := outbox.Mark(context.Background(), notification.DeliveryUpdate{Key: key, Digest: item.Digest, Lease: lease, Outcome: notification.OutcomeRetryable})
	if err != nil || effective != notification.OutcomeRejected {
		t.Fatalf("mark=%q err=%v", effective, err)
	}
	var outcome string
	var completed bool
	var generation []byte
	var until *time.Time
	var terminal bool
	if err := repository.pool.QueryRow(context.Background(), `SELECT outcome,completed_at IS NOT NULL,lease_generation,lease_until,(SELECT terminal FROM node_notification_publications WHERE account_id=$1 AND revision=$2) FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2`, key.Account.String(), int64(key.Revision)).Scan(&outcome, &completed, &generation, &until, &terminal); err != nil || outcome != "rejected" || !completed || generation != nil || until != nil || !terminal {
		t.Fatalf("row err=%v", err)
	}
}

func TestLiveNotificationOutboxSuppressesOldRecipientAndClaimsNewRecipient(t *testing.T) {
	repository, _ := liveRepository(t)
	outbox, err := repository.NewNotificationOutbox()
	if err != nil {
		t.Fatal(err)
	}
	oldID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	newID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000004")
	nodeID, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	nodeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	makeItem := func(id identity.DeviceID, replay byte, trustRevision uint64, marker string) notification.StoredEnvelope {
		recipientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		var route, head, message, replayID, collapse [32]byte
		route[0] = replay
		head = sha256.Sum256([]byte(marker))
		message = sha256.Sum256([]byte("same-message"))
		replayID[0] = replay
		collapse[0] = replay
		input := notification.EnvelopeInput{Account: liveAccount, Recipient: notification.Recipient{DeviceID: id, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)}, NodeID: nodeID, LogicalMailboxID: identity.LogicalMailboxID([32]byte{4}), ProducerAssignmentGeneration: 1, TrustEpoch: 2, TrustRevision: trustRevision, TrustHead: head, PolicyVersion: 1, MessageDigest: message, ReplayID: replayID, CollapseDigest: collapse, IssuedAt: time.Now().UTC().Truncate(time.Second), Content: notification.Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "m", Sender: "s", Subject: "s", Preview: "p"}}
		wire, err := notification.SealEnvelope(context.Background(), rand.Reader, input, notification.NewP256Signer(nodeID, nodeKey))
		if err != nil {
			t.Fatal(err)
		}
		header, err := notification.ParseOpaqueHeader(wire)
		if err != nil {
			t.Fatal(err)
		}
		return notification.StoredEnvelope{Recipient: input.Recipient, Header: header, Envelope: wire, Digest: sha256.Sum256(wire)}
	}
	oldV1, oldV2, fresh := makeItem(oldID, 1, 2, "snapshot-A"), makeItem(oldID, 1, 3, "snapshot-B"), makeItem(newID, 2, 3, "snapshot-B")
	if oldV1.Header.ReplayID != oldV2.Header.ReplayID || oldV1.Header.ReplayID == fresh.Header.ReplayID {
		t.Fatal("stable replay identity")
	}
	if oldV1.Digest == oldV2.Digest {
		t.Fatal("snapshot ciphertext unchanged")
	}
	first := notification.PublicationKey{Account: liveAccount, Revision: 7010}
	second := notification.PublicationKey{Account: liveAccount, Revision: 7011}
	prepare := func(key notification.PublicationKey, recipients []notification.Recipient, envelopes []notification.StoredEnvelope) notification.PreparedBatch {
		set := notification.RecipientSet{Account: liveAccount, Epoch: 2, Revision: envelopes[0].Header.TrustRevision, Head: envelopes[0].Header.TrustHead, Recipients: recipients}
		digest, err := notification.CanonicalRecipientSetDigest(set)
		if err != nil {
			t.Fatal(err)
		}
		return notification.PreparedBatch{Key: key, RecipientSet: set, RecipientSetDigest: digest, Envelopes: envelopes}
	}
	if _, err := outbox.Prepare(context.Background(), first, func() (notification.PreparedBatch, error) {
		return prepare(first, []notification.Recipient{oldV1.Recipient}, []notification.StoredEnvelope{oldV1}), nil
	}); err != nil {
		t.Fatal(err)
	}
	stored, err := outbox.Prepare(context.Background(), second, func() (notification.PreparedBatch, error) {
		return prepare(second, []notification.Recipient{oldV2.Recipient, fresh.Recipient}, []notification.StoredEnvelope{oldV2, fresh}), nil
	})
	if err != nil || len(stored.Envelopes) != 1 || stored.Envelopes[0].Digest != fresh.Digest {
		t.Fatalf("mixed prepare err=%v rows=%d", err, len(stored.Envelopes))
	}
	var oldDigest, oldWire []byte
	var oldOutcome *string
	if err := repository.pool.QueryRow(context.Background(), `SELECT envelope_digest,envelope,outcome FROM node_notification_envelopes WHERE account_id=$1 AND revision=$2`, liveAccount.String(), int64(first.Revision)).Scan(&oldDigest, &oldWire, &oldOutcome); err != nil || string(oldDigest) != string(oldV1.Digest[:]) || string(oldWire) != string(oldV1.Envelope) || oldOutcome != nil {
		t.Fatalf("old row changed err=%v", err)
	}
	var recipients int
	var trustRevision int64
	var trustHead []byte
	if err := repository.pool.QueryRow(context.Background(), `SELECT (SELECT count(*) FROM node_notification_publication_recipients WHERE account_id=$1 AND revision=$2),trust_revision,trust_head FROM node_notification_publications WHERE account_id=$1 AND revision=$2`, liveAccount.String(), int64(second.Revision)).Scan(&recipients, &trustRevision, &trustHead); err != nil || recipients != 2 || trustRevision != 3 || string(trustHead) != string(oldV2.Header.TrustHead[:]) {
		t.Fatalf("snapshot evidence err=%v recipients=%d revision=%d", err, recipients, trustRevision)
	}
	var lease notification.Lease
	lease[0] = 55
	claimed, err := outbox.Claim(context.Background(), second, lease, 5)
	if err != nil || len(claimed.Envelopes) != 1 || claimed.Envelopes[0].Digest != fresh.Digest {
		t.Fatalf("mixed claim err=%v rows=%d", err, len(claimed.Envelopes))
	}
}

func liveNotificationStoredEnvelope(t *testing.T, account identity.AccountID) notification.StoredEnvelope {
	return liveNotificationStoredEnvelopeWithLabel(t, account, "")
}

func liveNotificationStoredEnvelopeWithLabel(t *testing.T, account identity.AccountID, label string) notification.StoredEnvelope {
	t.Helper()
	recipientID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	nodeID, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	recipientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var route, head, message, replay, collapse [32]byte
	copy(route[:], "node-live-notification-route-test")
	head = sha256.Sum256([]byte("live trust head:" + label))
	message = sha256.Sum256([]byte("live stable message:" + label))
	replay = sha256.Sum256([]byte("live replay:" + label))
	collapse = sha256.Sum256([]byte("live collapse:" + label))
	issued := time.Now().UTC().Truncate(time.Second)
	input := notification.EnvelopeInput{Account: account, Recipient: notification.Recipient{DeviceID: recipientID, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)}, NodeID: nodeID, LogicalMailboxID: identity.LogicalMailboxID([32]byte{4}), ProducerAssignmentGeneration: 1, TrustEpoch: 2, TrustRevision: 3, TrustHead: head, PolicyVersion: 1, MessageDigest: message, ReplayID: replay, CollapseDigest: collapse, IssuedAt: issued, Content: notification.Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview", Badge: 1}}
	wire, err := notification.SealEnvelope(context.Background(), rand.Reader, input, notification.NewP256Signer(nodeID, nodeKey))
	if err != nil {
		t.Fatal(err)
	}
	header, err := notification.ParseOpaqueHeader(wire)
	if err != nil {
		t.Fatal(err)
	}
	return notification.StoredEnvelope{Recipient: input.Recipient, Header: header, Envelope: wire, Digest: sha256.Sum256(wire)}
}

func liveNotificationSetDigest(account identity.AccountID, item notification.StoredEnvelope) [sha256.Size]byte {
	digest, err := notification.CanonicalRecipientSetDigest(notification.RecipientSet{Account: account, Epoch: item.Header.TrustEpoch, Revision: item.Header.TrustRevision, Head: item.Header.TrustHead, Recipients: []notification.Recipient{item.Recipient}})
	if err != nil {
		panic(err)
	}
	return digest
}

func livePrepared(key notification.PublicationKey, items ...notification.StoredEnvelope) notification.PreparedBatch {
	set := notification.RecipientSet{Account: key.Account, Epoch: items[0].Header.TrustEpoch, Revision: items[0].Header.TrustRevision, Head: items[0].Header.TrustHead, Recipients: []notification.Recipient{items[0].Recipient}}
	digest, err := notification.CanonicalRecipientSetDigest(set)
	if err != nil {
		panic(err)
	}
	return notification.PreparedBatch{Key: key, RecipientSet: set, RecipientSetDigest: digest, Envelopes: items}
}
