package clientapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/changefeed"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestDeltaRequestWaitMillisecondsWire(t *testing.T) {
	legacy := []byte(`{"after":"","kind":"node-sync.delta-request.v1","limit":5}`)
	encoded, err := EncodeDeltaRequestV1(DeltaRequest{Limit: 5})
	if err != nil || !bytes.Equal(encoded, legacy) {
		t.Fatalf("wait 0 encodes %s, %v; want the unchanged legacy bytes", encoded, err)
	}
	if value, err := DecodeDeltaRequestV1(legacy); err != nil || value.WaitMilliseconds != 0 {
		t.Fatalf("legacy request = %#v, %v", value, err)
	}
	waiting := []byte(`{"after":"","kind":"node-sync.delta-request.v1","limit":5,"waitMilliseconds":25000}`)
	if value, err := DecodeDeltaRequestV1(waiting); err != nil || value.WaitMilliseconds != 25000 {
		t.Fatalf("wait request = %#v, %v; want 25000", value, err)
	}
	if encoded, err := EncodeDeltaRequestV1(DeltaRequest{Limit: 5, WaitMilliseconds: 25000}); err != nil || !bytes.Equal(encoded, waiting) {
		t.Fatalf("wait request encodes %s, %v", encoded, err)
	}
	for _, raw := range []string{
		`{"after":"","kind":"node-sync.delta-request.v1","limit":5,"waitMilliseconds":25001}`,
		`{"after":"","kind":"node-sync.delta-request.v1","limit":5,"waitMilliseconds":-1}`,
		`{"after":"","kind":"node-sync.delta-request.v1","limit":5,"waitMilliseconds":1.5}`,
		`{"after":"","kind":"node-sync.delta-request.v1","limit":5,"waitMilliseconds":"100"}`,
		// Canonical families omit a zero field.
		`{"after":"","kind":"node-sync.delta-request.v1","limit":5,"waitMilliseconds":0}`,
	} {
		if _, err := DecodeDeltaRequestV1([]byte(raw)); err == nil {
			t.Fatalf("DecodeDeltaRequestV1(%s) accepted an invalid wait", raw)
		}
	}
	if _, err := EncodeDeltaRequestV1(DeltaRequest{Limit: 5, WaitMilliseconds: 25001}); err == nil {
		t.Fatal("EncodeDeltaRequestV1 accepted a wait above 25000")
	}
}

func TestMailDeltasRouteDecodesWaitAndRejectsOutOfRange(t *testing.T) {
	spy := newMailModeHTTPServiceSpy(t)
	post := func(body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/v1/mail/deltas", bytes.NewReader([]byte(body)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		mailModeHTTPHandler(t, spy, clientAPIHTTPReady).ServeHTTP(response, request)
		return response
	}
	if response := post(`{"after":"","kind":"node-sync.delta-request.v1","limit":7,"waitMilliseconds":25000}`); response.Code != http.StatusOK || spy.allDeltas.WaitMilliseconds != 25000 {
		t.Fatalf("deltas with wait = %d request=%#v", response.Code, spy.allDeltas)
	}
	calls := spy.calls["deltas"]
	for _, body := range []string{
		`{"after":"","kind":"node-sync.delta-request.v1","limit":7,"waitMilliseconds":25001}`,
		`{"after":"","kind":"node-sync.delta-request.v1","limit":7,"waitMilliseconds":-5}`,
	} {
		if response := post(body); response.Code != http.StatusBadRequest {
			t.Fatalf("deltas %s = %d, want 400", body, response.Code)
		}
	}
	if spy.calls["deltas"] != calls {
		t.Fatal("an invalid wait reached the service")
	}
}

func TestLegacyDeltasRejectWait(t *testing.T) {
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000701")
	service := newService(&clientProjectionStoreFake{}, &clientProjectionSecretStore{key: cursorKey(71)}, &clientAttachmentIssuer{})
	if _, err := service.Deltas(context.Background(), principal, DeltaRequest{Limit: 5, WaitMilliseconds: 100}); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("legacy Deltas with wait = %v, want invalid request", err)
	}
}

// waitingDeltaStore answers every delta read from the current page, safely
// for concurrent waiters, and reports each read.
type waitingDeltaStore struct {
	clientProjectionStoreFake
	mu    sync.Mutex
	page  projectionDeltaPage
	reads chan struct{}
}

func (store *waitingDeltaStore) Deltas(_ context.Context, _ identity.AccountID, request projectionDeltaRequest) (projectionDeltaPage, error) {
	store.mu.Lock()
	page := store.page
	store.mu.Unlock()
	page.Changes = append([]projectionDeltaChange(nil), page.Changes...)
	if len(page.Changes) > request.Limit {
		page.Changes = page.Changes[:request.Limit]
	}
	select {
	case store.reads <- struct{}{}:
	default:
	}
	return page, nil
}

func (store *waitingDeltaStore) commit(page projectionDeltaPage) {
	store.mu.Lock()
	store.page = page
	store.mu.Unlock()
}

type deltaWaitFixture struct {
	t         *testing.T
	service   *Service
	store     *waitingDeltaStore
	feed      *changefeed.Feed
	principal sessionauth.Principal
	logical   identity.LogicalMailboxID
	cursor    string
}

func newDeltaWaitFixture(t *testing.T) *deltaWaitFixture {
	t.Helper()
	principal := clientPrincipal(t, "10000000-0000-4000-8000-000000000702")
	logical := clientMailbox(t, 72)
	store := &waitingDeltaStore{reads: make(chan struct{}, 16), page: projectionDeltaPage{Head: 4, Scope: []projectionScope{{LogicalMailbox: logical, ProviderMailboxID: "inbox", ProviderEpoch: 1}}}}
	feed := changefeed.New()
	service := newService(store, &clientProjectionSecretStore{key: cursorKey(72)}, &clientAttachmentIssuer{})
	service.changes = feed
	bootstrap, err := service.AllAccountDeltas(context.Background(), principal, DeltaRequest{Limit: 5, WaitMilliseconds: 25000})
	if err != nil || bootstrap.NextCursor == "" || len(bootstrap.Changes) != 0 {
		t.Fatalf("bootstrap = %#v, %v", bootstrap, err)
	}
	<-store.reads
	return &deltaWaitFixture{t: t, service: service, store: store, feed: feed, principal: principal, logical: logical, cursor: bootstrap.NextCursor}
}

type deltaWaitResult struct {
	page MailDeltaPage
	err  error
	at   time.Time
}

func (fixture *deltaWaitFixture) wait(ctx context.Context, principal sessionauth.Principal, milliseconds uint32) <-chan deltaWaitResult {
	result := make(chan deltaWaitResult, 1)
	go func() {
		page, err := fixture.service.AllAccountDeltas(ctx, principal, DeltaRequest{After: fixture.cursor, Limit: 5, WaitMilliseconds: milliseconds})
		result <- deltaWaitResult{page: page, err: err, at: time.Now()}
	}()
	return result
}

// awaitHeld waits for the request's first read; the request then holds.
func (fixture *deltaWaitFixture) awaitRead() {
	fixture.t.Helper()
	select {
	case <-fixture.store.reads:
	case <-time.After(2 * time.Second):
		fixture.t.Fatal("the delta request never read the projection")
	}
}

func expectHeld(t *testing.T, result <-chan deltaWaitResult) {
	t.Helper()
	select {
	case got := <-result:
		t.Fatalf("the request answered %#v, %v instead of holding", got.page, got.err)
	case <-time.After(50 * time.Millisecond):
	}
}

func receive(t *testing.T, result <-chan deltaWaitResult) deltaWaitResult {
	t.Helper()
	select {
	case got := <-result:
		return got
	case <-time.After(2 * time.Second):
		t.Fatal("the held request never answered")
		return deltaWaitResult{}
	}
}

func TestMailDeltasWaitWakesWhenAProjectionChangeCommits(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	result := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	expectHeld(t, result)
	fixture.store.commit(projectionDeltaPage{Head: 5, Scope: fixture.store.page.Scope, Changes: []projectionDeltaChange{clientDeltaChange(fixture.logical, 5, 0, mail.ProjectionUpsert, "new-mail", "thread")}})
	committed := time.Now()
	fixture.feed.Notify(fixture.principal.AccountID)
	got := receive(t, result)
	if got.err != nil || len(got.page.Changes) != 1 || got.page.Revision != "5" {
		t.Fatalf("woken page = %#v, %v; want the committed change", got.page, got.err)
	}
	if elapsed := got.at.Sub(committed); elapsed > 100*time.Millisecond {
		t.Fatalf("the request answered %v after the commit, want under 100ms", elapsed)
	}
}

func TestMailDeltasWaitIgnoresAnotherAccountsCommit(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	result := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	fixture.feed.Notify(clientPrincipal(t, "10000000-0000-4000-8000-000000000799").AccountID)
	expectHeld(t, result)
	fixture.store.commit(projectionDeltaPage{Head: 5, Scope: fixture.store.page.Scope, Changes: []projectionDeltaChange{clientDeltaChange(fixture.logical, 5, 0, mail.ProjectionUpsert, "own-mail", "thread")}})
	fixture.feed.Notify(fixture.principal.AccountID)
	receive(t, result)
}

// NA-10: a wake that brings nothing the read may return (a page of an account still on its first import) does not
// answer it with an empty page: the read holds on for the rest of its wait, and a later change still wakes it.
func TestMailDeltasWaitHoldsOnAfterAWakeWithNothingToReturn(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	result := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	for wake := 0; wake < 3; wake++ {
		fixture.feed.Notify(fixture.principal.AccountID)
		fixture.awaitRead()
		expectHeld(t, result)
	}
	fixture.store.commit(projectionDeltaPage{Head: 5, Scope: fixture.store.page.Scope, Changes: []projectionDeltaChange{clientDeltaChange(fixture.logical, 5, 0, mail.ProjectionUpsert, "new-mail", "thread")}})
	fixture.feed.Notify(fixture.principal.AccountID)
	if got := receive(t, result); got.err != nil || len(got.page.Changes) != 1 {
		t.Fatalf("page after the change = %#v, %v; want the committed change", got.page, got.err)
	}
}

func TestMailDeltasWaitTimesOutWithTheEmptyPage(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	started := time.Now()
	got := receive(t, fixture.wait(context.Background(), fixture.principal, 60))
	if got.err != nil || len(got.page.Changes) != 0 || got.page.NextCursor == "" || got.page.Revision != "4" {
		t.Fatalf("timed-out page = %#v, %v; want the empty page", got.page, got.err)
	}
	if elapsed := got.at.Sub(started); elapsed < 60*time.Millisecond {
		t.Fatalf("the request answered after %v, before its 60ms wait", elapsed)
	}
}

func TestMailDeltasWaitZeroAnswersAtOnce(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	got := receive(t, fixture.wait(context.Background(), fixture.principal, 0))
	if got.err != nil || len(got.page.Changes) != 0 {
		t.Fatalf("wait 0 page = %#v, %v", got.page, got.err)
	}
	if fixture.service.deltaWaiters.count(fixture.principal.ClientID) != 0 {
		t.Fatal("wait 0 took a waiter slot")
	}
}

func TestMailDeltasWaitCapsTwoWaitersPerDevice(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	first := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	second := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	expectHeld(t, first)
	expectHeld(t, second)
	third := receive(t, fixture.wait(context.Background(), fixture.principal, 25000))
	if third.err != nil || len(third.page.Changes) != 0 || third.page.NextCursor == "" {
		t.Fatalf("over-cap page = %#v, %v; want the empty page at once", third.page, third.err)
	}
	fixture.awaitRead()
	other := fixture.principal
	otherDevice, err := identity.ParseDeviceID("33333333-3333-4333-8333-333333333333")
	if err != nil {
		t.Fatal(err)
	}
	other.ClientID = otherDevice
	otherResult := fixture.wait(context.Background(), other, 25000)
	fixture.awaitRead()
	expectHeld(t, otherResult)
	fixture.store.commit(projectionDeltaPage{Head: 5, Scope: fixture.store.page.Scope, Changes: []projectionDeltaChange{clientDeltaChange(fixture.logical, 5, 0, mail.ProjectionUpsert, "new-mail", "thread")}})
	fixture.feed.Notify(fixture.principal.AccountID)
	for _, result := range []<-chan deltaWaitResult{first, second, otherResult} {
		if got := receive(t, result); got.err != nil {
			t.Fatal(got.err)
		}
	}
	if fixture.service.deltaWaiters.count(fixture.principal.ClientID) != 0 || fixture.service.deltaWaiters.count(otherDevice) != 0 {
		t.Fatal("answered waiters kept their slots")
	}
}

func TestMailDeltasWaitClientCancelReleasesTheWaiter(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancelled := fixture.wait(ctx, fixture.principal, 25000)
	fixture.awaitRead()
	held := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	cancel()
	got := receive(t, cancelled)
	if got.err == nil && len(got.page.Changes) != 0 {
		t.Fatalf("cancelled page = %#v", got.page)
	}
	if got.err != nil && !errors.Is(got.err, context.Canceled) {
		t.Fatalf("cancelled err = %v", got.err)
	}
	// The cancelled slot is free again: a new request holds instead of
	// answering at once over the cap.
	replacement := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	expectHeld(t, replacement)
	fixture.store.commit(projectionDeltaPage{Head: 5, Scope: fixture.store.page.Scope, Changes: []projectionDeltaChange{clientDeltaChange(fixture.logical, 5, 0, mail.ProjectionUpsert, "new-mail", "thread")}})
	fixture.feed.Notify(fixture.principal.AccountID)
	receive(t, held)
	receive(t, replacement)
}

func TestMailDeltasWaitEndsOnShutdown(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	result := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	expectHeld(t, result)
	fixture.feed.Close()
	if got := receive(t, result); got.err != nil || len(got.page.Changes) != 0 {
		t.Fatalf("shutdown page = %#v, %v; want the empty page", got.page, got.err)
	}
	started := time.Now()
	receive(t, fixture.wait(context.Background(), fixture.principal, 25000))
	if time.Since(started) > time.Second {
		t.Fatal("a request after shutdown waited")
	}
}

func TestMailDeltasWaitWithoutAFeedAnswersAtOnce(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	fixture.service.changes = nil
	got := receive(t, fixture.wait(context.Background(), fixture.principal, 25000))
	if got.err != nil || len(got.page.Changes) != 0 {
		t.Fatalf("no-feed page = %#v, %v", got.page, got.err)
	}
}

func TestMailDeltasNonEmptyPageAnswersAtOnce(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	fixture.store.commit(projectionDeltaPage{Head: 5, Scope: fixture.store.page.Scope, Changes: []projectionDeltaChange{clientDeltaChange(fixture.logical, 5, 0, mail.ProjectionUpsert, "new-mail", "thread")}})
	got := receive(t, fixture.wait(context.Background(), fixture.principal, 25000))
	if got.err != nil || len(got.page.Changes) != 1 {
		t.Fatalf("page = %#v, %v; want the change at once", got.page, got.err)
	}
}

func TestMailDeltasWaitClosesWhenTheDeviceIsRemoved(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	removed := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	expectHeld(t, removed)
	// Closing another device's waits leaves this one held.
	other, err := identity.ParseDeviceID("22222222-2222-4222-8222-222222222222")
	if err != nil {
		t.Fatal(err)
	}
	fixture.service.CloseDeviceWaits(other)
	expectHeld(t, removed)
	fixture.service.CloseDeviceWaits(fixture.principal.ClientID)
	if got := receive(t, removed); got.err != nil || len(got.page.Changes) != 0 {
		t.Fatalf("removed device's page = %#v, %v; want the empty page", got.page, got.err)
	}
}

func TestMailDeltasWaitAnswersWithTrustHeadChangedWhenTheHeadMoves(t *testing.T) {
	fixture := newDeltaWaitFixture(t)
	// Off by default: a Node following Central never sets the flag.
	first, endFirst := context.WithCancel(context.Background())
	defer endFirst()
	held := fixture.wait(first, fixture.principal, 25000)
	fixture.awaitRead()
	fixture.service.NotifyTrustHeadChanged()
	expectHeld(t, held)
	// A wake without a change no longer answers a held read (NA-10): the request ends when its caller does.
	endFirst()
	if got := receive(t, held); got.page.TrustHeadChanged {
		t.Fatal("a Node that doesn't order its trust set trustHeadChanged")
	}

	fixture.service.EnableTrustHeadSignal()
	result := fixture.wait(context.Background(), fixture.principal, 25000)
	fixture.awaitRead()
	expectHeld(t, result)
	fixture.service.NotifyTrustHeadChanged()
	got := receive(t, result)
	if got.err != nil || !got.page.TrustHeadChanged || len(got.page.Changes) != 0 {
		t.Fatalf("page = %#v, %v; want trustHeadChanged", got.page, got.err)
	}
	wire, err := EncodeMailDeltaPageV1(got.page)
	if err != nil || !bytes.Contains(wire, []byte(`"trustHeadChanged":true`)) {
		t.Fatalf("wire = %s, %v", wire, err)
	}
	decoded, err := DecodeMailDeltaPageV1(wire)
	if err != nil || !decoded.TrustHeadChanged {
		t.Fatalf("decoded = %#v, %v", decoded, err)
	}
	plain, _ := EncodeMailDeltaPageV1(MailDeltaPage{NextCursor: got.page.NextCursor, Revision: got.page.Revision, WaitingAccounts: []identity.LogicalMailboxID{}})
	if bytes.Contains(plain, []byte("trustHeadChanged")) {
		t.Fatalf("a page without the flag carries it: %s", plain)
	}
}
