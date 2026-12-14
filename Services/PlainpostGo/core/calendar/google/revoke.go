package google

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// revokeEndpoint is Google's OAuth token revocation endpoint.
const revokeEndpoint = "https://oauth2.googleapis.com/revoke"

// maxRevokeBody bounds the revocation response read.
const maxRevokeBody = 4 << 10

// ErrRevokeRefused reports a revocation Google refused for good (a 4xx
// other than invalid_token): retrying the same token cannot succeed.
var ErrRevokeRefused = errors.New("google: token revocation refused")

// errRevokeUnavailable is every retryable revocation failure (transport,
// 5xx, 429). It carries no token, URL or response body.
var errRevokeUnavailable = errors.New("google: token revocation unavailable")

// Revoke revokes refreshToken at Google (POST https://oauth2.googleapis.com/revoke,
// form token=…), which also revokes the grant's access tokens. A 200, and a
// 400 invalid_token (already revoked or expired), both count as revoked:
// nil. Any other 4xx is ErrRevokeRefused; a transport failure, a 429 or a 5xx
// is retryable. Errors never carry the token. client nil uses a 30 s client;
// redirects are never followed.
func Revoke(ctx context.Context, client *http.Client, refreshToken []byte) error {
	if len(refreshToken) == 0 {
		return errors.New("google: token revocation needs a token")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	safe := *client
	safe.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	form := url.Values{"token": {string(refreshToken)}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, revokeEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return errRevokeUnavailable
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response, err := safe.Do(request)
	if err != nil {
		return errRevokeUnavailable
	}
	defer response.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(response.Body, maxRevokeBody))
	switch {
	case response.StatusCode == http.StatusOK:
		return nil
	case response.StatusCode == http.StatusBadRequest:
		var problem struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &problem) == nil && problem.Error == "invalid_token" {
			return nil
		}
		return ErrRevokeRefused
	case response.StatusCode == http.StatusTooManyRequests || response.StatusCode >= 500:
		return errRevokeUnavailable
	case response.StatusCode >= 400 && response.StatusCode < 500:
		return ErrRevokeRefused
	default:
		return errRevokeUnavailable
	}
}
