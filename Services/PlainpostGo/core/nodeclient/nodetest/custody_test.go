package nodetest

import (
	"context"
	"crypto/sha256"
	"errors"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/nodeclient"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func verifyP256(public, transcript, signature []byte) bool {
	return account.VerifyP256Signature(public, transcript, signature)
}

var issued = time.Date(2027, 1, 15, 8, 0, 0, 0, time.UTC)

func prepare(t *testing.T, custody *Custody, method, path string, body []byte) nodeclient.Prepared {
	t.Helper()
	prepared, err := custody.Prepare(context.Background(), nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: method, Path: path, Body: body, IssuedAt: issued})
	if err != nil {
		t.Fatalf("prepare %s %s: %v", method, path, err)
	}
	return prepared
}

// state is the record as lane-v1 observes it, with the port's Pending answer checked against it.
func state(t *testing.T, custody *Custody) Observation {
	t.Helper()
	value, err := custody.Pending(context.Background(), laneAccount)
	if err != nil {
		t.Fatal(err)
	}
	observed, ok := custody.Observe(laneAccount)
	if !ok {
		t.Fatal("no record")
	}
	if (value.Pending == nil) != (observed.Pending == nil) || (value.RetainedMutation == nil) != (observed.Retained == nil) {
		t.Fatalf("Pending %+v disagrees with the record %+v", value, observed)
	}
	return observed
}

func settle(t *testing.T, custody *Custody, reservation *nodeclient.Reservation, outcome nodeclient.SettleOutcome) nodeclient.SettleResult {
	t.Helper()
	result, err := custody.Settle(context.Background(), laneAccount, reservation, outcome)
	if err != nil {
		t.Fatalf("settle %s: %v", outcome.Kind, err)
	}
	return result
}

func TestCustodySignsTheRequestTranscriptWithItsP256Key(t *testing.T) {
	custody := NewCustody(NewKeychain(), NewKey())
	custody.Enroll(laneAccount, LaneEnrollment(5))
	body := []byte(`{"q":1}`)
	prepared := prepare(t, custody, http.MethodPost, "/v1/search", body)
	signed, err := DecodeSignedRequestHeader(prepared.Header)
	if err != nil {
		t.Fatal(err)
	}
	if signed.Sequence != 5 || signed.Audience != DefaultHost || signed.ClientID != LaneEnrollment(1).ClientID || signed.BodySHA256 != sha256.Sum256(body) ||
		!signed.IssuedAt.Equal(issued) || prepared.Reservation.Digest != RequestDigest(signed) || prepared.Reservation.Sequence != 5 ||
		!prepared.Reservation.IssuedAt.Equal(issued) || !prepared.NewlyReserved || prepared.SignedRequestDigest != sha256.Sum256([]byte(prepared.Header)) {
		t.Fatalf("signed %+v", signed)
	}
	if !verifyP256(custody.PublicKey(), RequestTranscript(signed), signed.Signature) {
		t.Fatal("the request signature doesn't verify")
	}
	// Low S, as the Node demands.
	signed.Signature[0] ^= 1
	if verifyP256(custody.PublicKey(), RequestTranscript(signed), signed.Signature) {
		t.Fatal("a tampered signature verifies")
	}
	if EncodeSignedRequestHeader(mustDecode(t, prepared.Header)) != prepared.Header {
		t.Fatal("the header doesn't round-trip")
	}
	check, err := custody.Check(context.Background(), laneAccount)
	if err != nil || !check.ReadWrite || check.NodeID.String() != VectorNode || check.Audience != DefaultHost || check.TrustEpoch.Uint64() != 1 ||
		check.Binding == "" || check.Refusal != "" {
		t.Fatalf("check %+v %v", check, err)
	}
	custody.Refuse(laneAccount, "vaultLocked")
	if check, _ := custody.Check(context.Background(), laneAccount); check.ReadWrite || check.Refusal != nodeclient.RefusalNotAdmitted {
		t.Fatalf("refused check %+v", check)
	}
	if _, err := custody.Prepare(context.Background(), nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "GET", Path: "/v1/status", IssuedAt: issued}); nodeclient.RefusalOf(err) != nodeclient.RefusalNotAdmitted {
		t.Fatalf("prepare while refused: %v", err)
	}
	if check, err := custody.Check(context.Background(), "nobody"); err != nil || check.ReadWrite || check.Refusal != nodeclient.RefusalNoSession {
		t.Fatalf("check without a record %+v %v", check, err)
	}
}

func mustDecode(t *testing.T, header string) SignedRequest {
	t.Helper()
	signed, err := DecodeSignedRequestHeader(header)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func TestCustodyRecordPersistsAcrossReopen(t *testing.T) {
	keychain := NewKeychain()
	key := KeyFromScalar([]byte{7})
	custody := NewCustody(keychain, key)
	custody.Enroll(laneAccount, LaneEnrollment(1))
	delta := DeltaRequestBody("c1", 1, 25000)
	prepared := prepare(t, custody, http.MethodPost, "/v1/mail/deltas", delta)
	settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleUncertain})

	reopened := custody.Reopen()
	if string(reopened.PublicKey()) != string(custody.PublicKey()) {
		t.Fatal("the key changed across a restart")
	}
	got := state(t, reopened)
	if got.NextSequence != 1 || got.Pending == nil || string(got.Pending.Body) != string(delta) || got.Pending.Method != "POST" ||
		got.Pending.Path != "/v1/mail/deltas" || !got.Pending.IssuedAt.Equal(issued) || got.Pending.Digest != prepared.Reservation.Digest {
		t.Fatalf("after reopen %+v", got)
	}
	// Preparing the same request again is the replay: the same reservation and bytes, signed again.
	later := issued.Add(time.Minute)
	replay, err := reopened.Prepare(context.Background(), nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "POST", Path: "/v1/mail/deltas", Body: delta, IssuedAt: later})
	if err != nil || replay.NewlyReserved || replay.Reservation != prepared.Reservation || RequestDigest(mustDecode(t, replay.Header)) != prepared.Reservation.Digest {
		t.Fatalf("replay %+v %v", replay, err)
	}
	if _, err := reopened.Prepare(context.Background(), nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "GET", Path: "/v1/status", IssuedAt: later}); nodeclient.RefusalOf(err) != nodeclient.RefusalPendingMismatch || !errors.Is(err, nodeclient.ErrApplicationResultUncertain) {
		t.Fatalf("a different request over a pending one: %v", err)
	}
	settle(t, reopened, &replay.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit})
	if got := state(t, NewCustody(keychain, key)); got.NextSequence != 2 || got.Pending != nil {
		t.Fatalf("after the replay %+v", got)
	}

	// A generic body lives in memory only: after a restart it is lost and abandoned.
	search := prepare(t, reopened, http.MethodPost, "/v1/search", []byte(`{"q":1}`))
	settle(t, reopened, &search.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleUncertain})
	if got := state(t, reopened); got.Pending.Body == nil {
		t.Fatal("the live process lost the body")
	}
	restarted := reopened.Reopen()
	if got := state(t, restarted); got.Pending == nil || got.Pending.Body != nil {
		t.Fatalf("a generic body survived the restart: %+v", got.Pending)
	}
	// A body that didn't survive can't be replayed: the same request is a mismatch, and the gap is abandoned.
	if _, err := restarted.Prepare(context.Background(), nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "POST", Path: "/v1/search", Body: []byte(`{"q":1}`), IssuedAt: issued}); nodeclient.RefusalOf(err) != nodeclient.RefusalPendingMismatch {
		t.Fatalf("replaying a lost body: %v", err)
	}
	settle(t, restarted, &search.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleAbandonLostBody})
	if got := state(t, restarted); got.NextSequence != 3 || got.Pending != nil {
		t.Fatalf("after abandon %+v", got)
	}
	if keychain.Writes() == 0 || len(keychain.Raw(laneAccount)) == 0 {
		t.Fatal("nothing was written to the Keychain")
	}
}

func TestCustodySettleOutcomes(t *testing.T) {
	ctx := context.Background()
	custody := NewCustody(NewKeychain(), NewKey())
	custody.Enroll(laneAccount, LaneEnrollment(1))
	mutation := VectorMutationBody("k-1")

	// A mutation is retained from its reservation; commit with retain keeps it, clearRetained drops it.
	prepared := prepare(t, custody, http.MethodPost, "/v1/mutations", mutation)
	if got := state(t, custody); got.Retained == nil || got.RetainedKey != "k-1" || got.Retained.Path != "/v1/mutations" {
		t.Fatalf("reserved mutation %+v", got)
	}
	settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit, RetainMutation: true})
	if got := state(t, custody); got.NextSequence != 2 || got.Pending != nil || got.Retained == nil {
		t.Fatalf("commit with retain %+v", got)
	}
	// Any other request, committed or rolled back, leaves the retained mutation alone.
	status := prepare(t, custody, http.MethodGet, "/v1/status", nil)
	settle(t, custody, &status.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit})
	status = prepare(t, custody, http.MethodGet, "/v1/status", nil)
	settle(t, custody, &status.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback})
	if got := state(t, custody); got.NextSequence != 3 || got.RetainedKey != "k-1" {
		t.Fatalf("another request dropped the retained mutation %+v", got)
	}
	settle(t, custody, nil, nodeclient.SettleOutcome{Kind: nodeclient.SettleClearRetained})
	if got := state(t, custody); got.Retained != nil {
		t.Fatalf("clear retained %+v", got)
	}

	// Commit without retain drops it.
	prepared = prepare(t, custody, http.MethodPost, "/v1/mutations", mutation)
	settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit})
	if got := state(t, custody); got.NextSequence != 4 || got.Retained != nil {
		t.Fatalf("commit %+v", got)
	}

	// Rollback is digest-fenced, gives the sequence back and takes a mutation's retained body with it.
	prepared = prepare(t, custody, http.MethodPost, "/v1/mutations", mutation)
	forged := prepared.Reservation
	forged.Digest[0] ^= 1
	if _, err := custody.Settle(ctx, laneAccount, &forged, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback}); nodeclient.RefusalOf(err) != nodeclient.RefusalReservationMismatch {
		t.Fatalf("a rollback with another digest: %v", err)
	}
	if _, err := custody.Settle(ctx, laneAccount, nil, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback}); nodeclient.RefusalOf(err) != nodeclient.RefusalInvalidRequest {
		t.Fatalf("a rollback without a reservation: %v", err)
	}
	settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback})
	if got := state(t, custody); got.NextSequence != 4 || got.Pending != nil || got.Retained != nil {
		t.Fatalf("rollback %+v", got)
	}

	// Fast-forward rolls back and moves past the Node's last sequence, never backward; a retained
	// mutation from an earlier request stays.
	prepared = prepare(t, custody, http.MethodPost, "/v1/mutations", mutation)
	settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit, RetainMutation: true})
	prepared = prepare(t, custody, http.MethodGet, "/v1/status", nil)
	if result := settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleFastForward, NodeLastSequence: 20}); !result.FastForwarded {
		t.Fatal("fast-forward didn't move")
	}
	if got := state(t, custody); got.NextSequence != 21 || got.Pending != nil || got.RetainedKey != "k-1" {
		t.Fatalf("fast-forward %+v", got)
	}
	prepared = prepare(t, custody, http.MethodGet, "/v1/status", nil)
	if result := settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleFastForward, NodeLastSequence: 3}); result.FastForwarded {
		t.Fatal("fast-forward moved backward")
	}
	if got := state(t, custody); got.NextSequence != 21 || got.Pending != nil {
		t.Fatalf("fast-forward backward %+v", got)
	}

	// Terminal is the last sequence only.
	prepared = prepare(t, custody, http.MethodGet, "/v1/status", nil)
	if _, err := custody.Settle(ctx, laneAccount, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleTerminal}); nodeclient.RefusalOf(err) != nodeclient.RefusalInvalidRequest {
		t.Fatalf("terminal before the last sequence: %v", err)
	}
	settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleRollback})

	// A new client ID (signed in again) resets the stream to 1 and drops pending state; the same ID
	// changes nothing; a client ID that isn't this device's is refused.
	prepared = prepare(t, custody, http.MethodPost, "/v1/mutations", mutation)
	same, _ := identity.ParseDeviceID(LaneEnrollment(1).ClientID)
	if reset, err := custody.BindClient(ctx, laneAccount, same); err != nil || reset || state(t, custody).Pending == nil {
		t.Fatalf("rebinding the same client: %v %v", reset, err)
	}
	other, _ := identity.ParseDeviceID("44444444-5555-4666-8777-888888888888")
	if _, err := custody.BindClient(ctx, laneAccount, other); nodeclient.RefusalOf(err) != nodeclient.RefusalClientMismatch {
		t.Fatalf("binding another device's client: %v", err)
	}
	custody.SignInAgain(laneAccount, other.String())
	if reset, err := custody.BindClient(ctx, laneAccount, other); err != nil || !reset {
		t.Fatalf("binding the new client: %v %v", reset, err)
	}
	if got := state(t, custody); got.NextSequence != 1 || got.Pending != nil || got.Retained != nil {
		t.Fatalf("after a new client %+v", got)
	}
	if !strings.Contains(strings.Join(custody.Calls(), "\n"), "bindClient acc-0 44444444-5555-4666-8777-888888888888") {
		t.Fatalf("calls %v", custody.Calls())
	}
}

func TestCustodyTerminalRecord(t *testing.T) {
	ctx := context.Background()
	custody := NewCustody(NewKeychain(), NewKey())
	custody.Enroll(laneAccount, LaneEnrollment(math.MaxUint64))
	prepared := prepare(t, custody, http.MethodGet, "/v1/status", nil)
	if result := settle(t, custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleTerminal}); !result.Terminal {
		t.Fatal("the last sequence didn't end the record")
	}
	if _, err := custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "GET", Path: "/v1/status", IssuedAt: issued}); nodeclient.RefusalOf(err) != nodeclient.RefusalTerminal {
		t.Fatalf("prepare on a terminal record: %v", err)
	}
	if got, err := custody.Pending(ctx, laneAccount); err != nil || got.Pending != nil || got.RetainedMutation != nil {
		t.Fatalf("pending on a terminal record %+v %v", got, err)
	}
}

func TestCustodyLease(t *testing.T) {
	ctx := context.Background()
	custody := NewCustody(NewKeychain(), NewKey())
	custody.Enroll(laneAccount, LaneEnrollment(1))
	join, err := custody.Lease(ctx, laneAccount, nodeclient.LeaseJoin)
	if err != nil || !join.Granted || join.ID == "" {
		t.Fatalf("join's lease %+v %v", join, err)
	}
	for _, holder := range []nodeclient.LeaseHolder{nodeclient.LeaseRecovery, nodeclient.LeaseJoin} {
		if grant, err := custody.Lease(ctx, laneAccount, holder); err != nil || grant.Granted || grant.ID != "" || grant.HeldBy != nodeclient.LeaseJoin {
			t.Fatalf("%s while join holds it: %+v %v", holder, grant, err)
		}
	}
	if _, err := custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "GET", Path: "/v1/status", IssuedAt: issued}); !errors.Is(err, nodeclient.ErrLaneSuspended) {
		t.Fatalf("prepare under another's lease: %v", err)
	}
	if released, err := custody.Release(ctx, laneAccount, "lease-unknown"); err != nil || released {
		t.Fatalf("releasing a lease that isn't held: %v %v", released, err)
	}
	if released, err := custody.Release(ctx, laneAccount, join.ID); err != nil || !released {
		t.Fatalf("releasing join's lease: %v %v", released, err)
	}
	if released, _ := custody.Release(ctx, laneAccount, join.ID); released {
		t.Fatal("released twice")
	}
	if grant, err := custody.Lease(ctx, laneAccount, nodeclient.LeaseLane); err != nil || !grant.Granted {
		t.Fatalf("the lane's lease %+v %v", grant, err)
	}
	prepare(t, custody, "GET", "/v1/status", nil) // the lane's own lease admits it
	if _, err := custody.Lease(ctx, "nobody", nodeclient.LeaseJoin); nodeclient.RefusalOf(err) != nodeclient.RefusalNoSession {
		t.Fatalf("a lease without a record: %v", err)
	}
}

func TestCustodySignsOperations(t *testing.T) {
	custody := NewCustody(NewKeychain(), KeyFromScalar([]byte{7}))
	custody.Enroll(laneAccount, LaneEnrollment(1))
	canonical, err := custody.SignOperation(context.Background(), laneAccount, nodeclient.OperationToSign{LogicalMailboxID: AccountA,
		IdempotencyKey: "k", IssuedAt: issued, Variant: []byte(`{"kind":"archive","messageIDs":["msg_a"]}`), AuthorityEpoch: 7})
	if err != nil {
		t.Fatal(err)
	}
	operation, err := DecodeOperation(canonical)
	if err != nil || operation.AuthorityEpoch != 7 || operation.IssuedAt != "2027-01-15T08:00:00Z" || operation.AccountID != LaneEnrollment(1).NodeAccountID {
		t.Fatalf("operation %+v %v", operation, err)
	}
	unsigned, _ := UnsignedOperation(canonical)
	if !verifyP256(custody.PublicKey(), OperationTranscript(unsigned), operation.Signature) {
		t.Fatal("the operation signature doesn't verify")
	}
	if _, err := custody.SignOperation(context.Background(), laneAccount, nodeclient.OperationToSign{LogicalMailboxID: AccountA, IdempotencyKey: "k",
		IssuedAt: issued, Variant: []byte(`{}`)}); nodeclient.RefusalOf(err) != nodeclient.RefusalInvalidRequest {
		t.Fatal("signed without an authority epoch")
	}
}

func TestVectorMutationBodyMatchesTheSwiftBytes(t *testing.T) {
	// lane-v1's malformed-mutation-answer-is-ambiguous wire digest for k-malformed.
	if got := sha256B64(VectorMutationBody("k-malformed")); got != "BPjBQLpWo9lwSuCRfs9hMX8KZWkhqUDM_bp-Nhamnfs" {
		t.Fatalf("digest %s", got)
	}
}

func TestNodeVerifiesSignedRequestsAsTheMiddleware(t *testing.T) {
	h := newHarness(t, 1)
	ctx := context.Background()
	// A good request is consumed; its exact replay is node-sequence-consumed.
	prepared := prepare(t, h.custody, http.MethodGet, "/v1/status", nil)
	send := func(header string) (int, string) {
		t.Helper()
		request, _ := http.NewRequest(http.MethodGet, h.node.URL()+"/v1/status", nil)
		request.Header.Set(SignedRequestHeader, header)
		response, err := h.node.Client().Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		return response.StatusCode, response.Header.Get(LastSequenceHeader)
	}
	if status, _ := send(prepared.Header); status != 200 {
		t.Fatalf("good request %d", status)
	}
	if status, _ := send(prepared.Header); status != 409 {
		t.Fatalf("replay %d", status)
	}
	if requests := h.node.Requests(); requests[len(requests)-1] != "GET /v1/status (replay)" {
		t.Fatalf("requests %v", requests)
	}
	settle(t, h.custody, &prepared.Reservation, nodeclient.SettleOutcome{Kind: nodeclient.SettleCommit})
	// The same sequence with another digest (a later issue time) is rejected with the last sequence.
	h.clock.Advance(time.Second)
	h.custody.Enroll(laneAccount, LaneEnrollment(1))
	again, err := h.custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "GET", Path: "/v1/status", IssuedAt: h.clock.Now()})
	if err != nil {
		t.Fatal(err)
	}
	if status, last := send(again.Header); status != 409 || last != "1" {
		t.Fatalf("behind the Node: %d last %q", status, last)
	}
	// A bad signature, a stale issue time and an unsigned request are node-auth-rejected.
	h.custody.Enroll(laneAccount, LaneEnrollment(5))
	forged := mustDecode(t, prepare(t, h.custody, http.MethodGet, "/v1/status", nil).Header)
	forged.Signature[5] ^= 0xff
	if status, _ := send(EncodeSignedRequestHeader(forged)); status != 401 {
		t.Fatalf("forged %d", status)
	}
	h.custody.Enroll(laneAccount, LaneEnrollment(6))
	stale, _ := h.custody.Prepare(ctx, nodeclient.PrepareRequest{NodeAccount: laneAccount, Method: "GET", Path: "/v1/status", IssuedAt: h.clock.Now().Add(-10 * time.Minute)})
	if status, _ := send(stale.Header); status != 401 {
		t.Fatalf("stale %d", status)
	}
	if status, _ := send(""); status != 401 {
		t.Fatalf("unsigned %d", status)
	}
	if last, ok := h.node.LastSequence(LaneEnrollment(1).ClientID, 1); !ok || last != 1 {
		t.Fatalf("last sequence %d %v", last, ok)
	}
}
