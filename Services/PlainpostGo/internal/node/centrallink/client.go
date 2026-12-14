package centrallink

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/linkwire"
)

const (
	maxCentralResponseBytes = 64 * 1024
	defaultCentralTimeout   = 15 * time.Second
)

var (
	// ErrRefused is Central definitely refusing the link (401/403): the link
	// was deleted at Central or its credential and key no longer match.
	ErrRefused = errors.New("Central refused the link")
	// ErrNotFound is a route Central doesn't have (404, 405, 410): an older
	// Central, or (for a delete) a link that is gone already.
	ErrNotFound = errors.New("Central has no such link route")
	// ErrClockSkew is a refusal while Central's clock (its Date header) and
	// the Node's are further apart than a link proof allows: the proof's
	// time, not the link, was refused. Retryable; it is logged.
	ErrClockSkew = errors.New("the Node's clock and Central's are too far apart for a link proof")
	// ErrRejected is any other 4xx: no verdict on the link or credential.
	ErrRejected = errors.New("Central rejected the request")
)

// clockSkewed reports whether Central's Date header is further from now
// than a link proof's window allows (less a margin for transit).
func clockSkewed(header http.Header, now time.Time) bool {
	date, err := http.ParseTime(header.Get("Date"))
	if err != nil {
		return false
	}
	skew := date.Sub(now)
	if skew < 0 {
		skew = -skew
	}
	return skew > linkwire.ProofClockSkew-30*time.Second
}

// Signer signs a transcript with the Node's signing key.
type Signer func([]byte) ([]byte, error)

// Client sends the Node's requests under its link.
type Client struct {
	http   *http.Client
	sign   Signer
	random io.Reader
	clock  func() time.Time
}

func NewClient(httpClient *http.Client, sign Signer, random io.Reader, clock func() time.Time) (*Client, error) {
	if sign == nil || random == nil {
		return nil, ErrInvalid
	}
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultCentralTimeout}
	}
	// A copy, so the caller's client is untouched: it never follows a
	// redirect. Followed, a 307 would replay the method, body and link proof
	// to any host, port or plain-HTTP URL Central's answer names.
	copy := *httpClient
	if copy.Timeout <= 0 {
		copy.Timeout = defaultCentralTimeout
	}
	copy.CheckRedirect = RefuseRedirects
	httpClient = &copy
	if clock == nil {
		clock = time.Now
	}
	return &Client{http: httpClient, sign: sign, random: random, clock: clock}, nil
}

// RefuseRedirects is the CheckRedirect of every client that speaks to
// Central: the redirect response itself is returned, never followed.
func RefuseRedirects(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// LinkHeaders are the Authorization and Plainpost-Link-Proof headers of one
// request under the link. credential nil is "PlainpostLink none".
func (client *Client) LinkHeaders(linkID [16]byte, credential *[32]byte, method, target string, body []byte) (http.Header, error) {
	var presented []byte
	if credential != nil {
		presented = credential[:]
	}
	proof, err := linkwire.SignRequestProof(client.random, linkID, method, target, body, presented, client.clock(), client.sign)
	if err != nil {
		return nil, ErrInvalid
	}
	encoded, err := proof.Encode()
	if err != nil {
		return nil, ErrInvalid
	}
	header := http.Header{}
	header.Set("Authorization", linkwire.EncodeAuthorization(credential))
	header.Set(linkwire.ProofHeader, encoded)
	return header, nil
}

// do sends one request under record's link and returns a 2xx body.
func (client *Client) do(ctx context.Context, record Record, noCredential bool, method, target string, body []byte) ([]byte, error) {
	credential := &record.Credential
	if noCredential {
		credential = nil
	}
	header, err := client.LinkHeaders(record.LinkID, credential, method, target, body)
	if err != nil {
		return nil, err
	}
	return client.send(ctx, record.Origin+target, method, header, body)
}

func (client *Client) send(ctx context.Context, url, method string, header http.Header, body []byte) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return nil, ErrInvalid
	}
	for name, values := range header {
		request.Header[name] = values
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := client.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxCentralResponseBytes+1))
	if err != nil || len(raw) > maxCentralResponseBytes {
		return nil, ErrUnavailable
	}
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		return raw, nil
	case response.StatusCode >= 300 && response.StatusCode < 400:
		// Central never redirects a link call; one is unavailable, not followed.
		return nil, ErrUnavailable
	case response.StatusCode == http.StatusNotFound || response.StatusCode == http.StatusGone || response.StatusCode == http.StatusMethodNotAllowed:
		return nil, ErrNotFound
	case (response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden) && clockSkewed(response.Header, client.clock()):
		return nil, ErrClockSkew
	case response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden:
		return nil, ErrRefused
	case response.StatusCode >= 500 || response.StatusCode == http.StatusTooManyRequests || response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusConflict:
		// Central's 409 is a proof nonce it saw already: a fresh proof goes.
		return nil, ErrUnavailable
	default:
		return nil, fmt.Errorf("%w: Central answered %d", ErrRejected, response.StatusCode)
	}
}

// Credential rotates the link credential; resume presents no credential.
func (client *Client) Credential(ctx context.Context, record Record, resume bool) (linkwire.SealedCredential, error) {
	body, err := linkwire.EncodeCredentialRequest()
	if err != nil {
		return linkwire.SealedCredential{}, err
	}
	raw, err := client.do(ctx, record, resume, http.MethodPost, "/v1/links/self/credential", body)
	if err != nil {
		return linkwire.SealedCredential{}, err
	}
	sealed, err := linkwire.DecodeCredentialResult(raw)
	if err != nil {
		return linkwire.SealedCredential{}, ErrUnavailable
	}
	return sealed, nil
}

// Recipients replaces Central's recipient list of the link.
func (client *Client) Recipients(ctx context.Context, record Record, list linkwire.RecipientList) ([]linkwire.RecipientRoute, error) {
	body, err := linkwire.EncodeRecipientList(list)
	if err != nil {
		return nil, err
	}
	raw, err := client.do(ctx, record, false, http.MethodPut, "/v1/links/self/recipients", body)
	if err != nil {
		return nil, err
	}
	routes, err := linkwire.DecodeRecipientsResult(raw)
	if err != nil {
		return nil, ErrUnavailable
	}
	return routes, nil
}

// Entitlements fetches the link's Central-signed entitlements document.
func (client *Client) Entitlements(ctx context.Context, record Record) (linkwire.CentralDocument, []byte, error) {
	raw, err := client.do(ctx, record, false, http.MethodGet, "/v1/links/self/entitlements", nil)
	if err != nil {
		return linkwire.CentralDocument{}, nil, err
	}
	document, err := linkwire.DecodeCentralDocument(raw, linkwire.EntitlementsKind)
	if err != nil {
		return linkwire.CentralDocument{}, nil, ErrUnavailable
	}
	return document, raw, nil
}

// Delete deletes the link at Central. ErrNotFound (404, 405, 410) is not a
// deleted link: Central answers a link it no longer has as refused (401), which
// deleteAtCentral settles through a resume, so a 404 here means the route is
// missing, a Central rolled back to before the link routes. Taking it for
// "deleted" recorded the link off on the Node while it stayed active at Central,
// with its push routes, counting toward the identity's link cap (NL-6). The
// caller keeps the link turning off and tries again.
func (client *Client) Delete(ctx context.Context, record Record) error {
	_, err := client.do(ctx, record, false, http.MethodDelete, "/v1/links/self", nil)
	return err
}
