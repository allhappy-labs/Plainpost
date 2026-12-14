package provider

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
)

const microsoftGraphRotatedBody = `{"access_token":"synthetic-graph-access","refresh_token":"synthetic-graph-refresh","token_type":"Bearer","expires_in":3600,"scope":"https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send"}`

// The Graph token call names only the Graph scopes; a rotated refresh token is
// persisted over the credential it started from, Exchange token kept.
func TestMicrosoftGraphRefreshPersistsTheRotatedToken(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	store := &recordingSecretStore{value: stored}
	var scope string
	client := &http.Client{Transport: roundTripperFunc(func(request *http.Request) (*http.Response, error) {
		_ = request.ParseForm()
		scope = request.PostForm.Get("scope")
		return microsoftTokenResponse(http.StatusOK, microsoftGraphRotatedBody), nil
	})}
	graph, rotated, err := refreshMicrosoftGraph(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	if err != nil || !graph.mailSend || !graph.userRead || graph.accessToken != "synthetic-graph-access" {
		t.Fatalf("graph = %v (mailSend %v), %v", graph, graph.mailSend, err)
	}
	if scope != "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send" {
		t.Fatalf("scope = %q", scope)
	}
	if rotated.RefreshToken != "synthetic-graph-refresh" || rotated.AccessToken != current.AccessToken {
		t.Fatalf("rotated = %+v", rotated)
	}
	persisted, err := parseMicrosoftCredential(store.putValue, time.Now())
	if err != nil || persisted.RefreshToken != "synthetic-graph-refresh" || persisted.AccessToken != current.AccessToken {
		t.Fatalf("persisted = %+v, %v", persisted, err)
	}
}

// A sign-in elsewhere replaced the credential between read and write: the
// rotation is not written over it, and nothing of the answer is used.
func TestMicrosoftGraphRefreshNeverOverwritesAReplacement(t *testing.T) {
	current, stored := microsoftTestCredential(t)
	fresh, err := marshalMicrosoftCredential(withMicrosoftTestIdentity(oauthCredential{AccessToken: "fresh-access", RefreshToken: "fresh-refresh", ExpiresAt: current.ExpiresAt}))
	if err != nil {
		t.Fatal(err)
	}
	store := &casSecretStore{value: stored, revision: 1, afterRead: func(s *casSecretStore) { s.value, s.revision = fresh, s.revision+1 }}
	client := &http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) {
		return microsoftTokenResponse(http.StatusOK, microsoftGraphRotatedBody), nil
	})}
	graph, rotated, err := refreshMicrosoftGraph(context.Background(), host.SecretRef{}, store, current, MicrosoftOAuthRuntimeConfig{ClientID: microsoftInternalTestClient}, client, time.Now)
	assertRetry(t, err, TagUnavailable, RetrySafe)
	if graph.accessToken != "" || rotated.RefreshToken != current.RefreshToken || string(store.value) != string(fresh) {
		t.Fatal("a Graph refresh overwrote a replacement or used its answer")
	}
}

// A Graph grant names its scopes exactly; one naming another resource's scope by
// its resource URI is no Graph token. Unprefixed IMAP and SMTP permissions are Graph
// permissions (Protocol/oauth-v1, microsoft-graph-unprefixed-mailbox-permissions).
func TestMicrosoftGraphTokenScopes(t *testing.T) {
	expires := time.Now().Add(time.Hour)
	for scope, want := range map[string][2]bool{
		"": {true, true}, "https://graph.microsoft.com/User.Read": {true, false},
		"https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send openid": {true, true},
		"https://graph.microsoft.com/Mail.Send.Shared":                                       {false, false},
		"User.Read Mail.Send": {true, true},
		"https://graph.microsoft.com/user.read https://graph.microsoft.com/mail.send": {true, true},
		"smtp.send": {false, false}, "User.Read IMAP.AccessAsUser.All SMTP.Send Mail.Send": {true, true},
	} {
		graph, err := verifiedMicrosoftGraphToken(googleToken{accessToken: "a", tokenType: "Bearer", expiresAt: expires, scope: scope}, time.Now)
		if err != nil || graph.userRead != want[0] || graph.mailSend != want[1] {
			t.Fatalf("scope %q = %v %v, %v", scope, graph.userRead, graph.mailSend, err)
		}
	}
	if graph, _ := verifiedMicrosoftGraphToken(googleToken{accessToken: "a", tokenType: "Bearer", expiresAt: expires}, time.Now); graph.scopeNamed {
		t.Fatal("an answer naming no scope proves sending")
	}
	for _, scope := range []string{microsoftIMAPScope, microsoftGraphMailSendScope + " " + microsoftSMTPScope, gmailMailScope, "https://outlook.office365.com/SMTP.Send"} {
		if _, err := verifiedMicrosoftGraphToken(googleToken{accessToken: "a", tokenType: "Bearer", expiresAt: expires, scope: scope}, time.Now); err == nil {
			t.Fatalf("scope %q was taken as a Graph token", scope)
		}
	}
}

func TestMicrosoftGraphTokenNeverFormats(t *testing.T) {
	token := microsoftGraphToken{accessToken: "synthetic-graph-secret", expiresAt: time.Now(), mailSend: true}
	var logs bytes.Buffer
	slog.New(slog.NewTextHandler(&logs, nil)).Info("token", "value", token)
	for _, text := range []string{fmt.Sprintf("%v %+v %#v %s", token, token, token, token), logs.String()} {
		if strings.Contains(text, "synthetic-graph-secret") {
			t.Fatalf("formatted: %s", text)
		}
	}
}

// Graph takes its recipients from the headers: every envelope recipient not in
// To, Cc (or an existing Bcc) gets a Bcc line, one address per folded line.
func TestMicrosoftGraphMessageAddsTheBlindRecipients(t *testing.T) {
	message := []byte("Message-ID: <m@example.test>\r\nFrom: a@example.test\r\nTo: \"B\" <b@example.test>, c@example.test\r\nCc: D@Example.test\r\n\r\nbody\r\n")
	submission := SubmitOperation{Recipients: []string{"b@example.test", "c@example.test", "d@example.test"}, BCC: []string{"e@example.test", "f@example.test"}, Message: message}
	got, ok := microsoftGraphMessage(submission)
	if !ok || string(got) != "Bcc: e@example.test,\r\n f@example.test\r\n"+string(message) {
		t.Fatalf("Graph message = %q, %v", got, ok)
	}
	// A recipient that the headers somehow lack is not lost either.
	submission.Recipients = append(submission.Recipients, "g@example.test")
	if got, _ := microsoftGraphMessage(submission); !strings.HasPrefix(string(got), "Bcc: g@example.test,\r\n e@example.test,\r\n f@example.test\r\n") {
		t.Fatalf("Graph message = %q", got)
	}
	// The SMTP copy is never touched.
	if !slices.Equal(submission.Message, message) {
		t.Fatal("the submission's message changed")
	}
	if _, ok := microsoftGraphMessage(SubmitOperation{Message: []byte("To: <broken\r\n\r\nbody")}); ok {
		t.Fatal("unreadable headers went to Graph")
	}
}

// The Graph part of a Microsoft send (two Graph token calls and two Graph sends
// at most) fits in the Sent-copy part of the submit window, which a Microsoft
// account never uses (Exchange files sent mail itself), so the journal's
// provider-call lease still covers the whole submission.
func TestMicrosoftGraphFitsTheSubmitWindow(t *testing.T) {
	graph := 2*gmailRefreshTimeout + 2*MicrosoftGraphSendWindow(MicrosoftGraphMaxBodyBytes)
	if spare := SentCopyWindow(0); graph > spare {
		t.Fatalf("Graph needs %v, the spare Sent-copy window is %v", graph, spare)
	}
}
