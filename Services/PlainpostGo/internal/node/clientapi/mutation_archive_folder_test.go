package clientapi

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

type archiveFolderStarterStub struct {
	answer error
	begun  []identity.LogicalMailboxID
}

func (stub *archiveFolderStarterStub) Begin(_ context.Context, _ identity.AccountID, logical identity.LogicalMailboxID) error {
	stub.begun = append(stub.begun, logical)
	return stub.answer
}

// Archive on an account with no archive mailbox starts creating its Archive folder and
// answers unavailable (try again shortly) instead of a conflict; a refused folder keeps
// today's conflict, and an account with an archive never starts one.
func TestArchiveMutationCreatesMissingArchive(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 10)
	message := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 17}, RawID: "41"}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 19}
	resolve := func(t *testing.T, destinations map[provider.SpecialUse]provider.MailboxRef, starter *archiveFolderStarterStub) (mutation.ResolvedChild, error) {
		t.Helper()
		store := &mutationResolutionStoreStub{messages: map[string]provider.ProviderMessageRef{"message-001": message}, destinations: destinations}
		resolver, err := newMutationSemanticResolver(store, func() time.Time { return time.Date(2026, 10, 28, 12, 0, 0, 0, time.UTC) })
		if err != nil {
			t.Fatal(err)
		}
		if starter != nil {
			resolver.archiveFolders = starter
		}
		_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "archive-folder", OperationVariant{Kind: "archive", MessageIDs: []string{"message-001"}})
		return resolver.ResolveOperationOrdinal(context.Background(), principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)}, 0)
	}

	pending := &archiveFolderStarterStub{answer: archivefolder.ErrPending}
	if _, err := resolve(t, nil, pending); !errors.Is(err, mutation.ErrProviderUnavailable) {
		t.Fatalf("missing archive = %v, want ErrProviderUnavailable while the folder is set up", err)
	}
	if !reflect.DeepEqual(pending.begun, []identity.LogicalMailboxID{logical}) {
		t.Fatalf("begun = %v", pending.begun)
	}

	refused := &archiveFolderStarterStub{answer: archivefolder.ErrRefused}
	if _, err := resolve(t, nil, refused); !errors.Is(err, mail.ErrNotFound) || len(refused.begun) != 1 {
		t.Fatalf("refused folder = %v (begun %d), want today's not found", err, len(refused.begun))
	}
	busy := &archiveFolderStarterStub{answer: errors.New("database unavailable")}
	if _, err := resolve(t, nil, busy); err == nil || errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("a repository error = %v, want it passed on (retried)", err)
	}
	if _, err := resolve(t, nil, nil); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("without an ensurer = %v, want not found", err)
	}

	present := &archiveFolderStarterStub{answer: archivefolder.ErrPending}
	child, err := resolve(t, map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseArchive: archive}, present)
	if err != nil || child.Operation.Move == nil || child.Operation.Move.Destination != archive || len(present.begun) != 0 {
		t.Fatalf("existing archive = %#v, %v (begun %d)", child, err, len(present.begun))
	}
}
