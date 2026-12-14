package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The device decisions this package took over from Swift, read from the vectors that pinned the Swift side:
// a failed refresh's class (oauth-v1 token-errors-v1: appClass, else class), a token answer's scopes
// (oauth-v1 granted-scopes-v1: appAccepted, else accepted; readsIdentity and mailSend) and Graph's answers
// (graph-send-v1: app). The Swift readers of the same expectations stay until the Swift code goes (P4-g).

const microsoftVectorClientID = "00000000-0000-0000-0000-000000000001"

func scriptedClient(status *int, contentType, body string) *http.Client {
	return &http.Client{Transport: roundTripper(func(request *http.Request) (*http.Response, error) {
		if status == nil {
			return nil, errors.New("synthetic connection reset")
		}
		return &http.Response{StatusCode: *status, Header: http.Header{"Content-Type": {contentType}}, Body: io.NopCloser(strings.NewReader(body)), Request: request}, nil
	})}
}

func TestVectorAppRefreshClass(t *testing.T) {
	result := contracttest.Run(t, "oauth-v1", "token-errors-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Provider    string  `json:"provider"`
			Status      *int    `json:"status"`
			ContentType *string `json:"contentType"`
			Body        string  `json:"body"`
		}
		var want struct {
			Class    string `json:"class"`
			AppClass string `json:"appClass"`
		}
		c.DecodeInput(t, &in)
		c.DecodeExpect(t, &want)
		contentType := "application/json"
		if in.ContentType != nil {
			contentType = *in.ContentType
		}
		issuer := provider.OAuthProvider(in.Provider)
		clientID := "synthetic-client-id"
		if issuer == provider.OAuthMicrosoft {
			clientID = microsoftVectorClientID
		}
		_, f := provider.OAuthRefresh(context.Background(), scriptedClient(in.Status, contentType, in.Body), provider.OAuthRefreshRequest{
			Provider: issuer, RefreshToken: "synthetic-refresh-token", ClientID: clientID,
		})
		if f == nil {
			t.Fatalf("[%s] refresh succeeded", c.ID)
		}
		class := ClassifyRefreshFailure(issuer, f)
		got := string(class)
		if class.Transient() {
			got = "transient"
		}
		expected := want.Class
		if want.AppClass != "" {
			expected = want.AppClass
		}
		if got != expected {
			t.Fatalf("[%s] app class = %s (%+v), want %s", c.ID, got, f, expected)
		}
	})
	if result.Ran != 34 || result.Skipped != 0 {
		t.Fatalf("result = %+v, want 34 run", result)
	}
}

func TestVectorAppGrantedScopes(t *testing.T) {
	checkedCalendar := 0
	result := contracttest.Run(t, "oauth-v1", "granted-scopes-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Token string  `json:"token"`
			Scope *string `json:"scope"`
		}
		var want struct {
			Accepted      bool    `json:"accepted"`
			AppAccepted   *bool   `json:"appAccepted"`
			ReadsIdentity *bool   `json:"readsIdentity"`
			MailSend      *string `json:"mailSend"`
			Calendar      *string `json:"calendar"`
		}
		c.DecodeInput(t, &in)
		c.DecodeExpect(t, &want)
		fields := map[string]any{"access_token": "synthetic-access", "token_type": "Bearer", "expires_in": 3600}
		if in.Scope != nil {
			fields["scope"] = *in.Scope
		}
		body, _ := json.Marshal(fields)
		ok := 200
		request := provider.OAuthRefreshRequest{Provider: provider.OAuthGoogle, RefreshToken: "synthetic-refresh-token", ClientID: "synthetic-client-id"}
		switch in.Token {
		case "microsoft-exchange":
			request.Provider, request.Resource, request.ClientID = provider.OAuthMicrosoft, provider.MicrosoftExchange, microsoftVectorClientID
		case "microsoft-graph":
			request.Provider, request.Resource, request.ClientID = provider.OAuthMicrosoft, provider.MicrosoftGraph, microsoftVectorClientID
		}
		tokens, f := provider.OAuthRefresh(context.Background(), scriptedClient(&ok, "application/json", string(body)), request)
		if f != nil {
			t.Fatalf("[%s] refresh failed: %+v", c.ID, f)
		}
		check := CheckGrantedScopes(in.Token, tokens.Scopes)
		accepted := want.Accepted
		if want.AppAccepted != nil {
			accepted = *want.AppAccepted
		}
		if check.Accepted != accepted {
			t.Fatalf("[%s] accepted = %v, want %v", c.ID, check.Accepted, accepted)
		}
		if want.ReadsIdentity != nil && check.ReadsIdentity != *want.ReadsIdentity {
			t.Fatalf("[%s] readsIdentity = %v, want %v", c.ID, check.ReadsIdentity, *want.ReadsIdentity)
		}
		if want.MailSend != nil && string(check.MailSend) != *want.MailSend {
			t.Fatalf("[%s] mailSend = %s, want %s", c.ID, check.MailSend, *want.MailSend)
		}
		if want.Calendar != nil {
			calendar := "missing"
			if check.Calendar {
				calendar = "granted"
			}
			if calendar != *want.Calendar {
				t.Fatalf("[%s] calendar = %s, want %s", c.ID, calendar, *want.Calendar)
			}
			checkedCalendar++
		}
	})
	if result.Ran != 43 || result.Skipped != 0 || checkedCalendar != 10 {
		t.Fatalf("result = %+v, calendar checked %d; want 43 run, 10 calendar", result, checkedCalendar)
	}
}

func TestVectorAppGraphDecision(t *testing.T) {
	result := contracttest.Run(t, "graph-send-v1", "sendmail-v1.json", func(t *testing.T, c contracttest.Case) {
		var want struct {
			Result *struct {
				Status            int   `json:"status"`
				RequestWritten    bool  `json:"requestWritten"`
				RetryAfterSeconds int64 `json:"retryAfterSeconds"`
			} `json:"result"`
			Failure *struct {
				Kind           string `json:"kind"`
				RequestWritten bool   `json:"requestWritten"`
			} `json:"failure"`
			Node string `json:"node"`
			App  string `json:"app"`
		}
		c.DecodeExpect(t, &want)
		var got GraphDecision
		switch {
		case want.Result != nil:
			got = DecideGraphStatus(want.Result.Status)
		case want.Failure != nil:
			got = DecideGraphFailure(&failure.ProviderFailure{Kind: failure.Kind(want.Failure.Kind), RequestWritten: want.Failure.RequestWritten})
		default:
			t.Fatalf("[%s] neither result nor failure", c.ID)
		}
		if string(got) != want.App {
			t.Fatalf("[%s] app decision = %s, want %s", c.ID, got, want.App)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no graph-send-v1 case ran")
	}
}
