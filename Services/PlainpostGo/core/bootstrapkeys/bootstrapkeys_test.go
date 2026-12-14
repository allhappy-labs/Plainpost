package bootstrapkeys

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

func TestEmbeddedTrustMatchesTheProtocolFixtures(t *testing.T) {
	_, file, _, _ := runtime.Caller(0)
	fixtures := filepath.Join(filepath.Dir(file), "..", "..", "..", "..", "Protocol", "account-v1", "fixtures")
	for name, embedded := range map[string][]byte{"production-root-set.json": productionRootSet, "central-bootstrap-manifest-v1.json": productionManifest} {
		want, err := os.ReadFile(filepath.Join(fixtures, name))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(embedded, want) {
			t.Errorf("core/bootstrapkeys/%s differs from Protocol/account-v1/fixtures/%s: copy it", name, name)
		}
	}
}

func TestProductionTrustPinsThePrimaryAndHoldsManifestV1(t *testing.T) {
	trust, err := Production()
	if err != nil {
		t.Fatal(err)
	}
	if trust.Roots.Len() != 1 {
		t.Fatalf("roots = %d (the backup is still pending)", trust.Roots.Len())
	}
	if _, ok := trust.Roots.Root("plainpost-root-prod-2026-09"); !ok {
		t.Fatal("the production primary isn't pinned")
	}
	status := account.HeldManifestStatus(trust.Bundled, time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC))
	if status.Source != account.ManifestSourceBundled || status.Version != 1 || !status.ExpiresAt.Equal(time.Date(2027, 9, 6, 0, 0, 0, 0, time.UTC)) || !status.Valid || status.NeedsUpdate {
		t.Fatalf("status = %+v", status)
	}
	// The update prompt appears 30 days before 2027-09-06 unless a refresh brought a newer manifest.
	if !account.HeldManifestStatus(trust.Bundled, time.Date(2027, 8, 7, 0, 0, 0, 0, time.UTC)).NeedsUpdate {
		t.Fatal("no update prompt in the last 30 days")
	}
}

func TestValidOrigin(t *testing.T) {
	for origin, want := range map[string]bool{
		"https://central.plainpost.app":      true,
		"https://central.example:8443":       true,
		"http://central.plainpost.app":       false,
		"https://central.plainpost.app/":     false,
		"https://central.plainpost.app/x":    false,
		"https://Central.plainpost.app":      false,
		"https://central.plainpost.app:443":  false,
		"https://user@central.plainpost.app": false,
		"https://central.plainpost.app?x=1":  false,
		"https://central.plainpost.app#x":    false,
		"https://":                           false,
		"":                                   false,
	} {
		if got := ValidOrigin(origin); got != want {
			t.Errorf("ValidOrigin(%q) = %v, want %v", origin, got, want)
		}
	}
}

// fixture: a test root, the bundled v1 and a newer v2 it signs.
type fixture struct {
	root     *ecdsa.PrivateKey
	trust    Trust
	v1, v2   account.SignedManifest
	response map[uint64][]byte
}

var fixtureBase = time.Date(2027, 8, 10, 0, 0, 0, 0, time.UTC)

func newFixture(t *testing.T) fixture {
	t.Helper()
	root := newKey(t)
	f := fixture{root: root, response: map[uint64][]byte{}}
	f.v1 = f.sign(t, 1, time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC), time.Date(2027, 9, 6, 0, 0, 0, 0, time.UTC))
	f.v2 = f.sign(t, 2, time.Date(2027, 6, 15, 0, 0, 0, 0, time.UTC), time.Date(2028, 9, 6, 0, 0, 0, 0, time.UTC))
	public := elliptic.Marshal(elliptic.P256(), root.X, root.Y)
	digest := sha256.Sum256(public)
	rootSet, _ := json.Marshal(map[string]any{"kind": account.RootSetDescriptorKind, "version": 1, "roots": []any{
		map[string]string{"rootKeyID": "test-root", "suite": account.SuiteP256V1, "publicKey": base64.RawURLEncoding.EncodeToString(public), "publicKeySHA256": hex.EncodeToString(digest[:])},
		map[string]string{"pending": "backup"},
	}})
	bundled, err := account.EncodeManifestDocument(f.v1)
	if err != nil {
		t.Fatal(err)
	}
	if f.trust, err = NewTrust(rootSet, bundled); err != nil {
		t.Fatal(err)
	}
	if f.response[1], err = account.EncodeManifestResponse(f.v1, nil); err != nil {
		t.Fatal(err)
	}
	if f.response[2], err = account.EncodeManifestResponse(f.v2, []account.SignedManifest{f.v1}); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f fixture) sign(t *testing.T, version uint64, from, to time.Time) account.SignedManifest {
	t.Helper()
	leaf := newKey(t)
	manifest := account.SignedManifest{RootKeyID: "test-root", Version: version, NotBefore: from, ExpiresAt: to, Keys: []account.ManifestKey{{
		ID: "pagination-" + string(rune('0'+version)), Purpose: account.PurposeTrustPagination, PublicKey: elliptic.Marshal(elliptic.P256(), leaf.X, leaf.Y),
		NotBefore: from, ExpiresAt: to, Status: account.KeyActive,
	}}}
	digest := sha256.Sum256(account.ManifestTranscript(manifest))
	r, s, err := ecdsa.Sign(rand.Reader, f.root, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if half := new(big.Int).Rsh(elliptic.P256().Params().N, 1); s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	manifest.RootSignature = append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return manifest
}

func newKey(t *testing.T) *ecdsa.PrivateKey {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// memMeta is the store's client meta in memory.
type memMeta struct {
	mu     sync.Mutex
	values map[string]string
	fail   error
}

func (m *memMeta) ClientMetaValue(_ context.Context, key string) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	value, ok := m.values[key]
	return value, ok, nil
}

func (m *memMeta) SetClientMetaValue(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.fail != nil {
		return m.fail
	}
	if m.values == nil {
		m.values = map[string]string{}
	}
	m.values[key] = value
	return nil
}

func (m *memMeta) record(t *testing.T) record {
	t.Helper()
	value, err := loadRecord(context.Background(), m)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func serve(t *testing.T, handler http.HandlerFunc) (*http.Client, string) {
	t.Helper()
	server := httptest.NewTLSServer(handler)
	t.Cleanup(server.Close)
	return server.Client(), server.URL
}

func at(now time.Time) func() time.Time { return func() time.Time { return now } }

func TestCheckAdoptsANewerManifestFromCentralAndKeepsIt(t *testing.T) {
	f := newFixture(t)
	client, origin := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != Path {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(f.response[2])
	})
	meta := &memMeta{}
	before, err := ReadStatus(context.Background(), meta, f.trust, fixtureBase)
	if err != nil || before.Source != account.ManifestSourceBundled || before.Version != 1 || !before.NeedsUpdate {
		t.Fatalf("before = %+v, %v", before, err)
	}
	result, err := Check(context.Background(), meta, f.trust, HTTPFetch(client, origin), at(fixtureBase))
	if err != nil || result.Outcome != account.RefreshAdopted || result.Failure != "" {
		t.Fatalf("check = %+v, %v", result, err)
	}
	after, err := ReadStatus(context.Background(), meta, f.trust, fixtureBase.Add(time.Hour))
	if err != nil || after.Source != account.ManifestSourceCentral || after.Version != 2 || after.NeedsUpdate || !after.Valid || !bytes.Equal(after.Response, f.response[2]) {
		t.Fatalf("after = %+v, %v", after, err)
	}
	if after.CheckedAt == nil || !after.CheckedAt.Equal(fixtureBase) {
		t.Fatalf("checkedAt = %v", after.CheckedAt)
	}
	// Central later serving v1 again changes nothing: versions only go up.
	result, err = Apply(context.Background(), meta, f.trust, f.response[1], nil, fixtureBase.Add(2*time.Hour))
	if err != nil || result.Outcome != account.RefreshOlder || result.Status.Version != 2 {
		t.Fatalf("older = %+v, %v", result, err)
	}
}

func TestCheckFailuresKeepTheHeldManifest(t *testing.T) {
	f := newFixture(t)
	for name, handler := range map[string]struct {
		handler http.HandlerFunc
		want    Failure
	}{
		"not found": {func(w http.ResponseWriter, r *http.Request) { http.NotFound(w, r) }, FailureHTTP},
		"too large": {func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(bytes.Repeat([]byte(" "), MaxResponseBytes+1))
		}, FailureHTTP},
		"portal page": {func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte("<html>sign in</html>")) }, FailureInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			client, origin := serve(t, handler.handler)
			meta := &memMeta{}
			result, err := Check(context.Background(), meta, f.trust, HTTPFetch(client, origin), at(fixtureBase))
			if err != nil || result.Failure != handler.want || result.Status.Version != 1 || result.Status.Source != account.ManifestSourceBundled {
				t.Fatalf("check = %+v, %v", result, err)
			}
			value := meta.record(t)
			if value.Failures != 1 || value.LastFailure != handler.want || value.CheckedAt != nil || value.AttemptedAt == nil || value.Response != "" {
				t.Fatalf("record = %+v", value)
			}
		})
	}
	// An unreachable Central is a network failure, counted on top of the last.
	meta := &memMeta{}
	unreachable := func(context.Context) ([]byte, error) { return nil, errors.New("dial tcp: no route to host") }
	for range 2 {
		if result, err := Check(context.Background(), meta, f.trust, unreachable, at(fixtureBase)); err != nil || result.Failure != FailureNetwork {
			t.Fatalf("unreachable = %+v, %v", result, err)
		}
	}
	if value := meta.record(t); value.Failures != 2 {
		t.Fatalf("failures = %d", value.Failures)
	}
	// A success clears them.
	if _, err := Apply(context.Background(), meta, f.trust, f.response[1], nil, fixtureBase); err != nil {
		t.Fatal(err)
	}
	if value := meta.record(t); value.Failures != 0 || value.LastFailure != "" || value.CheckedAt == nil {
		t.Fatalf("after success = %+v", value)
	}
}

func TestCheckDropsAKeptResponseAReleaseCaughtUpWith(t *testing.T) {
	f := newFixture(t)
	meta := &memMeta{}
	if _, err := Apply(context.Background(), meta, f.trust, f.response[2], nil, fixtureBase); err != nil {
		t.Fatal(err)
	}
	// A release now bundles v2: the kept copy is dropped at the next check.
	bundled, _ := account.EncodeManifestDocument(f.v2)
	rootSet := mustRootSet(t, f)
	released, err := NewTrust(rootSet, bundled)
	if err != nil {
		t.Fatal(err)
	}
	result, err := Apply(context.Background(), meta, released, f.response[2], nil, fixtureBase)
	if err != nil || result.Outcome != account.RefreshUnchanged || result.Status.Source != account.ManifestSourceBundled {
		t.Fatalf("after release = %+v, %v", result, err)
	}
	if value := meta.record(t); value.Response != "" {
		t.Fatal("the kept response survived a release that bundles its version")
	}
}

func mustRootSet(t *testing.T, f fixture) []byte {
	t.Helper()
	public := elliptic.Marshal(elliptic.P256(), f.root.X, f.root.Y)
	digest := sha256.Sum256(public)
	document, err := json.Marshal(map[string]any{"kind": account.RootSetDescriptorKind, "version": 1, "roots": []any{
		map[string]string{"rootKeyID": "test-root", "suite": account.SuiteP256V1, "publicKey": base64.RawURLEncoding.EncodeToString(public), "publicKeySHA256": hex.EncodeToString(digest[:])},
	}})
	if err != nil {
		t.Fatal(err)
	}
	return document
}

func TestARecordThatDoesNotDecodeReadsAsEmpty(t *testing.T) {
	f := newFixture(t)
	meta := &memMeta{values: map[string]string{MetaKey: "{not json"}}
	status, err := ReadStatus(context.Background(), meta, f.trust, fixtureBase)
	if err != nil || status.Source != account.ManifestSourceBundled {
		t.Fatalf("status = %+v, %v", status, err)
	}
	if !strings.HasPrefix(MetaKey, "client.carried.") {
		t.Fatal("the record must be carried over a schema bump and a reset")
	}
}

func TestSchedule(t *testing.T) {
	f := newFixture(t)
	held := f.trust.Bundled // expires 2027-09-06
	early := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	ptr := func(v time.Time) *time.Time { return &v }
	for _, c := range []struct {
		name  string
		value record
		now   time.Time
		next  time.Time
		start bool
	}{
		{"never checked: now", record{}, early, early, true},
		{"daily, jitter low", record{AttemptedAt: ptr(early)}, early.Add(time.Hour), early.Add(18 * time.Hour), false},
		{"first failure retries in 15 min (×0.75)", record{AttemptedAt: ptr(early), Failures: 1}, early.Add(time.Minute), early.Add(15 * time.Minute * 3 / 4), false},
		{"third failure: an hour", record{AttemptedAt: ptr(early), Failures: 3}, early.Add(time.Minute), early.Add(time.Hour * 3 / 4), false},
		{"many failures cap at a day", record{AttemptedAt: ptr(early), Failures: 30}, early.Add(time.Minute), early.Add(18 * time.Hour), false},
		{"due: start checks", record{AttemptedAt: ptr(early)}, early.Add(19 * time.Hour), early.Add(18 * time.Hour), true},
		{"expiring within 60 days: start checks an hour later", record{AttemptedAt: ptr(time.Date(2027, 8, 1, 0, 0, 0, 0, time.UTC))}, time.Date(2027, 8, 1, 1, 0, 0, 0, time.UTC), time.Date(2027, 8, 1, 18, 0, 0, 0, time.UTC), true},
		{"expiring within 60 days, just tried: no", record{AttemptedAt: ptr(time.Date(2027, 8, 1, 0, 0, 0, 0, time.UTC))}, time.Date(2027, 8, 1, 0, 30, 0, 0, time.UTC), time.Date(2027, 8, 1, 18, 0, 0, 0, time.UTC), false},
		{"expiry comes first", record{AttemptedAt: ptr(time.Date(2027, 9, 5, 12, 0, 0, 0, time.UTC))}, time.Date(2027, 9, 5, 13, 0, 0, 0, time.UTC), time.Date(2027, 9, 6, 0, 0, 0, 0, time.UTC), true},
		{"clock went back: from now", record{AttemptedAt: ptr(early.Add(48 * time.Hour))}, early, early.Add(18 * time.Hour), false},
	} {
		if got := nextCheck(c.value, held, c.now, 0); !got.Equal(c.next) {
			t.Errorf("%s: next = %v, want %v", c.name, got, c.next)
		}
		if got := dueAtStart(c.value, held, c.now, 0); got != c.start {
			t.Errorf("%s: due at start = %v, want %v", c.name, got, c.start)
		}
	}
	if got := jittered(Daily, 0.999999); got <= Daily || got > Daily*5/4 {
		t.Errorf("jitter high = %v", got)
	}
}

func TestLoopChecksAtStartThenWaits(t *testing.T) {
	f := newFixture(t)
	meta := &memMeta{}
	var fetches atomic.Int32
	reported := make(chan CheckResult, 4)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Loop{Meta: meta, Trust: f.trust, Now: at(fixtureBase), Jitter: func() float64 { return 0.5 }, Poll: 10 * time.Millisecond,
			Fetch:  func(context.Context) ([]byte, error) { fetches.Add(1); return f.response[2], nil },
			Report: func(result CheckResult, err error) { reported <- result },
		}.Run(ctx)
	}()
	select {
	case result := <-reported:
		if result.Outcome != account.RefreshAdopted {
			t.Fatalf("start check = %+v", result)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no check at start")
	}
	time.Sleep(50 * time.Millisecond) // several polls: the next check is a day away
	cancel()
	<-done
	if n := fetches.Load(); n != 1 {
		t.Fatalf("fetches = %d", n)
	}
	if status, _ := ReadStatus(context.Background(), meta, f.trust, fixtureBase); status.Version != 2 {
		t.Fatalf("status = %+v", status)
	}
}

func TestLoopDoesNotSpinWhenTheRecordCannotBeSaved(t *testing.T) {
	f := newFixture(t)
	meta := &memMeta{fail: errors.New("disk full")}
	var fetches atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		Loop{Meta: meta, Trust: f.trust, Now: at(fixtureBase), Jitter: func() float64 { return 0 }, Poll: 5 * time.Millisecond,
			Fetch: func(context.Context) ([]byte, error) { fetches.Add(1); return f.response[2], nil }}.Run(ctx)
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if n := fetches.Load(); n != 1 {
		t.Fatalf("fetches = %d: a failed save must wait at least a minute", n)
	}
}

func TestLoopEndsWhenTheStoreGoes(t *testing.T) {
	f := newFixture(t)
	done := make(chan struct{})
	go func() {
		defer close(done)
		Loop{Meta: &memMeta{}, Trust: f.trust, Now: at(fixtureBase), Jitter: func() float64 { return 0 },
			Fetch: func(context.Context) ([]byte, error) { return nil, errors.New("unused") },
			Store: func(func(context.Context) error) bool { return false }}.Run(context.Background())
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop outlived its store")
	}
}
