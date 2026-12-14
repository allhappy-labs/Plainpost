package search

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/internal/node/scheduler"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/tenantkeystest"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestRebuilderStopsOnCancel(t *testing.T) {
	account := searchAccount(t, "20000000-0000-4000-8000-000000000001")
	// A repository with no database: a cancelled Run must return before it
	// touches it.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rebuilder := &Rebuilder{Repository: &postgres.Repository{}, Account: account}
	if err := rebuilder.Run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("Run(cancelled) = %v, want context.Canceled", err)
	}
	// A Run waiting out its interval returns when the context ends.
	ctx, cancel = context.WithCancel(context.Background())
	sleeping := make(chan struct{})
	var once sync.Once
	rebuilder = &Rebuilder{Repository: &postgres.Repository{}, Account: account, Log: func(string) {}, Wait: func(delay time.Duration) time.Duration {
		once.Do(func() { close(sleeping) })
		return time.Hour
	}}
	done := make(chan error, 1)
	go func() { done <- rebuilder.Run(ctx) }()
	<-sleeping
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop on cancel")
	}
}

func TestRebuilderRefusesMissingDependencies(t *testing.T) {
	if err := (&Rebuilder{}).Run(context.Background()); err == nil {
		t.Fatal("Run without a repository or account = nil error")
	}
}

// --- live ---

var liveRebuildKeys = tenantkeystest.NewEphemeral()

var liveRebuildAccount = func() identity.AccountID {
	account, err := identity.ParseAccountID("00000000-0000-0000-0000-000000000001")
	if err != nil {
		panic(err)
	}
	return account
}()

// switchableKeys fails DataKey with tenantkeys.ErrUnavailable while down.
type switchableKeys struct {
	tenantkeys.Provider
	down atomic.Bool
}

func (keys *switchableKeys) DataKey(ctx context.Context, id tenant.ID) (tenantkeys.DataKey, error) {
	if keys.down.Load() {
		return tenantkeys.DataKey{}, tenantkeys.ErrUnavailable
	}
	return keys.Provider.DataKey(ctx, id)
}

type liveRebuild struct {
	repository *postgres.Repository
	keys       *switchableKeys
	logical    identity.LogicalMailboxID
	revision   uint64
}

func newLiveRebuild(t *testing.T) *liveRebuild {
	t.Helper()
	base := os.Getenv("TEST_POSTGRES_URL")
	if base == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("node_search_rebuild_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	parsed, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := postgres.Open(ctx, parsed.String())
	if err != nil {
		t.Fatal(err)
	}
	keys := &switchableKeys{Provider: liveRebuildKeys}
	repository.SetContentSealer(contentseal.New(keys, repository.TenantOf))
	// The self-host default; the repository's own zero value is off.
	repository.SetSearchBodyIndexDefault(true)
	t.Cleanup(func() {
		repository.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+pgx.Identifier{schema}.Sanitize()+" CASCADE")
		admin.Close()
	})
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureAccount(ctx, liveRebuildAccount); err != nil {
		t.Fatal(err)
	}
	raw := make([]byte, 32)
	for index := range raw {
		raw[index] = 0x41
	}
	logical, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, liveRebuildAccount, logical, "inbox", 1); err != nil {
		t.Fatal(err)
	}
	return &liveRebuild{repository: repository, keys: keys, logical: logical}
}

func liveRebuildCursor(revision uint64) string {
	if revision == 0 {
		return ""
	}
	return fmt.Sprintf("cursor-%d", revision)
}

func (live *liveRebuild) commit(t *testing.T, count int, body string) {
	t.Helper()
	delta := mail.ProviderDelta{
		LogicalMailbox: live.logical, Provider: mail.ProviderMailbox{ID: "inbox", Epoch: 1},
		ExpectedRevision: live.revision, Revision: live.revision + 1,
		ExpectedCursor: liveRebuildCursor(live.revision), Cursor: liveRebuildCursor(live.revision + 1),
	}
	for index := range count {
		id := mail.MessageID(fmt.Sprintf("message-%d-%04d", live.revision, index))
		delta.Messages = append(delta.Messages, mail.Message{
			ID: id, ThreadID: mail.ThreadID("thread-" + string(id)),
			From: []mail.Address{{Mailbox: "ada@example.test"}}, Subject: "Quarterly",
			Body: body, TextBody: mail.BodyValue{State: mail.BodyComplete, Value: body}, HTMLBody: mail.BodyValue{State: mail.BodyAbsent},
			ReceivedAt: time.Date(2026, 10, 1, 12, 0, index, 0, time.UTC),
		})
		delta.Memberships = append(delta.Memberships, mail.Membership{LogicalMailbox: live.logical, Provider: delta.Provider, RawID: "raw-" + string(id), MessageID: id})
	}
	if _, err := live.repository.CommitProjectionDelta(context.Background(), liveRebuildAccount, delta); err != nil {
		t.Fatalf("CommitProjectionDelta = %v", err)
	}
	live.revision++
}

func (live *liveRebuild) put(t *testing.T, bodyIndex bool) {
	t.Helper()
	if _, err := live.repository.PutSearchSettings(context.Background(), liveRebuildAccount, true, postgres.SearchSettingsUpdate{Default: bodyIndex}); err != nil {
		t.Fatal(err)
	}
}

func (live *liveRebuild) rebuilding(t *testing.T) bool {
	t.Helper()
	settings, err := live.repository.SearchSettings(context.Background(), liveRebuildAccount, true)
	if err != nil {
		t.Fatal(err)
	}
	return settings.Accounts[0].Rebuilding
}

func (live *liveRebuild) found(t *testing.T, query string) int {
	t.Helper()
	page, err := live.repository.SearchPage(context.Background(), liveRebuildAccount, true, nil, query, nil, 201)
	if err != nil {
		t.Fatal(err)
	}
	return len(page.Results)
}

// runUntilIdle runs rebuilder until it sleeps for its idle backoff (the queue
// is empty), then stops it. onSleep sees every other sleep.
func runUntilIdle(t *testing.T, rebuilder *Rebuilder, onSleep func(time.Duration)) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rebuilder.Wait = func(delay time.Duration) time.Duration {
		if delay == rebuildIdleInterval {
			cancel()
			return delay
		}
		if onSleep != nil {
			onSleep(delay)
		}
		return 0
	}
	done := make(chan error, 1)
	go func() { done <- rebuilder.Run(ctx) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run = %v, want context.Canceled once idle", err)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("Run never went idle")
	}
}

func TestLiveRebuildWaitsOutUnavailableKey(t *testing.T) {
	live := newLiveRebuild(t)
	live.put(t, false)
	live.commit(t, 3, "zebra")
	live.put(t, true)
	live.keys.down.Store(true)
	var keyWaits int
	var logged []string
	rebuilder := &Rebuilder{Repository: live.repository, Account: liveRebuildAccount, Log: func(code string) { logged = append(logged, code) }}
	runUntilIdle(t, rebuilder, func(delay time.Duration) {
		if delay != scheduler.KeyRetryDelay {
			return
		}
		keyWaits++
		if !live.rebuilding(t) {
			t.Error("the queue row went away during a key outage")
		}
		if keyWaits == 2 {
			live.keys.down.Store(false)
		}
	})
	if keyWaits != 2 {
		t.Fatalf("Run waited KeyRetryDelay %d times, want 2", keyWaits)
	}
	if live.rebuilding(t) {
		t.Fatal("the rebuild did not complete once the key came back")
	}
	if got := live.found(t, "zebra"); got != 3 {
		t.Fatalf("body word found %d, want 3", got)
	}
	for _, code := range logged {
		if code != "key_unavailable" {
			t.Fatalf("logged %q, want only key_unavailable", code)
		}
	}

	// A rebuild to headers never needs the key.
	live.keys.down.Store(true)
	live.put(t, false)
	keyWaits = 0
	runUntilIdle(t, &Rebuilder{Repository: live.repository, Account: liveRebuildAccount}, func(delay time.Duration) {
		if delay == scheduler.KeyRetryDelay {
			keyWaits++
		}
	})
	if keyWaits != 0 || live.rebuilding(t) {
		t.Fatalf("a headers rebuild with the key down waited %d times, rebuilding %t", keyWaits, live.rebuilding(t))
	}
	if got := live.found(t, "zebra"); got != 0 {
		t.Fatalf("body word found %d after turning off, want 0", got)
	}
}

func TestLiveRebuildBatchMakesOldCursorsStale(t *testing.T) {
	live := newLiveRebuild(t)
	live.commit(t, 3, "zebra")
	service, err := newService(repositoryStore{repository: live.repository}, liveRebuildAccount, [32]byte{7}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Scope: Scope{Kind: ScopeAllCurrent}, Query: "Quarterly", Limit: 1}
	first, err := service.Search(context.Background(), request)
	if err != nil || len(first.Results) != 1 || first.NextCursor == "" {
		t.Fatalf("first page = %+v, %v", first, err)
	}
	live.put(t, false)
	if _, _, err := live.repository.RebuildSearchBatch(context.Background(), liveRebuildAccount, 500); err != nil {
		t.Fatal(err)
	}
	request.Cursor = first.NextCursor
	if _, err := service.Search(context.Background(), request); !errors.Is(err, ErrStaleCursor) {
		t.Fatalf("page 2 after a rebuild batch = %v, want ErrStaleCursor", err)
	}
}

// F1/F23: the Rebuilder reconciles at start (a cell default that changed
// under an account with no stored choice), and a settings change wakes it
// from its idle backoff.
func TestLiveRebuilderReconcilesAtStartAndWakesOnASettingsChange(t *testing.T) {
	live := newLiveRebuild(t)
	live.commit(t, 3, "zebra")
	live.repository.SetSearchBodyIndexDefault(false)
	runUntilIdle(t, &Rebuilder{Repository: live.repository, Account: liveRebuildAccount}, nil)
	if got := live.found(t, "zebra"); got != 0 {
		t.Fatalf("body word found %d after a start under an off default, want 0", got)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	idle := make(chan struct{}, 4)
	rebuilder := &Rebuilder{Repository: live.repository, Account: liveRebuildAccount, Wait: func(delay time.Duration) time.Duration {
		if delay == rebuildIdleInterval {
			idle <- struct{}{}
			return time.Hour
		}
		return 0
	}}
	done := make(chan error, 1)
	go func() { done <- rebuilder.Run(ctx) }()
	<-idle
	live.put(t, true)
	select {
	case <-idle:
	case <-time.After(30 * time.Second):
		t.Fatal("the Rebuilder did not wake on a settings change")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v", err)
	}
	if got := live.found(t, "zebra"); got != 3 || live.rebuilding(t) {
		t.Fatalf("body word found %d after the woken rebuild, want 3 (rebuilding %t)", got, live.rebuilding(t))
	}
}

// M2: after a default flip from off to on, nothing is queued until the
// Rebuilder's first reconcile, and v2 must not claim bodies were searched.
func TestLiveSearchV2NeverClaimsBodiesBeforeTheIndexIsApplied(t *testing.T) {
	live := newLiveRebuild(t)
	ctx := context.Background()
	live.commit(t, 3, "zebra")
	live.repository.SetSearchBodyIndexDefault(false)
	runUntilIdle(t, &Rebuilder{Repository: live.repository, Account: liveRebuildAccount}, nil)
	service, err := newService(repositoryStore{repository: live.repository}, liveRebuildAccount, [32]byte{8}, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	// Off: the provider is asked and answers in full.
	providers := &recordingProviders{}
	page, err := service.SearchV2(ctx, v2Request("zebra", 10, ""), providers.search)
	if err != nil || !page.BodySearched || providers.callCount() != 1 {
		t.Fatalf("index off: page %+v, %v, provider calls %d", page, err, providers.callCount())
	}
	live.repository.SetSearchBodyIndexDefault(true)
	providers.calls = nil
	page, err = service.SearchV2(ctx, v2Request("zebra", 10, ""), providers.search)
	if err != nil || page.BodySearched || providers.callCount() != 0 {
		t.Fatalf("default flipped, not reconciled: page %+v, %v, provider calls %d; want bodySearched false", page, err, providers.callCount())
	}
	runUntilIdle(t, &Rebuilder{Repository: live.repository, Account: liveRebuildAccount}, nil)
	page, err = service.SearchV2(ctx, v2Request("zebra", 10, ""), providers.search)
	if err != nil || !page.BodySearched || len(page.Results) != 3 || providers.callCount() != 0 {
		t.Fatalf("rebuilt: page %+v, %v, provider calls %d; want bodySearched with 3 hits", page, err, providers.callCount())
	}
}
