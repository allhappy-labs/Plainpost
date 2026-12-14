package tenantkeys

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys/openbaotest"
)

// writeTokenFile writes token to a 0600 file and returns its path.
func writeTokenFile(t *testing.T, path, token string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newFakeTransitClient(t *testing.T, fake *openbaotest.Transit) (*transitClient, string) {
	t.Helper()
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, fake.Token())
	c, err := newTransitClient(fake.URL(), "transit", tokenFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	return c, tokenFile
}

func testAAD(id tenant.ID) []byte {
	return []byte("Plainpost.TenantDataKey.v1|" + id.String())
}

func TestTransitRoundTrip(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	c, _ := newFakeTransitClient(t, fake)
	ctx := t.Context()
	id := tenant.NewID()
	name := TransitKeyName(id)

	if err := c.createKey(ctx, name); err != nil {
		t.Fatal(err)
	}
	if !fake.KeyExists(name) {
		t.Fatal("fake has no key after createKey")
	}
	exists, err := c.keyExists(ctx, name)
	if err != nil || !exists {
		t.Fatalf("keyExists = %v, %v; want true, nil", exists, err)
	}
	wrapped, err := c.wrappedDataKey(ctx, name, testAAD(id))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(wrapped, "vault:v1:") {
		t.Fatalf("wrapped key %q lacks the vault:v1: prefix", wrapped)
	}
	var first, second [32]byte
	if err := c.decrypt(ctx, name, wrapped, testAAD(id), &first); err != nil {
		t.Fatal(err)
	}
	if first == ([32]byte{}) {
		t.Fatal("decrypt returned a zero key")
	}
	second = [32]byte{1, 2, 3}
	if err := c.decrypt(ctx, name, wrapped, testAAD(id), &second); err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatal("two decrypts of the same wrapped key differ")
	}
	if fake.Calls("datakey") != 1 || fake.Calls("decrypt") != 2 {
		t.Fatalf("calls: datakey %d, decrypt %d; want 1, 2", fake.Calls("datakey"), fake.Calls("decrypt"))
	}
}

func TestTransitDecryptRejectsOtherAAD(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	c, _ := newFakeTransitClient(t, fake)
	ctx := t.Context()
	id, other := tenant.NewID(), tenant.NewID()
	name := TransitKeyName(id)
	if err := c.createKey(ctx, name); err != nil {
		t.Fatal(err)
	}
	wrapped, err := c.wrappedDataKey(ctx, name, testAAD(id))
	if err != nil {
		t.Fatal(err)
	}
	into := [32]byte{9, 9, 9}
	err = c.decrypt(ctx, name, wrapped, testAAD(other), &into)
	if err == nil {
		t.Fatal("decrypt with another tenant's aad succeeded")
	}
	if errors.Is(err, ErrUnavailable) {
		t.Fatalf("decrypt rejection is ErrUnavailable: %v", err)
	}
	if !errors.Is(err, errDecryptRejected) {
		t.Fatalf("decrypt rejection = %v; want errDecryptRejected", err)
	}
	if into != ([32]byte{}) {
		t.Fatal("a rejected decrypt left bytes in the buffer")
	}
	// A missing key is a rejection too, so the caller checks keyExists.
	err = c.decrypt(ctx, TransitKeyName(other), wrapped, testAAD(other), &into)
	if !errors.Is(err, errDecryptRejected) {
		t.Fatalf("decrypt under a missing key = %v; want errDecryptRejected", err)
	}
	if strings.Contains(err.Error(), other.String()) || strings.Contains(err.Error(), wrapped) {
		t.Fatalf("error %q names the tenant or the wrapped key", err)
	}
}

func TestTransitDownIsUnavailable(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	c, _ := newFakeTransitClient(t, fake)
	ctx := t.Context()
	id := tenant.NewID()
	name := TransitKeyName(id)
	if err := c.createKey(ctx, name); err != nil {
		t.Fatal(err)
	}
	wrapped, err := c.wrappedDataKey(ctx, name, testAAD(id))
	if err != nil {
		t.Fatal(err)
	}
	fake.SetDown(true)
	var into [32]byte
	_, existsErr := c.keyExists(ctx, name)
	_, wrapErr := c.wrappedDataKey(ctx, name, testAAD(id))
	for op, err := range map[string]error{
		"createKey":      c.createKey(ctx, name),
		"keyExists":      existsErr,
		"wrappedDataKey": wrapErr,
		"decrypt":        c.decrypt(ctx, name, wrapped, testAAD(id), &into),
		"destroyKey":     c.destroyKey(ctx, name),
	} {
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s while down = %v; want ErrUnavailable", op, err)
		}
		if err != nil && strings.Contains(err.Error(), id.String()) {
			t.Errorf("%s error %q names the tenant", op, err)
		}
	}
	if !fake.KeyExists(name) {
		t.Fatal("destroyKey while down removed the key")
	}
	fake.SetDown(false)
	if err := c.decrypt(ctx, name, wrapped, testAAD(id), &into); err != nil {
		t.Fatalf("decrypt after recovery: %v", err)
	}

	// A closed server is a transport error.
	closed := httptest.NewServer(http.NotFoundHandler())
	addr, _ := url.Parse(closed.URL)
	closed.Close()
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, fake.Token())
	dead, err := newTransitClient(addr, "transit", tokenFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	err = dead.decrypt(ctx, name, wrapped, testAAD(id), &into)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("decrypt against a closed server = %v; want ErrUnavailable", err)
	}
	if strings.Contains(err.Error(), id.String()) {
		t.Fatalf("transport error %q names the tenant", err)
	}
}

func TestTransitForbiddenIsUnavailable(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	const wrong = "s.wrong-token-value-1234"
	writeTokenFile(t, tokenFile, wrong)
	c, err := newTransitClient(fake.URL(), "transit", tokenFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	name := TransitKeyName(tenant.NewID())
	err = c.createKey(t.Context(), name)
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("createKey with a wrong token = %v; want ErrUnavailable", err)
	}
	if strings.Contains(err.Error(), wrong) || strings.Contains(err.Error(), fake.Token()) {
		t.Fatalf("error %q contains a token", err)
	}
	if !strings.Contains(err.Error(), "403") {
		t.Fatalf("error %q does not name the status", err)
	}
	if fake.KeyExists(name) {
		t.Fatal("forbidden createKey created the key")
	}
}

func TestTransitTokenFileReread(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, "s.stale")
	c, err := newTransitClient(fake.URL(), "transit", tokenFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	name := TransitKeyName(tenant.NewID())
	if err := c.createKey(t.Context(), name); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("createKey with the stale token = %v; want ErrUnavailable", err)
	}
	writeTokenFile(t, tokenFile, fake.Token())
	if err := c.createKey(t.Context(), name); err != nil {
		t.Fatalf("createKey after the token file was rewritten: %v", err)
	}
	if err := os.Remove(tokenFile); err != nil {
		t.Fatal(err)
	}
	if _, err := c.keyExists(t.Context(), name); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("keyExists with no token file = %v; want ErrUnavailable", err)
	}
}

func TestTransitDestroyIsIdempotent(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	c, _ := newFakeTransitClient(t, fake)
	ctx := t.Context()
	id := tenant.NewID()
	name := TransitKeyName(id)
	if err := c.createKey(ctx, name); err != nil {
		t.Fatal(err)
	}
	wrapped, err := c.wrappedDataKey(ctx, name, testAAD(id))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.destroyKey(ctx, name); err != nil {
		t.Fatalf("first destroyKey: %v", err)
	}
	// The retry meets OpenBao's 400 for a missing key on config, and reads
	// the key to confirm it is gone rather than sending DELETE again.
	reads, deletes := fake.Calls("read"), fake.Calls("delete")
	if err := c.destroyKey(ctx, name); err != nil {
		t.Fatalf("second destroyKey: %v", err)
	}
	if fake.Calls("read") != reads+1 || fake.Calls("delete") != deletes {
		t.Fatalf("second destroyKey: reads %d→%d, deletes %d→%d; want one read, no delete",
			reads, fake.Calls("read"), deletes, fake.Calls("delete"))
	}
	exists, err := c.keyExists(ctx, name)
	if err != nil || exists {
		t.Fatalf("keyExists after destroy = %v, %v; want false, nil", exists, err)
	}
	if fake.KeyExists(name) {
		t.Fatal("fake still has the key")
	}
	var into [32]byte
	if err := c.decrypt(ctx, name, wrapped, testAAD(id), &into); !errors.Is(err, errDecryptRejected) {
		t.Fatalf("decrypt after destroy = %v; want errDecryptRejected", err)
	}
}

// OpenBao may answer 400 rather than 404 for a key that is already gone. A
// destroy retry must still succeed once keyExists confirms the key is absent.
func TestTransitDestroyTreatsBadRequestForMissingKeyAsDone(t *testing.T) {
	var deletes int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodDelete:
			deletes++
			w.WriteHeader(http.StatusBadRequest)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":["no existing key named plainpost-tenant-x could be found"]}`))
		}
	}))
	t.Cleanup(srv.Close)
	addr, _ := url.Parse(srv.URL)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, "s.token")
	c, err := newTransitClient(addr, "transit", tokenFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.destroyKey(t.Context(), TransitKeyName(tenant.NewID())); err != nil {
		t.Fatalf("destroyKey of a missing key answered 400: %v", err)
	}
	if deletes != 0 {
		t.Fatalf("DELETE sent %d times after the key was confirmed gone", deletes)
	}
}

func TestTransitResponseCap(t *testing.T) {
	big := bytes.Repeat([]byte("a"), 65*1024)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		body, _ := json.Marshal(map[string]any{"data": map[string]any{"ciphertext": "vault:v1:" + string(big)}})
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	addr, _ := url.Parse(srv.URL)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, "s.token")
	c, err := newTransitClient(addr, "transit", tokenFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := c.wrappedDataKey(t.Context(), TransitKeyName(tenant.NewID()), []byte("aad"))
	if err == nil {
		t.Fatalf("a 65 KiB response was accepted (%d bytes)", len(wrapped))
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("oversized response = %v; want ErrUnavailable", err)
	}
}

func TestTransitCreateKeyIsIdempotent(t *testing.T) {
	fake := openbaotest.NewTransit(t)
	c, _ := newFakeTransitClient(t, fake)
	ctx := t.Context()
	id := tenant.NewID()
	name := TransitKeyName(id)
	if err := c.createKey(ctx, name); err != nil {
		t.Fatal(err)
	}
	wrapped, err := c.wrappedDataKey(ctx, name, testAAD(id))
	if err != nil {
		t.Fatal(err)
	}
	var before [32]byte
	if err := c.decrypt(ctx, name, wrapped, testAAD(id), &before); err != nil {
		t.Fatal(err)
	}
	if err := c.createKey(ctx, name); err != nil {
		t.Fatalf("second createKey: %v", err)
	}
	var after [32]byte
	if err := c.decrypt(ctx, name, wrapped, testAAD(id), &after); err != nil {
		t.Fatalf("decrypt after a second createKey: %v", err)
	}
	if before != after {
		t.Fatal("a second createKey replaced the key")
	}
}

func TestTransitRequestShape(t *testing.T) {
	type seen struct {
		method, path, token string
		body                map[string]any
	}
	var got []seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		got = append(got, seen{r.Method, r.URL.EscapedPath(), r.Header.Get("X-Vault-Token"), body})
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/datakey/"):
			_, _ = w.Write([]byte(`{"data":{"ciphertext":"vault:v1:abc"}}`))
		case r.Method == http.MethodPost && !strings.HasSuffix(r.URL.Path, "/config"):
			_, _ = w.Write([]byte(`{"data":{"type":"aes256-gcm96","exportable":false,"allow_plaintext_backup":false,"imported_key":false}}`))
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	t.Cleanup(srv.Close)
	addr, _ := url.Parse(srv.URL)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, "s.token")
	c, err := newTransitClient(addr, "kms", tokenFile, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := c.createKey(ctx, "plainpost-tenant-a/b"); err != nil {
		t.Fatal(err)
	}
	if _, err := c.wrappedDataKey(ctx, "plainpost-tenant-a", []byte{0, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if err := c.destroyKey(ctx, "plainpost-tenant-a"); err != nil {
		t.Fatal(err)
	}
	want := []struct{ method, path string }{
		{"POST", "/v1/kms/keys/plainpost-tenant-a%2Fb"},
		{"POST", "/v1/kms/datakey/wrapped/plainpost-tenant-a"},
		{"POST", "/v1/kms/keys/plainpost-tenant-a/config"},
		{"DELETE", "/v1/kms/keys/plainpost-tenant-a"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d requests, want %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i].method != w.method || got[i].path != w.path || got[i].token != "s.token" {
			t.Errorf("request %d = %s %s token %q; want %s %s token s.token", i, got[i].method, got[i].path, got[i].token, w.method, w.path)
		}
	}
	if b := got[0].body; b["type"] != "aes256-gcm96" || b["exportable"] != false || b["allow_plaintext_backup"] != false || len(b) != 3 {
		t.Errorf("createKey body = %v", b)
	}
	if b := got[1].body; b["bits"] != float64(256) || b["associated_data"] != "AAEC" || len(b) != 2 {
		t.Errorf("wrappedDataKey body = %v", b)
	}
	if b := got[2].body; b["deletion_allowed"] != true || len(b) != 1 {
		t.Errorf("config body = %v", b)
	}
}

func TestTransitDoesNotFollowRedirects(t *testing.T) {
	var leaked string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("X-Vault-Token")
	}))
	t.Cleanup(target.Close)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(srv.Close)
	addr, _ := url.Parse(srv.URL)
	tokenFile := filepath.Join(t.TempDir(), "token")
	writeTokenFile(t, tokenFile, "s.token")
	c, err := newTransitClient(addr, "transit", tokenFile, "", &http.Client{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.keyExists(t.Context(), "plainpost-tenant-a"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("redirect = %v; want ErrUnavailable", err)
	}
	if leaked != "" {
		t.Fatal("the token followed a redirect")
	}
}

func TestNewTransitClientValidates(t *testing.T) {
	addr, _ := url.Parse("https://bao.internal:8200")
	dir := t.TempDir()
	badCA := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(badCA, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		addr                 *url.URL
		mount, tokenFile, ca string
	}{
		"nil addr":   {nil, "transit", "/run/token", ""},
		"no mount":   {addr, "", "/run/token", ""},
		"no token":   {addr, "transit", "", ""},
		"missing CA": {addr, "transit", "/run/token", filepath.Join(dir, "missing.pem")},
		"CA not PEM": {addr, "transit", "/run/token", badCA},
	} {
		if _, err := newTransitClient(tc.addr, tc.mount, tc.tokenFile, tc.ca, nil); err == nil {
			t.Errorf("%s: newTransitClient accepted it", name)
		}
	}
}

// A key planted under the tenant's name before the Node created it is refused:
// Transit answers 200 to create for an existing key, whatever its settings.
func TestTransitCreateKeyRefusesPlantedKey(t *testing.T) {
	for name, settings := range map[string]string{
		"exportable":       `{"type":"aes256-gcm96","exportable":true,"allow_plaintext_backup":false}`,
		"plaintext backup": `{"type":"aes256-gcm96","exportable":true,"allow_plaintext_backup":true}`,
		"another key type": `{"type":"chacha20-poly1305","exportable":false,"allow_plaintext_backup":false}`,
	} {
		t.Run(name, func(t *testing.T) {
			fake := openbaotest.NewTransit(t)
			c, _ := newFakeTransitClient(t, fake)
			key := TransitKeyName(tenant.NewID())
			req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, fake.URL().String()+"/v1/transit/keys/"+key, strings.NewReader(settings))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("X-Vault-Token", fake.Token())
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("planting the key: status %d", resp.StatusCode)
			}
			err = c.createKey(t.Context(), key)
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("createKey over a planted key = %v; want ErrCorrupt", err)
			}
			if strings.Contains(err.Error(), key) {
				t.Fatalf("error %q names the key", err)
			}
		})
	}
}

func TestTransitCreateKeyChecksImportedAndMissingData(t *testing.T) {
	for name, tc := range map[string]struct {
		create, read string
		ok           bool
	}{
		"imported":                    {`{"data":{"type":"aes256-gcm96","exportable":false,"allow_plaintext_backup":false,"imported_key":true}}`, "", false},
		"no data, read is custodial":  {"", `{"data":{"type":"aes256-gcm96","exportable":false,"allow_plaintext_backup":false}}`, true},
		"no data, read is exportable": {"", `{"data":{"type":"aes256-gcm96","exportable":true,"allow_plaintext_backup":false}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body := tc.create
				if r.Method == http.MethodGet {
					body = tc.read
				}
				if body == "" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				_, _ = w.Write([]byte(body))
			}))
			t.Cleanup(srv.Close)
			addr, _ := url.Parse(srv.URL)
			tokenFile := filepath.Join(t.TempDir(), "token")
			writeTokenFile(t, tokenFile, "s.token")
			c, err := newTransitClient(addr, "transit", tokenFile, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			err = c.createKey(t.Context(), "plainpost-tenant-a")
			if tc.ok && err != nil {
				t.Fatalf("createKey = %v; want nil", err)
			}
			if !tc.ok && !errors.Is(err, ErrCorrupt) {
				t.Fatalf("createKey = %v; want ErrCorrupt", err)
			}
		})
	}
}

// A 404 from config or DELETE is tolerated as a missing key.
func TestTransitDestroyToleratesNotFound(t *testing.T) {
	for _, step := range []string{"config", "delete"} {
		t.Run(step, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				isConfig := strings.HasSuffix(r.URL.Path, "/config")
				if (step == "config" && isConfig) || (step == "delete" && r.Method == http.MethodDelete) {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_, _ = w.Write([]byte(`{"data":{}}`))
			}))
			t.Cleanup(srv.Close)
			addr, _ := url.Parse(srv.URL)
			tokenFile := filepath.Join(t.TempDir(), "token")
			writeTokenFile(t, tokenFile, "s.token")
			c, err := newTransitClient(addr, "transit", tokenFile, "", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.destroyKey(t.Context(), "plainpost-tenant-a"); err != nil {
				t.Fatalf("destroyKey with a 404 on %s: %v", step, err)
			}
		})
	}
}

// The default client never sends the token through an environment proxy.
func TestTransitIgnoresEnvironmentProxy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "http://proxy.invalid:3128")
	t.Setenv("HTTP_PROXY", "http://proxy.invalid:3128")
	addr, _ := url.Parse("https://bao.internal:8200")
	c, err := newTransitClient(addr, "transit", "/run/token", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := c.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("default transport is %T", c.http.Transport)
	}
	if transport.Proxy != nil {
		req, _ := http.NewRequest(http.MethodGet, "https://bao.internal:8200/v1/sys/health", nil)
		proxy, _ := transport.Proxy(req)
		t.Fatalf("default transport has a proxy func (resolves to %v)", proxy)
	}
}
