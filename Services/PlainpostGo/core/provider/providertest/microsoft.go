package providertest

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// Microsoft scopes as the token endpoint grants them.
const (
	MicrosoftIMAPScope = "https://outlook.office.com/IMAP.AccessAsUser.All"
	// MicrosoftUserID is the Graph user ID /me names: the credential's subject.
	MicrosoftUserID        = "00000000-0000-0000-0000-0000000000aa"
	MicrosoftSMTPScope     = "https://outlook.office.com/SMTP.Send"
	MicrosoftUserReadScope = "https://graph.microsoft.com/User.Read"
	MicrosoftMailSendScope = "https://graph.microsoft.com/Mail.Send"
)

// MicrosoftOptions configure a Microsoft fake: Entra's token endpoint and
// Microsoft Graph (/v1.0/me and /v1.0/me/sendMail).
type MicrosoftOptions struct {
	// ExchangeToken is the access token every Exchange token call answers: the
	// IMAP/SMTP Server's Password.
	ExchangeToken string
	// GraphToken is the Graph access token Graph token calls answer and Graph
	// accepts. Empty is "synthetic-graph-access".
	GraphToken string
	// Mail and UserPrincipalName are /me's answer.
	Mail, UserPrincipalName string
	// NoMailSend leaves Mail.Send out of the Graph grant (an older consent, or a
	// tenant that blocks it).
	NoMailSend bool
	// GraphTokenRefused makes every Graph token call answer invalid_grant.
	GraphTokenRefused bool
	// RotateRefresh makes every token call answer a new refresh token.
	RotateRefresh bool
}

// GraphSend is one message Graph sendMail took: the decoded MIME.
type GraphSend struct {
	MIME []byte
}

// Microsoft is a running Microsoft fake. Tokens never reach its records.
type Microsoft struct {
	server   *httptest.Server
	mu       sync.Mutex
	options  MicrosoftOptions
	sends    []GraphSend
	forms    []url.Values
	statuses []int
	rotation int
	// retryAfter is the Retry-After header of a 429 send answer ("" for none).
	retryAfter string
}

// StartMicrosoft starts the fake and points the provider's Microsoft token
// endpoint and Graph at it until the test ends.
func StartMicrosoft(t testing.TB, options MicrosoftOptions) *Microsoft {
	t.Helper()
	if options.GraphToken == "" {
		options.GraphToken = "synthetic-graph-access"
	}
	fake := &Microsoft{options: options}
	fake.server = httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(fake.server.Close)
	t.Cleanup(provider.WithMicrosoftTokenEndpointForTest(fake.server.URL + "/token"))
	t.Cleanup(provider.WithMicrosoftGraphEndpointForTest(fake.server.URL))
	return fake
}

// SendDropsConnection, as a send status, reads the whole request and closes the
// connection without an answer.
const SendDropsConnection = -1

// SetSendStatuses makes the next sendMail calls answer these statuses in turn;
// after them, 202.
func (m *Microsoft) SetSendStatuses(statuses ...int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses = append([]int(nil), statuses...)
}

// SetSendRetryAfter makes a 429 send answer carry this Retry-After header.
func (m *Microsoft) SetSendRetryAfter(value string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.retryAfter = value
}

// SetGraphToken changes the Graph token later token calls answer and Graph
// accepts.
func (m *Microsoft) SetGraphToken(token string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.options.GraphToken = token
}

// Sends is every message Graph sendMail took.
func (m *Microsoft) Sends() []GraphSend {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]GraphSend(nil), m.sends...)
}

// TokenScopes is the scope of every token call, in order.
func (m *Microsoft) TokenScopes() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	scopes := make([]string, 0, len(m.forms))
	for _, form := range m.forms {
		scopes = append(scopes, form.Get("scope"))
	}
	return scopes
}

// RefreshTokens is the refresh token every token call presented, in order.
func (m *Microsoft) RefreshTokens() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	tokens := make([]string, 0, len(m.forms))
	for _, form := range m.forms {
		tokens = append(tokens, form.Get("refresh_token"))
	}
	return tokens
}

func (m *Microsoft) serve(writer http.ResponseWriter, request *http.Request) {
	switch request.URL.Path {
	case "/token":
		m.token(writer, request)
	case "/v1.0/me":
		m.me(writer, request)
	case "/v1.0/me/sendMail":
		m.sendMail(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func (m *Microsoft) token(writer http.ResponseWriter, request *http.Request) {
	if request.ParseForm() != nil {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.forms = append(m.forms, request.PostForm)
	refresh := ""
	if m.options.RotateRefresh || request.PostForm.Get("grant_type") == "authorization_code" {
		m.rotation++
		refresh = fmt.Sprintf("synthetic-rotated-refresh-%d", m.rotation)
	}
	writer.Header().Set("Content-Type", "application/json")
	if strings.Contains(request.PostForm.Get("scope"), "graph.microsoft.com") {
		if m.options.GraphTokenRefused {
			writer.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(writer, `{"error":"invalid_grant"}`)
			return
		}
		scope := MicrosoftUserReadScope
		if !m.options.NoMailSend {
			scope += " " + MicrosoftMailSendScope
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"access_token": m.options.GraphToken, "refresh_token": refresh, "token_type": "Bearer", "expires_in": 3600, "scope": scope})
		return
	}
	_ = json.NewEncoder(writer).Encode(map[string]any{"access_token": m.options.ExchangeToken, "refresh_token": refresh, "token_type": "Bearer", "expires_in": 3600, "scope": MicrosoftIMAPScope + " " + MicrosoftSMTPScope})
}

func (m *Microsoft) authorized(request *http.Request) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return request.Header.Get("Authorization") == "Bearer "+m.options.GraphToken
}

func (m *Microsoft) me(writer http.ResponseWriter, request *http.Request) {
	if !m.authorized(request) {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	writer.Header().Set("Content-Type", "application/json")
	answer := map[string]any{"id": MicrosoftUserID, "mail": nil, "userPrincipalName": nil}
	if m.options.Mail != "" {
		answer["mail"] = m.options.Mail
	}
	if m.options.UserPrincipalName != "" {
		answer["userPrincipalName"] = m.options.UserPrincipalName
	}
	_ = json.NewEncoder(writer).Encode(answer)
}

func (m *Microsoft) sendMail(writer http.ResponseWriter, request *http.Request) {
	if !m.authorized(request) {
		writer.WriteHeader(http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(request.Body)
	if err != nil || request.Method != http.MethodPost || request.Header.Get("Content-Type") != "text/plain" {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	status := http.StatusAccepted
	if len(m.statuses) > 0 {
		status, m.statuses = m.statuses[0], m.statuses[1:]
	}
	if status == SendDropsConnection {
		if hijacker, ok := writer.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
		return
	}
	if status == http.StatusAccepted {
		decoded, err := base64.StdEncoding.DecodeString(string(body))
		if err != nil {
			writer.WriteHeader(http.StatusBadRequest)
			return
		}
		m.sends = append(m.sends, GraphSend{MIME: decoded})
	}
	if status == http.StatusTooManyRequests && m.retryAfter != "" {
		writer.Header().Set("Retry-After", m.retryAfter)
	}
	writer.WriteHeader(status)
}
