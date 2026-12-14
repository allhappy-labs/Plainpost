package attachment

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func startAttachmentRepositoryForTest(t *testing.T, repository *Repository, account identity.AccountID) {
	t.Helper()
	if err := repository.StartMaintenance(context.Background(), account); err != nil {
		t.Fatal("start attachment repository test fixture")
	}
	t.Cleanup(func() { _ = repository.Close() })
}

func startAttachmentRepositoryForTestWithMaintenanceStopped(t *testing.T, repository *Repository, account identity.AccountID) {
	t.Helper()
	if err := repository.StartMaintenance(context.Background(), account); err != nil {
		t.Fatal("start attachment repository test fixture")
	}
	stopAttachmentMaintenanceForTest(t, repository)
	t.Cleanup(func() { _ = repository.Close() })
}

func stopAttachmentMaintenanceForTest(t *testing.T, repository *Repository) {
	t.Helper()
	repository.mu.Lock()
	maintenanceCancel := repository.maintenanceCancel
	maintenanceDone := repository.maintenanceDone
	repository.mu.Unlock()
	if maintenanceCancel == nil || maintenanceDone == nil {
		t.Fatal("attachment maintenance owner was not started")
	}
	maintenanceCancel()
	select {
	case <-maintenanceDone:
	case <-time.After(5 * time.Second):
		t.Fatal("attachment maintenance owner did not stop")
	}
}

// TestMessageAggregateActualBytesBound catches a message aggregate being
// rejected before its remote MIME siblings have authenticated actual sizes.
// Claims still reserve each part independently against account quota; the
// message ceiling is enforced from exact bytes when a part is finalized.
func TestMessageAggregateActualBytesBound(t *testing.T) {
	runLedgerMessageAggregateContract(t, newMemoryLedgerContractFixture(t, 500<<20))
}

func TestMessageAggregateConcurrentClaimsCommitExactLimit(t *testing.T) {
	runLedgerMessageAggregateConcurrencyContract(t, newMemoryLedgerContractFixture(t, 500<<20))
}

func TestMessageAggregateFinalizeIsAtomicAtExactPlusOne(t *testing.T) {
	for _, test := range []struct {
		name string
		size uint64
		fail bool
	}{
		{name: "exact", size: 0},
		{name: "plus one", size: 1, fail: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ledger := newMemoryAttachmentLedger(500 << 20)
			ref := testAttachmentRef(t, "6.1")
			prior := []AttachmentRef{testAttachmentRef(t, "6.2"), testAttachmentRef(t, "6.3")}
			for _, value := range append([]AttachmentRef{ref}, prior...) {
				ledger.addRemote(value, 1)
			}
			for index, priorRef := range prior {
				priorClaim, err := ledger.claim(context.Background(), priorRef, time.Now().UTC())
				if err != nil {
					t.Fatal("claim exact-size aggregate sibling")
				}
				priorValue := testPublishedFilesystemPublicationSize(t, maxAttachmentBytes, byte(140+index))
				if err := ledger.attachStage(priorRef, priorClaim.token, priorValue.stage); err != nil {
					t.Fatal("attach aggregate sibling publication stage")
				}
				if err := ledger.publish(priorRef, priorClaim.token, priorValue); err != nil {
					t.Fatal("persist aggregate sibling publication intent")
				}
				if err := ledger.recordPublished(priorRef, priorClaim.token, priorValue); err != nil {
					t.Fatal("record aggregate sibling object")
				}
				if err := ledger.available(priorRef, priorClaim.token, priorValue); err != nil {
					t.Fatal("finalize exact-size aggregate sibling")
				}
			}
			claim, err := ledger.claim(context.Background(), ref, time.Now().UTC())
			if err != nil {
				t.Fatal("claim candidate below message aggregate")
			}
			value := testPublishedFilesystemPublicationSize(t, test.size, byte(130+test.size))
			if err := ledger.attachStage(ref, claim.token, value.stage); err != nil {
				t.Fatal("attach publication stage")
			}
			if err := ledger.publish(ref, claim.token, value); err != nil {
				t.Fatal("persist publication intent")
			}
			if err := ledger.recordPublished(ref, claim.token, value); err != nil {
				t.Fatal("record exact published object")
			}
			err = ledger.available(ref, claim.token, value)
			if test.fail {
				if !errors.Is(err, ErrQuotaExceeded) {
					t.Fatal("one-byte message overflow did not reject finalization")
				}
				ledger.mu.Lock()
				binding := ledger.bindings[ref]
				unchanged := binding.state == AttachmentHydrating && binding.reserved == maxAttachmentBytes && binding.publish != nil && samePublication(*binding.publish, value)
				ledger.mu.Unlock()
				if !unchanged || ledger.reservedBytes() != maxAttachmentBytes || ledger.usedBytes() != maxMessageAttachmentBytes {
					t.Fatal("rejected finalization partially changed binding, blob, or quota")
				}
				return
			}
			if err != nil || ledger.reservedBytes() != 0 || ledger.usedBytes() != maxMessageAttachmentBytes {
				t.Fatal("exact 100 MiB finalization did not commit atomically")
			}
		})
	}
}

// TestHydrationClaimReservesWorstCaseBeforeProviderIO is the first lifecycle
// boundary: the ledger must reserve the full Task 4 maximum before the caller
// can be authorised to fetch a single provider byte.  A declared descriptor
// size is deliberately absent from this test because it is non-authoritative.
func TestHydrationClaimReservesWorstCaseBeforeProviderIO(t *testing.T) {
	runLedgerReserveContract(t, newMemoryLedgerContractFixture(t, 100<<20))
}

// TestHydrationClaimLeaseTakeoverFencesOldToken proves that ownership lives in
// durable state rather than a process-local singleflight map. The former owner
// cannot attach a stage, publish, or release quota after an expired-lease CAS.
func TestHydrationClaimLeaseTakeoverFencesOldToken(t *testing.T) {
	runLedgerTakeoverContract(t, newMemoryLedgerContractFixture(t, 150<<20))
}

// TestHydrationClaimQuotaRejectsBeforeProviderIO makes quota exhaustion
// observable at the claim boundary. This is intentionally two 100 MiB
// accounts: the 50 MiB reservation is exact, while plus-one cannot fetch.
func TestHydrationClaimQuotaRejectsBeforeProviderIO(t *testing.T) {
	runLedgerQuotaContract(t, newMemoryLedgerContractFixture(t, 100<<20))
}

// TestHydrationClaimRejectsConfiguredQuotaDriftBeforeProviderIO proves an
// existing quota row cannot be silently rewritten or bypassed by a direct
// hydration claim before maintenance reports the configuration error.
func TestHydrationClaimRejectsConfiguredQuotaDriftBeforeProviderIO(t *testing.T) {
	runLedgerConfiguredQuotaDriftContract(t, newMemoryLedgerContractFixture(t, 100<<20))
}

func testAttachmentRef(t *testing.T, part string) AttachmentRef {
	return testAttachmentRefFor(t, "repository-message", part)
}

func testAttachmentRefFor(t *testing.T, message, part string) AttachmentRef {
	return testAttachmentRefForMailbox(t, mail.MessageID(message), part, []byte("0123456789abcdefghijklmnopqrstuv"))
}

func testAttachmentRefForMailbox(t *testing.T, message mail.MessageID, part string, mailboxBytes []byte) AttachmentRef {
	t.Helper()
	mailbox, err := identity.NewLogicalMailboxID(mailboxBytes)
	if err != nil {
		t.Fatal("test mailbox must be valid")
	}
	ref, err := NewAttachmentRef(testAttachmentAccount(), mailbox, message, part)
	if err != nil {
		t.Fatal("test attachment ref must be valid")
	}
	return ref
}
