package tenantkeys

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
)

// liveBao calls a real OpenBao server's HTTP API with one token.
type liveBao struct {
	addr  string
	token string
}

// call sends body as JSON and returns the status and the raw response.
func (b liveBao) call(t testing.TB, method, path string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(encoded)
	}
	// Not t.Context(): cleanups run after it is cancelled.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, b.addr+"/v1/"+path, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Vault-Token", b.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

func (b liveBao) must(t testing.TB, want int, method, path string, body any) []byte {
	t.Helper()
	status, raw := b.call(t, method, path, body)
	if status != want {
		t.Fatalf("%s %s = %d %s, want %d", method, path, status, raw, want)
	}
	return raw
}

// TestLiveOpenBaoProviderContract runs the provider against a real OpenBao
// (TEST_OPENBAO_ADDR, with an admin TEST_OPENBAO_TOKEN that may mount engines
// and write policies). It mounts a fresh Transit engine, loads the Node policy
// from Deploy/sync-node/openbao for that mount, and drives the provider with a
// token limited to that policy. It also pins the OpenBao 2.7.1 status codes
// the transit client relies on.
func TestLiveOpenBaoProviderContract(t *testing.T) {
	addr, rootToken := os.Getenv("TEST_OPENBAO_ADDR"), os.Getenv("TEST_OPENBAO_TOKEN")
	if addr == "" || rootToken == "" {
		t.Skip("set TEST_OPENBAO_ADDR and TEST_OPENBAO_TOKEN to run against a real OpenBao")
	}
	addr = strings.TrimRight(addr, "/")
	admin := liveBao{addr: addr, token: rootToken}
	suffix := time.Now().UnixNano()
	mount := fmt.Sprintf("transit-test-%d", suffix)
	admin.must(t, http.StatusNoContent, http.MethodPost, "sys/mounts/"+mount, map[string]any{"type": "transit"})
	t.Cleanup(func() { admin.call(t, http.MethodDelete, "sys/mounts/"+mount, nil) })

	policyText, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Deploy", "sync-node", "openbao", "plainpost-node-policy.hcl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Count(string(policyText), `path "transit/`) != 4 {
		t.Fatal("the Node policy no longer names four transit/ paths")
	}
	policy := fmt.Sprintf("plainpost-node-test-%d", suffix)
	admin.must(t, http.StatusNoContent, http.MethodPut, "sys/policies/acl/"+policy,
		map[string]any{"policy": strings.ReplaceAll(string(policyText), `path "transit/`, `path "`+mount+`/`)})
	t.Cleanup(func() { admin.call(t, http.MethodDelete, "sys/policies/acl/"+policy, nil) })
	var created struct {
		Auth struct {
			ClientToken string `json:"client_token"`
		} `json:"auth"`
	}
	if err := json.Unmarshal(admin.must(t, http.StatusOK, http.MethodPost, "auth/token/create",
		map[string]any{"policies": []string{policy}, "no_default_policy": true, "ttl": "15m"}), &created); err != nil || created.Auth.ClientToken == "" {
		t.Fatalf("token create: %v", err)
	}
	nodeToken := created.Auth.ClientToken
	t.Cleanup(func() { admin.call(t, http.MethodPost, "auth/token/revoke", map[string]any{"token": nodeToken}) })
	node := liveBao{addr: addr, token: nodeToken}

	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, nodeToken)
	baseURL, err := url.Parse(addr)
	if err != nil {
		t.Fatal(err)
	}
	newProvider := func(store WrappedKeyStore) *openBaoProvider {
		p, err := NewOpenBaoProvider(OpenBaoConfig{Addr: baseURL, Mount: mount, TokenFile: tokenFile}, store)
		if err != nil {
			t.Fatal(err)
		}
		return p.(*openBaoProvider)
	}

	t.Run("StatusCodes", func(t *testing.T) {
		missing := TransitKeyName(tenant.NewID())
		node.must(t, http.StatusNotFound, http.MethodGet, mount+"/keys/"+missing, nil)
		node.must(t, http.StatusBadRequest, http.MethodPost, mount+"/keys/"+missing+"/config", map[string]any{"deletion_allowed": true})
		node.must(t, http.StatusBadRequest, http.MethodDelete, mount+"/keys/"+missing, nil)
		for _, path := range []string{"datakey/wrapped/", "decrypt/"} {
			raw := node.must(t, http.StatusBadRequest, http.MethodPost, mount+"/"+path+missing,
				map[string]any{"bits": 256, "ciphertext": "vault:v1:AAAA", "associated_data": "QQ=="})
			if !strings.Contains(string(raw), "encryption key not found") {
				t.Errorf("%s on a missing key answered %s", path, raw)
			}
		}

		id := tenant.NewID()
		name := TransitKeyName(id)
		settings := map[string]any{"type": "aes256-gcm96", "exportable": false, "allow_plaintext_backup": false}
		if status, raw := node.call(t, http.MethodPost, mount+"/keys/"+name, settings); status != http.StatusOK && status != http.StatusNoContent {
			t.Fatalf("create = %d %s", status, raw)
		}
		node.must(t, http.StatusOK, http.MethodPost, mount+"/keys/"+name, settings) // create on an existing key
		// The policy refuses an exportable key or one of another type.
		node.must(t, http.StatusForbidden, http.MethodPost, mount+"/keys/"+TransitKeyName(tenant.NewID()), map[string]any{"type": "aes256-gcm96", "exportable": true})
		node.must(t, http.StatusForbidden, http.MethodPost, mount+"/keys/"+name+"/config", map[string]any{"exportable": true})
		aad := tenantKeyAAD(id)
		var wrapped struct {
			Data struct {
				Ciphertext string `json:"ciphertext"`
				Plaintext  string `json:"plaintext"`
			} `json:"data"`
		}
		if err := json.Unmarshal(node.must(t, http.StatusOK, http.MethodPost, mount+"/datakey/wrapped/"+name, map[string]any{"bits": 256, "associated_data": aad}), &wrapped); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(wrapped.Data.Ciphertext, "vault:v1:") || wrapped.Data.Plaintext != "" {
			t.Fatalf("datakey/wrapped = %+v", wrapped.Data)
		}
		node.must(t, http.StatusOK, http.MethodPost, mount+"/decrypt/"+name, map[string]any{"ciphertext": wrapped.Data.Ciphertext, "associated_data": aad})
		node.must(t, http.StatusBadRequest, http.MethodPost, mount+"/decrypt/"+name, map[string]any{"ciphertext": wrapped.Data.Ciphertext, "associated_data": tenantKeyAAD(tenant.NewID())})
		node.must(t, http.StatusBadRequest, http.MethodPost, mount+"/decrypt/"+name, map[string]any{"ciphertext": wrapped.Data.Ciphertext})
		liveBao{addr: addr, token: "s.not-a-token"}.must(t, http.StatusForbidden, http.MethodGet, mount+"/keys/"+name, nil)
		node.must(t, http.StatusBadRequest, http.MethodDelete, mount+"/keys/"+name, nil) // deletion_allowed is false
		node.must(t, http.StatusOK, http.MethodPost, mount+"/keys/"+name+"/config", map[string]any{"deletion_allowed": true})
		node.must(t, http.StatusNoContent, http.MethodDelete, mount+"/keys/"+name, nil)
		node.must(t, http.StatusNotFound, http.MethodGet, mount+"/keys/"+name, nil)
	})

	t.Run("CreateDataKeyDestroy", func(t *testing.T) {
		store := newMemStore()
		p := newProvider(store)
		ctx := t.Context()
		a, b := tenant.NewID(), tenant.NewID()
		for _, id := range []tenant.ID{a, b} {
			if err := p.Create(ctx, id); err != nil {
				t.Fatal(err)
			}
			if err := p.Create(ctx, id); err != nil {
				t.Fatalf("second Create = %v", err)
			}
			node.must(t, http.StatusOK, http.MethodGet, mount+"/keys/"+TransitKeyName(id), nil)
		}
		ka, err := p.DataKey(ctx, a)
		if err != nil {
			t.Fatal(err)
		}
		kb, err := p.DataKey(ctx, b)
		if err != nil {
			t.Fatal(err)
		}
		wantA, wantB := keyBytes(t, ka), keyBytes(t, kb)
		if ka.Version() != 1 || wantA == ([32]byte{}) || wantA == wantB {
			t.Fatal("tenant keys are not distinct non-zero version-1 keys")
		}
		// A second provider (another process) unwraps the same key.
		other := newProvider(store)
		if k, err := other.DataKey(ctx, a); err != nil || keyBytes(t, k) != wantA {
			t.Fatalf("second provider DataKey(A) = %v", err)
		}

		// A row holding B's wrapped key is corrupt.
		rowA, _ := store.row(a)
		rowB, _ := store.row(b)
		swapped := rowA
		swapped.Ciphertext = rowB.Ciphertext
		store.set(a, swapped)
		p.Forget(a)
		if _, err := p.DataKey(ctx, a); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("swapped wrapped key = %v, want ErrCorrupt", err)
		}
		store.set(a, rowA)

		if err := p.Destroy(ctx, a); err != nil {
			t.Fatal(err)
		}
		node.must(t, http.StatusNotFound, http.MethodGet, mount+"/keys/"+TransitKeyName(a), nil)
		if _, err := p.DataKey(ctx, a); !errors.Is(err, ErrDestroyed) {
			t.Fatalf("DataKey(A) after Destroy = %v, want ErrDestroyed", err)
		}
		if err := p.Destroy(ctx, a); err != nil {
			t.Fatalf("second Destroy = %v", err)
		}
		if err := p.Create(ctx, a); !errors.Is(err, ErrDestroyed) {
			t.Fatalf("Create after Destroy = %v, want ErrDestroyed", err)
		}
		// A restored backup row without destroyed_at still finds the key gone.
		store.set(a, rowA)
		other.Forget(a)
		if _, err := other.DataKey(ctx, a); !errors.Is(err, ErrDestroyed) {
			t.Fatalf("DataKey on a restored row = %v, want ErrDestroyed", err)
		}
		if k, err := p.DataKey(ctx, b); err != nil || keyBytes(t, k) != wantB {
			t.Fatalf("DataKey(B) after Destroy(A) = %v", err)
		}

		// A tenant with no row loses its Transit key by name.
		c := tenant.NewID()
		if err := p.transit.createKey(ctx, TransitKeyName(c)); err != nil {
			t.Fatal(err)
		}
		if err := p.Destroy(ctx, c); err != nil {
			t.Fatalf("Destroy without a row = %v", err)
		}
		node.must(t, http.StatusNotFound, http.MethodGet, mount+"/keys/"+TransitKeyName(c), nil)
		if _, err := p.DataKey(ctx, tenant.NewID()); !errors.Is(err, ErrNotProvisioned) {
			t.Fatalf("DataKey without a row = %v, want ErrNotProvisioned", err)
		}
	})

	// SEC-5 under the Node policy: a data key rotation (datakey/wrapped and
	// decrypt with the version-bound associated data), then, after the
	// operator rotates the Transit key, a rewrap of both data keys (encrypt),
	// after which min_decryption_version can be raised.
	t.Run("RotateAndRewrap", func(t *testing.T) {
		store := newRotatingStore()
		p := newProvider(store)
		ctx := t.Context()
		id := tenant.NewID()
		if err := p.Create(ctx, id); err != nil {
			t.Fatal(err)
		}
		before, err := p.DataKey(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		old := keyBytes(t, before)
		rotation, err := p.RotateTenantKey(ctx, id)
		if err != nil || !rotation.Started || rotation.Version != 2 {
			t.Fatalf("RotateTenantKey = %+v, %v", rotation, err)
		}
		key, err := newProvider(store).DataKey(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		previous, ok := key.Previous()
		if key.Version() != 2 || !ok || keyBytes(t, previous) != old || keyBytes(t, key) == old {
			t.Fatal("the rotated key is not a fresh v2 beside the replaced v1")
		}
		current := keyBytes(t, key)
		name := TransitKeyName(id)
		admin.must(t, http.StatusOK, http.MethodPost, mount+"/keys/"+name+"/rotate", nil)
		if rewrapped, err := p.RewrapTenantKey(ctx, id); err != nil || !rewrapped {
			t.Fatalf("RewrapTenantKey under the Node policy = %t, %v", rewrapped, err)
		}
		admin.must(t, http.StatusOK, http.MethodPost, mount+"/keys/"+name+"/config", map[string]any{"min_decryption_version": 2})
		loaded, err := newProvider(store).DataKey(ctx, id)
		if err != nil {
			t.Fatalf("DataKey after retiring Transit v1 = %v", err)
		}
		loadedPrevious, _ := loaded.Previous()
		if keyBytes(t, loaded) != current || keyBytes(t, loadedPrevious) != old {
			t.Fatal("a rewrapped data key opens to another key")
		}
		if retired, err := p.RetirePreviousKey(ctx, id, 2); err != nil || !retired {
			t.Fatalf("RetirePreviousKey = %t, %v", retired, err)
		}
	})
}
