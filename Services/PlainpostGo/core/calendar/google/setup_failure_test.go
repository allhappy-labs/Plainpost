package google

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
)

// A failed Google setup names its cause: the consent left a permission
// unticked, Google refused the code or the Node's client, or the Calendar API
// is off for the client's Cloud project.
func TestExchangeFailuresNameTheirCause(t *testing.T) {
	const scopes = `"scope":"https://www.googleapis.com/auth/calendar.calendarlist.readonly https://www.googleapis.com/auth/calendar.events"`
	for name, tc := range map[string]struct {
		token, list   string
		tokenStatus   int
		listStatus    int
		wantCode      string
		wantSentinel  error
		wantAPIStatus int
	}{
		"calendar permission left unticked": {token: `{"access_token":"a","expires_in":3600,"scope":"openid"}`, tokenStatus: 200, wantSentinel: ErrMissingConsent},
		"expired code":                      {token: `{"error":"invalid_grant"}`, tokenStatus: 400, wantCode: CodeAuthorizationRejected, wantAPIStatus: 400},
		"wrong client secret":               {token: `{"error":"invalid_client"}`, tokenStatus: 401, wantCode: CodeClientRejected, wantAPIStatus: 401},
		"calendar API disabled": {token: `{"access_token":"a","expires_in":3600,` + scopes + `}`, tokenStatus: 200,
			list: `{"error":{"code":403,"errors":[{"reason":"accessNotConfigured"}],"status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`, listStatus: 403,
			wantCode: CodeAPIDisabled, wantAPIStatus: 403},
	} {
		t.Run(name, func(t *testing.T) {
			h := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "oauth2.googleapis.com" {
					return response(tc.tokenStatus, tc.token), nil
				}
				return response(tc.listStatus, tc.list), nil
			})}
			cfg := OAuthConfig{ClientID: "calendar-client", ClientSecret: func() ([]byte, error) { return []byte("secret"), nil }}
			auth := Authorization{Code: "code", Verifier: strings.Repeat("v", 43), ClientID: cfg.ClientID, RedirectURI: "http://127.0.0.1:53682/oauth/calendar/google"}
			_, err := Exchange(context.Background(), cfg, auth, h)
			if tc.wantSentinel != nil {
				if !errors.Is(err, tc.wantSentinel) {
					t.Fatalf("err = %v, want %v", err, tc.wantSentinel)
				}
				return
			}
			var api *APIError
			if !errors.As(err, &api) || api.Code != tc.wantCode || api.Status != tc.wantAPIStatus {
				t.Fatalf("err = %#v, want %s (HTTP %d)", err, tc.wantCode, tc.wantAPIStatus)
			}
			var uncertain *ExchangeUncertainError
			if errors.As(err, &uncertain) {
				t.Fatal("a definitive answer reported as uncertain")
			}
		})
	}
}
