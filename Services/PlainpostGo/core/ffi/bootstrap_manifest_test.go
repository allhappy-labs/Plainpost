//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package ffi

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/bootstrapkeys"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

// The production trust: a writer without centralOrigin holds the manifest built into the app and fetches nothing.
func TestBootstrapManifestStatusReadsTheBundledManifest(t *testing.T) {
	setBootstrapKeysClock(t, time.Date(2027, 8, 10, 0, 0, 0, 0, time.UTC))
	for _, role := range []string{"writer", "reader"} {
		handle, _ := openCore(t, nil, Host{})
		if role == "reader" {
			_, dir := openCore(t, nil, Host{}) // a writer creates the file a reader opens
			handle, _ = openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
		}
		status := readOK(t, handle, `{"kind":"BootstrapManifestStatus"}`).BootstrapManifestStatusResult
		if status == nil || status.Source != api.BootstrapManifestSourceBundled || status.ManifestVersion != "1" ||
			status.ExpiresAt != time.Date(2027, 9, 6, 0, 0, 0, 0, time.UTC).Unix() || !status.Valid || !status.NeedsUpdate ||
			status.CheckedAt != nil || status.LastFailure != nil {
			t.Fatalf("%s: status = %+v", role, status)
		}
		if _, err := account.ParseManifestResponse([]byte(status.Response)); err != nil {
			t.Fatalf("%s: response = %v", role, err)
		}
	}
}

func TestCentralOriginMustBeACanonicalHTTPSOrigin(t *testing.T) {
	for _, origin := range []string{"http://central.plainpost.app", "https://central.plainpost.app/", "https://Central.plainpost.app", "https://central.plainpost.app:443", "https://"} {
		raw, _ := json.Marshal(map[string]any{"apiVersion": APIVersion, "role": "writer", "dataDir": t.TempDir(), "centralOrigin": origin})
		if got := Open(raw, Host{}); got != OpenInvalidConfig {
			if got > 0 {
				Close(got)
			}
			t.Errorf("centralOrigin %q: Open = %d, want OpenInvalidConfig", origin, got)
		}
	}
}

// A writer with centralOrigin fetches at start, adopts the newer manifest Central serves and keeps it: the status
// read, a reopen and a reader all see it. Central serving it again later changes nothing.
func TestWriterRefreshesTheManifestFromCentral(t *testing.T) {
	now := time.Date(2027, 8, 10, 0, 0, 0, 0, time.UTC)
	setBootstrapKeysClock(t, now)
	root, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	v1 := signTestManifest(t, root, 1, time.Date(2026, 9, 6, 0, 0, 0, 0, time.UTC), time.Date(2027, 9, 6, 0, 0, 0, 0, time.UTC))
	v2 := signTestManifest(t, root, 2, time.Date(2027, 6, 15, 0, 0, 0, 0, time.UTC), time.Date(2028, 9, 6, 0, 0, 0, 0, time.UTC))
	trust := testTrust(t, root, v1)
	previous := bootstrapKeysTrust
	bootstrapKeysTrust = func() (bootstrapkeys.Trust, error) { return trust, nil }
	t.Cleanup(func() { bootstrapKeysTrust = previous })
	response, err := account.EncodeManifestResponse(v2, []account.SignedManifest{v1})
	if err != nil {
		t.Fatal(err)
	}
	var fetches atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != bootstrapkeys.Path {
			http.NotFound(w, r)
			return
		}
		fetches.Add(1)
		_, _ = w.Write(response)
	}))
	t.Cleanup(server.Close)
	provider.TrustCertificateForTest(server.Certificate())

	config := map[string]any{"centralOrigin": server.URL, "debugHooks": true}
	handle, dir := openCore(t, config, Host{})
	deadline := time.Now().Add(10 * time.Second)
	var status *api.BootstrapManifestStatusResult
	for {
		status = readOK(t, handle, `{"kind":"BootstrapManifestStatus"}`).BootstrapManifestStatusResult
		if status.Source == api.BootstrapManifestSourceCentral || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if status.Source != api.BootstrapManifestSourceCentral || status.ManifestVersion != "2" || status.NeedsUpdate || !status.Valid ||
		status.CheckedAt == nil || *status.CheckedAt != now.Unix() || status.LastFailure != nil || status.Response != string(response) {
		t.Fatalf("status = %+v", status)
	}
	reader, _ := openCore(t, map[string]any{"role": "reader", "dataDir": dir}, Host{})
	if got := readOK(t, reader, `{"kind":"BootstrapManifestStatus"}`).BootstrapManifestStatusResult; got.ManifestVersion != "2" {
		t.Fatalf("reader = %+v", got)
	}
	Close(reader)
	Close(handle)
	// Reopened within the day: nothing is due, so no second fetch, and the kept manifest is still in use.
	handle, _ = openCore(t, map[string]any{"centralOrigin": server.URL, "debugHooks": true, "dataDir": dir}, Host{})
	time.Sleep(100 * time.Millisecond)
	if got := readOK(t, handle, `{"kind":"BootstrapManifestStatus"}`).BootstrapManifestStatusResult; got.ManifestVersion != "2" || got.Source != api.BootstrapManifestSourceCentral {
		t.Fatalf("after reopen = %+v", got)
	}
	if n := fetches.Load(); n != 1 {
		t.Fatalf("fetches = %d", n)
	}
}

// Central unreachable: the bundled manifest stays in use and the failure is reported.
func TestARefreshFailureKeepsTheBundledManifest(t *testing.T) {
	setBootstrapKeysClock(t, time.Date(2027, 8, 10, 0, 0, 0, 0, time.UTC))
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "maintenance", http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	provider.TrustCertificateForTest(server.Certificate())
	handle, _ := openCore(t, map[string]any{"centralOrigin": server.URL, "debugHooks": true}, Host{})
	deadline := time.Now().Add(10 * time.Second)
	for {
		status := readOK(t, handle, `{"kind":"BootstrapManifestStatus"}`).BootstrapManifestStatusResult
		if status.LastFailure != nil {
			if *status.LastFailure != api.BootstrapManifestFailureHTTP || status.Source != api.BootstrapManifestSourceBundled || status.ManifestVersion != "1" || status.CheckedAt != nil {
				t.Fatalf("status = %+v", status)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("no failure reported: %+v", status)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func setBootstrapKeysClock(t *testing.T, now time.Time) {
	t.Helper()
	previous := bootstrapKeysNow
	bootstrapKeysNow = func() time.Time { return now }
	t.Cleanup(func() { bootstrapKeysNow = previous })
}

func signTestManifest(t *testing.T, root *ecdsa.PrivateKey, version uint64, from, to time.Time) account.SignedManifest {
	t.Helper()
	leaf, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	manifest := account.SignedManifest{RootKeyID: "test-root", Version: version, NotBefore: from, ExpiresAt: to, Keys: []account.ManifestKey{{
		ID: "pagination-" + strings.Repeat("v", int(version)), Purpose: account.PurposeTrustPagination, PublicKey: elliptic.Marshal(elliptic.P256(), leaf.X, leaf.Y),
		NotBefore: from, ExpiresAt: to, Status: account.KeyActive,
	}}}
	digest := sha256.Sum256(account.ManifestTranscript(manifest))
	r, s, err := ecdsa.Sign(rand.Reader, root, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	if half := new(big.Int).Rsh(elliptic.P256().Params().N, 1); s.Cmp(half) > 0 {
		s.Sub(elliptic.P256().Params().N, s)
	}
	manifest.RootSignature = append(r.FillBytes(make([]byte, 32)), s.FillBytes(make([]byte, 32))...)
	return manifest
}

func testTrust(t *testing.T, root *ecdsa.PrivateKey, bundled account.SignedManifest) bootstrapkeys.Trust {
	t.Helper()
	public := elliptic.Marshal(elliptic.P256(), root.X, root.Y)
	digest := sha256.Sum256(public)
	rootSet, _ := json.Marshal(map[string]any{"kind": account.RootSetDescriptorKind, "version": 1, "roots": []any{
		map[string]string{"rootKeyID": "test-root", "suite": account.SuiteP256V1, "publicKey": base64.RawURLEncoding.EncodeToString(public), "publicKeySHA256": hex.EncodeToString(digest[:])},
	}})
	document, err := account.EncodeManifestDocument(bundled)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := bootstrapkeys.NewTrust(rootSet, document)
	if err != nil {
		t.Fatal(err)
	}
	return trust
}
