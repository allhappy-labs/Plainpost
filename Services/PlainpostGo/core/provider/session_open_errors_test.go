package provider

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/host"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type failingSecretStore struct {
	recordingSecretStore
	err error
}

func (s *failingSecretStore) Get(context.Context, host.SecretRef) ([]byte, error) {
	return nil, s.err
}

// Opening a session reads its credential. A credential that is missing or
// empty needs a new one (authentication, never retried); a secret store that
// is briefly unavailable (a database restart) is a transient failure the
// worker retries, not a reason to block the mailbox.
func TestOpenClassifiesCredentialReadFailures(t *testing.T) {
	account, err := identity.ParseAccountID("44444444-4444-4444-8444-444444444445")
	if err != nil {
		t.Fatal(err)
	}
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{5}, 32))
	if err != nil {
		t.Fatal(err)
	}
	config := SessionConfig{
		Account: account, Logical: logical, Provider: ProviderGeneric,
		IMAPUsername: "user", SMTPUsername: "user",
		Generic: &GenericProfile{
			Authentication: AuthenticationAppPassword,
			IMAP:           Endpoint{Host: "mail.example.invalid", Port: 993, Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "smtp.example.invalid", Port: 587, Security: TransportSTARTTLS},
			SentPolicy:     SentDisabled,
		},
	}
	for _, test := range []struct {
		name  string
		store host.SecretStore
		tag   ErrorTag
		retry RetryDisposition
	}{
		{name: "missing", store: &recordingSecretStore{}, tag: TagAuthentication, retry: RetryNever},
		{name: "empty", store: &recordingSecretStore{value: []byte{}}, tag: TagAuthentication, retry: RetryNever},
		{name: "store unavailable", store: &failingSecretStore{err: errors.New("connection refused")}, tag: TagUnavailable, retry: RetrySafe},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := Open(context.Background(), config, test.store)
			var providerErr *ProviderError
			if !errors.As(err, &providerErr) || providerErr.Tag != test.tag || providerErr.Retry != test.retry {
				t.Fatalf("Open() = %v; want %s/%s", err, test.tag, test.retry)
			}
		})
	}
}

// The core's own OAuth client reads no proxy from the environment; a host that wants one (the
// Sync Node passes http.DefaultClient) gives the opener its client, and its sessions use it.
func TestSessionsUseTheHostsHTTPClientElseTheCoresOwn(t *testing.T) {
	transport, ok := runtimeOAuthHTTPClient.Transport.(*http.Transport)
	if !ok || transport.Proxy != nil {
		t.Fatalf("the core's OAuth transport = %#v; want an *http.Transport with no Proxy", runtimeOAuthHTTPClient.Transport)
	}
	if got := (&session{}).oauthHTTPClient(); got != runtimeOAuthHTTPClient {
		t.Fatal("a session without a host client doesn't use the core's own")
	}
	opener, err := NewOpener(GoogleOAuthRuntimeConfig{})
	if err != nil {
		t.Fatal(err)
	}
	host := &http.Client{}
	opener.SetHTTPClient(host)
	if got := (&session{httpClient: opener.hostHTTPClient()}).oauthHTTPClient(); got != host {
		t.Fatal("a session doesn't use its opener's host client")
	}
}
