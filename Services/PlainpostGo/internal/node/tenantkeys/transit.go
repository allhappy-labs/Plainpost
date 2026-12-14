package tenantkeys

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	// transitTimeout bounds every Transit request.
	transitTimeout = 5 * time.Second
	// transitMaxResponse caps a Transit response body.
	transitMaxResponse = 64 << 10
)

// errDecryptRejected is a 400 or 404 from decrypt: the wrapped key does not
// open, or its Transit key is gone. The caller checks keyExists to tell which.
var errDecryptRejected = errors.New("tenantkeys: transit rejected the wrapped key")

// transitClient calls the OpenBao Transit HTTP API. It re-reads the token file
// on every request so an OpenBao Agent sink can rotate the token. Errors never
// carry the token, the key name (which holds the tenant ID), request URLs or
// response bodies.
type transitClient struct {
	base      *url.URL
	mount     string
	tokenFile string
	http      *http.Client
}

// newTransitClient builds a client for the Transit engine at mount. A nil
// client gets a default with the system roots, or caFile's PEM bundle when it
// is set. A supplied client is copied as is (caFile does not apply to it).
// Redirects are never followed, so the token cannot leave addr.
func newTransitClient(addr *url.URL, mount, tokenFile, caFile string, client *http.Client) (*transitClient, error) {
	if addr == nil || addr.Scheme == "" || addr.Host == "" {
		return nil, errors.New("tenantkeys: transit address is required")
	}
	if mount == "" || strings.Contains(mount, "/") {
		return nil, errors.New("tenantkeys: transit mount must be a single path segment")
	}
	if tokenFile == "" {
		return nil, errors.New("tenantkeys: transit token file is required")
	}
	var hc http.Client
	if client != nil {
		hc = *client
	} else {
		transport := http.DefaultTransport.(*http.Transport).Clone()
		// Never send the token through an environment proxy.
		transport.Proxy = nil
		transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		if caFile != "" {
			pem, err := os.ReadFile(caFile)
			if err != nil {
				return nil, fmt.Errorf("tenantkeys: read transit CA file: %w", err)
			}
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(pem) {
				return nil, errors.New("tenantkeys: transit CA file holds no PEM certificate")
			}
			transport.TLSClientConfig.RootCAs = pool
		}
		hc = http.Client{Transport: transport, Timeout: transitTimeout}
	}
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	base := *addr
	base.Path = strings.TrimRight(base.Path, "/")
	base.RawPath = ""
	base.RawQuery, base.Fragment = "", ""
	return &transitClient{base: &base, mount: mount, tokenFile: tokenFile, http: &hc}, nil
}

// transitKeySettings are the key fields createKey checks.
type transitKeySettings struct {
	Type                 string `json:"type"`
	Exportable           *bool  `json:"exportable"`
	AllowPlaintextBackup *bool  `json:"allow_plaintext_backup"`
	ImportedKey          *bool  `json:"imported_key"`
}

// custodial reports whether the key is an aes256-gcm96 key Transit generated
// and will never release: not exportable, no plaintext backup, not imported.
// A missing imported_key field counts as not imported.
func (k transitKeySettings) custodial() bool {
	return k.Type == "aes256-gcm96" &&
		k.Exportable != nil && !*k.Exportable &&
		k.AllowPlaintextBackup != nil && !*k.AllowPlaintextBackup &&
		(k.ImportedKey == nil || !*k.ImportedKey)
}

// createKey creates the named aes256-gcm96 key. Transit answers 200 for a key
// that already exists, whatever its settings, so the returned key is checked:
// a key planted under the name before the Node created it (exportable, with
// plaintext backup, imported or of another type) is ErrCorrupt. When the
// response carries no key data, the key is read back and checked instead.
func (c *transitClient) createKey(ctx context.Context, name string) error {
	path := "keys/" + url.PathEscape(name)
	body := map[string]any{"type": "aes256-gcm96", "exportable": false, "allow_plaintext_backup": false}
	var out struct {
		Data *transitKeySettings `json:"data"`
	}
	status, err := c.do(ctx, "create key", http.MethodPost, path, body, &out)
	if err != nil {
		return err
	}
	if !success(status) {
		return unavailableStatus("create key", status)
	}
	if out.Data == nil {
		status, err = c.do(ctx, "read key", http.MethodGet, path, nil, &out)
		if err != nil {
			return err
		}
		if status != http.StatusOK || out.Data == nil {
			return unavailableStatus("read key", status)
		}
	}
	if !out.Data.custodial() {
		return fmt.Errorf("tenantkeys: transit create key: existing key has unexpected settings: %w", ErrCorrupt)
	}
	return nil
}

// keyExists reads the named key: 200 is true, 404 false.
func (c *transitClient) keyExists(ctx context.Context, name string) (bool, error) {
	status, err := c.do(ctx, "read key", http.MethodGet, "keys/"+url.PathEscape(name), nil, nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusOK:
		return true, nil
	case status == http.StatusNotFound:
		return false, nil
	default:
		return false, unavailableStatus("read key", status)
	}
}

// wrappedDataKey asks Transit for a new 256-bit data key wrapped by the named
// key under aad. The Node never sees the plaintext key here.
func (c *transitClient) wrappedDataKey(ctx context.Context, name string, aad []byte) (string, error) {
	body := map[string]any{"bits": 256, "associated_data": aad}
	var out struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	status, err := c.do(ctx, "datakey", http.MethodPost, "datakey/wrapped/"+url.PathEscape(name), body, &out)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", unavailableStatus("datakey", status)
	}
	if !strings.HasPrefix(out.Data.Ciphertext, "vault:v") {
		return "", fmt.Errorf("tenantkeys: transit datakey: malformed response: %w", ErrUnavailable)
	}
	return out.Data.Ciphertext, nil
}

// encrypt wraps plaintext under the named key's latest version and aad (a
// rewrap: decrypt then encrypt, since the data key is bound to aad and Transit's
// rewrap takes none).
func (c *transitClient) encrypt(ctx context.Context, name string, plaintext *[32]byte, aad []byte) (string, error) {
	body := map[string]any{"plaintext": plaintext[:], "associated_data": aad}
	var out struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	status, err := c.do(ctx, "encrypt", http.MethodPost, "encrypt/"+url.PathEscape(name), body, &out)
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", unavailableStatus("encrypt", status)
	}
	if !strings.HasPrefix(out.Data.Ciphertext, "vault:v") {
		return "", fmt.Errorf("tenantkeys: transit encrypt: malformed response: %w", ErrUnavailable)
	}
	return out.Data.Ciphertext, nil
}

// latestVersion reads the named key's latest_version.
func (c *transitClient) latestVersion(ctx context.Context, name string) (int, error) {
	var out struct {
		Data struct {
			LatestVersion int `json:"latest_version"`
		} `json:"data"`
	}
	status, err := c.do(ctx, "read key", http.MethodGet, "keys/"+url.PathEscape(name), nil, &out)
	switch {
	case err != nil:
		return 0, err
	case status == http.StatusNotFound:
		return 0, ErrDestroyed
	case status != http.StatusOK:
		return 0, unavailableStatus("read key", status)
	case out.Data.LatestVersion < 1:
		return 0, fmt.Errorf("tenantkeys: transit read key: malformed response: %w", ErrUnavailable)
	}
	return out.Data.LatestVersion, nil
}

// decrypt unwraps ciphertext under the named key and aad into *into, which is
// wiped first and left wiped on any error. A 400 or 404 is errDecryptRejected.
func (c *transitClient) decrypt(ctx context.Context, name, ciphertext string, aad []byte, into *[32]byte) error {
	wipe32(into)
	body := map[string]any{"ciphertext": ciphertext, "associated_data": aad}
	var out struct {
		Data struct {
			Plaintext []byte `json:"plaintext"`
		} `json:"data"`
	}
	defer func() { clear(out.Data.Plaintext) }()
	status, err := c.do(ctx, "decrypt", http.MethodPost, "decrypt/"+url.PathEscape(name), body, &out)
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusBadRequest || status == http.StatusNotFound:
		return fmt.Errorf("%w (status %d)", errDecryptRejected, status)
	case status != http.StatusOK:
		return unavailableStatus("decrypt", status)
	case len(out.Data.Plaintext) != len(into):
		return fmt.Errorf("tenantkeys: transit decrypt: malformed response: %w", ErrUnavailable)
	}
	copy(into[:], out.Data.Plaintext)
	return nil
}

// destroyKey allows deletion of the named key and deletes it. A key that is
// already gone is success, so a retry after a partial destroy finishes.
// OpenBao 2.7.1 answers 400 to both config and DELETE for a missing key, so a
// 400 is success once keyExists confirms the key is absent. A 404 is accepted
// as well, as harmless tolerance for servers that answer it.
func (c *transitClient) destroyKey(ctx context.Context, name string) error {
	path := "keys/" + url.PathEscape(name)
	status, err := c.do(ctx, "configure key", http.MethodPost, path+"/config", map[string]any{"deletion_allowed": true}, nil)
	if err != nil {
		return err
	}
	if !success(status) {
		return c.goneOr(ctx, name, "configure key", status)
	}
	status, err = c.do(ctx, "delete key", http.MethodDelete, path, nil, nil)
	if err != nil {
		return err
	}
	if success(status) {
		return nil
	}
	return c.goneOr(ctx, name, "delete key", status)
}

// goneOr maps a failed destroy step: a 404, or a 400 for a key keyExists then
// finds absent, is success; anything else is ErrUnavailable with the status.
func (c *transitClient) goneOr(ctx context.Context, name, op string, status int) error {
	switch status {
	case http.StatusNotFound:
		return nil
	case http.StatusBadRequest:
		exists, err := c.keyExists(ctx, name)
		if err != nil {
			return err
		}
		if !exists {
			return nil
		}
	}
	return unavailableStatus(op, status)
}

// do sends one request to {mount}/{path} and returns the status. On a 200 with
// out set, the body is decoded into out. The body is read into one buffer of
// the cap's size and wiped, so a decoded plaintext key leaves no copy there.
// A transport error, an unreadable token file and an oversized or malformed
// body are ErrUnavailable.
func (c *transitClient) do(ctx context.Context, op, method, path string, body, out any) (int, error) {
	token, err := c.token()
	if err != nil {
		return 0, fmt.Errorf("tenantkeys: transit %s: %w: %w", op, ErrUnavailable, err)
	}
	var reqBody io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("tenantkeys: transit %s: encode request: %w", op, err)
		}
		reqBody = bytes.NewReader(encoded)
	}
	ctx, cancel := context.WithTimeout(ctx, transitTimeout)
	defer cancel()
	u := *c.base
	u.Path = c.base.Path + "/v1/" + c.mount + "/" + mustUnescape(path)
	u.RawPath = c.base.EscapedPath() + "/v1/" + c.mount + "/" + path
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reqBody)
	if err != nil {
		return 0, fmt.Errorf("tenantkeys: transit %s: build request: %w", op, ErrUnavailable)
	}
	req.Header.Set("X-Vault-Token", token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, fmt.Errorf("tenantkeys: transit %s: %w: %w", op, ErrUnavailable, transportCause(err))
	}
	defer resp.Body.Close()
	buf := make([]byte, transitMaxResponse+1)
	defer clear(buf)
	n, err := io.ReadFull(resp.Body, buf)
	switch {
	case n > transitMaxResponse:
		return 0, fmt.Errorf("tenantkeys: transit %s: response exceeds %d bytes: %w", op, transitMaxResponse, ErrUnavailable)
	case err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF):
		return 0, fmt.Errorf("tenantkeys: transit %s: read response: %w: %w", op, ErrUnavailable, transportCause(err))
	}
	if out != nil && resp.StatusCode == http.StatusOK {
		if err := json.Unmarshal(buf[:n], out); err != nil {
			return 0, fmt.Errorf("tenantkeys: transit %s: malformed response: %w", op, ErrUnavailable)
		}
	}
	return resp.StatusCode, nil
}

// token reads the token file. The error names neither the path's contents
// nor the token.
func (c *transitClient) token() (string, error) {
	raw, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return "", errors.New("token file is unreadable")
	}
	token := strings.TrimSpace(string(raw))
	clear(raw)
	if token == "" {
		return "", errors.New("token file is empty")
	}
	for i := 0; i < len(token); i++ {
		if token[i] < 0x21 || token[i] == 0x7f {
			return "", errors.New("token file holds a control or space character")
		}
	}
	return token, nil
}

// transportCause drops the *url.Error wrapper, whose text holds the request
// URL and therefore the key name.
func transportCause(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

func mustUnescape(path string) string {
	p, err := url.PathUnescape(path)
	if err != nil {
		return path
	}
	return p
}

func success(status int) bool { return status >= 200 && status < 300 }

func unavailableStatus(op string, status int) error {
	return fmt.Errorf("tenantkeys: transit %s: status %d: %w", op, status, ErrUnavailable)
}
