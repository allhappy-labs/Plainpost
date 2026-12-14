package devicesim

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/allhappy-labs/plainpost/services/internal/node/clientapi"
	"github.com/allhappy-labs/plainpost/services/internal/node/enrollment"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
	"github.com/allhappy-labs/plainpost/services/protocol/nodesession"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

const testOrigin = "https://abc.eu.sync.plainpost.dev:443"

// stateDir is a fresh 0700 state directory.
func stateDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// testTLS is a CA and a TLS server certificate for *.eu.sync.plainpost.dev
// it signed.
func testTLS(t *testing.T) (*x509.CertPool, tls.Certificate) {
	t.Helper()
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ca := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "devicesim test CA"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	caDER, err := x509.CreateCertificate(rand.Reader, ca, ca, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, _ := x509.ParseCertificate(caDER)
	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leaf := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "devicesim test"}, DNSNames: []string{"*.eu.sync.plainpost.dev"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return pool, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

// tlsServer serves handler with the test certificate; config dials it.
func tlsServer(t *testing.T, handler http.Handler) (Config, *httptest.Server) {
	t.Helper()
	roots, certificate := testTLS(t)
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return Config{StateDir: stateDir(t), Dial: server.Listener.Addr().String(), RootCAs: roots}, server
}

// memberDevice writes a member device's state for config and opens it.
func memberDevice(t *testing.T, config Config) (*Device, *ecdsa.PrivateKey) {
	t.Helper()
	signing, _ := newKey()
	agreement, _ := newKey()
	node, _ := newKey()
	device, err := createState(config, deviceState{
		AccountID: uuid.NewString(), DeviceID: uuid.NewString(), NodeID: uuid.NewString(), Origin: testOrigin, Platform: PlatformMacOS, PersonID: uuid.NewString(), Role: account.RoleAdmin, TrustEpoch: 1,
		SigningScalar: b64.EncodeToString(scalarSlice(signing)), AgreementScalar: b64.EncodeToString(scalarSlice(agreement)), NodeSigningPublicKey: b64.EncodeToString(publicOf(node)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return device, signing
}

func TestOpenRefusesLooseStateDirectory(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "loose")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(Config{StateDir: dir}); err == nil || err.Error() != "devicesim: state directory must be mode 0700" {
		t.Fatalf("Open(0755) = %v", err)
	}
}

func TestOpenWithoutMembershipIsErrNoMembership(t *testing.T) {
	if _, err := Open(Config{StateDir: stateDir(t)}); !errors.Is(err, ErrNoMembership) {
		t.Fatalf("Open(empty) = %v; want ErrNoMembership", err)
	}
}

func TestSignedRequestVerifiesAndSequenceSurvivesReopen(t *testing.T) {
	var mu sync.Mutex
	var sequences []uint64
	var public *ecdsa.PublicKey
	var failure string
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		signed, err := sessionauth.DecodeSignedRequestHeader(request.Header.Get(sessionauth.SignedRequestHeader))
		if err != nil {
			failure = "decode: " + err.Error()
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		digest := sha256.Sum256(nodesession.RequestTranscript(signed))
		r, s := new(big.Int).SetBytes(signed.Signature[:32]), new(big.Int).SetBytes(signed.Signature[32:])
		if !ecdsa.Verify(public, digest[:], r, s) || signed.Audience != "abc.eu.sync.plainpost.dev:443" || signed.Path != request.URL.RequestURI() || signed.Method != request.Method {
			failure = "signature or binding"
			writer.WriteHeader(http.StatusForbidden)
			return
		}
		sequences = append(sequences, signed.Sequence)
		writer.WriteHeader(http.StatusOK)
	}))
	device, signing := memberDevice(t, config)
	public = &signing.PublicKey
	for _, path := range []string{"/v1/status", "/v1/trust/chain?after=genesis"} {
		if response, err := device.Do(context.Background(), http.MethodGet, path, nil); err != nil || response.Status != http.StatusOK {
			t.Fatalf("Do %s = %+v, %v (%s)", path, response, err, failure)
		}
	}
	reopened, err := Open(config)
	if err != nil {
		t.Fatal(err)
	}
	if response, err := reopened.Do(context.Background(), http.MethodPost, "/v1/status", []byte(`{}`)); err != nil || response.Status != http.StatusOK {
		t.Fatalf("reopened Do = %+v, %v (%s)", response, err, failure)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sequences) != 3 || sequences[0] != 1 || sequences[1] != 2 || sequences[2] != 3 {
		t.Fatalf("sequences = %v; want [1 2 3]", sequences)
	}
}

func TestStateFileIsOwnerOnly(t *testing.T) {
	config, _ := tlsServer(t, http.NotFoundHandler())
	device, _ := memberDevice(t, config)
	if _, err := device.Do(context.Background(), http.MethodGet, "/v1/status", nil); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(config.StateDir, "device.json"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("device.json mode = %v; want 0600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(config.StateDir)
	if len(entries) != 1 {
		t.Fatalf("state directory holds %d entries; want device.json only", len(entries))
	}
}

func TestDialSendsToTargetWithOriginHost(t *testing.T) {
	var mu sync.Mutex
	var host, serverName string
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		host, serverName = request.Host, request.TLS.ServerName
		mu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
	}))
	device, _ := memberDevice(t, config)
	response, err := device.Do(context.Background(), http.MethodGet, "/v1/status", nil)
	if err != nil || response.Status != http.StatusNoContent {
		t.Fatalf("Do = %+v, %v", response, err)
	}
	mu.Lock()
	if host != "abc.eu.sync.plainpost.dev" || serverName != "abc.eu.sync.plainpost.dev" {
		t.Fatalf("server saw Host %q, SNI %q", host, serverName)
	}
	mu.Unlock()
	// DoAtHost keeps the device's audience and sends another Host.
	if _, err := device.DoAtHost(context.Background(), "other.eu.sync.plainpost.dev", http.MethodGet, "/v1/status", nil); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if host != "other.eu.sync.plainpost.dev" {
		t.Fatalf("DoAtHost sent Host %q", host)
	}
}

func TestGenesisRefusesAPresentationWithAnotherSigningKey(t *testing.T) {
	pinned, _ := newKey()
	other, _ := newKey()
	agreement, _ := newKey()
	nodeID := identity.DeviceID(uuid.New())
	capabilityID, capability := [16]byte{1, 2, 3}, [32]byte{4, 5, 6}
	digest := sha256.Sum256(publicOf(pinned))
	profile, _ := json.Marshal(map[string]string{
		"capability": b64.EncodeToString(capability[:]), "capabilityID": b64.EncodeToString(capabilityID[:]), "canonicalOrigin": testOrigin,
		"kind": "sync-node.bootstrap-profile.v3", "nodeDeviceID": nodeID.String(), "purpose": "genesis", "signingKeyDigest": b64.EncodeToString(digest[:]),
	})
	noise := make([]byte, 32)
	noise[0] = 9
	// A presentation the other key really signed: only the pinned digest
	// tells it apart.
	signature, _ := lowSSignature(other, trust.NodePresentationTranscript(capabilityID, nodeID, publicOf(other), publicOf(agreement), noise, testOrigin, "genesis"))
	presented, _ := json.Marshal(map[string]string{
		"agreementPublicKey": b64.EncodeToString(publicOf(agreement)), "canonicalOrigin": testOrigin, "capabilityID": b64.EncodeToString(capabilityID[:]),
		"kind": enrollment.NodePresentationKind, "nodeDeviceID": nodeID.String(), "noiseStaticPublicKey": b64.EncodeToString(noise),
		"presentationSignature": b64.EncodeToString(signature), "purpose": "genesis", "signingPublicKey": b64.EncodeToString(publicOf(other)),
	})
	var mu sync.Mutex
	var authorizations []string
	genesisPosts := 0
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		authorizations = append(authorizations, request.Header.Get("Authorization"))
		switch request.URL.Path {
		case presentationPath:
			writer.Header().Set("Content-Type", "application/json")
			_, _ = writer.Write(append(presented, '\n'))
		case genesisPath:
			genesisPosts++
			writer.WriteHeader(http.StatusOK)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	_, err := Genesis(context.Background(), config, append(profile, '\n'), "Devicesim Mac")
	if err == nil || !strings.Contains(err.Error(), "another signing key") {
		t.Fatalf("Genesis = %v; want a refused presentation", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if genesisPosts != 0 {
		t.Fatalf("%d genesis POSTs sent after a refused presentation", genesisPosts)
	}
	want := "Plainpost-Bootstrap-v1 " + b64.EncodeToString(capabilityID[:]) + "." + b64.EncodeToString(capability[:])
	if len(authorizations) != 1 || authorizations[0] != want {
		t.Fatalf("Authorization = %q; want %q", authorizations, want)
	}
	if _, err := Open(config); !errors.Is(err, ErrNoMembership) {
		t.Fatalf("Open after a refused genesis = %v", err)
	}
}

// centralManifest is a manifest response listing central's key for link
// documents, signed by root (key ID "root-test").
func centralManifest(t *testing.T, central, root *ecdsa.PrivateKey) []byte {
	t.Helper()
	key := map[string]string{"keyID": "pagination-test", "purpose": "trust_pagination", "publicKey": b64.EncodeToString(publicOf(central)), "notBefore": "2026-01-01T00:00:00Z", "expiresAt": "2027-12-31T23:59:59Z", "status": "active"}
	manifest := map[string]any{"kind": "central.bootstrap-key-manifest.v1", "rootKeyID": "root-test", "manifestVersion": "1", "notBefore": "2026-01-01T00:00:00Z", "expiresAt": "2027-12-31T23:59:59Z", "previousManifestDigest": nil, "keys": []any{key}, "rootSignature": b64.EncodeToString(make([]byte, 64))}
	response := func() []byte {
		raw, err := json.Marshal(map[string]any{"kind": "central.bootstrap-key-manifest-response.v1", "current": manifest, "overlap": []any{}})
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	parsed, err := account.ParseManifestResponse(response())
	if err != nil {
		t.Fatal(err)
	}
	signature, err := lowSSignature(root, account.ManifestTranscript(parsed[0]))
	if err != nil {
		t.Fatal(err)
	}
	manifest["rootSignature"] = b64.EncodeToString(signature)
	return response()
}

func TestInstallLinkPinsTheManifestKeyUnderTheChallengesOrigin(t *testing.T) {
	central, _ := newKey()
	root, _ := newKey()
	stranger, _ := newKey()
	nodeAgreement, _ := newKey()
	var mu sync.Mutex
	var installed []byte
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/central/link-challenge":
			document, err := linkwire.SignNodeDocument(linkwire.ChallengeKind, []byte(`{}`), func(transcript []byte) ([]byte, error) { return lowSSignature(central, transcript) })
			if err != nil {
				t.Error(err)
			}
			raw, err := linkwire.ChallengeResult{CentralOrigin: "https://api.plainpost.dev", Challenge: document}.Encode()
			if err != nil {
				t.Error(err)
			}
			_, _ = writer.Write(raw)
		case "/v1/central/link":
			mu.Lock()
			installed, _ = io.ReadAll(request.Body)
			mu.Unlock()
			_, _ = writer.Write([]byte(`{}`))
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	config.CentralManifest = centralManifest(t, central, root)
	config.CentralRootKeyID, config.CentralRootPublicKey = "root-test", publicOf(root)
	config.Clock = func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) }
	device, _ := memberDevice(t, config)
	membership := device.Membership()
	linkID := [16]byte(uuid.New())
	link := func(accountID identity.AccountID) json.RawMessage {
		document := linkwire.LinkDocument{AccountID: accountID, ChallengeNonce: &[32]byte{1}, LinkID: linkID, NodeID: membership.NodeID, NodeSigningKeyDigest: linkwire.NodeSigningKeyDigest(mustDecode(device.state.NodeSigningPublicKey))}
		payload, err := document.Encode()
		if err != nil {
			t.Fatal(err)
		}
		signed, err := linkwire.SignCentralDocument(account.ManifestKey{ID: "pagination-test", Purpose: account.PurposeTrustPagination, PublicKey: publicOf(central), NotBefore: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ExpiresAt: time.Date(2027, 12, 31, 0, 0, 0, 0, time.UTC), Status: account.KeyActive, PrivateKey: central}, linkwire.LinkDocumentKind, payload, config.Clock())
		if err != nil {
			t.Fatal(err)
		}
		sealed, err := linkwire.SealCredential(rand.Reader, [32]byte{9}, publicOf(nodeAgreement), linkwire.SealBinding{AccountID: accountID, ExpiresAt: config.Clock().Add(time.Hour), LinkID: linkID, NodeID: membership.NodeID})
		if err != nil {
			t.Fatal(err)
		}
		raw, err := linkwire.LinkResult{Link: signed, SealedCredential: sealed}.Encode()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	ctx := context.Background()
	if err := device.InstallLink(ctx, link(membership.AccountID)); err == nil || !strings.Contains(err.Error(), "no link challenge") {
		t.Fatalf("InstallLink before a challenge = %v", err)
	}
	if _, err := device.LinkChallenge(ctx); err != nil {
		t.Fatal(err)
	}
	if err := device.InstallLink(ctx, link(identity.AccountID(uuid.New()))); err == nil || !strings.Contains(err.Error(), "another account") {
		t.Fatalf("InstallLink of another account's link = %v", err)
	}
	// A manifest another root signed is not trusted, nor one with no root.
	device.config.CentralManifest = centralManifest(t, central, stranger)
	if err := device.InstallLink(ctx, link(membership.AccountID)); err == nil || !strings.Contains(err.Error(), "not authenticated by the offline root") {
		t.Fatalf("InstallLink with a manifest another root signed = %v", err)
	}
	device.config.CentralManifest, device.config.CentralRootKeyID = config.CentralManifest, ""
	if err := device.InstallLink(ctx, link(membership.AccountID)); err == nil || !strings.Contains(err.Error(), "no Central offline root") {
		t.Fatalf("InstallLink with no root configured = %v", err)
	}
	device.config.CentralRootKeyID = "root-test"
	mu.Lock()
	if installed != nil {
		t.Fatalf("a refused link was installed: %s", installed)
	}
	mu.Unlock()
	if err := device.InstallLink(ctx, link(membership.AccountID)); err != nil {
		t.Fatalf("InstallLink = %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	install, err := linkwire.DecodeLinkInstall(installed)
	if err != nil {
		t.Fatalf("installed %s: %v", installed, err)
	}
	if install.Origin != "https://api.plainpost.dev" || install.CentralKey.ServerKeyID != "pagination-test" || !bytes.Equal(install.CentralKey.PublicKey, publicOf(central)) {
		t.Fatalf("install = origin %q key %q", install.Origin, install.CentralKey.ServerKeyID)
	}
}

func TestGenesisSendResendsThePreparedBytesForAReencodedBody(t *testing.T) {
	nodeID := identity.DeviceID(uuid.New())
	var mu sync.Mutex
	var received [][]byte
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		raw, _ := io.ReadAll(request.Body)
		mu.Lock()
		received = append(received, raw)
		mu.Unlock()
		_, _ = writer.Write([]byte(`{"kind":"node.genesis-result.v1","nodeID":"` + nodeID.String() + `"}`))
	}))
	signing, _ := newKey()
	agreement, _ := newKey()
	node, _ := newKey()
	prepared := &PreparedGenesis{Body: []byte(`{"kind":"node.genesis-request.v2","label":"Ada & Bo"}`), config: config, client: httpClient(config), profile: bootstrapProfile{origin: testOrigin, nodeID: nodeID},
		state: deviceState{AccountID: uuid.NewString(), DeviceID: uuid.NewString(), NodeID: nodeID.String(), Origin: testOrigin, Platform: PlatformMacOS, PersonID: uuid.NewString(), Role: account.RoleAdmin, TrustEpoch: 1,
			SigningScalar: b64.EncodeToString(scalarSlice(signing)), AgreementScalar: b64.EncodeToString(scalarSlice(agreement)), NodeSigningPublicKey: b64.EncodeToString(publicOf(node))}}
	// Another body is sent as it is and commits nothing.
	if _, err := prepared.Send(context.Background(), []byte(`{"kind":"node.genesis-request.v2","label":"Eve"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := prepared.Commit(); err == nil {
		t.Fatal("Commit after another body's 200 succeeded")
	}
	if _, err := prepared.Send(context.Background(), []byte(`{ "label": "Ada & Bo", "kind": "node.genesis-request.v2" }`)); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(received) != 2 || string(received[0]) != `{"kind":"node.genesis-request.v2","label":"Eve"}` || !bytes.Equal(received[1], prepared.Body) {
		t.Fatalf("received %q", received)
	}
	mu.Unlock()
	if _, err := prepared.Commit(); err != nil {
		t.Fatalf("Commit = %v", err)
	}
	if _, err := Open(config); err != nil {
		t.Fatalf("Open after Commit = %v", err)
	}
}

// presentationFixture is a profile and the fields of the Node's
// presentation, which a case may change before it is signed.
type presentationFixture struct {
	profile               bootstrapProfile
	signing, agreement    *ecdsa.PrivateKey
	noise                 []byte
	origin, nodeID, capID string
}

func newPresentationFixture(t *testing.T) presentationFixture {
	t.Helper()
	signing, _ := newKey()
	agreement, _ := newKey()
	nodeID := identity.DeviceID(uuid.New())
	noise := make([]byte, 32)
	noise[0] = 9
	profile := bootstrapProfile{capabilityID: [16]byte{1, 2, 3}, capability: [32]byte{4}, origin: testOrigin, nodeID: nodeID, signingKeyDigest: sha256.Sum256(publicOf(signing))}
	return presentationFixture{profile: profile, signing: signing, agreement: agreement, noise: noise, origin: testOrigin, nodeID: nodeID.String(), capID: b64.EncodeToString(profile.capabilityID[:])}
}

// wire is the presentation for the given signed fields, signed over them.
func (f presentationFixture) wire(t *testing.T, signature func([]byte) []byte) []byte {
	t.Helper()
	nodeID, err := identity.ParseDeviceID(f.nodeID)
	if err != nil {
		t.Fatal(err)
	}
	capID, _ := b64.DecodeString(f.capID)
	transcript := trust.NodePresentationTranscript([16]byte(capID), nodeID, publicOf(f.signing), publicOf(f.agreement), f.noise, f.origin, "genesis")
	raw, _ := json.Marshal(map[string]string{
		"agreementPublicKey": b64.EncodeToString(publicOf(f.agreement)), "canonicalOrigin": f.origin, "capabilityID": f.capID,
		"kind": enrollment.NodePresentationKind, "nodeDeviceID": f.nodeID, "noiseStaticPublicKey": b64.EncodeToString(f.noise),
		"presentationSignature": b64.EncodeToString(signature(transcript)), "purpose": "genesis", "signingPublicKey": b64.EncodeToString(publicOf(f.signing)),
	})
	return raw
}

func TestGenesisRefusesAnUntrustedPresentation(t *testing.T) {
	lowS := func(f presentationFixture) func([]byte) []byte {
		return func(transcript []byte) []byte {
			signature, _ := lowSSignature(f.signing, transcript)
			return signature
		}
	}
	cases := []struct {
		name   string
		change func(*presentationFixture) func([]byte) []byte
		want   string
	}{
		{"high-S signature", func(f *presentationFixture) func([]byte) []byte {
			return func(transcript []byte) []byte {
				signature := lowS(*f)(transcript)
				s := new(big.Int).SetBytes(signature[32:])
				s.Sub(elliptic.P256().Params().N, s)
				s.FillBytes(signature[32:])
				return signature
			}
		}, "signature does not verify"},
		{"bad signature", func(f *presentationFixture) func([]byte) []byte {
			return func(transcript []byte) []byte {
				signature := lowS(*f)(transcript)
				signature[5] ^= 1
				return signature
			}
		}, "signature does not verify"},
		{"wrong origin", func(f *presentationFixture) func([]byte) []byte {
			f.origin = "https://other.eu.sync.plainpost.dev:443"
			return lowS(*f)
		}, "does not match the bootstrap"},
		{"wrong Node ID", func(f *presentationFixture) func([]byte) []byte {
			f.nodeID = uuid.NewString()
			return lowS(*f)
		}, "does not match the bootstrap"},
		{"wrong capability ID", func(f *presentationFixture) func([]byte) []byte {
			f.capID = b64.EncodeToString([]byte("0123456789abcdef"))
			return lowS(*f)
		}, "does not match the bootstrap"},
	}
	valid := newPresentationFixture(t)
	if _, err := checkPresentation(valid.profile, valid.wire(t, lowS(valid))); err != nil {
		t.Fatalf("the valid presentation = %v", err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fixture := newPresentationFixture(t)
			sign := c.change(&fixture)
			if _, err := checkPresentation(fixture.profile, fixture.wire(t, sign)); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("checkPresentation = %v; want %q", err, c.want)
			}
		})
	}
}

// accountsServer answers /v1/mail/accounts with state for every logical
// the device imports, and a draft read with draftState.
func accountsServer(t *testing.T, state clientapi.MailAccountState, draftState string) (Config, *identity.LogicalMailboxID) {
	t.Helper()
	logical := new(identity.LogicalMailboxID)
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.Path == "/v1/mail/providers/imap/import":
			raw, _ := io.ReadAll(request.Body)
			decoded, err := clientapi.DecodeIMAPProviderImportRequestV1(raw)
			if err != nil {
				t.Error(err)
			}
			*logical = decoded.LogicalMailboxID
			answer, _ := clientapi.EncodeProviderImportResultV1(clientapi.ProviderImportResult{LogicalMailboxID: decoded.LogicalMailboxID, ProviderIdentity: decoded.ExpectedProviderIdentity, State: clientapi.ProviderImportCreated})
			_, _ = writer.Write(answer)
		case request.URL.Path == "/v1/mail/accounts":
			answer, err := clientapi.EncodeMailAccountsResultV1(clientapi.MailAccountsResult{PrimaryState: clientapi.MailPrimaryAvailable, Accounts: []clientapi.MailAccount{{LogicalMailboxID: *logical, ProviderIdentity: "u@example.test", Primary: true, ProviderKind: "generic", State: state, Reason: reasonFor(state)}}})
			if err != nil {
				t.Error(err)
			}
			_, _ = writer.Write(answer)
		case strings.HasPrefix(request.URL.Path, "/v1/drafts/"):
			answer, _ := clientapi.EncodeDraftStateV1(clientapi.DraftState{DraftID: strings.TrimPrefix(request.URL.Path, "/v1/drafts/"), Revision: "2", State: draftState})
			_, _ = writer.Write(answer)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	return config, logical
}

func reasonFor(state clientapi.MailAccountState) clientapi.ProblemReason {
	if state == clientapi.MailAccountAuthenticationRequired {
		return clientapi.ReasonProviderAuthentication
	}
	return ""
}

func TestImportFailsAtOnceWhenTheAccountNeedsAuthentication(t *testing.T) {
	config, _ := accountsServer(t, clientapi.MailAccountAuthenticationRequired, "appended")
	device, _ := memberDevice(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	started := time.Now()
	_, err := device.ImportIMAP(ctx, IMAPAccount{IMAP: Endpoint{Host: "imap.test", Port: 993, Security: "implicit_tls"}, SMTP: Endpoint{Host: "smtp.test", Port: 587, Security: "starttls"}, User: "u", Password: "wrong", Address: "u@example.test"})
	if err == nil || !strings.Contains(err.Error(), "authentication_required") || time.Since(started) > 5*time.Second {
		t.Fatalf("ImportIMAP = %v after %s; want an immediate authentication_required", err, time.Since(started))
	}
}

func TestImportStillDegradedNamesTheStateWhenTheWaitEnds(t *testing.T) {
	config, _ := accountsServer(t, clientapi.MailAccountDegraded, "appended")
	device, _ := memberDevice(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	_, err := device.ImportIMAP(ctx, IMAPAccount{IMAP: Endpoint{Host: "imap.test", Port: 993, Security: "implicit_tls"}, SMTP: Endpoint{Host: "smtp.test", Port: 587, Security: "starttls"}, User: "u", Password: "p", Address: "u@example.test"})
	if err == nil || !strings.Contains(err.Error(), "still degraded") {
		t.Fatalf("ImportIMAP = %v; want the wait to name degraded", err)
	}
}

func TestSaveDraftStopsOnADraftThatWillNotBeFiled(t *testing.T) {
	for _, state := range []string{"deleted", "send_uncertain"} {
		t.Run(state, func(t *testing.T) {
			config, _ := accountsServer(t, clientapi.MailAccountReady, state)
			device, _ := memberDevice(t, config)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			// SaveDraft's wait after an applied save_draft.
			_, err := device.waitDraftAppended(ctx, "d1")
			if err == nil || !strings.Contains(err.Error(), "the draft is "+state) {
				t.Fatalf("wait = %v; want a refusal naming %s", err, state)
			}
		})
	}
}

// The Sent copy and the delivered copy of a message share a subject; the
// canary looks for the one in the Inbox.
func TestFindMessagePrefersTheInboxCopyOfASharedSubject(t *testing.T) {
	logical := identity.LogicalMailboxID{1}
	empty := ""
	messageOf := func(id string) clientapi.Message {
		return clientapi.Message{
			Attachments: []clientapi.Attachment{}, BCC: []clientapi.Address{}, CC: []clientapi.Address{}, ConversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", Flags: []string{},
			From: []clientapi.Address{}, ID: id, InReplyTo: []string{}, Labels: []string{}, References: []string{}, ReplyTo: []clientapi.Address{}, To: []clientapi.Address{},
			ReceivedAt: "2026-10-29T10:00:00Z", Subject: "shared", ThreadID: "t-" + id,
			TextBody: clientapi.Body{State: clientapi.BodyComplete, Value: &empty}, HTMLBody: clientapi.Body{State: clientapi.BodyAbsent},
		}
	}
	paths := map[string]string{"m-a": "Sent", "m-b": "INBOX"}
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/mail/snapshot":
			answer, err := clientapi.EncodeSnapshotPageV1(clientapi.SnapshotPage{Messages: []clientapi.Message{messageOf("m-a"), messageOf("m-b")}, Revision: "1"})
			if err != nil {
				t.Error(err)
			}
			_, _ = writer.Write(answer)
		case "/v1/mail/mirror/coordinates":
			raw, _ := io.ReadAll(request.Body)
			decoded, err := clientapi.DecodeMirrorCoordinatesRequestV1(raw)
			if err != nil {
				t.Error(err)
			}
			result := clientapi.MirrorCoordinatesResult{}
			for _, id := range decoded.MessageIDs {
				result.Records = append(result.Records, clientapi.MirrorCoordinate{MessageID: id, Memberships: []clientapi.MirrorMembership{{Flags: []string{}, LogicalMailboxID: logical, MailboxPath: paths[id], UID: 1, UIDValidity: 1}}})
			}
			answer, err := clientapi.EncodeMirrorCoordinatesResultV1(result)
			if err != nil {
				t.Error(err)
			}
			_, _ = writer.Write(answer)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	device, _ := memberDevice(t, config)
	location, found, err := device.FindMessage(context.Background(), logical, "shared")
	if err != nil || !found || location.MessageID != "m-b" || len(location.MailboxPaths) != 1 || location.MailboxPaths[0] != "INBOX" {
		t.Fatalf("FindMessage = %+v %v %v; want m-b in INBOX", location, found, err)
	}
}

// Snapshot pages are newest first, so the scan stops at the first page with a match.
func TestFindMessageStopsAtTheFirstPageWithAMatch(t *testing.T) {
	logical := identity.LogicalMailboxID{1}
	empty := ""
	message := clientapi.Message{
		Attachments: []clientapi.Attachment{}, BCC: []clientapi.Address{}, CC: []clientapi.Address{}, ConversationKey: "cv1_0123456789abcdef0123456789abcdef01234567", Flags: []string{},
		From: []clientapi.Address{}, ID: "m-a", InReplyTo: []string{}, Labels: []string{}, References: []string{}, ReplyTo: []clientapi.Address{}, To: []clientapi.Address{},
		ReceivedAt: "2026-10-29T10:00:00Z", Subject: "shared", ThreadID: "t",
		TextBody: clientapi.Body{State: clientapi.BodyComplete, Value: &empty}, HTMLBody: clientapi.Body{State: clientapi.BodyAbsent},
	}
	snapshots := 0
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/mail/snapshot":
			snapshots++
			answer, _ := clientapi.EncodeSnapshotPageV1(clientapi.SnapshotPage{Messages: []clientapi.Message{message}, NextCursor: "more", Revision: "1"})
			_, _ = writer.Write(answer)
		case "/v1/mail/mirror/coordinates":
			answer, _ := clientapi.EncodeMirrorCoordinatesResultV1(clientapi.MirrorCoordinatesResult{Records: []clientapi.MirrorCoordinate{{MessageID: "m-a", Memberships: []clientapi.MirrorMembership{{Flags: []string{}, LogicalMailboxID: logical, MailboxPath: "Sent", UID: 1, UIDValidity: 1}}}}})
			_, _ = writer.Write(answer)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	device, _ := memberDevice(t, config)
	if location, found, err := device.FindMessage(context.Background(), logical, "shared"); err != nil || !found || location.MessageID != "m-a" || snapshots != 1 {
		t.Fatalf("FindMessage = %+v %v %v after %d snapshot reads; want m-a from the first page only", location, found, err, snapshots)
	}
}

// A Node answers a mutation 503 unavailable when it cannot take it yet (a
// just-imported account's Drafts mailbox not observed): nothing is recorded,
// and the app sends the same operation again. So does the device.
func TestSaveDraftAsksAgainWhileTheNodeIsUnavailable(t *testing.T) {
	logical := identity.LogicalMailboxID{7}
	posts := 0
	var keys []string
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.URL.Path == "/v1/mail/accounts":
			assigned := logical
			answer, err := clientapi.EncodeMailAccountsResultV1(clientapi.MailAccountsResult{PrimaryState: clientapi.MailPrimaryAvailable, Accounts: []clientapi.MailAccount{{
				LogicalMailboxID: logical, ProviderIdentity: "u@example.test", Primary: true, ProviderKind: "generic", State: clientapi.MailAccountReady,
				Assignments: []clientapi.DiscoveredMailbox{{DisplayName: "Drafts", LogicalMailboxID: &assigned, MailboxHandle: "drafts-handle-0000000000000000000000000000", Role: "drafts", AuthorityEpoch: "1"}},
			}}})
			if err != nil {
				t.Error(err)
			}
			_, _ = writer.Write(answer)
		case request.URL.Path == "/v1/mutations":
			raw, _ := io.ReadAll(request.Body)
			decoded, err := clientapi.DecodeMutationRequestV1(raw)
			if err != nil {
				t.Error(err)
			}
			operation, err := clientapi.DecodeOperationV2(decoded.CanonicalOperation)
			if err != nil {
				t.Error(err)
			}
			keys = append(keys, operation.Unsigned.IdempotencyKey)
			posts++
			if posts < 3 {
				writer.Header().Set("Content-Type", "application/json")
				writer.WriteHeader(http.StatusServiceUnavailable)
				_, _ = writer.Write([]byte(`{"category":"unavailable","kind":"node-sync.problem.v1"}`))
				return
			}
			answer, _ := clientapi.EncodeMutationResultV1(clientapi.MutationResult{IdempotencyKey: operation.Unsigned.IdempotencyKey, State: "applied"})
			_, _ = writer.Write(answer)
		case strings.HasPrefix(request.URL.Path, "/v1/drafts/"):
			answer, _ := clientapi.EncodeDraftStateV1(clientapi.DraftState{DraftID: strings.TrimPrefix(request.URL.Path, "/v1/drafts/"), Revision: "1", State: "appended"})
			_, _ = writer.Write(answer)
		default:
			writer.WriteHeader(http.StatusNotFound)
		}
	}))
	device, _ := memberDevice(t, config)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if _, err := device.SaveDraft(ctx, Draft{Logical: logical, ID: "d1", From: "u@example.test", To: []string{"u@example.test"}, Subject: "s", Body: "b"}); err != nil {
		t.Fatalf("SaveDraft = %v; want applied after the Node's 503s", err)
	}
	if posts != 3 || keys[0] != keys[1] || keys[1] != keys[2] {
		t.Fatalf("posted %d times with keys %v; want the same operation three times", posts, keys)
	}
}

// A Node that keeps answering 503 is asked again only for unavailableLimit;
// then the device returns the Node's problem rather than waiting for ctx.
func TestNodeStuckUnavailableEndsWithTheProblem(t *testing.T) {
	saved := unavailableLimit
	unavailableLimit = 600 * time.Millisecond
	t.Cleanup(func() { unavailableLimit = saved })
	logical := identity.LogicalMailboxID{7}
	unavailable := func(writer http.ResponseWriter) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusServiceUnavailable)
		_, _ = writer.Write([]byte(`{"category":"unavailable","kind":"node-sync.problem.v1"}`))
	}
	config, _ := tlsServer(t, http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/v1/mail/accounts":
			assigned := logical
			answer, _ := clientapi.EncodeMailAccountsResultV1(clientapi.MailAccountsResult{PrimaryState: clientapi.MailPrimaryAvailable, Accounts: []clientapi.MailAccount{{
				LogicalMailboxID: logical, ProviderIdentity: "u@example.test", Primary: true, ProviderKind: "generic", State: clientapi.MailAccountReady,
				Assignments: []clientapi.DiscoveredMailbox{{DisplayName: "Drafts", LogicalMailboxID: &assigned, MailboxHandle: "drafts-handle-0000000000000000000000000000", Role: "drafts", AuthorityEpoch: "1"}},
			}}})
			_, _ = writer.Write(answer)
		default:
			unavailable(writer)
		}
	}))
	device, _ := memberDevice(t, config)
	calls := map[string]func(context.Context) error{
		"save_draft": func(ctx context.Context) error {
			_, err := device.SaveDraft(ctx, Draft{Logical: logical, ID: "d1", From: "u@example.test", To: []string{"u@example.test"}, Subject: "s", Body: "b"})
			return err
		},
		"provider_sync": func(ctx context.Context) error { return device.ProviderSync(ctx, logical) },
	}
	for name, call := range calls {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			err := call(ctx)
			var answer *ProblemError
			if !errors.As(err, &answer) || answer.Response.Status != http.StatusServiceUnavailable || ctx.Err() != nil {
				t.Fatalf("err = %v (ctx %v); want the 503 problem once unavailableLimit passed", err, ctx.Err())
			}
		})
	}
}
