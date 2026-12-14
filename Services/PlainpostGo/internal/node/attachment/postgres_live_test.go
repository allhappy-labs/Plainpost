package attachment

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// TestLivePostgresAttachmentLedgerClaimLeaseAndQuota executes the reusable
// ledger contract through serializable PostgreSQL transactions. It deliberately
// uses a disposable schema with the exact tables/columns the private ledger
// touches, so no test needs a raw catalog API or a production fallback.
func TestLivePostgresAttachmentLedgerClaimLeaseAndQuota(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	for _, test := range []struct {
		name  string
		quota uint64
		run   func(*testing.T, ledgerContractFixture)
	}{
		{name: "reserve", quota: 100 << 20, run: runLedgerReserveContract},
		{name: "takeover", quota: 150 << 20, run: runLedgerTakeoverContract},
		{name: "quota", quota: 100 << 20, run: runLedgerQuotaContract},
		{name: "configured quota drift", quota: 100 << 20, run: runLedgerConfiguredQuotaDriftContract},
		{name: "message aggregate", quota: 500 << 20, run: runLedgerMessageAggregateContract},
		{name: "message aggregate concurrency", quota: 500 << 20, run: runLedgerMessageAggregateConcurrencyContract},
	} {
		t.Run(test.name, func(t *testing.T) {
			run := newLivePostgresLedgerFixture(t, test.quota)
			test.run(t, run)
		})
	}
}

func TestLiveAttachmentClaimsSerializeAndRecover(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	fixture := newLivePostgresLedgerFixture(t, 100<<20)
	ledger, ok := fixture.ledger.(*postgresAttachmentLedger)
	if !ok {
		t.Fatal("live fixture did not construct PostgreSQL ledger")
	}
	ref := fixture.prepare(t, "6.3")
	now := time.Now().UTC()
	first, err := ledger.claim(context.Background(), ref, now)
	if err != nil || first.token == (claimToken{}) || first.reserved != maxAttachmentBytes {
		t.Fatal("first PostgreSQL claim did not create one durable lease and reservation")
	}
	if _, err := ledger.claim(context.Background(), ref, now.Add(time.Second)); !errors.Is(err, ErrConflict) {
		t.Fatal("concurrent PostgreSQL claim did not serialize behind the live lease")
	}
	if _, err := ledger.pool.Exec(context.Background(), `UPDATE node_attachment_bindings
		SET lease_expires_at=clock_timestamp()-interval '1 second'
		WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4`,
		ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath); err != nil {
		t.Fatal("expire live claim lease")
	}
	second, err := ledger.claim(context.Background(), ref, now.Add(2*time.Second))
	if err != nil || second.token == first.token {
		t.Fatal("expired PostgreSQL claim did not fence old token with a new durable owner")
	}
	if err := ledger.release(ref, first.token); !errors.Is(err, ErrConflict) {
		t.Fatal("expired PostgreSQL claimant released the successor reservation")
	}
	if err := ledger.release(ref, second.token); err != nil {
		t.Fatal("current PostgreSQL claimant did not release its own reservation")
	}
	if fixture.reserved(t) != 0 {
		t.Fatal("claim takeover/release retained a PostgreSQL quota reservation")
	}
}

// TestLiveAttachmentPublishAvailabilityIsAtomic drives the real serializable
// ledger across each durable publication boundary. Before recordPublished the
// backend receipt is absent; before available the binding remains hydrating;
// only the final transaction exposes a verified binding and converts quota.
func TestLiveAttachmentPublishAvailabilityIsAtomic(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	fixture := newLivePostgresLedgerFixture(t, 100<<20)
	ledger, ok := fixture.ledger.(*postgresAttachmentLedger)
	if !ok {
		t.Fatal("live fixture did not construct PostgreSQL ledger")
	}
	ref := fixture.prepare(t, "6.1")
	claim, err := ledger.claim(context.Background(), ref, time.Now().UTC())
	if err != nil {
		t.Fatal("claim live publication")
	}
	value := testPublishedFilesystemPublication(t)
	if err := ledger.attachStage(ref, claim.token, value.stage); err != nil {
		t.Fatal("attach live publication stage")
	}
	if err := ledger.publish(ref, claim.token, value); err != nil {
		t.Fatal("persist live publication intent")
	}
	if info, _, statusErr := ledger.status(context.Background(), ref); statusErr != nil || info.State() != AttachmentHydrating {
		t.Fatal("publication intent exposed attachment before exact receipt and availability")
	}
	if err := ledger.available(ref, claim.token, value); !errors.Is(err, ErrConflict) {
		t.Fatal("availability accepted publication before exact backend receipt")
	}
	if err := ledger.recordPublished(ref, claim.token, value); err != nil {
		t.Fatal("record exact live publication receipt")
	}
	if info, _, statusErr := ledger.status(context.Background(), ref); statusErr != nil || info.State() != AttachmentHydrating {
		t.Fatal("receipt record exposed attachment before final availability transaction")
	}
	if err := ledger.available(ref, claim.token, value); err != nil {
		t.Fatal("finalize live publication availability")
	}
	if info, _, statusErr := ledger.status(context.Background(), ref); statusErr != nil || info.State() != AttachmentAvailable {
		t.Fatal("final availability transaction did not expose verified attachment")
	}
	if fixture.reserved(t) != 0 {
		t.Fatal("final availability transaction retained a claim reservation")
	}
	runLivePostgresPublicationCrashMatrix(t)
}

// TestLivePostgresHydrateCancellationDuringReceiptLock proves a canceled
// request does not remain attached to a PostgreSQL publication receipt row.
// The lock is held by a separate transaction after the exact publishing row
// exists and before the gated backend commit is released, so the subsequent
// recordPublished UPDATE is deterministically blocked. The old
// context.Background implementation could not return until this lock was
// released; the context-aware implementation returns promptly, leaves the
// connection usable, and reconciliation finishes the exact durable receipt.
func TestLivePostgresHydrateCancellationDuringReceiptLock(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	fixture := newLivePostgresLedgerFixture(t, 100<<20)
	ledger, ok := fixture.ledger.(*postgresAttachmentLedger)
	if !ok {
		t.Fatal("live fixture did not construct PostgreSQL ledger")
	}
	ref := fixture.prepare(t, "6.40")
	commitEntered := make(chan struct{})
	commitRelease := make(chan struct{})
	store := &liveReceiptLockCommitBlobStore{
		BlobStore: newMemoryBlobStore(), entered: commitEntered, release: commitRelease,
	}
	repository := newRepositoryOwnerFixture(t, ledger, &testPartSource{
		payload: []byte("live receipt lock cancellation"), descriptor: testPartDescriptor(ref), completeDigest: true,
	}, store, ref.account)
	defer store.releaseCommit()

	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := repository.Hydrate(ctx, ref)
		result <- err
	}()
	select {
	case <-commitEntered:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("live hydration did not reach the gated publication commit")
	}

	lockTx, err := ledger.pool.Begin(context.Background())
	if err != nil {
		cancel()
		t.Fatal("begin exact publication receipt lock transaction")
	}
	locked := false
	defer func() {
		if !locked {
			_ = lockTx.Rollback(context.Background())
		}
	}()
	var blobID []byte
	if err := lockTx.QueryRow(context.Background(), `SELECT blob_id FROM node_attachment_blobs
		WHERE account_id=$1 AND state='publishing' LIMIT 1`, ref.account.String()).Scan(&blobID); err != nil {
		cancel()
		t.Fatal("find exact publishing receipt row")
	}
	if _, err := lockTx.Exec(context.Background(), `SELECT 1 FROM node_attachment_blobs
		WHERE account_id=$1 AND blob_id=$2 FOR UPDATE`, ref.account.String(), blobID); err != nil {
		cancel()
		t.Fatal("lock exact publishing receipt row")
	}
	locked = true
	store.releaseCommit()
	waitForLivePostgresReceiptLock(t, ledger.pool.(*pgxpool.Pool))
	cancel()
	select {
	case err := <-result:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled live hydration returned %v", err)
		}
	case <-time.After(750 * time.Millisecond):
		_ = lockTx.Commit(context.Background())
		t.Fatal("canceled live hydration remained blocked behind receipt lock")
	}
	if err := lockTx.Commit(context.Background()); err != nil {
		t.Fatal("release exact publication receipt lock")
	}
	locked = false
	waitForLivePostgresPoolIdle(t, ledger.pool.(*pgxpool.Pool))
	if err := repository.refreshMaintenance(context.Background()); err != nil {
		t.Fatalf("reconcile canceled publication receipt: %v", err)
	}
	info, _, err := ledger.status(context.Background(), ref)
	if err != nil || info.State() != AttachmentAvailable {
		t.Fatalf("reconciled publication state = %v, %v", info.State(), err)
	}
	if _, err := repository.Hydrate(context.Background(), ref); err != nil {
		t.Fatalf("fresh hydration after receipt recovery: %v", err)
	}
}

func waitForLivePostgresReceiptLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		var blocked bool
		err := pool.QueryRow(ctx, `SELECT EXISTS(
			SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type='Lock' AND query LIKE '%UPDATE node_attachment_blobs%'
		)`).Scan(&blocked)
		cancel()
		if err != nil {
			t.Fatalf("inspect live receipt lock wait: %v", err)
		}
		if blocked {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("live publication receipt UPDATE did not become lock-blocked")
}

func waitForLivePostgresPoolIdle(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if pool.Stat().AcquiredConns() == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("live PostgreSQL pool retained %d acquired connections", pool.Stat().AcquiredConns())
}

type liveReceiptLockCommitBlobStore struct {
	BlobStore
	entered, release chan struct{}
	releaseOnce      sync.Once
}

func (s *liveReceiptLockCommitBlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	stage, err := s.BlobStore.Begin(ctx, limit)
	if err != nil {
		return nil, err
	}
	return liveReceiptLockCommitStage{BlobStage: stage, store: s}, nil
}

func (s *liveReceiptLockCommitBlobStore) releaseCommit() {
	s.releaseOnce.Do(func() { close(s.release) })
}

type liveReceiptLockCommitStage struct {
	BlobStage
	store *liveReceiptLockCommitBlobStore
}

func (s liveReceiptLockCommitStage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	object, err := s.BlobStage.Commit(ctx, key)
	if err != nil {
		return StoredObject{}, err
	}
	close(s.store.entered)
	select {
	case <-s.store.release:
		return object, nil
	case <-ctx.Done():
		return StoredObject{}, ctx.Err()
	}
}

// TestLiveGCReferenceRaceAndCrashMatrix proves the real deletion ledger keeps
// the durable quota charge until an exact backend-delete acknowledgement can
// be finalized, fences a late reference, and cannot release the same bytes
// twice after a worker restart/replay.
func TestLiveGCReferenceRaceAndCrashMatrix(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	fixture := newLivePostgresLedgerFixture(t, 100<<20)
	ledger, ok := fixture.ledger.(*postgresAttachmentLedger)
	if !ok {
		t.Fatal("live fixture did not construct PostgreSQL ledger")
	}
	ref := fixture.prepare(t, "6.2")
	claim, err := ledger.claim(context.Background(), ref, time.Now().UTC())
	if err != nil {
		t.Fatal("claim live GC candidate")
	}
	value := testPublishedFilesystemPublication(t)
	if err := ledger.attachStage(ref, claim.token, value.stage); err != nil {
		t.Fatal("attach live GC stage")
	}
	if err := ledger.publish(ref, claim.token, value); err != nil {
		t.Fatal("persist live GC intent")
	}
	if err := ledger.recordPublished(ref, claim.token, value); err != nil {
		t.Fatal("record live GC receipt")
	}
	if err := ledger.available(ref, claim.token, value); err != nil {
		t.Fatal("finalize live GC availability")
	}
	ctx := context.Background()
	if _, err := ledger.pool.Exec(ctx, `DELETE FROM node_attachment_bindings WHERE account_id=$1 AND logical_mailbox=$2 AND message_id=$3 AND part_id=$4`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath); err != nil {
		t.Fatal("remove final live GC binding")
	}
	if _, err := ledger.pool.Exec(ctx, `UPDATE node_attachments SET hydrated=false,content_digest=NULL,actual_size=NULL,blob_id=NULL
		WHERE account_id=$1 AND message_id=$2 AND part_id=$3`, ref.account.String(), string(ref.messageID), ref.partPath); err != nil {
		t.Fatal("clear live GC aggregate")
	}
	if _, err := ledger.pool.Exec(ctx, `UPDATE node_attachment_blobs SET state='deleting',delete_after=clock_timestamp()-interval '1 second',hard_deadline=clock_timestamp()+interval '24 hours'
		WHERE account_id=$1 AND blob_id=$2`, ref.account.String(), value.blob.bytes[:]); err != nil {
		t.Fatal("schedule live GC candidate")
	}
	jobs, err := ledger.dueDeletes(ctx, time.Now().UTC(), 1)
	if err != nil || len(jobs) != 1 {
		t.Fatal("live GC did not return one exact deletion receipt")
	}
	job := jobs[0]
	if _, err := ledger.pool.Exec(ctx, `INSERT INTO node_attachment_bindings(account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,blob_id,reserved_bytes)
		VALUES($1,$2,'late-reference','6.2',1,'available',$3,0)`, ref.account.String(), ref.logicalMailbox.Bytes(), value.blob.bytes[:]); err != nil {
		t.Fatal("seed late live GC reference")
	}
	if err := ledger.finishDelete(ctx, job); !errors.Is(err, ErrConflict) {
		t.Fatal("live GC finalized while a late reference existed")
	}
	if _, err := ledger.pool.Exec(ctx, `DELETE FROM node_attachment_bindings WHERE account_id=$1 AND message_id='late-reference'`, ref.account.String()); err != nil {
		t.Fatal("remove late live GC reference")
	}
	if err := ledger.finishDelete(ctx, job); err != nil {
		t.Fatal("live GC did not finalize exact deletion receipt")
	}
	if err := ledger.finishDelete(ctx, job); !errors.Is(err, ErrConflict) {
		t.Fatal("live GC replay released quota twice after durable delete")
	}
	var used int64
	if err := ledger.pool.QueryRow(ctx, `SELECT used_bytes FROM node_attachment_quota WHERE account_id=$1`, ref.account.String()).Scan(&used); err != nil || used != 0 {
		t.Fatal("live GC retained or over-released the unique quota charge")
	}
	runLivePostgresDeleteCrashMatrix(t)
}

// TestLiveAttachmentRestoreValidation proves the production PostgreSQL
// snapshot seam supplies the same exact facts as the in-memory contract. The
// outer authenticated archive and restore marker remain Task 9 ownership.
func TestLiveAttachmentRestoreValidation(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	for _, test := range []struct {
		name   string
		mutate func(*testing.T, *pgxpool.Pool, *memoryBlobStore, AttachmentRef)
		valid  bool
	}{
		{name: "coherent", valid: true},
		{name: "quota mismatch", mutate: func(t *testing.T, pool *pgxpool.Pool, _ *memoryBlobStore, ref AttachmentRef) {
			t.Helper()
			if _, err := pool.Exec(context.Background(), `UPDATE node_attachment_quota SET used_bytes=used_bytes+1 WHERE account_id=$1`, ref.account.String()); err != nil {
				t.Fatal("mutate restore quota")
			}
		}},
		{name: "descriptor mismatch", mutate: func(t *testing.T, pool *pgxpool.Pool, _ *memoryBlobStore, ref AttachmentRef) {
			t.Helper()
			if _, err := pool.Exec(context.Background(), `UPDATE node_attachments SET actual_size=actual_size+1 WHERE account_id=$1`, ref.account.String()); err != nil {
				t.Fatal("mutate restore descriptor")
			}
		}},
		{name: "due deletion", mutate: func(t *testing.T, pool *pgxpool.Pool, _ *memoryBlobStore, ref AttachmentRef) {
			t.Helper()
			if _, err := pool.Exec(context.Background(), `UPDATE node_attachment_blobs SET state='deleting',delete_after=clock_timestamp()-interval '1 second' WHERE account_id=$1`, ref.account.String()); err != nil {
				t.Fatal("mutate restore deletion")
			}
		}},
		{name: "missing object", mutate: func(_ *testing.T, _ *pgxpool.Pool, store *memoryBlobStore, _ AttachmentRef) {
			store.mu.Lock()
			clear(store.objects)
			store.mu.Unlock()
		}},
		{name: "extra object", mutate: func(t *testing.T, _ *pgxpool.Pool, store *memoryBlobStore, _ AttachmentRef) {
			t.Helper()
			key := testBlobKey(219)
			object, err := newStoredObject(key, "", 1)
			if err != nil {
				t.Fatal("construct extra restore object")
			}
			store.mu.Lock()
			store.objects[key] = memoryObject{stored: object, data: []byte{1}, created: time.Now().UTC()}
			store.mu.Unlock()
		}},
		{name: "tampered object", mutate: func(_ *testing.T, _ *pgxpool.Pool, store *memoryBlobStore, _ AttachmentRef) {
			store.mu.Lock()
			for key, object := range store.objects {
				object.data[len(object.data)-1] ^= 1
				store.objects[key] = object
			}
			store.mu.Unlock()
		}},
		{name: "wrong version", mutate: func(_ *testing.T, _ *pgxpool.Pool, store *memoryBlobStore, _ AttachmentRef) {
			store.mu.Lock()
			for key, object := range store.objects {
				object.stored.version = "wrong-version"
				store.objects[key] = object
			}
			store.mu.Unlock()
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			ledger, store, ref, root := seedLivePostgresRestoreCandidate(t)
			if test.mutate != nil {
				test.mutate(t, ledger.pool.(*pgxpool.Pool), store, ref)
			}
			source := &testPartSource{descriptor: testPartDescriptor(ref), completeDigest: true}
			repository, err := newAttachmentRepository(repositoryDependencies{ledger: ledger, source: source, blobs: store, roots: root})
			if err != nil {
				t.Fatal("construct live restore validator")
			}
			keys, deriveErr := deriveAttachmentSubkeys(testRoots(root.root))
			if deriveErr != nil {
				t.Fatal("derive live restore subkeys")
			}
			err = repository.validateRestoreCandidate(context.Background(), ref.account, keys)
			wipeAttachmentSubkeys(&keys)
			if test.valid && err != nil {
				t.Fatal("coherent live restore candidate failed")
			}
			if !test.valid && err == nil {
				t.Fatal("incoherent live restore candidate passed")
			}
			if source.calls != 0 {
				t.Fatal("live restore validation performed provider I/O")
			}
		})
	}
}

func seedLivePostgresRestoreCandidate(t *testing.T) (*postgresAttachmentLedger, *memoryBlobStore, AttachmentRef, fixedAttachmentRootProvider) {
	t.Helper()
	memoryLedger, store, ref, root := seedRestoreCandidate(t)
	memoryLedger.mu.Lock()
	binding := memoryLedger.bindings[ref]
	publication := *binding.publish
	object := *binding.object
	memoryLedger.mu.Unlock()
	pool := newLiveS3LedgerPool(t)
	ledger, err := newPostgresAttachmentLedger(context.Background(), pool, 100<<20, nil)
	if err != nil {
		t.Fatal("construct live restore ledger")
	}
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes) VALUES($1,$2,$3,0)`,
		ref.account.String(), int64(100<<20), int64(publication.envelope.plaintextSize)); err != nil {
		t.Fatal("seed live restore quota")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_blobs(
		account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,format,chunk_size,object_id,nonce_prefix,
		canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state
	) VALUES($1,$2,$3,$4,$5,$6,1,1048576,$7,$8,$9,$10,'filesystem','','available')`,
		ref.account.String(), publication.blob.bytes[:], publication.envelope.plaintextDigest[:], int64(publication.envelope.plaintextSize),
		publication.envelope.ciphertextDigest[:], int64(publication.envelope.ciphertextSize), publication.envelope.objectID[:], publication.envelope.noncePrefix[:],
		publication.canonical.nonce[:], publication.canonical.ciphertext[:]); err != nil {
		t.Fatal("seed live restore blob")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_attachments(account_id,message_id,part_id,descriptor_generation,hydrated,content_digest,actual_size,blob_id)
		VALUES($1,$2,$3,1,true,$4,$5,$6)`, ref.account.String(), string(ref.messageID), ref.partPath,
		publication.envelope.plaintextDigest[:], int64(publication.envelope.plaintextSize), publication.blob.bytes[:]); err != nil {
		t.Fatal("seed live restore descriptor")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_bindings(
		account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,blob_id,ref_wrap_nonce,ref_wrapped_data_key,reserved_bytes
	) VALUES($1,$2,$3,$4,1,'available',$5,$6,$7,0)`, ref.account.String(), ref.logicalMailbox.Bytes(), string(ref.messageID), ref.partPath,
		publication.blob.bytes[:], publication.reference.nonce[:], publication.reference.ciphertext[:]); err != nil {
		t.Fatal("seed live restore binding")
	}
	if !sameStoredObject(publication.object, object) {
		t.Fatal("seed live restore receipt")
	}
	return ledger, store, ref, root
}

// TestLivePostgresAttachmentLedgerPreservesS3StoredObjectVersions proves the
// durable ledger does not reinterpret S3 rows as filesystem rows. A versioned
// object receipt is the authorization target for verification and deletion,
// so dropping or rejecting it would make the production S3 adapter unusable.
func TestLivePostgresAttachmentLedgerPreservesS3StoredObjectVersions(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	pool := newLiveS3LedgerPool(t)
	ledger, err := newPostgresAttachmentLedger(context.Background(), pool, 100<<20, nil)
	if err != nil {
		t.Fatal("construct PostgreSQL attachment ledger")
	}
	account := testAttachmentRef(t, "1.1").account
	if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_blobs(
		account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
		canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,delete_after,hard_deadline
	) VALUES(
		$1,decode(repeat('11',32),'hex'),decode(repeat('12',32),'hex'),4,decode(repeat('13',32),'hex'),88,decode(repeat('14',32),'hex'),decode(repeat('15',4),'hex'),
		decode(repeat('16',12),'hex'),decode(repeat('17',56),'hex'),'s3','fixture-version-available','available',NULL,NULL
	),(
		$1,decode(repeat('21',32),'hex'),decode(repeat('22',32),'hex'),5,decode(repeat('23',32),'hex'),89,decode(repeat('24',32),'hex'),decode(repeat('25',4),'hex'),
		decode(repeat('26',12),'hex'),decode(repeat('27',56),'hex'),'s3','fixture-version-deleting','deleting',clock_timestamp()-interval '1 second',clock_timestamp()+interval '1 hour'
	)`, account.String()); err != nil {
		t.Fatal("seed S3 attachment rows")
	}
	verification, err := ledger.availableForVerification(ctx, 1)
	if err != nil || len(verification) != 1 || verification[0].value.object.version != "fixture-version-available" {
		t.Fatal("available S3 receipt did not retain its exact version")
	}
	deletions, err := ledger.dueDeletes(ctx, time.Now().UTC(), 1)
	if err != nil || len(deletions) != 1 || deletions[0].object.version != "fixture-version-deleting" {
		t.Fatal("deleting S3 receipt did not retain its exact version")
	}
}

// TestLivePostgresAttachmentLedgerPersistsManagedCursor proves that a
// reconciler restart resumes an opaque backend marker with a CAS rather than
// restarting the first bounded page. The value is intentionally synthetic:
// only the private adapter decodes a real continuation token.
func TestLivePostgresAttachmentLedgerPersistsManagedCursor(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	pool := newLiveS3LedgerPool(t)
	ledger, err := newPostgresAttachmentLedger(context.Background(), pool, 100<<20, nil)
	if err != nil {
		t.Fatal("construct attachment ledger")
	}
	var scope [32]byte
	scope[0] = 1
	first, err := ledger.managedScanCursor(ctx, scope)
	if err != nil || len(first) != 0 {
		t.Fatal("read empty managed cursor")
	}
	cursor := []byte{1, 2, 3}
	if err := ledger.advanceManagedScanCursor(ctx, scope, first, cursor); err != nil {
		t.Fatal("persist managed cursor")
	}
	restarted, err := newPostgresAttachmentLedger(context.Background(), pool, 100<<20, nil)
	if err != nil {
		t.Fatal("restart attachment ledger")
	}
	loaded, err := restarted.managedScanCursor(ctx, scope)
	if err != nil || !constantTimeEqual(loaded, cursor) {
		t.Fatal("restart did not load the exact managed cursor")
	}
	if err := restarted.advanceManagedScanCursor(ctx, scope, nil, nil); !errors.Is(err, ErrConflict) {
		t.Fatal("managed cursor advance accepted a stale predecessor")
	}
	if err := restarted.advanceManagedScanCursor(ctx, scope, loaded, nil); err != nil {
		t.Fatal("clear managed cursor at namespace EOF")
	}
	cleared, err := restarted.managedScanCursor(ctx, scope)
	if err != nil || len(cleared) != 0 {
		t.Fatal("managed cursor did not clear for durable wrap")
	}
}

// TestLivePostgresAttachmentLedgerReconciliationCandidatesRotateAfterRestart
// catches a fixed oldest-first 128-row query permanently starving a later
// candidate. Each subtest leaves its first page untouched, rebuilds the
// ledger as a process-restart model, and requires the second page to include
// the formerly starved tail.
func TestLivePostgresAttachmentLedgerReconciliationCandidatesRotateAfterRestart(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, test := range []struct {
		name  string
		state string
		list  func(*postgresAttachmentLedger) ([]BlobKey, error)
	}{
		{
			name:  "publishing",
			state: "publishing",
			list: func(ledger *postgresAttachmentLedger) ([]BlobKey, error) {
				jobs, err := ledger.publishingForReconciliation(ctx, now, attachmentReconcileBatch)
				if err != nil {
					return nil, err
				}
				result := make([]BlobKey, 0, len(jobs))
				for _, job := range jobs {
					result = append(result, job.value.blob)
				}
				return result, nil
			},
		},
		{
			name:  "available",
			state: "available",
			list: func(ledger *postgresAttachmentLedger) ([]BlobKey, error) {
				jobs, err := ledger.availableForVerification(ctx, attachmentReconcileBatch)
				if err != nil {
					return nil, err
				}
				result := make([]BlobKey, 0, len(jobs))
				for _, job := range jobs {
					result = append(result, job.value.blob)
				}
				return result, nil
			},
		},
		{
			name:  "deleting",
			state: "deleting",
			list: func(ledger *postgresAttachmentLedger) ([]BlobKey, error) {
				jobs, err := ledger.dueDeletes(ctx, now, attachmentReconcileBatch)
				if err != nil {
					return nil, err
				}
				result := make([]BlobKey, 0, len(jobs))
				for _, job := range jobs {
					result = append(result, job.blob)
				}
				return result, nil
			},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			pool := newLiveS3LedgerPool(t)
			ledger, err := newPostgresAttachmentLedger(context.Background(), pool, 100<<20, nil)
			if err != nil {
				t.Fatal("construct attachment ledger")
			}
			tail := seedLiveReconciliationCandidates(t, pool, test.state, now)
			first, err := test.list(ledger)
			if err != nil {
				t.Fatal("list first bounded reconciliation candidates")
			}
			assertLiveReconciliationCandidatePage(t, first, tail, false)
			restarted, err := newPostgresAttachmentLedger(context.Background(), pool, 100<<20, nil)
			if err != nil {
				t.Fatal("restart attachment ledger")
			}
			second, err := test.list(restarted)
			if err != nil {
				t.Fatal("list restarted bounded reconciliation candidates")
			}
			assertLiveReconciliationCandidatePage(t, second, tail, true)
		})
	}
}

func assertLiveReconciliationCandidatePage(t *testing.T, jobs []BlobKey, tail BlobKey, wantTail bool) {
	t.Helper()
	if len(jobs) != int(attachmentReconcileBatch) {
		t.Fatal("reconciliation candidate page did not have the exact bounded size")
	}
	for _, job := range jobs {
		if job == tail {
			if !wantTail {
				t.Fatal("first candidate page reached the tail before the stable head")
			}
			return
		}
	}
	if wantTail {
		t.Fatal("restarted candidate page did not advance to the actionable tail")
	}
}

func seedLiveReconciliationCandidates(t *testing.T, pool *pgxpool.Pool, state string, now time.Time) BlobKey {
	t.Helper()
	if state != "publishing" && state != "available" && state != "deleting" {
		t.Fatal("seed reconciliation candidates with an unsupported state")
	}
	ctx := context.Background()
	ref := testAttachmentRef(t, "1.1")
	var tail BlobKey
	for index := 0; index <= int(attachmentReconcileBatch); index++ {
		seed := byte(index + 1)
		blob := testBlobKey(seed)
		if index == int(attachmentReconcileBatch) {
			tail = blob
		}
		stage := fixedLiveBytes(16, seed)
		claim := fixedLiveBytes(16, seed+1)
		publishToken := fixedLiveBytes(16, seed+2)
		orderedAt := now.Add(time.Duration(index) * time.Microsecond)
		if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_blobs(
			account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
			canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,stage_id,publish_token,state,
			delete_after,hard_deadline,updated_at
		) VALUES($1,$2,$3,0,$4,$5,$6,$7,$8,$9,'filesystem','',$10,$11,$12,$13,$14,$15)`,
			ref.account.String(), blob.bytes[:], fixedLiveBytes(32, seed+3), fixedLiveBytes(32, seed+4), int64(ciphertextSizeForPlaintext(0)),
			fixedLiveBytes(32, seed+5), fixedLiveBytes(4, seed+6), fixedLiveBytes(12, seed+7),
			fixedLiveBytes(wrappedKeySize, seed+8), nullableLiveStage(state, stage), nullableLiveToken(state, publishToken), state,
			liveReconciliationDeleteAfter(state, orderedAt), liveReconciliationHardDeadline(state, orderedAt), orderedAt); err != nil {
			t.Fatal("seed bounded reconciliation blob candidates")
		}
		if state != "publishing" {
			continue
		}
		if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_bindings(
			account_id,logical_mailbox,message_id,part_id,state,stage_id,claim_token,publishing_ref_wrap_nonce,publishing_ref_wrapped_data_key
		) VALUES($1,$2,$3,'1.1','hydrating',$4,$5,$6,$7)`,
			ref.account.String(), ref.logicalMailbox.Bytes(), fmt.Sprintf("reconciliation-%d", index), stage, claim,
			fixedLiveBytes(12, seed+9), fixedLiveBytes(wrappedKeySize, seed+10)); err != nil {
			t.Fatal("seed bounded publishing binding candidates")
		}
	}
	return tail
}

func fixedLiveBytes(length int, seed byte) []byte {
	result := make([]byte, length)
	for index := range result {
		result[index] = seed + byte(index)
	}
	return result
}

func nullableLiveStage(state string, stage []byte) any {
	if state != "publishing" {
		return nil
	}
	return stage
}

func nullableLiveToken(state string, token []byte) any {
	if state != "publishing" {
		return nil
	}
	return token
}

func liveReconciliationDeleteAfter(state string, orderedAt time.Time) any {
	if state != "deleting" {
		return nil
	}
	return orderedAt.Add(-time.Hour)
}

func liveReconciliationHardDeadline(state string, orderedAt time.Time) any {
	if state == "available" {
		return nil
	}
	return orderedAt.Add(time.Hour)
}

// TestLivePostgresManagedObjectOwnershipAndCleanupEvidence proves the
// reconciler's orphan classification stays in PostgreSQL: an exact owned S3
// version is retained, while a no-owner/unknown-age receipt records one
// durable cleanup-required fact without an account or object path column.
func TestLivePostgresManagedObjectOwnershipAndCleanupEvidence(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	pool := newLiveS3LedgerPool(t)
	ledger, err := newPostgresAttachmentLedger(context.Background(), pool, 100<<20, nil)
	if err != nil {
		t.Fatal("construct PostgreSQL attachment ledger")
	}
	account := testAttachmentRef(t, "1.2").account
	ownedKey := testBlobKey(116)
	owned, err := newStoredObject(ownedKey, "owned-version", 91)
	if err != nil {
		t.Fatal("construct owned S3 object")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_blobs(
		account_id,blob_id,plaintext_digest,plaintext_size,ciphertext_digest,ciphertext_size,object_id,nonce_prefix,
		canonical_wrap_nonce,canonical_wrapped_data_key,backend_kind,backend_version,state,delete_after,hard_deadline
	) VALUES(
		$1,$2,decode(repeat('31',32),'hex'),6,decode(repeat('32',32),'hex'),91,decode(repeat('33',32),'hex'),decode(repeat('34',4),'hex'),
		decode(repeat('35',12),'hex'),decode(repeat('36',56),'hex'),'s3',$3,'available',NULL,NULL
	)`, account.String(), ownedKey.bytes[:], owned.version); err != nil {
		t.Fatal("seed owned exact object")
	}
	ownedResult, err := ledger.managedObjectOwned(ctx, owned)
	if err != nil || !ownedResult {
		t.Fatal("owned exact S3 version was not retained")
	}
	orphan, err := newStoredObject(testBlobKey(117), "orphan-version", 92)
	if err != nil {
		t.Fatal("construct orphan S3 object")
	}
	orphanResult, err := ledger.managedObjectOwned(ctx, orphan)
	if err != nil || orphanResult {
		t.Fatal("orphan exact S3 version was misclassified")
	}
	entry := ManagedEntry{kind: managedObject, obj: orphan}
	recorded, err := ledger.recordManagedCleanup(ctx, entry)
	if err != nil || !recorded {
		t.Fatal("first unknown-age cleanup evidence was not recorded")
	}
	duplicate, err := ledger.recordManagedCleanup(ctx, entry)
	if err != nil || duplicate {
		t.Fatal("duplicate unknown-age cleanup evidence was not deduplicated")
	}
	count, err := ledger.managedCleanupRequired(ctx)
	if err != nil || count != 1 {
		t.Fatal("unknown-age cleanup evidence was not durable")
	}
}

func newLiveS3LedgerPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx := context.Background()
	url := os.Getenv("TEST_POSTGRES_URL")
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal("open live PostgreSQL")
	}
	schema := fmt.Sprintf("attachment_s3_ledger_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal("create isolated S3 attachment ledger schema")
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal("parse live PostgreSQL configuration")
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal("open isolated S3 attachment ledger schema")
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if _, err := pool.Exec(ctx, `CREATE TABLE node_attachment_blobs (
		tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
		account_id UUID NOT NULL,
		blob_id BYTEA NOT NULL,
		plaintext_digest BYTEA NOT NULL,
		plaintext_size BIGINT NOT NULL,
		ciphertext_digest BYTEA NOT NULL,
		ciphertext_size BIGINT NOT NULL,
		object_id BYTEA NOT NULL,
		nonce_prefix BYTEA NOT NULL,
		canonical_wrap_nonce BYTEA NOT NULL,
		canonical_wrapped_data_key BYTEA NOT NULL,
		format INTEGER NOT NULL DEFAULT 1,
		chunk_size INTEGER NOT NULL DEFAULT 1048576,
		backend_kind TEXT NOT NULL,
		backend_version TEXT,
		backend_receipt_recorded BOOLEAN NOT NULL DEFAULT true,
		stage_id BYTEA,
		publish_token BYTEA,
		state TEXT NOT NULL,
		delete_after TIMESTAMPTZ,
		hard_deadline TIMESTAMPTZ,
		reconcile_attempted_at TIMESTAMPTZ,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
	)`); err != nil {
		t.Fatal("create S3 attachment ledger table")
	}
	if _, err := pool.Exec(ctx, `CREATE TABLE node_attachment_bindings (
		tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
		account_id UUID NOT NULL, logical_mailbox BYTEA NOT NULL, message_id TEXT NOT NULL, part_id TEXT NOT NULL,
		descriptor_generation BIGINT NOT NULL DEFAULT 1, state TEXT NOT NULL, blob_id BYTEA, ref_wrap_nonce BYTEA, ref_wrapped_data_key BYTEA,
		reserved_bytes BIGINT NOT NULL DEFAULT 0, stage_id BYTEA, claim_token BYTEA,
		publishing_ref_wrap_nonce BYTEA, publishing_ref_wrapped_data_key BYTEA,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp()
	);
	CREATE TABLE node_attachments (
		tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
		account_id UUID NOT NULL, message_id TEXT NOT NULL, part_id TEXT NOT NULL, descriptor_generation BIGINT NOT NULL,
		hydrated BOOLEAN NOT NULL, content_digest BYTEA, actual_size BIGINT, blob_id BYTEA,
		PRIMARY KEY(tenant_id,account_id,message_id,part_id)
	);
	CREATE TABLE node_attachment_quota (
		tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
		account_id UUID NOT NULL, limit_bytes BIGINT NOT NULL, used_bytes BIGINT NOT NULL, reserved_bytes BIGINT NOT NULL,
		updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
		PRIMARY KEY(tenant_id,account_id)
	);
	CREATE TABLE node_attachment_orphan_cleanup (
		tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
		backend_kind TEXT NOT NULL, blob_id BYTEA NOT NULL, backend_version TEXT NOT NULL, ciphertext_size BIGINT NOT NULL,
		first_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), last_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
		PRIMARY KEY(tenant_id,backend_kind,blob_id,backend_version)
	);
	CREATE TABLE node_attachment_publishing_cleanup (
		tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
		account_id UUID NOT NULL, blob_id BYTEA NOT NULL, stage_id BYTEA NOT NULL, publish_token BYTEA NOT NULL,
		first_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), last_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
		PRIMARY KEY(tenant_id,account_id,blob_id)
	);
	CREATE TABLE node_attachment_reconcile_cursors (
		tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
		scanner_scope BYTEA NOT NULL CHECK (octet_length(scanner_scope)=32),
		cursor BYTEA NOT NULL CHECK (octet_length(cursor) BETWEEN 1 AND 4096),
		updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
		PRIMARY KEY(tenant_id,scanner_scope)
	)`); err != nil {
		t.Fatal("create managed cleanup ledger tables")
	}
	return pool
}

func newLivePostgresLedgerFixture(t *testing.T, quota uint64) ledgerContractFixture {
	t.Helper()
	ctx := context.Background()
	url := os.Getenv("TEST_POSTGRES_URL")
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal("open live PostgreSQL")
	}
	schema := fmt.Sprintf("attachment_ledger_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal("create isolated attachment ledger schema")
	}
	config, err := pgxpool.ParseConfig(url)
	if err != nil {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal("parse live PostgreSQL configuration")
	}
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal("open isolated attachment ledger schema")
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if _, err := pool.Exec(ctx, liveAttachmentLedgerTables); err != nil {
		t.Fatal("create attachment ledger tables")
	}
	ledger, err := newPostgresAttachmentLedger(context.Background(), pool, quota, nil)
	if err != nil {
		t.Fatal("construct PostgreSQL attachment ledger")
	}
	ref := testAttachmentRef(t, "1.1")
	if _, err := pool.Exec(ctx, `INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id)
		VALUES($1,$2,'inbox',1,'fixture-raw','repository-message')`, ref.account.String(), ref.logicalMailbox.Bytes()); err != nil {
		t.Fatal("seed captured provider membership")
	}
	if _, err := pool.Exec(ctx, `INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active,projection_revision)
		VALUES($1,$2,'inbox',1,true,1)`, ref.account.String(), ref.logicalMailbox.Bytes()); err != nil {
		t.Fatal("seed captured provider mailbox")
	}
	return ledgerContractFixture{
		ledger: ledger,
		prepare: func(t *testing.T, part string) AttachmentRef {
			t.Helper()
			value := testAttachmentRef(t, part)
			if _, err := pool.Exec(ctx, `INSERT INTO node_attachments(
				account_id,message_id,part_id,descriptor_generation,actual_size,hydrated,filename,mime,disposition,content_id,size
			) VALUES($1,$2,$3,1,NULL,false,'fixture.bin','application/octet-stream','attachment','',0)`,
				value.account.String(), string(value.messageID), value.partPath); err != nil {
				t.Fatal("seed attachment descriptor")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_bindings(
				account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,reserved_bytes
			) VALUES($1,$2,$3,$4,1,'remote',0)`, value.account.String(), value.logicalMailbox.Bytes(), string(value.messageID), value.partPath); err != nil {
				t.Fatal("seed remote attachment binding")
			}
			return value
		},
		prepareMessage: func(t *testing.T, message, part string) AttachmentRef {
			t.Helper()
			value := testAttachmentRefFor(t, message, part)
			if _, err := pool.Exec(ctx, `INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id)
				VALUES($1,$2,'inbox',1,'fixture-raw',$3) ON CONFLICT DO NOTHING`, value.account.String(), value.logicalMailbox.Bytes(), string(value.messageID)); err != nil {
				t.Fatal("seed attachment membership")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO node_attachments(
				account_id,message_id,part_id,descriptor_generation,actual_size,hydrated,filename,mime,disposition,content_id,size
			) VALUES($1,$2,$3,1,NULL,false,'fixture.bin','application/octet-stream','attachment','',0)`,
				value.account.String(), string(value.messageID), value.partPath); err != nil {
				t.Fatal("seed attachment descriptor")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_bindings(
				account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,reserved_bytes
			) VALUES($1,$2,$3,$4,1,'remote',0)`, value.account.String(), value.logicalMailbox.Bytes(), string(value.messageID), value.partPath); err != nil {
				t.Fatal("seed remote attachment binding")
			}
			return value
		},
		duplicate: func(t *testing.T, source AttachmentRef) AttachmentRef {
			t.Helper()
			value := testAttachmentRefForMailbox(t, source.messageID, source.partPath, bytes.Repeat([]byte{'d'}, 32))
			if _, err := pool.Exec(ctx, `INSERT INTO node_memberships(account_id,logical_mailbox,provider_mailbox_id,epoch,raw_id,message_id)
				VALUES($1,$2,'duplicate',1,'fixture-raw',$3)`, value.account.String(), value.logicalMailbox.Bytes(), string(value.messageID)); err != nil {
				t.Fatal("seed duplicate attachment membership")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO node_provider_mailboxes(account_id,logical_mailbox,provider_mailbox_id,epoch,active,projection_revision)
				VALUES($1,$2,'duplicate',1,true,1)`, value.account.String(), value.logicalMailbox.Bytes()); err != nil {
				t.Fatal("seed duplicate attachment mailbox")
			}
			if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_bindings(
				account_id,logical_mailbox,message_id,part_id,descriptor_generation,state,reserved_bytes
			) VALUES($1,$2,$3,$4,1,'remote',0)`, value.account.String(), value.logicalMailbox.Bytes(), string(value.messageID), value.partPath); err != nil {
				t.Fatal("seed duplicate remote binding")
			}
			return value
		},
		reserved: func(t *testing.T) uint64 {
			t.Helper()
			var reserved int64
			if err := pool.QueryRow(ctx, `SELECT reserved_bytes FROM node_attachment_quota WHERE account_id=$1`, ref.account.String()).Scan(&reserved); err != nil || reserved < 0 {
				t.Fatal("read attachment quota reservation")
			}
			return uint64(reserved)
		},
		setQuota: func(t *testing.T, limit, used uint64) {
			t.Helper()
			if _, err := pool.Exec(ctx, `INSERT INTO node_attachment_quota(account_id,limit_bytes,used_bytes,reserved_bytes)
				VALUES($1,$2,$3,0) ON CONFLICT(tenant_id,account_id) DO UPDATE SET limit_bytes=EXCLUDED.limit_bytes,used_bytes=EXCLUDED.used_bytes`, ref.account.String(), int64(limit), int64(used)); err != nil {
				t.Fatal("seed configured quota drift")
			}
		},
		quotaLimit: func(t *testing.T) uint64 {
			t.Helper()
			var limit int64
			if err := pool.QueryRow(ctx, `SELECT limit_bytes FROM node_attachment_quota WHERE account_id=$1`, ref.account.String()).Scan(&limit); err != nil || limit < 0 {
				t.Fatal("read attachment quota limit")
			}
			return uint64(limit)
		},
	}
}

const liveAttachmentLedgerTables = `
CREATE TABLE node_attachments (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  account_id UUID NOT NULL, message_id TEXT NOT NULL, part_id TEXT NOT NULL,
  descriptor_generation BIGINT NOT NULL, actual_size BIGINT, hydrated BOOLEAN NOT NULL, content_digest BYTEA, blob_id BYTEA,
  filename TEXT NOT NULL, mime TEXT NOT NULL, disposition TEXT NOT NULL, content_id TEXT NOT NULL, size BIGINT NOT NULL,
  PRIMARY KEY(tenant_id,account_id,message_id,part_id)
);
CREATE TABLE node_memberships (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  account_id UUID NOT NULL, logical_mailbox BYTEA NOT NULL, provider_mailbox_id TEXT NOT NULL,
  epoch BIGINT NOT NULL, raw_id TEXT NOT NULL, message_id TEXT NOT NULL
);
CREATE TABLE node_provider_mailboxes (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  account_id UUID NOT NULL, logical_mailbox BYTEA NOT NULL, provider_mailbox_id TEXT NOT NULL,
  epoch BIGINT NOT NULL, active BOOLEAN NOT NULL, projection_revision BIGINT NOT NULL
);
CREATE TABLE node_attachment_quota (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  account_id UUID NOT NULL, limit_bytes BIGINT NOT NULL, used_bytes BIGINT NOT NULL, reserved_bytes BIGINT NOT NULL, updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(tenant_id,account_id)
);
CREATE TABLE node_attachment_bindings (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  account_id UUID NOT NULL, logical_mailbox BYTEA NOT NULL, message_id TEXT NOT NULL, part_id TEXT NOT NULL,
  descriptor_generation BIGINT NOT NULL, state TEXT NOT NULL, blob_id BYTEA, ref_wrap_nonce BYTEA, ref_wrapped_data_key BYTEA,
  publishing_ref_wrap_nonce BYTEA, publishing_ref_wrapped_data_key BYTEA,
  claim_token BYTEA, claim_started_at TIMESTAMPTZ, lease_expires_at TIMESTAMPTZ, reserved_bytes BIGINT NOT NULL, stage_id BYTEA,
  captured_provider_mailbox_id TEXT, captured_provider_epoch BIGINT, captured_provider_raw_id TEXT, captured_projection_revision BIGINT,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(tenant_id,account_id,logical_mailbox,message_id,part_id)
);
CREATE TABLE node_attachment_blobs (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  account_id UUID NOT NULL, blob_id BYTEA NOT NULL, plaintext_digest BYTEA NOT NULL, plaintext_size BIGINT NOT NULL,
  ciphertext_digest BYTEA NOT NULL, ciphertext_size BIGINT NOT NULL, format INTEGER NOT NULL, chunk_size INTEGER NOT NULL,
  object_id BYTEA NOT NULL, nonce_prefix BYTEA NOT NULL,
  canonical_wrap_nonce BYTEA NOT NULL, canonical_wrapped_data_key BYTEA NOT NULL, backend_kind TEXT NOT NULL, backend_version TEXT,
  backend_receipt_recorded BOOLEAN NOT NULL DEFAULT true,
  stage_id BYTEA, state TEXT NOT NULL, publish_token BYTEA, lease_expires_at TIMESTAMPTZ, delete_after TIMESTAMPTZ,
  hard_deadline TIMESTAMPTZ, reconcile_attempted_at TIMESTAMPTZ, updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(tenant_id,account_id,blob_id)
);
CREATE TABLE node_attachment_orphan_cleanup (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  backend_kind TEXT NOT NULL, blob_id BYTEA NOT NULL, backend_version TEXT NOT NULL, ciphertext_size BIGINT NOT NULL,
  first_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), last_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(tenant_id,backend_kind,blob_id,backend_version)
);
CREATE TABLE node_attachment_publishing_cleanup (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  account_id UUID NOT NULL, blob_id BYTEA NOT NULL, stage_id BYTEA NOT NULL, publish_token BYTEA NOT NULL,
  first_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(), last_observed_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(tenant_id,account_id,blob_id)
);
CREATE TABLE node_attachment_reconcile_cursors (
  tenant_id UUID NOT NULL DEFAULT '00000000-0000-4000-8000-0000000000aa',
  scanner_scope BYTEA NOT NULL, cursor BYTEA NOT NULL,
  updated_at TIMESTAMPTZ NOT NULL DEFAULT clock_timestamp(),
  PRIMARY KEY(tenant_id,scanner_scope)
);
`

// TestLivePostgresAttachmentStartupAdoptsChangedQuota restarts the attachment
// repository over stored attachment bytes with a different configured quota.
// A larger limit is adopted (the row is rewritten and the repository becomes
// ready); one below the stored bytes is refused with ErrQuotaBelowUsage and
// leaves the row alone.
func TestLivePostgresAttachmentStartupAdoptsChangedQuota(t *testing.T) {
	if os.Getenv("TEST_POSTGRES_URL") == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	// Start with quota A = 100 MiB and store one attachment.
	fixture := newLivePostgresLedgerFixture(t, 100<<20)
	seeded, ok := fixture.ledger.(*postgresAttachmentLedger)
	if !ok {
		t.Fatal("live fixture did not construct PostgreSQL ledger")
	}
	pool := seeded.pool
	ref := fixture.prepare(t, "9.1")
	source := &testPartSource{payload: []byte("attachment stored before a quota change"), descriptor: testPartDescriptor(ref), completeDigest: true}
	blobs := newMemoryBlobStore()
	first := newLivePostgresCrashRepository(t, seeded, source, blobs, ref.account)
	if _, err := first.Hydrate(ctx, ref); err != nil {
		t.Fatalf("store attachment under quota A = %v", err)
	}
	if err := first.Close(); err != nil {
		t.Fatal("close first repository")
	}
	storedLimit := func() (limit, used int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT limit_bytes,used_bytes FROM node_attachment_quota WHERE account_id=$1`, ref.account.String()).Scan(&limit, &used); err != nil {
			t.Fatal("read attachment quota row")
		}
		return limit, used
	}
	start := func(quota uint64) (*Repository, error) {
		t.Helper()
		ledger, err := newPostgresAttachmentLedger(context.Background(), pool, quota, nil)
		if err != nil {
			t.Fatal("construct restarted attachment ledger")
		}
		repository, err := newAttachmentRepository(repositoryDependencies{
			ledger: ledger, source: source, blobs: blobs, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
		})
		if err != nil {
			t.Fatal("construct restarted attachment repository")
		}
		return repository, repository.StartMaintenance(ctx, ref.account)
	}
	if _, used := storedLimit(); used <= 0 {
		t.Fatal("seeded attachment did not store any bytes")
	}

	// Restart with a larger quota B.
	larger, err := start(250 << 20)
	if err != nil {
		t.Fatalf("restart with a larger quota = %v", err)
	}
	if err := larger.Ready(ctx); err != nil {
		t.Fatalf("readiness after a larger quota = %v", err)
	}
	if limit, _ := storedLimit(); limit != 250<<20 {
		t.Fatalf("stored quota limit = %d, want %d", limit, int64(250<<20))
	}
	if err := larger.Close(); err != nil {
		t.Fatal("close repository")
	}

	// Restart with a quota below the bytes already stored.
	if _, err := pool.Exec(ctx, `UPDATE node_attachment_quota SET used_bytes=$2 WHERE account_id=$1`, ref.account.String(), int64(150<<20)); err != nil {
		t.Fatal("grow stored attachment usage")
	}
	smaller, err := start(100 << 20)
	defer smaller.Close()
	if !errors.Is(err, ErrQuotaBelowUsage) {
		t.Fatalf("restart with a quota below usage = %v, want ErrQuotaBelowUsage", err)
	}
	var below *QuotaBelowUsageError
	if !errors.As(err, &below) || below.ConfiguredBytes != 100<<20 || below.StoredBytes != 150<<20 {
		t.Fatalf("quota below usage detail = %#v", below)
	}
	if err := smaller.Ready(ctx); !errors.Is(err, ErrQuotaBelowUsage) {
		t.Fatalf("readiness with a quota below usage = %v, want ErrQuotaBelowUsage", err)
	}
	if limit, _ := storedLimit(); limit != 250<<20 {
		t.Fatalf("refused quota change rewrote the stored limit to %d", limit)
	}
}
