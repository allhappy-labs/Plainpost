package attachment

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// runLivePostgresPublicationCrashMatrix injects one failure at each SQL
// lifecycle boundary while all successful transitions use the real
// serializable PostgreSQL ledger.  The post-commit boundaries must converge
// on a fresh Repository without fetching or publishing a second object.
func runLivePostgresPublicationCrashMatrix(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name           string
		partPath       string
		boundary       livePublicationBoundary
		needsRehydrate bool
	}{
		{name: "attach stage transaction", partPath: "6.1", boundary: liveAttachStageBoundary, needsRehydrate: true},
		{name: "publish intent transaction", partPath: "6.2", boundary: livePublishBoundary, needsRehydrate: true},
		{name: "published receipt transaction", partPath: "6.3", boundary: liveRecordPublishedBoundary},
		{name: "availability transaction", partPath: "6.4", boundary: liveAvailableBoundary},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newLivePostgresLedgerFixture(t, 100<<20)
			ledger, ok := fixture.ledger.(*postgresAttachmentLedger)
			if !ok {
				t.Fatal("live fixture did not construct PostgreSQL ledger")
			}
			ref := fixture.prepare(t, tc.partPath)
			descriptor := testPartDescriptor(ref)
			source := &testPartSource{payload: []byte("live PostgreSQL publication DB boundary"), descriptor: descriptor, completeDigest: true}
			faults := &livePostgresPublicationFailpointLedger{postgresAttachmentLedger: ledger, boundary: tc.boundary}
			blobs := newMemoryBlobStore()
			repository := newLivePostgresCrashRepository(t, faults, source, blobs, ref.account)
			if _, err := repository.Hydrate(context.Background(), ref); !errors.Is(err, ErrUnavailable) {
				t.Fatalf("%s failure = %v, want unavailable", tc.name, err)
			}
			if !faults.fired {
				t.Fatal("publication crash fixture did not reach its intended failpoint")
			}
			if err := repository.Close(); err != nil {
				t.Fatal("close crashed live PostgreSQL publisher")
			}

			restarted := newLivePostgresCrashRepository(t, ledger, source, blobs, ref.account)
			defer restarted.Close()
			if tc.needsRehydrate {
				if _, err := restarted.Hydrate(context.Background(), ref); err != nil {
					t.Fatalf("%s restart retry = %v", tc.name, err)
				}
			} else {
				// StartMaintenance runs recovery before readiness; no second provider
				// fetch is permitted after Commit succeeded.
				if source.calls != 1 {
					t.Fatalf("%s committed publication refetched before restart recovery", tc.name)
				}
			}
			reader, err := restarted.Open(context.Background(), ref)
			if err != nil {
				t.Fatalf("%s did not converge to an available exact receipt: %v", tc.name, err)
			}
			if err := reader.Close(); err != nil {
				t.Fatal("close recovered live PostgreSQL reader")
			}
			if tc.needsRehydrate && source.calls != 2 {
				t.Fatalf("%s retry calls = %d, want exactly two", tc.name, source.calls)
			}
		})
	}
}

type livePublicationBoundary uint8

const (
	liveAttachStageBoundary livePublicationBoundary = iota + 1
	livePublishBoundary
	liveRecordPublishedBoundary
	liveAvailableBoundary
)

type livePostgresPublicationFailpointLedger struct {
	*postgresAttachmentLedger
	boundary livePublicationBoundary
	fired    bool
}

// TestLivePostgresPublicationFailpointsRouteEachOperation is intentionally
// non-live: it proves every crash owner reaches its own injected boundary
// before a PostgreSQL call is attempted. The live matrix below then proves
// the real ledger converges after that boundary fails.
func TestLivePostgresPublicationFailpointsRouteEachOperation(t *testing.T) {
	ref := testAttachmentRef(t, "6.9")
	token := claimToken{bytes: [16]byte{1}}
	stage := StageID{bytes: [16]byte{1}}
	for _, tc := range []struct {
		name     string
		boundary livePublicationBoundary
		invoke   func(*livePostgresPublicationFailpointLedger) error
	}{
		{name: "attach stage", boundary: liveAttachStageBoundary, invoke: func(ledger *livePostgresPublicationFailpointLedger) error {
			return ledger.attachStage(ref, token, stage)
		}},
		{name: "publish", boundary: livePublishBoundary, invoke: func(ledger *livePostgresPublicationFailpointLedger) error {
			return ledger.publish(ref, token, publication{})
		}},
		{name: "record published", boundary: liveRecordPublishedBoundary, invoke: func(ledger *livePostgresPublicationFailpointLedger) error {
			return ledger.recordPublished(ref, token, publication{})
		}},
		{name: "available", boundary: liveAvailableBoundary, invoke: func(ledger *livePostgresPublicationFailpointLedger) error {
			return ledger.available(ref, token, publication{})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := &livePostgresPublicationFailpointLedger{boundary: tc.boundary}
			if err := tc.invoke(ledger); !errors.Is(err, ErrUnavailable) {
				t.Fatal("publication failpoint did not return unavailable")
			}
			if !ledger.fired {
				t.Fatal("publication failpoint was not reached")
			}
		})
	}
	t.Run("record published contextual dispatch", func(t *testing.T) {
		ledger := &livePostgresPublicationFailpointLedger{boundary: liveRecordPublishedBoundary}
		if err := recordPublishedWithContext(context.Background(), ledger, ref, token, publication{}); !errors.Is(err, ErrUnavailable) {
			t.Fatal("contextual publication failpoint did not return unavailable")
		}
		if !ledger.fired {
			t.Fatal("contextual publication failpoint was not reached")
		}
	})
}

func (l *livePostgresPublicationFailpointLedger) fail(boundary livePublicationBoundary) error {
	if l.boundary == boundary && !l.fired {
		l.fired = true
		return ErrUnavailable
	}
	return nil
}

func (l *livePostgresPublicationFailpointLedger) attachStage(ref AttachmentRef, token claimToken, stage StageID) error {
	if err := l.fail(liveAttachStageBoundary); err != nil {
		return err
	}
	return l.postgresAttachmentLedger.attachStage(ref, token, stage)
}

func (l *livePostgresPublicationFailpointLedger) publish(ref AttachmentRef, token claimToken, value publication) error {
	if err := l.fail(livePublishBoundary); err != nil {
		return err
	}
	return l.postgresAttachmentLedger.publish(ref, token, value)
}

func (l *livePostgresPublicationFailpointLedger) recordPublished(ref AttachmentRef, token claimToken, value publication) error {
	if err := l.fail(liveRecordPublishedBoundary); err != nil {
		return err
	}
	return l.postgresAttachmentLedger.recordPublished(ref, token, value)
}

func (l *livePostgresPublicationFailpointLedger) recordPublishedContext(ctx context.Context, ref AttachmentRef, token claimToken, value publication) error {
	if err := l.fail(liveRecordPublishedBoundary); err != nil {
		return err
	}
	return l.postgresAttachmentLedger.recordPublishedContext(ctx, ref, token, value)
}

func (l *livePostgresPublicationFailpointLedger) available(ref AttachmentRef, token claimToken, value publication) error {
	if err := l.fail(liveAvailableBoundary); err != nil {
		return err
	}
	return l.postgresAttachmentLedger.available(ref, token, value)
}

// runLivePostgresDeleteCrashMatrix drives actual BlobStore.Delete through a
// real PostgreSQL deletion receipt.  A pre-delete outage retains the receipt;
// a post-delete cancellation models process death before database finalization
// and the restarted repository proves exact absence before releasing quota.
func runLivePostgresDeleteCrashMatrix(t *testing.T) {
	t.Helper()
	for _, tc := range []struct {
		name     string
		partPath string
		mode     liveDeleteCrashMode
	}{
		{name: "before backend delete", partPath: "7.1", mode: liveDeleteCrashBefore},
		{name: "after backend delete before DB acknowledgement", partPath: "7.2", mode: liveDeleteCrashAfter},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newLivePostgresLedgerFixture(t, 100<<20)
			ledger, ok := fixture.ledger.(*postgresAttachmentLedger)
			if !ok {
				t.Fatal("live fixture did not construct PostgreSQL ledger")
			}
			ref := fixture.prepare(t, tc.partPath)
			descriptor := testPartDescriptor(ref)
			blobs := &liveDeleteCrashBlobStore{BlobStore: newMemoryBlobStore(), mode: tc.mode}
			repository := newLivePostgresCrashRepository(t, ledger, &testPartSource{payload: []byte("live PostgreSQL deletion receipt"), descriptor: descriptor, completeDigest: true}, blobs, ref.account)
			if _, err := repository.Hydrate(context.Background(), ref); err != nil {
				t.Fatal("seed live PostgreSQL available deletion candidate")
			}
			result, err := repository.purgeAccount(context.Background(), ref.account)
			if !errors.Is(err, ErrUnavailable) && !errors.Is(err, context.Canceled) {
				t.Fatalf("%s initial crash result = %+v, %v", tc.name, result, err)
			}
			if !blobs.fired {
				t.Fatal("delete crash fixture did not reach its intended failpoint")
			}
			if fixture.reserved(t) != 0 {
				t.Fatal("delete crash retained a hydration reservation")
			}
			var used int64
			if err := ledger.pool.QueryRow(context.Background(), `SELECT used_bytes FROM node_attachment_quota WHERE account_id=$1`, ref.account.String()).Scan(&used); err != nil || used == 0 {
				t.Fatal("delete crash released the real PostgreSQL quota before replay")
			}
			if err := repository.Close(); err != nil {
				t.Fatal("close crashed live PostgreSQL deleter")
			}

			blobs.mode = liveDeleteCrashNone
			restarted := newLivePostgresCrashRepository(t, ledger, &testPartSource{descriptor: descriptor, completeDigest: true}, blobs, ref.account)
			defer restarted.Close()
			if err := ledger.pool.QueryRow(context.Background(), `SELECT used_bytes FROM node_attachment_quota WHERE account_id=$1`, ref.account.String()).Scan(&used); err != nil || used != 0 {
				t.Fatal("restart deletion replay did not finalize the one exact PostgreSQL receipt")
			}
		})
	}
}

type liveDeleteCrashMode uint8

const (
	liveDeleteCrashNone liveDeleteCrashMode = iota
	liveDeleteCrashBefore
	liveDeleteCrashAfter
)

type liveDeleteCrashBlobStore struct {
	BlobStore
	mode  liveDeleteCrashMode
	fired bool
}

func (s *liveDeleteCrashBlobStore) Delete(ctx context.Context, object StoredObject) error {
	if s.mode == liveDeleteCrashBefore {
		s.mode = liveDeleteCrashNone
		s.fired = true
		return ErrUnavailable
	}
	if err := s.BlobStore.Delete(ctx, object); err != nil {
		return err
	}
	if s.mode == liveDeleteCrashAfter {
		s.mode = liveDeleteCrashNone
		s.fired = true
		return context.Canceled
	}
	return nil
}

func newLivePostgresCrashRepository(t *testing.T, ledger attachmentLedger, source *testPartSource, blobs BlobStore, account identity.AccountID) *Repository {
	t.Helper()
	repository, err := newAttachmentRepository(repositoryDependencies{
		ledger: ledger, source: source, blobs: blobs, roots: fixedAttachmentRootProvider{root: fixedRootKey()}, now: func() time.Time { return time.Now().UTC() },
	})
	if err != nil {
		t.Fatal("construct live PostgreSQL crash repository")
	}
	startAttachmentRepositoryForTest(t, repository, account)
	return repository
}
