package accounttrust

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/accounttrust/trusttest"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

func (w *localWorld) postRecovery(path string, body []byte) *httptest.ResponseRecorder {
	w.t.Helper()
	request := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	recorder := httptest.NewRecorder()
	NewJoinHTTPHandler(w.authority).ServeHTTP(recorder, request)
	return recorder
}

func (w *localWorld) chainRequest(id identity.DeviceID, signer trusttest.Device, issued time.Time) []byte {
	w.t.Helper()
	issued = issued.UTC().Truncate(time.Second)
	body, err := json.Marshal(map[string]any{"kind": "node.recovery-chain-request.v1", "deviceID": id.String(), "issuedAt": issued.Format(time.RFC3339), "proof": base64.RawURLEncoding.EncodeToString(trusttest.Sign(signer.Signing, trust.RecoveryChainTranscript(id, w.audience, issued)))})
	if err != nil {
		w.t.Fatal(err)
	}
	return body
}

func (w *localWorld) useRequest(parent trust.TrustCheckpoint, entry trust.HistoryEntryV2, label string) []byte {
	w.t.Helper()
	return trusttest.RecoveryUseRequest(parent, w.wire(entry), label)
}

// newAuthority is a fresh authority over the world's store.
func (w *localWorld) newAuthority(operatorAdmission bool) *LocalAuthority {
	w.t.Helper()
	authority, err := NewLocalAuthority(LocalAuthorityConfig{Store: w.store, Account: w.accountID, Keys: w.node, Endpoints: []string{w.origin}, RecoveryAudience: w.audience, OperatorAdmission: operatorAdmission, Clock: w.clock.Now})
	if err != nil {
		w.t.Fatal(err)
	}
	return authority
}

// newPhone is a phone for the recovery key's person (pa).
func (w *localWorld) newPhone() trusttest.Device {
	return trusttest.NewDevice(w.a.PersonID, "ios", account.RoleAdmin)
}

// useWorld is an account whose admin a added a recovery key for its person
// through the Node, as the apps do.
func useWorld(t *testing.T) (*localWorld, trusttest.Device, account.TrustStateV2) {
	t.Helper()
	w := newLocalWorld(t, false)
	w.seedGenesis()
	key := trusttest.NewRecoveryKey(w.a.PersonID, account.RoleAdmin)
	evidence := trusttest.RecoveryMemberEvidence(w.accountID, key, w.nodeDev, w.clock.Now())
	if _, err := w.submit(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}, Evidence: evidence}); err != nil {
		t.Fatalf("add the recovery key = %v", err)
	}
	_, previous := w.head()
	return w, key, previous
}

// recoveryUsage is key's use after previous, adding added; signer, when set,
// signs instead of the key (a forgery).
func (w *localWorld) recoveryUsage(previous account.TrustStateV2, key, added trusttest.Device, signer *trusttest.Device) trust.HistoryEntryV2 {
	evidence := trusttest.RecoveryUseEvidence(w.accountID, key.ID, added.ID, w.clock.Now())
	by := key
	if signer != nil {
		by = *signer
		by.ID = key.ID
	}
	state := trusttest.Next(previous, by, trusttest.Change{Kind: account.TransitionV2Recovery, Add: []trusttest.Device{added}, Remove: []identity.DeviceID{key.ID}, Evidence: evidence})
	return trust.HistoryEntryV2{State: state, Evidence: evidence}
}

func TestRecoveryChainNeedsAValidProof(t *testing.T) {
	w, key, _ := useWorld(t)
	response := w.postRecovery("/v1/recovery/chain", w.chainRequest(key.ID, key, w.clock.Now()))
	if response.Code != http.StatusOK {
		t.Fatalf("with the key = %d %s", response.Code, response.Body)
	}
	var document struct{ Kind, Payload, Signature string }
	if err := json.Unmarshal(response.Body.Bytes(), &document); err != nil || document.Kind != ChainPageKind {
		t.Fatalf("page = %s", response.Body)
	}
	payload, _ := base64.RawURLEncoding.DecodeString(document.Payload)
	signature, _ := base64.RawURLEncoding.DecodeString(document.Signature)
	if !account.VerifyProtocolSignature(account.OperationNodeDocumentVerify, account.RoleDeviceSigning, w.node.SigningPublic(), trust.NodeDocumentTranscript(document.Kind, payload), signature) {
		t.Fatal("the page is not signed by the Node")
	}
	var page struct {
		Entries []json.RawMessage `json:"entries"`
	}
	if json.Unmarshal(payload, &page) != nil || len(page.Entries) != 2 {
		t.Fatalf("page holds %d entries, want genesis, add", len(page.Entries))
	}
}

func TestWrongProofAndUnknownIDLookTheSame(t *testing.T) {
	w, key, _ := useWorld(t)
	now := w.clock.Now()
	stranger := w.newPhone()
	wrong := w.postRecovery("/v1/recovery/chain", w.chainRequest(key.ID, stranger, now))
	cases := map[string]*httptest.ResponseRecorder{
		"unknown ID":    w.postRecovery("/v1/recovery/chain", w.chainRequest(stranger.ID, stranger, now)),
		"stale proof":   w.postRecovery("/v1/recovery/chain", w.chainRequest(key.ID, key, now.Add(-6*time.Minute))),
		"future proof":  w.postRecovery("/v1/recovery/chain", w.chainRequest(key.ID, key, now.Add(6*time.Minute))),
		"a device's ID": w.postRecovery("/v1/recovery/chain", w.chainRequest(w.a.ID, w.a, now)),
		"the Node's ID": w.postRecovery("/v1/recovery/chain", w.chainRequest(w.node.NodeID, w.nodeDev, now)),
	}
	none := newLocalWorld(t, false)
	none.seedGenesis()
	cases["a Node without a recovery member"] = none.postRecovery("/v1/recovery/chain", none.chainRequest(key.ID, key, none.clock.Now()))
	if wrong.Code != http.StatusNotFound {
		t.Fatalf("wrong proof = %d", wrong.Code)
	}
	for name, response := range cases {
		if response.Code != wrong.Code || !bytes.Equal(response.Body.Bytes(), wrong.Body.Bytes()) {
			t.Fatalf("%s = %d %s, want the same as a wrong proof: %s", name, response.Code, response.Body, wrong.Body)
		}
	}
}

// The whole use, through the route: the key leaves in the commit that adds the
// device, a lost answer can repeat, and the key is dead afterwards.
func TestUseThroughTheRoute(t *testing.T) {
	w, key, previous := useWorld(t)
	head, _ := w.head()
	phone := w.newPhone()
	entry := w.recoveryUsage(previous, key, phone, nil)
	response := w.postRecovery("/v1/recovery/use", w.useRequest(head.Checkpoint, entry, "Olha's iPhone"))
	if response.Code != http.StatusOK {
		t.Fatalf("use = %d %s", response.Code, response.Body)
	}
	after, commit := w.head()
	if after.Checkpoint != entry.Checkpoint() {
		t.Fatal("the head did not move")
	}
	if _, found := trust.MemberV2(commit.Members, key.ID); found {
		t.Fatal("the used key stayed in the same commit")
	}
	// Labels and the notice.
	labels, err := w.store.Labels(context.Background())
	if err != nil || labels[phone.ID] != "Olha's iPhone" {
		t.Fatalf("labels = %v, %v", labels, err)
	}
	notices := w.store.(*MemoryLocalStore).RecoveryNotices
	if len(notices) != 1 || notices[0].Platform != "ios" {
		t.Fatalf("notices = %+v", notices)
	}
	// The same entry again answers the receipt and writes nothing.
	repeat := w.postRecovery("/v1/recovery/use", w.useRequest(head.Checkpoint, entry, "Olha's iPhone"))
	payload := func(r *httptest.ResponseRecorder) string {
		var document struct{ Payload string }
		_ = json.Unmarshal(r.Body.Bytes(), &document)
		return document.Payload
	}
	if repeat.Code != http.StatusOK || payload(repeat) != payload(response) || payload(repeat) == "" {
		t.Fatalf("repeat = %d %s", repeat.Code, repeat.Body)
	}
	if len(w.store.(*MemoryLocalStore).RecoveryNotices) != 1 {
		t.Fatal("the repeat notified again")
	}
	// The key no longer reads the chain, and no longer signs a use.
	if read := w.postRecovery("/v1/recovery/chain", w.chainRequest(key.ID, key, w.clock.Now())); read.Code != http.StatusNotFound {
		t.Fatalf("chain after use = %d", read.Code)
	}
	again := w.newPhone()
	if second := w.postRecovery("/v1/recovery/use", w.useRequest(after.Checkpoint, w.recoveryUsage(previous, key, again, nil), "Thief")); second.Code != http.StatusNotFound {
		t.Fatalf("second use = %d %s", second.Code, second.Body)
	}
}

// Sync Control holds nothing, so what it could send is what the operator and a
// Node holding only public data could: entries without the seed's signature.
func TestNobodyWithoutTheSeedCanAdmitADevice(t *testing.T) {
	w, key, previous := useWorld(t)
	head, _ := w.head()
	phone := w.newPhone()
	stranger := trusttest.Device{Signing: trusttest.NewKey()}
	for name, forger := range map[string]trusttest.Device{"the Node": w.nodeDev, "a member device": w.a, "someone holding only public data": stranger} {
		entry := w.recoveryUsage(previous, key, phone, &forger)
		if response := w.postRecovery("/v1/recovery/use", w.useRequest(head.Checkpoint, entry, "Thief")); response.Code != http.StatusNotFound {
			t.Fatalf("%s = %d %s", name, response.Code, response.Body)
		}
		if after, _ := w.head(); after.Checkpoint != head.Checkpoint {
			t.Fatalf("%s moved the head", name)
		}
	}
	// A non-use change on this route is invalid.
	removal := trust.HistoryEntryV2{State: trusttest.Next(previous, w.a, trusttest.Change{Kind: account.TransitionV2Revocation, Remove: []identity.DeviceID{key.ID}})}
	if response := w.postRecovery("/v1/recovery/use", w.useRequest(head.Checkpoint, removal, "Thief")); response.Code != http.StatusBadRequest {
		t.Fatalf("a removal on the route = %d", response.Code)
	}
	if _, err := w.authority.NewOperatorOffer(context.Background(), nil); !errors.Is(err, ErrOperatorAdmissionOff) {
		t.Fatalf("operator offer = %v", err)
	}
	// The key's signature does not transfer to another device.
	honest := w.wire(w.recoveryUsage(previous, key, phone, nil))
	tampered := bytes.Replace(honest, []byte(phone.ID.String()), []byte(w.d.ID.String()), -1)
	if response := w.postRecovery("/v1/recovery/use", trusttest.RecoveryUseRequest(head.Checkpoint, tampered, "Thief")); response.Code == http.StatusOK {
		t.Fatal("a tampered entry was taken")
	}
}

// TestAMembersKeyAddsOnlyAMemberDevice: a member's recovery key adds a device
// for its own person with the member role; an admin device is refused.
func TestAMembersKeyAddsOnlyAMemberDevice(t *testing.T) {
	ctx := context.Background()
	w := newLocalWorld(t, false)
	w.seedGenesis()
	w.join(w.a, w.c, "Pixel")
	key := trusttest.NewRecoveryKey(w.c.PersonID, account.RoleMember)
	if _, err := w.submit(w.c, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}, Evidence: trusttest.RecoveryMemberEvidence(w.accountID, key, w.nodeDev, w.clock.Now())}); err != nil {
		t.Fatalf("member adds own key = %v", err)
	}
	head, previous := w.head()
	escalated := trusttest.NewDevice(w.c.PersonID, "ios", account.RoleAdmin)
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(w.recoveryUsage(previous, key, escalated, nil)), "Phone"); !errors.Is(err, ErrRefused) {
		t.Fatalf("member key adding an admin = %v", err)
	}
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(w.recoveryUsage(previous, key, trusttest.NewDevice(w.c.PersonID, "ios", account.RoleMember), nil)), "Phone"); err != nil {
		t.Fatalf("member key adding a member = %v", err)
	}
}

// TestARecoveryKeyNeedsItsOwnSignature: an admission of a recovery record
// without the key's own evidence, or with evidence for another person, is
// refused.
func TestARecoveryKeyNeedsItsOwnSignature(t *testing.T) {
	w := newLocalWorld(t, false)
	w.seedGenesis()
	key := trusttest.NewRecoveryKey(w.a.PersonID, account.RoleAdmin)
	if _, err := w.submit(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}}); !errors.Is(err, ErrRefused) {
		t.Fatalf("key without evidence = %v", err)
	}
	other := key
	other.PersonID = trusttest.NewPerson()
	if _, err := w.submit(w.a, trusttest.Change{Kind: account.TransitionV2Admission, Add: []trusttest.Device{key}, Evidence: trusttest.RecoveryMemberEvidence(w.accountID, other, w.nodeDev, w.clock.Now())}); !errors.Is(err, ErrRefused) {
		t.Fatalf("evidence for another person = %v", err)
	}
}

func TestStaleParentAnswersOnlyTheKeysHolder(t *testing.T) {
	w, key, previous := useWorld(t)
	head, _ := w.head()
	entry := w.recoveryUsage(previous, key, w.newPhone(), nil)
	w.join(w.a, w.b, "Mac")
	response := w.postRecovery("/v1/recovery/use", w.useRequest(head.Checkpoint, entry, "Phone"))
	if response.Code != http.StatusConflict {
		t.Fatalf("stale = %d %s", response.Code, response.Body)
	}
}

// A proof made for one Node isn't a proof at another: a hostile server the owner
// is tricked into can't replay it at the real one within its five minutes.
func TestChainProofForAnotherNodeIsRefused(t *testing.T) {
	w, key, _ := useWorld(t)
	issued := w.clock.Now().UTC().Truncate(time.Second)
	body, err := json.Marshal(map[string]any{"kind": "node.recovery-chain-request.v1", "deviceID": key.ID.String(), "issuedAt": issued.Format(time.RFC3339), "proof": base64.RawURLEncoding.EncodeToString(trusttest.Sign(key.Signing, trust.RecoveryChainTranscript(key.ID, "hostile.example:443", issued)))})
	if err != nil {
		t.Fatal(err)
	}
	if response := w.postRecovery("/v1/recovery/chain", body); response.Code != http.StatusNotFound {
		t.Fatalf("a proof for another Node = %d", response.Code)
	}
}

// countingStore counts how often the whole chain is read.
type countingStore struct {
	LocalStore
	chainReads int
}

func (store *countingStore) Commits(ctx context.Context) ([]Commit, error) {
	store.chainReads++
	return store.LocalStore.Commits(ctx)
}

// An unauthenticated request proves its key before it touches the mutex or the chain.
func TestAForgedUseTakesNoMutexAndReadsNoChain(t *testing.T) {
	w, key, previous := useWorld(t)
	head, _ := w.head()
	counting := &countingStore{LocalStore: w.store}
	w.store = counting
	w.authority = w.newAuthority(false)
	entry := w.recoveryUsage(previous, key, w.newPhone(), &w.a)
	w.authority.order.Lock()
	defer w.authority.order.Unlock()
	done := make(chan error, 1)
	wire := w.wire(entry)
	go func() {
		_, err := w.authority.UseRecoveryKey(context.Background(), head.Checkpoint, wire, "Thief")
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, ErrNotFound) {
			t.Fatalf("forged use = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a forged use waited for the trust mutex")
	}
}

// Forged requests that do read the chain (they may be repeats) stop at a budget, and answer
// "unavailable", so a real device's journal isn't cleared by it. A real key isn't budgeted.
func TestForgedUsesStopAtABudgetAndARealOneStillWorks(t *testing.T) {
	w, key, previous := useWorld(t)
	head, _ := w.head()
	counting := &countingStore{LocalStore: w.store}
	w.store = counting
	w.authority = w.newAuthority(false)
	ctx := context.Background()
	wire := w.wire(w.recoveryUsage(previous, key, w.newPhone(), &w.a))
	var last error
	for attempt := 0; attempt < maxUnprovenRecoveryReads+5; attempt++ {
		_, last = w.authority.UseRecoveryKey(ctx, head.Checkpoint, wire, "Thief")
	}
	if !errors.Is(last, ErrUnavailable) {
		t.Fatalf("past the budget = %v", last)
	}
	if counting.chainReads > maxUnprovenRecoveryReads {
		t.Fatalf("read the chain %d times", counting.chainReads)
	}
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, w.wire(w.recoveryUsage(previous, key, w.newPhone(), nil)), "Phone"); err != nil {
		t.Fatalf("the real key = %v", err)
	}
}

// A journalled entry that never landed goes stale; one that landed still answers.
func TestAStaleUseIsRefusedButARepeatStillAnswers(t *testing.T) {
	w, key, previous := useWorld(t)
	ctx := context.Background()
	head, _ := w.head()
	stale := w.wire(w.recoveryUsage(previous, key, w.newPhone(), nil))
	w.clock.Advance(maxRecoveryUseAge + time.Minute)
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, stale, "Phone"); !errors.Is(err, ErrRefused) {
		t.Fatalf("stale first apply = %v", err)
	}
	if after, _ := w.head(); after.Checkpoint != head.Checkpoint {
		t.Fatal("the stale use moved the head")
	}
	fresh := w.wire(w.recoveryUsage(previous, key, w.newPhone(), nil))
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, fresh, "Phone"); err != nil {
		t.Fatalf("fresh = %v", err)
	}
	w.clock.Advance(24 * time.Hour)
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, fresh, "Phone"); err != nil {
		t.Fatalf("a repeat long after = %v", err)
	}
}

// A restored Node has no high-water mark: its old head still holds a key that was used or replaced
// since. So after a restore the recovery routes wait for a member device to confirm the head.
func TestARestoredNodeServesNoRecoveryUntilADeviceConfirms(t *testing.T) {
	w, key, previous := useWorld(t)
	store := w.store.(*MemoryLocalStore)
	store.MarkRestored()
	ctx := context.Background()
	head, _ := w.head()
	if response := w.postRecovery("/v1/recovery/chain", w.chainRequest(key.ID, key, w.clock.Now())); response.Code != http.StatusNotFound {
		t.Fatalf("chain after a restore = %d", response.Code)
	}
	entry := w.wire(w.recoveryUsage(previous, key, w.newPhone(), nil))
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, entry, "Phone"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("use after a restore = %v", err)
	}
	// A page says so, so a device knows to confirm.
	page, err := w.authority.Chain(ctx, nil, MaxChainPageEntries)
	if err != nil || !page.RecoveryHold {
		t.Fatalf("page hold = %v, %v", page.RecoveryHold, err)
	}
	// A device behind or ahead of this head can't confirm it.
	stale := head.Checkpoint
	stale.Revision++
	if err := w.authority.ConfirmRecoveryRoutes(ctx, stale); err == nil {
		t.Fatal("confirmed another head")
	}
	if err := w.authority.ConfirmRecoveryRoutes(ctx, head.Checkpoint); err != nil {
		t.Fatal(err)
	}
	if response := w.postRecovery("/v1/recovery/chain", w.chainRequest(key.ID, key, w.clock.Now())); response.Code != http.StatusOK {
		t.Fatalf("chain once confirmed = %d", response.Code)
	}
	if _, err := w.authority.UseRecoveryKey(ctx, head.Checkpoint, entry, "Phone"); err != nil {
		t.Fatalf("use once confirmed = %v", err)
	}
}
