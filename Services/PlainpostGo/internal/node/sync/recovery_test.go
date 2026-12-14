package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
)

type recoveryCatalogSession struct {
	scriptedSession
	catalog provider.MailboxCatalog
	err     error
}

func (session *recoveryCatalogSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return session.catalog, session.err
}

// Recovery treats an observer failure that says nothing about the provider
// effect as "not observed" instead of failing the runtime. Provider I/O errors
// already carry that meaning; a Sent mailbox whose sync is durably blocked or
// still in backoff (common right after a boot without network) must report
// mutation.ErrObservationUnavailable rather than an opaque checkpoint failure.
func TestGmailRecoveryObserverReportsUnreadableSentAsUnavailable(t *testing.T) {
	account := testAccount(t, "10000000-0000-4000-8000-000000000091")
	logical := testLogical(t, 91)
	sent := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Sent", Epoch: 1}}
	catalog := provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{{ID: "Sent", DisplayName: "Sent", SpecialUse: provider.SpecialUseSent, Selectable: true}}}
	entry := mail.OperationJournal{ID: "uncertain-send", LogicalMailbox: logical, Kind: provider.OperationSubmit, State: mail.OperationDeliveryUncertain, RecoveryEvidence: mail.RecoveryEvidence{Kind: mail.RecoveryEvidenceKindMessageID, MessageID: "<uncertain@example.test>"}}
	future := time.Now().UTC().Add(time.Hour)
	for _, test := range []struct {
		name        string
		discoverErr error
		checkpoint  func(*mail.MailboxCheckpoint)
		providerErr bool
	}{
		{name: "discovery transport failure", discoverErr: provider.NewError(provider.TagUnavailable, provider.RetrySafe, 0, nil), providerErr: true},
		{name: "durably blocked Sent", checkpoint: func(state *mail.MailboxCheckpoint) { state.BlockedErrorTag = provider.TagAuthentication }},
		{name: "Sent in backoff", checkpoint: func(state *mail.MailboxCheckpoint) { state.FailureCount, state.NextAttemptAt = 2, &future }},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := newMultiCheckpointStore(sent)
			if test.checkpoint != nil {
				state := store.states[sent.Provider.ID]
				test.checkpoint(&state)
				store.states[sent.Provider.ID] = state
			}
			session := &recoveryCatalogSession{catalog: catalog, err: test.discoverErr}
			owner := testSessionOwner(t, logical, session)
			defer owner.Close()
			if err := owner.ConfigureProviderViews([]provider.MailboxRef{sent}); err != nil {
				t.Fatal(err)
			}
			runtime, err := newRuntime(store, []Worker{{Account: account, Mailbox: sent, Owner: owner}}, nil, Options{})
			if err != nil {
				t.Fatal(err)
			}
			observer := newGmailRecoveryObserver(runtime, &postgres.Repository{})
			_, observed, err := observer.ObserveOperation(context.Background(), entry)
			if observed || err == nil {
				t.Fatalf("ObserveOperation() observed=%v err=%v; want an unavailable observation", observed, err)
			}
			var providerErr *provider.ProviderError
			if test.providerErr {
				if !errors.As(err, &providerErr) {
					t.Fatalf("ObserveOperation() error = %v; want the provider error", err)
				}
				return
			}
			if !errors.Is(err, mutation.ErrObservationUnavailable) {
				t.Fatalf("ObserveOperation() error = %v; want mutation.ErrObservationUnavailable", err)
			}
		})
	}
}
