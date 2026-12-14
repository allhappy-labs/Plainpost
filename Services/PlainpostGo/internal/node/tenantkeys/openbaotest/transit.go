// Package openbaotest is an httptest fake of the OpenBao Transit endpoints the
// Node uses: create, read, configure, rotate and delete a key, datakey/wrapped,
// encrypt and decrypt. Each key version wraps with AES-256-GCM under its own
// random secret (ciphertexts "vault:v<n>:"), honours min_decryption_version, and
// checks associated_data, like an aes256-gcm96 Transit key. It serves only the
// "transit" mount and accepts only Token(). Status codes and messages follow
// OpenBao 2.7.1: create on an existing key answers 200 with the key's data and
// ignores the body; config and DELETE on a missing key answer 400; read on a
// missing key answers 404; decrypt and datakey under a missing key answer 400.
// It does not enforce the ACL policy, so it accepts any key settings.
package openbaotest

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Transit is a fake OpenBao Transit server.
type Transit struct {
	srv   *httptest.Server
	token string

	mu    sync.Mutex
	down  bool
	keys  map[string]*fakeKey
	calls map[string]int
}

type fakeKey struct {
	// versions holds each key version's AEAD, version n at index n-1.
	versions             []cipher.AEAD
	minDecryption        int
	keyType              string
	exportable           bool
	allowPlaintextBackup bool
	deletionAllowed      bool
}

// info is the key's data in a create, read or config response.
func (k *fakeKey) info(name string) map[string]any {
	return map[string]any{
		"name": name, "type": k.keyType, "exportable": k.exportable,
		"allow_plaintext_backup": k.allowPlaintextBackup, "deletion_allowed": k.deletionAllowed,
		"imported_key": false, "latest_version": len(k.versions), "min_decryption_version": k.minDecryption,
		"supports_encryption": true, "supports_decryption": true, "supports_derivation": true,
	}
}

// NewTransit starts a fake Transit server, closed when the test ends.
func NewTransit(t testing.TB) *Transit {
	t.Helper()
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		t.Fatal(err)
	}
	f := &Transit{token: "s." + hex.EncodeToString(token[:]), keys: map[string]*fakeKey{}, calls: map[string]int{}}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// URL is the server origin, as PLAINPOST_NODE_OPENBAO_ADDR would name it.
func (f *Transit) URL() *url.URL {
	u, err := url.Parse(f.srv.URL)
	if err != nil {
		panic(err)
	}
	return u
}

// Token is the only X-Vault-Token the server accepts.
func (f *Transit) Token() string { return f.token }

// SetDown makes every request answer 503 {"errors":["Vault is sealed"]}.
func (f *Transit) SetDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// KeyExists reports whether the named Transit key exists.
func (f *Transit) KeyExists(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.keys[name]
	return ok
}

// Calls counts the requests routed to endpoint, including those refused while
// down or for a wrong token. Endpoints: "create" (POST keys), "read" (GET
// keys), "delete" (DELETE keys), "config", "datakey" and "decrypt".
func (f *Transit) Calls(endpoint string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[endpoint]
}

func (f *Transit) serve(w http.ResponseWriter, r *http.Request) {
	endpoint, name := route(r)
	if endpoint == "" {
		writeErrors(w, http.StatusNotFound)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls[endpoint]++
	if f.down {
		writeErrors(w, http.StatusServiceUnavailable, "Vault is sealed")
		return
	}
	if r.Header.Get("X-Vault-Token") != f.token {
		writeErrors(w, http.StatusForbidden, "permission denied")
		return
	}
	key := f.keys[name]
	switch endpoint {
	case "create":
		// Like OpenBao, an existing key answers 200 with its data and the
		// body's settings are ignored.
		if key == nil {
			var body struct {
				Type                 string `json:"type"`
				Exportable           bool   `json:"exportable"`
				AllowPlaintextBackup bool   `json:"allow_plaintext_backup"`
			}
			if !decode(r, &body) {
				writeErrors(w, http.StatusBadRequest, "invalid request")
				return
			}
			if body.Type == "" {
				body.Type = "aes256-gcm96"
			}
			aead, err := newAEAD()
			if err != nil {
				writeErrors(w, http.StatusInternalServerError, err.Error())
				return
			}
			key = &fakeKey{versions: []cipher.AEAD{aead}, minDecryption: 1, keyType: body.Type, exportable: body.Exportable, allowPlaintextBackup: body.AllowPlaintextBackup}
			f.keys[name] = key
		}
		writeJSON(w, key.info(name))
	case "read":
		if key == nil {
			writeErrors(w, http.StatusNotFound)
			return
		}
		writeJSON(w, key.info(name))
	case "config":
		var body struct {
			DeletionAllowed      *bool `json:"deletion_allowed"`
			Exportable           *bool `json:"exportable"`
			MinDecryptionVersion *int  `json:"min_decryption_version"`
		}
		if !decode(r, &body) {
			writeErrors(w, http.StatusBadRequest, "invalid request")
			return
		}
		if key == nil {
			writeErrors(w, http.StatusBadRequest, "no existing key named "+name+" could be found")
			return
		}
		if body.DeletionAllowed != nil {
			key.deletionAllowed = *body.DeletionAllowed
		}
		if body.Exportable != nil && *body.Exportable {
			key.exportable = true
		}
		if body.MinDecryptionVersion != nil {
			if *body.MinDecryptionVersion < 1 || *body.MinDecryptionVersion > len(key.versions) {
				writeErrors(w, http.StatusBadRequest, "invalid min_decryption_version")
				return
			}
			key.minDecryption = *body.MinDecryptionVersion
		}
		writeJSON(w, key.info(name))
	case "rotate":
		if key == nil {
			writeErrors(w, http.StatusBadRequest, "encryption key not found")
			return
		}
		aead, err := newAEAD()
		if err != nil {
			writeErrors(w, http.StatusInternalServerError, err.Error())
			return
		}
		key.versions = append(key.versions, aead)
		writeJSON(w, key.info(name))
	case "encrypt":
		var body struct {
			Plaintext      []byte `json:"plaintext"`
			AssociatedData []byte `json:"associated_data"`
		}
		if !decode(r, &body) {
			writeErrors(w, http.StatusBadRequest, "invalid request")
			return
		}
		defer clear(body.Plaintext)
		if key == nil {
			writeErrors(w, http.StatusBadRequest, "encryption key not found")
			return
		}
		ciphertext, err := key.seal(body.Plaintext, body.AssociatedData)
		if err != nil {
			writeErrors(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ciphertext": ciphertext, "key_version": len(key.versions)})
	case "delete":
		if key == nil {
			writeErrors(w, http.StatusBadRequest, "error deleting policy "+name+": could not delete key; not found")
			return
		}
		if !key.deletionAllowed {
			writeErrors(w, http.StatusBadRequest, "deletion is not allowed for this key")
			return
		}
		delete(f.keys, name)
		w.WriteHeader(http.StatusNoContent)
	case "datakey":
		var body struct {
			Bits           int    `json:"bits"`
			AssociatedData []byte `json:"associated_data"`
		}
		if !decode(r, &body) || body.Bits != 256 {
			writeErrors(w, http.StatusBadRequest, "invalid request")
			return
		}
		if key == nil {
			writeErrors(w, http.StatusBadRequest, "encryption key not found")
			return
		}
		plaintext := make([]byte, 32)
		if _, err := rand.Read(plaintext); err != nil {
			writeErrors(w, http.StatusInternalServerError, err.Error())
			return
		}
		ciphertext, err := key.seal(plaintext, body.AssociatedData)
		clear(plaintext)
		if err != nil {
			writeErrors(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, map[string]any{"ciphertext": ciphertext, "key_version": len(key.versions)})
	case "decrypt":
		var body struct {
			Ciphertext     string `json:"ciphertext"`
			AssociatedData []byte `json:"associated_data"`
		}
		if !decode(r, &body) {
			writeErrors(w, http.StatusBadRequest, "invalid request")
			return
		}
		if key == nil {
			writeErrors(w, http.StatusBadRequest, "encryption key not found")
			return
		}
		version, raw, ok := parseCiphertext(body.Ciphertext)
		sealed, err := base64.StdEncoding.DecodeString(raw)
		if !ok || err != nil || version > len(key.versions) {
			writeErrors(w, http.StatusBadRequest, "invalid ciphertext")
			return
		}
		if version < key.minDecryption {
			writeErrors(w, http.StatusBadRequest, "ciphertext or signature version is disallowed by policy (too old)")
			return
		}
		aead := key.versions[version-1]
		n := aead.NonceSize()
		if len(sealed) < n {
			writeErrors(w, http.StatusBadRequest, "invalid ciphertext")
			return
		}
		plaintext, err := aead.Open(nil, sealed[:n], sealed[n:], body.AssociatedData)
		if err != nil {
			writeErrors(w, http.StatusBadRequest, "cipher: message authentication failed")
			return
		}
		writeJSON(w, map[string]any{"plaintext": base64.StdEncoding.EncodeToString(plaintext)})
		clear(plaintext)
	}
}

// route maps a request to an endpoint and key name; "" means not served.
func route(r *http.Request) (endpoint, name string) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/v1/transit/")
	if !ok {
		return "", ""
	}
	parts := strings.Split(rest, "/")
	switch {
	case len(parts) == 2 && parts[0] == "keys":
		switch r.Method {
		case http.MethodPost:
			return "create", parts[1]
		case http.MethodGet:
			return "read", parts[1]
		case http.MethodDelete:
			return "delete", parts[1]
		}
	case len(parts) == 3 && parts[0] == "keys" && parts[2] == "config" && r.Method == http.MethodPost:
		return "config", parts[1]
	case len(parts) == 3 && parts[0] == "keys" && parts[2] == "rotate" && r.Method == http.MethodPost:
		return "rotate", parts[1]
	case len(parts) == 2 && parts[0] == "encrypt" && r.Method == http.MethodPost:
		return "encrypt", parts[1]
	case len(parts) == 3 && parts[0] == "datakey" && parts[1] == "wrapped" && r.Method == http.MethodPost:
		return "datakey", parts[2]
	case len(parts) == 2 && parts[0] == "decrypt" && r.Method == http.MethodPost:
		return "decrypt", parts[1]
	}
	return "", ""
}

// seal wraps plaintext under the key's latest version.
func (k *fakeKey) seal(plaintext, aad []byte) (string, error) {
	aead := k.versions[len(k.versions)-1]
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, plaintext, aad)
	return "vault:v" + strconv.Itoa(len(k.versions)) + ":" + base64.StdEncoding.EncodeToString(sealed), nil
}

// parseCiphertext splits "vault:v<n>:<base64>".
func parseCiphertext(value string) (version int, raw string, ok bool) {
	rest, ok := strings.CutPrefix(value, "vault:v")
	if !ok {
		return 0, "", false
	}
	digits, raw, ok := strings.Cut(rest, ":")
	version, err := strconv.Atoi(digits)
	if !ok || err != nil || version < 1 {
		return 0, "", false
	}
	return version, raw, true
}

// CreateKey creates the named aes256-gcm96 key, as POST keys/<name> does; an
// existing key is kept.
func (f *Transit) CreateKey(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.keys[name] != nil {
		return
	}
	aead, err := newAEAD()
	if err != nil {
		panic(err)
	}
	f.keys[name] = &fakeKey{versions: []cipher.AEAD{aead}, minDecryption: 1, keyType: "aes256-gcm96"}
}

// Rotate adds a key version to the named key, as POST keys/<name>/rotate does.
func (f *Transit) Rotate(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key := f.keys[name]; key != nil {
		aead, err := newAEAD()
		if err != nil {
			panic(err)
		}
		key.versions = append(key.versions, aead)
	}
}

// SetMinDecryptionVersion sets the named key's min_decryption_version.
func (f *Transit) SetMinDecryptionVersion(name string, version int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if key := f.keys[name]; key != nil {
		key.minDecryption = version
	}
}

func newAEAD() (cipher.AEAD, error) {
	secret := make([]byte, 32)
	defer clear(secret)
	if _, err := rand.Read(secret); err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func decode(r *http.Request, into any) bool {
	return json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<16)).Decode(into) == nil
}

func writeJSON(w http.ResponseWriter, data map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func writeErrors(w http.ResponseWriter, status int, errs ...string) {
	if errs == nil {
		errs = []string{}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": errs})
}
