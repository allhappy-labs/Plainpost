package provider_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/provider/providertest"
)

type microsoftSendHarness struct {
	server    *providertest.Server
	microsoft *providertest.Microsoft
	session   provider.ProviderSession
	store     *gmailTestSecretStore
	config    provider.SessionConfig
}

func newMicrosoftSendHarness(t *testing.T, server providertest.Options, graph providertest.MicrosoftOptions) microsoftSendHarness {
	t.Helper()
	server.XOAuth2, server.User, server.Password = true, microsoftTestAddress, microsoftTestAccess
	fake := providertest.Start(t, server)
	imap, smtp := fake.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
	graph.ExchangeToken = microsoftTestAccess
	microsoft := providertest.StartMicrosoft(t, graph)
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	storeMicrosoftTestCredential(t, store, config.Account, config.Logical)
	session, err := microsoftTestOpener(t).Open(context.Background(), config, store)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	t.Cleanup(func() { _ = session.Close() })
	return microsoftSendHarness{server: fake, microsoft: microsoft, session: session, store: store, config: config}
}

func microsoftSubmit(body string) provider.Operation {
	message := "Message-ID: <graph@example.test>\r\nFrom: " + microsoftTestAddress + "\r\nTo: Grace <grace@example.test>\r\nCc: alan@example.test\r\nSubject: hi\r\n\r\n" + body
	return provider.Operation{ID: "submit", Kind: provider.OperationSubmit, Submit: &provider.SubmitOperation{
		EnvelopeFrom: microsoftTestAddress, Recipients: []string{"grace@example.test", "alan@example.test"}, BCC: []string{"Boss@Example.test"}, MessageID: "<graph@example.test>",
		Message: []byte(message),
	}}
}

// Graph sends the message, with the blind recipient as a Bcc header Graph alone
// sees; SMTP is not used, and Exchange files the Sent copy.
func TestMicrosoftSendsThroughGraphWithBcc(t *testing.T) {
	harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
	outcome, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n"))
	if err != nil || outcome.State != provider.OutcomeApplied || outcome.Code != provider.CodeAccepted || outcome.SentCopy != provider.SentCopyProviderManaged {
		t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
	}
	sends := harness.microsoft.Sends()
	if len(sends) != 1 {
		t.Fatalf("Graph sends = %d", len(sends))
	}
	mime := string(sends[0].MIME)
	if !strings.HasPrefix(mime, "Bcc: Boss@Example.test\r\n") || strings.Count(mime, "Bcc:") != 1 || !strings.Contains(mime, "Message-ID: <graph@example.test>\r\n") || !strings.HasSuffix(mime, "\r\n\r\nbody\r\n") {
		t.Fatalf("Graph MIME = %q", mime)
	}
	if len(harness.server.Submissions()) != 0 || containsCommand(harness.server.Commands(), "AUTH XOAUTH2") {
		t.Fatal("SMTP was used beside Graph")
	}
	if scopes := harness.microsoft.TokenScopes(); len(scopes) != 1 || scopes[0] != "https://graph.microsoft.com/User.Read https://graph.microsoft.com/Mail.Send" {
		t.Fatalf("token calls = %q", scopes)
	}
	// The Graph token is reused while it is good.
	if _, err := harness.session.Apply(context.Background(), microsoftSubmit("again\r\n")); err != nil || len(harness.microsoft.TokenScopes()) != 1 {
		t.Fatalf("second send = %v, token calls %d", err, len(harness.microsoft.TokenScopes()))
	}
}

// Without a Bcc there is no Bcc header, and every listed recipient stays put.
func TestMicrosoftGraphAddsNoBccHeaderWithoutBlindRecipients(t *testing.T) {
	harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
	submit := microsoftSubmit("body\r\n")
	submit.Submit.BCC = nil
	submit.Submit.Recipients = []string{"GRACE@example.test", "alan@example.test"}
	if _, err := harness.session.Apply(context.Background(), submit); err != nil {
		t.Fatal(err)
	}
	if sends := harness.microsoft.Sends(); len(sends) != 1 || !bytes.Equal(sends[0].MIME, submit.Submit.Message) {
		t.Fatalf("Graph MIME = %q", sends)
	}
}

// Graph refusing to send for the account (403), a Graph grant without Mail.Send,
// or no Graph token at all: SMTP sends it, and never with a Bcc header.
func TestMicrosoftFallsBackToSMTPWhenGraphCannotSend(t *testing.T) {
	for name, tc := range map[string]struct {
		graph    providertest.MicrosoftOptions
		statuses []int
	}{
		"400":            {statuses: []int{http.StatusBadRequest}},
		"403":            {statuses: []int{http.StatusForbidden}},
		"404":            {statuses: []int{http.StatusNotFound}},
		"413":            {statuses: []int{http.StatusRequestEntityTooLarge}},
		"no Mail.Send":   {graph: providertest.MicrosoftOptions{NoMailSend: true}},
		"no Graph grant": {graph: providertest.MicrosoftOptions{GraphTokenRefused: true}},
	} {
		t.Run(name, func(t *testing.T) {
			harness := newMicrosoftSendHarness(t, providertest.Options{}, tc.graph)
			harness.microsoft.SetSendStatuses(tc.statuses...)
			outcome, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n"))
			if err != nil || outcome.State != provider.OutcomeApplied || outcome.SentCopy != provider.SentCopyProviderManaged {
				t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
			}
			submissions := harness.server.Submissions()
			if len(submissions) != 1 || len(harness.microsoft.Sends()) != 0 {
				t.Fatalf("SMTP %d, Graph %d", len(submissions), len(harness.microsoft.Sends()))
			}
			if strings.Contains(string(submissions[0].Message), "Bcc") || !containsString(submissions[0].To, "Boss@Example.test") {
				t.Fatalf("SMTP submission = %+v", submissions[0])
			}
		})
	}
}

// A shared mailbox (a member's delegated grant, shared_mailbox.v1) never sends
// through Graph /me/sendMail, which would send as the member: SMTP sends as
// the mailbox, and no Graph token is asked for.
func TestMicrosoftSharedMailboxSendsOverSMTP(t *testing.T) {
	harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
	_ = harness.session.Close()
	ref, err := host.NewMailboxSecretRef(harness.config.Account, harness.config.Logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	if err := harness.store.Put(context.Background(), ref, microsoftTestCredentialDocumentFor(t, microsoftTestAccess, time.Now().Add(time.Hour), "grace@contoso.example", microsoftTestAddress)); err != nil {
		t.Fatal(err)
	}
	session, err := microsoftTestOpener(t).Open(context.Background(), harness.config, harness.store)
	if err != nil {
		t.Fatalf("Open = %v", err)
	}
	defer session.Close()
	outcome, err := session.Apply(context.Background(), microsoftSubmit("body\r\n"))
	if err != nil || outcome.State != provider.OutcomeApplied {
		t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
	}
	if len(harness.server.Submissions()) != 1 || len(harness.microsoft.Sends()) != 0 || len(harness.microsoft.TokenScopes()) != 0 {
		t.Fatalf("SMTP %d, Graph %d, token calls %q", len(harness.server.Submissions()), len(harness.microsoft.Sends()), harness.microsoft.TokenScopes())
	}
}

// A message whose base64 is over Graph's cap goes over SMTP without a Graph call.
func TestMicrosoftSendsALargeMessageOverSMTP(t *testing.T) {
	harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
	line := strings.Repeat("x", 76) + "\r\n"
	body := strings.Repeat(line, provider.MicrosoftGraphMaxBodyBytes*3/4/len(line)+1)
	outcome, err := harness.session.Apply(context.Background(), microsoftSubmit(body))
	if err != nil || outcome.State != provider.OutcomeApplied {
		t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
	}
	if len(harness.server.Submissions()) != 1 || len(harness.microsoft.Sends()) != 0 || len(harness.microsoft.TokenScopes()) != 0 {
		t.Fatalf("SMTP %d, Graph %d, token calls %q", len(harness.server.Submissions()), len(harness.microsoft.Sends()), harness.microsoft.TokenScopes())
	}
}

// Once a request may have reached Graph nothing retries it: no SMTP send, no
// second Graph send. It may have been sent.
func TestMicrosoftGraphUnansweredSendIsUncertain(t *testing.T) {
	for name, status := range map[string]int{"408": http.StatusRequestTimeout, "500": http.StatusInternalServerError, "503": http.StatusServiceUnavailable, "dropped": providertest.SendDropsConnection} {
		t.Run(name, func(t *testing.T) {
			harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
			harness.microsoft.SetSendStatuses(status, status)
			outcome, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n"))
			if err != nil || outcome.State != provider.OutcomeDeliveryUncertain || outcome.Code != provider.CodeAcceptanceUnknown || outcome.SentCopy != provider.SentCopyUnknown {
				t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
			}
			if len(harness.server.Submissions()) != 0 || containsCommand(harness.server.Commands(), "AUTH XOAUTH2") {
				t.Fatal("an unanswered Graph send fell back to SMTP")
			}
		})
	}
}

// Graph throttling a send (429) refused it: nothing was sent, a later retry is
// safe, and SMTP is not tried meanwhile.
func TestMicrosoftGraphThrottlingIsRetrySafe(t *testing.T) {
	harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
	harness.microsoft.SetSendStatuses(http.StatusTooManyRequests)
	if _, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n")); !errors.Is(err, provider.ErrUnavailable) {
		t.Fatalf("Apply(submit) error = %v, want unavailable", err)
	}
	if len(harness.server.Submissions()) != 0 {
		t.Fatal("a throttled Graph send went over SMTP")
	}
}

// PRV-8: the Node's retry of a throttled send waits as long as Graph's Retry-After asks, and says it was throttled.
func TestMicrosoftGraphThrottlingCarriesRetryAfter(t *testing.T) {
	harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
	harness.microsoft.SetSendStatuses(http.StatusTooManyRequests)
	harness.microsoft.SetSendRetryAfter("37")
	_, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n"))
	var providerErr *provider.ProviderError
	if !errors.As(err, &providerErr) || providerErr.Retry != provider.RetrySafe || providerErr.RetryAfter != 37*time.Second ||
		providerErr.Detail != provider.DetailRateLimited {
		t.Fatalf("Apply(submit) error = %#v, want retry-safe after 37s, rate limited", err)
	}
}

// Graph refusing the message itself (another 4xx) is a rejection: nothing sent.
func TestMicrosoftGraphRejectionIsDefinitive(t *testing.T) {
	harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
	harness.microsoft.SetSendStatuses(http.StatusConflict)
	outcome, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n"))
	if err != nil || outcome.State != provider.OutcomeRejected || outcome.Code != provider.CodeProviderRejected {
		t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
	}
	if len(harness.server.Submissions()) != 0 {
		t.Fatal("a refused message went over SMTP")
	}
}

// A refused Graph token is renewed once; a second refusal asks for a sign-in.
func TestMicrosoftGraphRenewsARefusedTokenOnce(t *testing.T) {
	t.Run("renewed", func(t *testing.T) {
		harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
		harness.microsoft.SetSendStatuses(http.StatusUnauthorized)
		if outcome, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n")); err != nil || outcome.State != provider.OutcomeApplied {
			t.Fatalf("Apply(submit) = %+v, %v", outcome, err)
		}
		if calls := len(harness.microsoft.TokenScopes()); calls != 2 || len(harness.microsoft.Sends()) != 1 {
			t.Fatalf("token calls %d, sends %d", calls, len(harness.microsoft.Sends()))
		}
	})
	t.Run("refused again", func(t *testing.T) {
		harness := newMicrosoftSendHarness(t, providertest.Options{}, providertest.MicrosoftOptions{})
		harness.microsoft.SetSendStatuses(http.StatusUnauthorized, http.StatusUnauthorized, http.StatusUnauthorized)
		if _, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n")); !errors.Is(err, provider.ErrAuthentication) {
			t.Fatalf("Apply(submit) = %v, want authentication", err)
		}
		if calls := len(harness.microsoft.TokenScopes()); calls != 2 || len(harness.server.Submissions()) != 0 {
			t.Fatalf("token calls %d, SMTP %d", calls, len(harness.server.Submissions()))
		}
	})
}

// SMTP AUTH off: too large for Graph says exactly that; with no Graph send
// permission it is a sign-in problem (a new consent may grant Mail.Send).
func TestMicrosoftSMTPAuthDisabledIsItsOwnFailure(t *testing.T) {
	t.Run("too large for Graph", func(t *testing.T) {
		harness := newMicrosoftSendHarness(t, providertest.Options{SMTPClientAuthDisabled: true}, providertest.MicrosoftOptions{})
		line := strings.Repeat("x", 76) + "\r\n"
		_, err := harness.session.Apply(context.Background(), microsoftSubmit(strings.Repeat(line, provider.MicrosoftGraphMaxBodyBytes*3/4/len(line)+1)))
		var providerErr *provider.ProviderError
		if !errors.As(err, &providerErr) || providerErr.Tag != provider.TagPermission || providerErr.Retry != provider.RetryNever || providerErr.Detail != provider.DetailSMTPAuthDisabled {
			t.Fatalf("too large with SMTP AUTH off = %#v", err)
		}
	})
	t.Run("no Mail.Send", func(t *testing.T) {
		harness := newMicrosoftSendHarness(t, providertest.Options{SMTPClientAuthDisabled: true}, providertest.MicrosoftOptions{NoMailSend: true})
		if _, err := harness.session.Apply(context.Background(), microsoftSubmit("body\r\n")); !errors.Is(err, provider.ErrAuthentication) {
			t.Fatalf("no Mail.Send with SMTP AUTH off = %v, want authentication", err)
		}
	})
}

// A refresh token Microsoft rotates in a Graph token call is stored before it is
// used, and the next Exchange refresh presents it: the two refreshes share one
// lane and never fork the token.
func TestMicrosoftGraphRotationIsPersistedAndShared(t *testing.T) {
	fake := providertest.Start(t, providertest.Options{XOAuth2: true, User: microsoftTestAddress, Password: microsoftTestAccess})
	imap, smtp := fake.Endpoints()
	t.Cleanup(provider.WithMicrosoftEndpointsForTest(imap, smtp))
	microsoft := providertest.StartMicrosoft(t, providertest.MicrosoftOptions{ExchangeToken: microsoftTestAccess, RotateRefresh: true})
	store := newGmailTestSecretStore()
	config := microsoftTestConfig(t)
	ref, err := host.NewMailboxSecretRef(config.Account, config.Logical, host.SecretKindProviderOAuthCredential)
	if err != nil {
		t.Fatal(err)
	}
	// The Exchange token has expired: the mailbox call after the send refreshes it.
	if err := store.Put(context.Background(), ref, microsoftTestCredentialDocument(t, "synthetic-expired-access", time.Now().Add(-time.Hour))); err != nil {
		t.Fatal(err)
	}
	session, err := microsoftTestOpener(t).Open(context.Background(), config, store)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	stored := func() map[string]any {
		var document map[string]any
		if err := json.Unmarshal(store.value(t, config.Account, config.Logical, host.SecretKindProviderOAuthCredential), &document); err != nil {
			t.Fatal(err)
		}
		return document
	}
	if _, err := session.Apply(context.Background(), microsoftSubmit("body\r\n")); err != nil {
		t.Fatal(err)
	}
	if document := stored(); document["refreshToken"] != "synthetic-rotated-refresh-1" || document["accessToken"] != "synthetic-expired-access" {
		t.Fatalf("after the Graph call: %v", document)
	}
	if _, err := session.DiscoverMailboxes(context.Background()); err != nil {
		t.Fatalf("DiscoverMailboxes = %v", err)
	}
	if refreshes := microsoft.RefreshTokens(); len(refreshes) != 2 || refreshes[0] != microsoftTestRefresh || refreshes[1] != "synthetic-rotated-refresh-1" {
		t.Fatalf("refresh tokens presented = %q", refreshes)
	}
	if document := stored(); document["refreshToken"] != "synthetic-rotated-refresh-2" || document["accessToken"] != microsoftTestAccess {
		t.Fatalf("after the Exchange refresh: %v", document)
	}
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
