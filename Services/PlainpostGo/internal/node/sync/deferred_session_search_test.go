package sync

import (
	"context"
	"errors"
	"github.com/allhappy-labs/plainpost/services/core/host"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
)

type searchingSession struct {
	provider.ProviderSession
	got    provider.TextSearch
	result provider.TextSearchResult
}

func (s *searchingSession) SearchText(_ context.Context, request provider.TextSearch) (provider.TextSearchResult, error) {
	s.got = request
	return s.result, nil
}
func (s *searchingSession) Close() error { return nil }

type plainSession struct{ provider.ProviderSession }

func (plainSession) Close() error { return nil }

func TestDeferredSessionForwardsTextSearch(t *testing.T) {
	want := provider.TextSearchResult{Refs: []provider.ProviderMessageRef{{RawID: "7"}}}
	inner := &searchingSession{result: want}
	opens := 0
	factory := ProviderSessionOpener(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
		opens++
		return inner, nil
	})
	deferred := newDeferredSession(factory, deferredTestConfig(), nil)
	var searcher provider.TextSearcher = deferred
	request := provider.TextSearch{Query: "foo\" OR ALL", Limit: 5, Mailboxes: []provider.TextSearchMailbox{{Role: provider.SpecialUseAll}}}
	got, err := searcher.SearchText(context.Background(), request)
	if err != nil || len(got.Refs) != 1 || got.Refs[0].RawID != "7" || inner.got.Query != request.Query || inner.got.Limit != 5 || len(inner.got.Mailboxes) != 1 || opens != 1 {
		t.Fatalf("SearchText = %+v, %v; inner saw %+v; opens %d", got, err, inner.got, opens)
	}
}

func TestDeferredSessionTextSearchReportsOpenFailuresAndMissingSupport(t *testing.T) {
	failing := newDeferredSession(ProviderSessionOpener(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
		return nil, provider.NewError(provider.TagAuthentication, provider.RetryNever, 0, nil)
	}), deferredTestConfig(), nil)
	var providerErr *provider.ProviderError
	if _, err := failing.SearchText(context.Background(), provider.TextSearch{}); !errors.As(err, &providerErr) || providerErr.Tag != provider.TagAuthentication {
		t.Fatalf("open failure = %v", err)
	}
	plain := newDeferredSession(ProviderSessionOpener(func(context.Context, provider.SessionConfig, host.SecretStore) (provider.ProviderSession, error) {
		return plainSession{}, nil
	}), deferredTestConfig(), nil)
	if _, err := plain.SearchText(context.Background(), provider.TextSearch{}); !errors.As(err, &providerErr) || providerErr.Tag != provider.TagUnsupported {
		t.Fatalf("missing support = %v", err)
	}
}

func deferredTestConfig() provider.SessionConfig {
	return provider.SessionConfig{Provider: provider.ProviderGeneric, Generic: &provider.GenericProfile{
		IMAP:           provider.Endpoint{Host: "imap.example.test", Port: 993, Security: provider.TransportImplicitTLS},
		SMTP:           provider.Endpoint{Host: "smtp.example.test", Port: 587, Security: provider.TransportSTARTTLS},
		Authentication: provider.AuthenticationPassword, SentPolicy: provider.SentAppendRequired,
	}}
}
