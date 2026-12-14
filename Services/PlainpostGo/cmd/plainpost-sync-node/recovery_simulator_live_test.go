package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// The Go side of the P2-6 simulator gate. It runs a real Node on PostgreSQL, adds a recovery key
// made as the apps make it, serves the Node over TLS through a proxy, and writes where to find it
// for the iOS-hosted RecoveryKeyLocalNodeTests, which recovers a fresh install. It then checks what
// the Node holds. Skipped unless PLAINPOST_RECOVERY_SIM_FILE names that file.
func TestRecoveryOnTheSimulatorAgainstALocalNode(t *testing.T) {
	file := os.Getenv("PLAINPOST_RECOVERY_SIM_FILE")
	if file == "" {
		t.Skip("simulator gate only")
	}
	node := newSingleConformanceNode(t)
	defer func() {
		if closer, ok := node.(interface{ close() }); ok {
			closer.close()
		}
	}()
	d := node.Device(t)
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		t.Fatal(err)
	}
	key := recoveryKeyFromSeed(t, seed)
	d.addGivenRecoveryKey(t, key)

	target, err := url.Parse("http://" + d.targets[0])
	if err != nil {
		t.Fatal(err)
	}
	proxy := httputil.NewSingleHostReverseProxy(target)
	director := proxy.Director
	proxy.Director = func(request *http.Request) {
		director(request)
		request.Host = d.host
	}
	server := httptest.NewTLSServer(proxy)
	defer server.Close()
	raw, err := json.Marshal(map[string]string{
		"origin": "https://" + d.audience, "proxy": server.URL,
		"certificate": base64.StdEncoding.EncodeToString(server.TLS.Certificates[0].Certificate[0]),
		"words":       strings.Join(recoveryWords(t, seed), " "),
		"code":        "plainpost-recovery:" + base64.RawURLEncoding.EncodeToString(seed),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(file)
	t.Logf("harness ready at %s", file)

	deadline := time.Now().Add(40 * time.Minute)
	var phone identity.DeviceID
	for phone.IsZero() {
		if time.Now().After(deadline) {
			t.Fatal("the simulator never recovered")
		}
		select {
		case <-time.After(3 * time.Second):
		case <-context.Background().Done():
		}
		head := d.trustChain(t)
		for _, member := range head.last().Members {
			if member.Platform == "ios" && head.labels[member.DeviceID.String()] == "Simulator iPhone" {
				phone = member.DeviceID
			}
		}
	}
	chain := d.trustChain(t)
	last := chain.entries[len(chain.entries)-1]
	if last.EvidenceKind() != trust.EvidenceRecoveryUseV2 {
		t.Fatalf("the last commit isn't a use: %s", last.Evidence)
	}
	for _, member := range last.State.Members {
		if member.Kind == account.RecordKindRecovery {
			t.Fatal("the used key stayed")
		}
	}
	// The device that was there keeps working, and the key is dead on the route.
	d.expect(t, http.StatusOK, http.MethodGet, "/v1/status", nil)
	expectTrustProblem(t, d.raw(t, http.MethodPost, "/v1/recovery/chain", key.chainRequest(t, key.signing, d.audience)), http.StatusNotFound, "not-found")
	// Give the simulator time to finish its own checks against this Node.
	time.Sleep(time.Duration(90) * time.Second)
}

// recoveryKeyFromSeed derives a key as Sources/PlainpostAccountRuntime/RecoveryKey.swift does
// (checked against the shared fixture by protocol/trust).
func recoveryKeyFromSeed(t *testing.T, seed []byte) *conformanceRecoveryKey {
	t.Helper()
	derive := func(info string) *ecdsa.PrivateKey {
		curve := elliptic.P256()
		for counter := 0; counter < 256; counter++ {
			candidate, err := hkdf.Key(sha256.New, seed, nil, info+string([]byte{byte(counter)}), 32)
			if err != nil {
				t.Fatal(err)
			}
			value := new(big.Int).SetBytes(candidate)
			if value.Sign() > 0 && value.Cmp(curve.Params().N) < 0 {
				x, y := curve.ScalarBaseMult(candidate)
				return &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y}, D: value}
			}
		}
		t.Fatal("no scalar")
		return nil
	}
	idBytes, err := hkdf.Key(sha256.New, seed, nil, "Plainpost.RecoveryKey.v1.device", 16)
	if err != nil {
		t.Fatal(err)
	}
	idBytes[6] = idBytes[6]&0x0f | 0x40
	idBytes[8] = idBytes[8]&0x3f | 0x80
	var uuidBytes [16]byte
	copy(uuidBytes[:], idBytes)
	id := identity.DeviceID(uuidBytes)
	return &conformanceRecoveryKey{id: id, signing: derive("Plainpost.RecoveryKey.v1.signing"), agreement: derive("Plainpost.RecoveryKey.v1.agreement")}
}

// recoveryWords encodes seed as the BIP39 words the page prints.
func recoveryWords(t *testing.T, seed []byte) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "Sources", "PlainpostAccountRuntime", "Resources", "bip39-english.txt"))
	if err != nil {
		t.Fatal(err)
	}
	list := strings.Fields(string(bytes.TrimSpace(raw)))
	digest := sha256.Sum256(seed)
	all := append(append([]byte(nil), seed...), digest[0])
	words := make([]string, 0, 24)
	for position := 0; position < 24; position++ {
		value := 0
		for bit := 0; bit < 11; bit++ {
			index := position*11 + bit
			value = value<<1 | int(all[index/8]>>(7-index%8))&1
		}
		words = append(words, list[value])
	}
	return words
}
