package centrallink

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

// linkedHarness is a Node with a Central configured and its manifests
// mounted, linked by a device's Turn On.
func linkedHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, nil)
	central := h.central
	h.manager.config.CentralOrigin = central.origin()
	h.manager.config.Manifests = func(time.Time) ([]account.SignedManifest, error) {
		key := central.key
		key.PrivateKey = nil
		return []account.SignedManifest{{Keys: []account.ManifestKey{key}}}, nil
	}
	h.install()
	return h
}

// S1: Central refusing an envelope makes the Node resync and resume at
// once, not after the daily rotation.
func TestRelayRefusalResyncsAndResumesAtOnce(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	syncs := len(h.central.recipients)
	h.manager.pass(ctx, false)
	if h.central.resumes != 0 || len(h.central.recipients) != syncs {
		t.Fatal("an idle pass resumed or resynced")
	}
	RelayAuthorizer{Store: h.store, Client: h.config.Client, Refused: h.manager.RelayRefused}.RelayRefused(401, "")
	h.manager.pass(ctx, false)
	if h.central.resumes != 1 {
		t.Fatalf("resumes after a refusal = %d", h.central.resumes)
	}
	if len(h.central.recipients) != syncs+1 {
		t.Fatal("no resync after a refusal")
	}
	record, _, _, _ := h.store.Load(ctx)
	if record.State != linkwire.StateOn || record.Credential != h.central.credential {
		t.Fatalf("record after resume = %+v", record)
	}
	// Bounded: another refusal within the minute resyncs but doesn't resume.
	h.manager.RelayRefused(401, "")
	h.manager.pass(ctx, false)
	if h.central.resumes != 1 {
		t.Fatal("resumed again within the minute")
	}
	h.clock.Advance(2 * time.Minute)
	h.manager.pass(ctx, false)
	if h.central.resumes != 2 {
		t.Fatal("a pending resume never ran")
	}
}

// S1: a resume Central refuses for good stops the link, which /v1/status
// reports; the producer then falls back (the record isn't active).
func TestRefusedResumeStopsTheLink(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	h.central.set(func(central *fakeCentral) { central.deleted = true })
	h.manager.RelayRefused(401, "")
	h.manager.pass(ctx, false)
	record, _, _, _ := h.store.Load(ctx)
	if record.State != linkwire.StateStopped || record.Active() {
		t.Fatalf("state after a refused resume = %q", record.State)
	}
	object, found := h.manager.StatusObject(ctx)
	state, err := linkwire.DecodeStatusObject(object)
	if !found || err != nil || state.State != linkwire.StateStopped {
		t.Fatalf("status = %s %v", object, err)
	}
	if _, err := (RelayAuthorizer{Store: h.store, Client: h.config.Client}).AuthorizeRelayHeaders(ctx, http.MethodPost, "/v1/notifications", []byte("{}")); err == nil {
		t.Fatal("a stopped link still authorizes envelopes")
	}
	// Turn On again replaces it.
	h.central.set(func(central *fakeCentral) { central.deleted = false })
	h.install()
	record, _, _, _ = h.store.Load(ctx)
	if record.State != linkwire.StateOn {
		t.Fatalf("Turn On after a stop = %q", record.State)
	}
}

// A challenge is good for one install even when two race: it is consumed
// before anything is written.
func TestChallengeIsConsumedBeforeTheWrite(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	result, err := h.manager.Challenge(ctx, h.principal(h.iphone))
	if err != nil {
		t.Fatal(err)
	}
	challenge, _ := linkwire.VerifiedChallenge(result.Challenge, time.Now())
	linkResult := h.central.linkResult(&challenge.Nonce, false, challenge.AccountID, challenge.NodeID, challenge.NodeSigningPublicKey)
	install := linkwire.LinkInstall{CentralKey: h.central.pinned(), Link: linkResult.Link, Origin: h.central.origin(), SealedCredential: linkResult.SealedCredential}
	// The store refuses the write: the challenge is spent all the same.
	h.manager.config.Store = failingStore{h.store}
	if _, err := h.manager.Install(ctx, h.principal(h.iphone), install); err == nil {
		t.Fatal("install over a failing store")
	}
	h.manager.config.Store = h.store
	if _, err := h.manager.Install(ctx, h.principal(h.iphone), install); err != ErrChallenge {
		t.Fatalf("second install of one challenge = %v", err)
	}
}

type failingStore struct{ Store }

func (failingStore) Save(context.Context, uint64, Record) (uint64, error) { return 0, ErrUnavailable }

// The recipient sync carries when the Node last removed a member, so
// Central voids older deletion orders.
func TestRecipientSyncCarriesOrdersNotBefore(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, nil)
	h.install()
	if got := h.central.ordersNotBefore[len(h.central.ordersNotBefore)-1]; got != nil {
		t.Fatalf("orders not before with no removal = %v", got)
	}
	removal := time.Date(2026, 10, 24, 12, 0, 1, 0, time.UTC)
	h.sync.mu.Lock()
	h.sync.notBefore = &removal
	h.sync.mu.Unlock()
	h.sync.bump()
	h.manager.pass(ctx, false)
	got := h.central.ordersNotBefore[len(h.central.ordersNotBefore)-1]
	if got == nil || !got.Equal(removal) {
		t.Fatalf("orders not before = %v", got)
	}
}
