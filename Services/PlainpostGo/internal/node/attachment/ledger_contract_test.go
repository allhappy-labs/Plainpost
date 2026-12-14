package attachment

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"
)

// ledgerContractFixture is deliberately small: production and in-memory
// ledgers execute the same public-to-repository transition assertions without
// making the memory implementation a second production path.
type ledgerContractFixture struct {
	ledger         attachmentLedger
	prepare        func(*testing.T, string) AttachmentRef
	prepareMessage func(*testing.T, string, string) AttachmentRef
	duplicate      func(*testing.T, AttachmentRef) AttachmentRef
	reserved       func(*testing.T) uint64
	// setQuota stores an existing quota row as an earlier deployment left it.
	setQuota   func(t *testing.T, limit, used uint64)
	quotaLimit func(*testing.T) uint64
}

func runLedgerReserveContract(t *testing.T, fixture ledgerContractFixture) {
	t.Helper()
	ref := fixture.prepare(t, "1.2")
	claim, err := fixture.ledger.claim(context.Background(), ref, time.Now().UTC())
	if err != nil {
		t.Fatal("claim rejected a remote descriptor under an exact quota")
	}
	if claim.reserved != maxAttachmentBytes || fixture.reserved(t) != maxAttachmentBytes {
		t.Fatal("claim did not reserve the full attachment maximum before provider I/O")
	}
	if _, err := fixture.ledger.claim(context.Background(), ref, time.Now().UTC()); !errors.Is(err, ErrConflict) {
		t.Fatal("unexpired cross-process claim was not fenced")
	}
}

func runLedgerTakeoverContract(t *testing.T, fixture ledgerContractFixture) {
	t.Helper()
	ref := fixture.prepare(t, "2.3")
	// PostgreSQL TIMESTAMPTZ is microsecond-granular. Keeping the shared
	// boundary on that precision prevents the live takeover assertion from
	// accidentally falling just before a rounded stored lease.
	now := time.Now().UTC().Truncate(time.Microsecond)
	first, err := fixture.ledger.claim(context.Background(), ref, now)
	if err != nil {
		t.Fatal("initial claim failed")
	}
	if _, err := fixture.ledger.claim(context.Background(), ref, now.Add(attachmentClaimLease)); !errors.Is(err, ErrConflict) {
		t.Fatal("claim was stolen before the lease expired")
	}
	second, err := fixture.ledger.claim(context.Background(), ref, now.Add(attachmentClaimLease+time.Nanosecond))
	if err != nil {
		t.Fatal("expired claim was not taken over")
	}
	if first.token == second.token || fixture.reserved(t) != maxAttachmentBytes {
		t.Fatal("takeover did not replace the lease atomically")
	}
	if err := fixture.ledger.release(ref, first.token); !errors.Is(err, ErrConflict) {
		t.Fatal("stale claim token released a new owner's reservation")
	}
	if fixture.reserved(t) != maxAttachmentBytes {
		t.Fatal("stale release changed the live reservation")
	}
}

func runLedgerQuotaContract(t *testing.T, fixture ledgerContractFixture) {
	t.Helper()
	first := fixture.prepareMessage(t, "quota-message-1", "3.1")
	second := fixture.prepareMessage(t, "quota-message-2", "3.2")
	third := fixture.prepareMessage(t, "quota-message-3", "3.3")
	if _, err := fixture.ledger.claim(context.Background(), first, time.Now().UTC()); err != nil {
		t.Fatal("first worst-case reservation failed")
	}
	if _, err := fixture.ledger.claim(context.Background(), second, time.Now().UTC()); err != nil {
		t.Fatal("exact quota reservation failed")
	}
	if _, err := fixture.ledger.claim(context.Background(), third, time.Now().UTC()); !errors.Is(err, ErrQuotaExceeded) {
		t.Fatal("plus-one reservation did not fail before provider I/O")
	}
}

func runLedgerConfiguredQuotaDriftContract(t *testing.T, fixture ledgerContractFixture) {
	t.Helper()
	if fixture.setQuota == nil || fixture.quotaLimit == nil {
		t.Fatal("ledger fixture cannot establish an existing quota row")
	}
	ref := fixture.prepare(t, "3.4")
	// A changed deployment limit that still covers the stored bytes is adopted:
	// the configuration is the operator's current policy.
	for _, stored := range []uint64{150 << 20, 400 << 20} {
		fixture.setQuota(t, stored, 0)
		if err := fixture.ledger.ensureConfiguredQuota(context.Background(), ref.account); err != nil {
			t.Fatalf("configured quota change from %d bytes = %v, want adopted", stored, err)
		}
		if got := fixture.quotaLimit(t); got != 100<<20 {
			t.Fatalf("stored quota limit = %d, want the configured %d", got, uint64(100<<20))
		}
	}
	claim, err := fixture.ledger.claim(context.Background(), ref, time.Now().UTC())
	if err != nil {
		t.Fatalf("claim after an adopted quota change = %v", err)
	}
	if err := fixture.ledger.release(ref, claim.token); err != nil {
		t.Fatal("release claim after adopted quota change")
	}

	// A configured limit below the bytes already stored cannot be adopted
	// without evicting data, so it fails closed with its own category.
	fixture.setQuota(t, 300<<20, 150<<20)
	err = fixture.ledger.ensureConfiguredQuota(context.Background(), ref.account)
	if !errors.Is(err, ErrQuotaBelowUsage) {
		t.Fatalf("configured quota below usage = %v, want ErrQuotaBelowUsage", err)
	}
	var below *QuotaBelowUsageError
	if !errors.As(err, &below) || below.ConfiguredBytes != 100<<20 || below.StoredBytes != 150<<20 {
		t.Fatalf("configured quota below usage detail = %#v", below)
	}
	if _, err := fixture.ledger.claim(context.Background(), ref, time.Now().UTC()); !errors.Is(err, ErrQuotaBelowUsage) {
		t.Fatalf("claim with configured quota below usage = %v, want ErrQuotaBelowUsage", err)
	}
	if fixture.reserved(t) != 0 {
		t.Fatal("configured quota below usage retained a reservation")
	}
	if got := fixture.quotaLimit(t); got != 300<<20 {
		t.Fatalf("refused quota change rewrote the stored limit to %d", got)
	}
}

func runLedgerMessageAggregateContract(t *testing.T, fixture ledgerContractFixture) {
	t.Helper()
	first := fixture.prepare(t, "4.1")
	duplicate := fixture.duplicate(t, first)
	second := fixture.prepare(t, "4.2")
	now := time.Now().UTC()
	for _, ref := range []AttachmentRef{first, duplicate, second} {
		if _, err := fixture.ledger.claim(context.Background(), ref, now); err != nil {
			t.Fatal("unresolved distinct-part message claim was rejected")
		}
	}
	if fixture.reserved(t) != 3*maxAttachmentBytes {
		t.Fatal("logical mailbox claims did not retain independent account reservations")
	}
	third := fixture.prepare(t, "4.3")
	if _, err := fixture.ledger.claim(context.Background(), third, now); err != nil {
		t.Fatal("unresolved fourth distinct-part message claim was rejected")
	}
	if fixture.reserved(t) != 4*maxAttachmentBytes {
		t.Fatal("message aggregate claim changed the wrong reservation count")
	}
}

func runLedgerMessageAggregateConcurrencyContract(t *testing.T, fixture ledgerContractFixture) {
	t.Helper()
	refs := []AttachmentRef{fixture.prepare(t, "5.1"), fixture.prepare(t, "5.2")}
	start := make(chan struct{})
	errorsFound := make(chan error, len(refs))
	for _, ref := range refs {
		go func(value AttachmentRef) {
			<-start
			_, err := fixture.ledger.claim(context.Background(), value, time.Now().UTC())
			errorsFound <- err
		}(ref)
	}
	close(start)
	for range refs {
		if err := <-errorsFound; err != nil {
			t.Fatal("concurrent exact-limit claim was rejected")
		}
	}
	if fixture.reserved(t) != maxMessageAttachmentBytes {
		t.Fatal("concurrent exact-limit claims did not commit exactly 100 MiB")
	}
}

func newMemoryLedgerContractFixture(t *testing.T, quota uint64) ledgerContractFixture {
	t.Helper()
	ledger := newMemoryAttachmentLedger(quota)
	prepareMessage := func(t *testing.T, message, part string) AttachmentRef {
		t.Helper()
		ref := testAttachmentRefFor(t, message, part)
		ledger.addRemote(ref, 1)
		return ref
	}
	return ledgerContractFixture{
		ledger: ledger,
		prepare: func(t *testing.T, part string) AttachmentRef {
			t.Helper()
			return prepareMessage(t, "repository-message", part)
		},
		prepareMessage: prepareMessage,
		duplicate: func(t *testing.T, ref AttachmentRef) AttachmentRef {
			t.Helper()
			duplicate := testAttachmentRefForMailbox(t, ref.messageID, ref.partPath, bytes.Repeat([]byte{'d'}, 32))
			ledger.addRemote(duplicate, 1)
			return duplicate
		},
		reserved: func(*testing.T) uint64 { return ledger.reservedBytes() },
		setQuota: func(t *testing.T, limit, used uint64) {
			t.Helper()
			ledger.mu.Lock()
			defer ledger.mu.Unlock()
			ledger.quotaRow = true
			ledger.storedQuotaLimit = limit
			ledger.used = used
		},
		quotaLimit: func(*testing.T) uint64 {
			ledger.mu.Lock()
			defer ledger.mu.Unlock()
			return ledger.storedQuotaLimit
		},
	}
}
