package sync

import (
	"context"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// genericSteadySession is a generic IMAP account on a server without
// SPECIAL-USE. It serves each mailbox one complete page (the Drafts page may
// carry a message with a chosen Message-ID) and then holds steady state.
type genericSteadySession struct {
	scriptedSession
	draftsMessageID string
}

func (session *genericSteadySession) Capabilities() provider.ProviderCapabilities {
	return genericTestCapabilities()
}

func (session *genericSteadySession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{Mailboxes: []provider.ProviderMailboxDescriptor{
		{ID: "INBOX", DisplayName: "INBOX", Selectable: true},
		{ID: "Drafts", DisplayName: "Drafts", Selectable: true},
	}}, nil
}

func (session *genericSteadySession) Synchronize(_ context.Context, request provider.SyncRequest) (provider.SyncPage, error) {
	change := upsert(request.Mailbox, "1", "stable-"+request.Mailbox.Provider.ID, "thread-"+request.Mailbox.Provider.ID, "message in "+request.Mailbox.Provider.ID)
	if request.Mailbox.Provider.ID == "Drafts" && session.draftsMessageID != "" {
		change.Message.RFCMessageID = session.draftsMessageID
	}
	return provider.SyncPage{Mailbox: request.Mailbox, ObservedUIDValidity: 17, NextCursor: "complete", Changes: []provider.ProviderMessageChange{change}}, nil
}

func (session *genericSteadySession) WaitForChange(ctx context.Context, _ provider.ChangeRequest) (provider.ChangeSignal, error) {
	<-ctx.Done()
	return provider.ChangeSignal{}, ctx.Err()
}

// A Node restarted with a draft save interrupted on a generic account whose
// server lacks SPECIAL-USE still starts: the other account syncs, reads are
// admitted, and only the draft's mailbox waits. When the stored Drafts role
// lets recovery find the saved copy, the draft resolves without a restart.
func TestLiveGenericReconcilingDraftDoesNotKeepTheNodeDown(t *testing.T) {
	for _, test := range []struct {
		name       string
		observable bool
	}{{name: "unobservable", observable: false}, {name: "found through the stored Drafts role", observable: true}} {
		t.Run(test.name, func(t *testing.T) {
			repository := liveSyncRepository(t)
			ctx := context.Background()
			account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000310")
			generic := testLogical(t, 150)
			other := testLogical(t, 151)
			if err := repository.EnsureAccount(ctx, account); err != nil {
				t.Fatal(err)
			}
			for _, view := range []struct {
				logical identity.LogicalMailboxID
				id      string
				role    provider.SpecialUse
			}{{generic, "INBOX", provider.SpecialUseInbox}, {generic, "Drafts", provider.SpecialUseDrafts}, {other, "INBOX", provider.SpecialUseInbox}} {
				if err := repository.EnsureProviderMailbox(ctx, account, view.logical, view.id, 1); err != nil {
					t.Fatal(err)
				}
				if err := repository.EnsureProviderMailboxRole(ctx, account, view.logical, view.id, 1, view.role); err != nil {
					t.Fatal(err)
				}
			}
			messageID := "<interrupted-draft@example.test>"
			body := []byte("Message-ID: " + messageID + "\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: draft\r\n\r\ndraft body")
			digest := mail.Digest(body)
			draft := mail.Draft{
				ID: "interrupted-draft", Revision: 1, Subject: "draft", Body: "draft body", UpdatedAt: time.Now().UTC(),
				LogicalMailbox: generic, From: []mail.Address{{Mailbox: "sender@example.test"}}, To: []mail.Address{{Mailbox: "recipient@example.test"}},
				RFCMessageID: messageID, RFC5322: body, ContentDigest: digest[:], SyncState: mail.DraftReconciling,
			}
			if err := repository.SaveDraft(ctx, account, draft, 0); err != nil {
				t.Fatalf("SaveDraft() = %v", err)
			}
			genericSession := &genericSteadySession{}
			if test.observable {
				genericSession.draftsMessageID = messageID
			}
			genericOwner := testSessionOwner(t, generic, genericSession)
			otherOwner := testSessionOwner(t, other, &genericSteadySession{})
			views := map[identity.LogicalMailboxID][]provider.MailboxRef{
				generic: {{Logical: generic, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, {Logical: generic, Provider: mail.ProviderMailbox{ID: "Drafts", Epoch: 1}}},
				other:   {{Logical: other, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}},
			}
			var workers []Worker
			for logical, refs := range views {
				owner := genericOwner
				if logical == other {
					owner = otherOwner
				}
				if err := owner.ConfigureProviderViews(refs); err != nil {
					t.Fatal(err)
				}
				for _, ref := range refs {
					workers = append(workers, Worker{Account: account, Mailbox: ref, Owner: owner})
				}
			}
			runtime, err := newRuntimeFromWorkers(repository, workers, nil, Options{})
			if err != nil {
				t.Fatal(err)
			}
			for _, owner := range []*SessionOwner{genericOwner, otherOwner} {
				runtime.recordProviderIdentityScope(owner, rawProviderIdentities)
			}
			runtime.recoveryFactory = RecoveryFactoryFunc(func(account identity.AccountID) (Recovery, error) {
				return mutation.NewSupervisor(repository, account, newGmailRecoveryObserver(runtime, repository))
			})
			runCtx, cancel := context.WithCancel(ctx)
			runDone := make(chan error, 1)
			go func() { runDone <- runtime.Run(runCtx) }()
			defer func() {
				cancel()
				select {
				case err := <-runDone:
					if err != nil {
						t.Errorf("Run() = %v", err)
					}
				case <-time.After(5 * time.Second):
					t.Error("Run() did not stop")
				}
			}()
			deadline := time.Now().Add(10 * time.Second)
			for {
				select {
				case err := <-runDone:
					t.Fatalf("Run() = %v; want the Node running beside the interrupted draft", err)
				default:
				}
				state, err := repository.LoadProviderSyncState(ctx, account, other, "INBOX")
				if err == nil && state.BaselineComplete && runtime.ClientAPIReady(ctx) == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatalf("the other account did not sync with reads admitted: state=%+v err=%v admission=%v", state, err, runtime.ClientAPIReady(ctx))
				}
				time.Sleep(20 * time.Millisecond)
			}
			stored, err := repository.ReadDraft(ctx, account, draft.ID)
			if err != nil {
				t.Fatal(err)
			}
			if test.observable {
				if stored.SyncState != mail.DraftAppended || stored.ProviderRef == nil || stored.ProviderRef.Mailbox.ID != "Drafts" {
					t.Fatalf("draft = %s ref %+v; want appended to the stored Drafts mailbox", stored.SyncState, stored.ProviderRef)
				}
				if runtime.Health().RecoveryBlocked {
					t.Fatal("recovery stayed blocked after the draft was observed")
				}
				return
			}
			if stored.SyncState != mail.DraftReconciling || !runtime.Health().RecoveryBlocked {
				t.Fatalf("draft = %s, recovery blocked = %v; want it still reconciling inside its window", stored.SyncState, runtime.Health().RecoveryBlocked)
			}
		})
	}
}
