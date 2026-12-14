package clientapi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/archivefolder"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestMutationSemanticResolverExpandsEveryVariantFromDurableReferences is the
// real semantic-resolver owner, not just a verifier-stub test. The signed
// operation supplies only logical message/label/draft identifiers. Message
// refs and special-use folders used in provider commands come only from the
// account/logical-mailbox/authority-fenced durable store. Labels retain the
// frozen projected vocabulary, but durable active membership must prove their
// exact ID and display data before the provider sees them.
func TestMutationSemanticResolverExpandsEveryVariantFromDurableReferences(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 10)
	messageOne := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX-provider-only", Epoch: 91}, ExpectedUIDValidity: 17}, RawID: "raw-provider-message-one"}
	messageTwo := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL-provider-only", Epoch: 92}, ExpectedUIDValidity: 18}, RawID: "raw-provider-message-two"}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "ALL-provider-only", Epoch: 93}, ExpectedUIDValidity: 19}
	drafts := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS-provider-only", Epoch: 94}, ExpectedUIDValidity: 17}
	draftSource := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS-provider-only", Epoch: 94}, ExpectedUIDValidity: 17}
	receipts := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Receipts", Epoch: 95}, ExpectedUIDValidity: 21}
	read := true
	unread := false
	rfc5322 := []byte("Message-ID: <resolver-draft@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: resolver\r\n\r\nbody")
	cases := []struct {
		name           string
		variant        OperationVariant
		wantOperations []provider.Operation
		wantLabels     []string
		wantSpecialUse []provider.SpecialUse
		wantPaths      []string
		wantDraft      *mutation.VerifiedDraft
	}{
		{
			name:    "set read",
			variant: OperationVariant{Kind: "set_read", MessageIDs: []string{"message-001", "message-002"}, Read: &read},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: messageOne, Add: []provider.MessageFlag{provider.FlagSeen}}},
				{Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: messageTwo, Add: []provider.MessageFlag{provider.FlagSeen}}},
			},
		},
		{
			name:    "clear read",
			variant: OperationVariant{Kind: "set_read", MessageIDs: []string{"message-001", "message-002"}, Read: &unread},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: messageOne, Remove: []provider.MessageFlag{provider.FlagSeen}}},
				{Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: messageTwo, Remove: []provider.MessageFlag{provider.FlagSeen}}},
			},
		},
		{
			name:       "set labels",
			variant:    OperationVariant{Kind: "set_labels", MessageIDs: []string{"message-001", "message-002"}, AddLabelIDs: []string{"label-add"}, RemoveLabelIDs: []string{"label-remove"}},
			wantLabels: []string{"label-add", "label-remove", "label-add", "label-remove"},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationSetLabels, SetLabels: &provider.SetLabelsOperation{Ref: messageOne, Add: []provider.ProviderLabel{{ID: "label-add", DisplayName: "Add durable"}}, Remove: []provider.ProviderLabel{{ID: "label-remove", DisplayName: "Remove durable"}}}},
				{Kind: provider.OperationSetLabels, SetLabels: &provider.SetLabelsOperation{Ref: messageTwo, Add: []provider.ProviderLabel{{ID: "label-add", DisplayName: "Add durable"}}, Remove: []provider.ProviderLabel{{ID: "label-remove", DisplayName: "Remove durable"}}}},
			},
		},
		{
			name:           "archive",
			variant:        OperationVariant{Kind: "archive", MessageIDs: []string{"message-001", "message-002"}},
			wantSpecialUse: []provider.SpecialUse{provider.SpecialUseAll, provider.SpecialUseAll},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: messageOne, Destination: archive, Archive: true}},
				{Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: messageTwo, Destination: archive, Archive: true}},
			},
		},
		{
			name:    "set flagged",
			variant: OperationVariant{Kind: "set_flagged", MessageIDs: []string{"message-001", "message-002"}, Flagged: &read},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: messageOne, Add: []provider.MessageFlag{provider.FlagFlagged}}},
				{Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: messageTwo, Add: []provider.MessageFlag{provider.FlagFlagged}}},
			},
		},
		{
			name:    "clear flagged",
			variant: OperationVariant{Kind: "set_flagged", MessageIDs: []string{"message-001"}, Flagged: &unread},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{Ref: messageOne, Remove: []provider.MessageFlag{provider.FlagFlagged}}},
			},
		},
		{
			name:      "move",
			variant:   OperationVariant{Kind: "move", MessageIDs: []string{"message-001", "message-002"}, DestinationMailboxPath: "Receipts"},
			wantPaths: []string{"Receipts", "Receipts"},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: messageOne, Destination: receipts}},
				{Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: messageTwo, Destination: receipts}},
			},
		},
		{
			name:    "delete",
			variant: OperationVariant{Kind: "delete", MessageIDs: []string{"message-001", "message-002"}},
			wantOperations: []provider.Operation{
				{Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{Ref: messageOne}},
				{Kind: provider.OperationDelete, Delete: &provider.DeleteOperation{Ref: messageTwo}},
			},
		},
		{
			name:           "save draft",
			variant:        OperationVariant{Kind: "save_draft", DraftID: "resolver-draft", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))},
			wantSpecialUse: []provider.SpecialUse{provider.SpecialUseDrafts},
			wantDraft:      &mutation.VerifiedDraft{Action: mutation.DraftSave, DraftsDestination: drafts, ExpectedRevision: 0},
		},
		{
			name:      "delete draft",
			variant:   OperationVariant{Kind: "delete_draft", DraftID: "resolver-draft", ExpectedRevision: "2"},
			wantDraft: &mutation.VerifiedDraft{Action: mutation.DraftDelete, DraftID: "resolver-draft", DraftMailbox: draftSource, ExpectedRevision: 2},
		},
		{
			name:      "send draft",
			variant:   OperationVariant{Kind: "send", DraftID: "resolver-draft", ExpectedRevision: "2"},
			wantDraft: &mutation.VerifiedDraft{Action: mutation.DraftSend, DraftID: "resolver-draft", ExpectedRevision: 2},
		},
	}

	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			store := &mutationResolutionStoreStub{
				messages: map[string]provider.ProviderMessageRef{"message-001": messageOne, "message-002": messageTwo},
				labels: map[string]mail.ProviderLabel{
					"label-add":    {ID: "label-add", DisplayName: "Add durable"},
					"label-remove": {ID: "label-remove", DisplayName: "Remove durable"},
				},
				destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseAll: archive, provider.SpecialUseDrafts: drafts},
				drafts:       map[mail.DraftID]provider.MailboxRef{"resolver-draft": draftSource},
				paths:        map[string]provider.MailboxRef{"Receipts": receipts},
			}
			resolver, err := newMutationSemanticResolver(store, func() time.Time { return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC) })
			if err != nil {
				t.Fatal(err)
			}
			_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "resolver-"+test.name, test.variant)
			got, err := resolver.ResolveSignedOperation(context.Background(), principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)})
			if err != nil {
				t.Fatalf("ResolveSignedOperation() = %v", err)
			}
			if got.LogicalMailbox != logical || got.AuthorityEpoch != 7 || got.IdempotencyKey != unsigned.IdempotencyKey {
				t.Fatalf("verified operation metadata = %#v; want signed logical mailbox/writer epoch/key", got)
			}
			if !reflect.DeepEqual(stripOperationIDs(got.Operations), test.wantOperations) {
				t.Fatalf("provider operations = %#v; want durable-only expansion %#v", got.Operations, test.wantOperations)
			}
			if !reflect.DeepEqual(store.messageCalls, test.variant.MessageIDs) {
				t.Fatalf("message resolution order = %#v; want signed order %#v", store.messageCalls, test.variant.MessageIDs)
			}
			if !reflect.DeepEqual(store.pathCalls, test.wantPaths) {
				t.Fatalf("mailbox path resolution = %#v; want %#v", store.pathCalls, test.wantPaths)
			}
			if !reflect.DeepEqual(store.labelCalls, test.wantLabels) || !reflect.DeepEqual(store.specialCalls, test.wantSpecialUse) {
				t.Fatalf("label/special-use resolution = %#v/%#v; want %#v/%#v", store.labelCalls, store.specialCalls, test.wantLabels, test.wantSpecialUse)
			}
			wantDraftCalls := []mail.DraftID(nil)
			if test.variant.Kind == "delete_draft" {
				wantDraftCalls = []mail.DraftID{"resolver-draft"}
			}
			if !reflect.DeepEqual(store.draftCalls, wantDraftCalls) {
				t.Fatalf("draft authority resolution = %#v; want %#v", store.draftCalls, wantDraftCalls)
			}
			wantSubmitDraftCalls := []mail.DraftID(nil)
			if test.variant.Kind == "send" {
				wantSubmitDraftCalls = []mail.DraftID{"resolver-draft"}
			}
			if !reflect.DeepEqual(store.submitDraftCalls, wantSubmitDraftCalls) {
				t.Fatalf("submit draft authority resolution = %#v; want %#v", store.submitDraftCalls, wantSubmitDraftCalls)
			}
			if test.wantDraft == nil {
				if got.Draft != nil {
					t.Fatalf("message variant returned draft = %#v", got.Draft)
				}
				return
			}
			if got.Draft == nil || got.Draft.Action != test.wantDraft.Action || got.Draft.DraftsDestination != test.wantDraft.DraftsDestination || got.Draft.DraftMailbox != test.wantDraft.DraftMailbox || got.Draft.DraftID != test.wantDraft.DraftID || got.Draft.ExpectedRevision != test.wantDraft.ExpectedRevision {
				t.Fatalf("verified draft = %#v; want %#v", got.Draft, test.wantDraft)
			}
			if test.variant.Kind == "save_draft" && (got.Draft.Draft.RFCMessageID != "<resolver-draft@example.test>" || string(got.Draft.Draft.RFC5322) != string(rfc5322)) {
				t.Fatalf("save draft lost its one parsed persisted composition: %#v", got.Draft.Draft)
			}
		})
	}
}

func TestMutationSemanticResolverFailsClosedOnMissingDurableReferences(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 11)
	store := &mutationResolutionStoreStub{err: mail.ErrNotFound}
	resolver, err := newMutationSemanticResolver(store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	read := true
	_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "resolver-missing", OperationVariant{Kind: "set_read", MessageIDs: []string{"message-001"}, Read: &read})
	if _, err := resolver.ResolveSignedOperation(context.Background(), principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)}); !errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("missing durable provider reference = %v; want ErrNotFound", err)
	}
}

// Every one-above-headroom signed draft revision is syntactically canonical
// but cannot complete its required durable state transitions. Reject it as a
// deterministic conflict before any semantic/provider reference lookup.
func TestMutationSemanticResolverRejectsUnfinalizableDraftRevisionBeforeStoreLookup(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 12)
	rfc5322 := []byte("Message-ID: <overflow@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody")
	for _, test := range []struct {
		name    string
		variant OperationVariant
	}{
		{"save one above", OperationVariant{Kind: "save_draft", DraftID: "overflow-save", ExpectedRevision: "18446744073709551614", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))}},
		{"save max", OperationVariant{Kind: "save_draft", DraftID: "overflow-save-max", ExpectedRevision: "18446744073709551615", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))}},
		{"delete one above", OperationVariant{Kind: "delete_draft", DraftID: "overflow-delete", ExpectedRevision: "18446744073709551614"}},
		{"delete max", OperationVariant{Kind: "delete_draft", DraftID: "overflow-delete-max", ExpectedRevision: "18446744073709551615"}},
		{"send one above", OperationVariant{Kind: "send", DraftID: "overflow-send", ExpectedRevision: "18446744073709551613"}},
		{"send max", OperationVariant{Kind: "send", DraftID: "overflow-send-max", ExpectedRevision: "18446744073709551615"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			store := &mutationResolutionStoreStub{
				destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseDrafts: {Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}},
				drafts:       map[mail.DraftID]provider.MailboxRef{mail.DraftID(test.variant.DraftID): {Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}},
			}
			resolver, err := newMutationSemanticResolver(store, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "resolver-overflow-"+test.name, test.variant)
			if _, err := resolver.ResolveSignedOperation(context.Background(), principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)}); !errors.Is(err, mail.ErrConflict) {
				t.Fatalf("ResolveSignedOperation() = %v; want durable ErrConflict", err)
			}
			if len(store.specialCalls) != 0 || len(store.draftCalls) != 0 || len(store.messageCalls) != 0 || len(store.labelCalls) != 0 {
				t.Fatalf("unfinalizable draft reached durable lookup: %#v", store)
			}
		})
	}
}

type mutationResolutionStoreStub struct {
	messages     map[string]provider.ProviderMessageRef
	labels       map[string]mail.ProviderLabel
	destinations map[provider.SpecialUse]provider.MailboxRef
	drafts       map[mail.DraftID]provider.MailboxRef
	paths        map[string]provider.MailboxRef
	// unobserved roles and paths exist but have no UIDVALIDITY yet.
	unobserved       map[provider.SpecialUse]bool
	unobservedPaths  map[string]bool
	pathCalls        []string
	messageCalls     []string
	labelCalls       []string
	specialCalls     []provider.SpecialUse
	draftCalls       []mail.DraftID
	submitDraftCalls []mail.DraftID
	// uploads are completed draft uploads by digest, read by a referenced save_draft.
	uploads     map[[sha256.Size]byte][]byte
	uploadCalls int
	uploadErr   error
	err         error
}

func (stub *mutationResolutionStoreStub) ReadDraftUploadContent(_ context.Context, _ identity.AccountID, digest [sha256.Size]byte, total int64, _ time.Time) ([]byte, error) {
	stub.uploadCalls++
	if stub.uploadErr != nil {
		return nil, stub.uploadErr
	}
	content, found := stub.uploads[digest]
	if !found || int64(len(content)) != total {
		return nil, mail.ErrNotFound
	}
	return content, nil
}

func (stub *mutationResolutionStoreStub) ResolveClientMutationMessage(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ uint64, messageID string) (provider.ProviderMessageRef, error) {
	stub.messageCalls = append(stub.messageCalls, messageID)
	if stub.err != nil {
		return provider.ProviderMessageRef{}, stub.err
	}
	value, found := stub.messages[messageID]
	if !found {
		return provider.ProviderMessageRef{}, mail.ErrNotFound
	}
	return value, nil
}

func (stub *mutationResolutionStoreStub) ResolveClientMutationLabel(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ uint64, labelID string) (mail.ProviderLabel, error) {
	stub.labelCalls = append(stub.labelCalls, labelID)
	if stub.err != nil {
		return mail.ProviderLabel{}, stub.err
	}
	value, found := stub.labels[labelID]
	if !found {
		return mail.ProviderLabel{}, mail.ErrNotFound
	}
	return value, nil
}

func (stub *mutationResolutionStoreStub) ResolveClientMutationSpecialUseMailbox(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ uint64, specialUse provider.SpecialUse) (provider.MailboxRef, error) {
	stub.specialCalls = append(stub.specialCalls, specialUse)
	if stub.err != nil {
		return provider.MailboxRef{}, stub.err
	}
	if stub.unobserved[specialUse] {
		return provider.MailboxRef{}, fmt.Errorf("%w: %w", mail.ErrNotFound, mail.ErrMailboxNotObserved)
	}
	value, found := stub.destinations[specialUse]
	if !found {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	return value, nil
}

func (stub *mutationResolutionStoreStub) ResolveClientMutationMailboxPath(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ uint64, path string) (provider.MailboxRef, error) {
	stub.pathCalls = append(stub.pathCalls, path)
	if stub.err != nil {
		return provider.MailboxRef{}, stub.err
	}
	if stub.unobservedPaths[path] {
		return provider.MailboxRef{}, fmt.Errorf("%w: %w", mail.ErrNotFound, mail.ErrMailboxNotObserved)
	}
	value, found := stub.paths[path]
	if !found {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	return value, nil
}

func (stub *mutationResolutionStoreStub) ResolveClientMutationDraft(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ uint64, draftID mail.DraftID) (provider.MailboxRef, error) {
	stub.draftCalls = append(stub.draftCalls, draftID)
	if stub.err != nil {
		return provider.MailboxRef{}, stub.err
	}
	value, found := stub.drafts[draftID]
	if !found {
		return provider.MailboxRef{}, mail.ErrNotFound
	}
	return value, nil
}

func (stub *mutationResolutionStoreStub) ResolveClientMutationDraftForSubmit(_ context.Context, _ identity.AccountID, _ identity.LogicalMailboxID, _ uint64, draftID mail.DraftID) error {
	stub.submitDraftCalls = append(stub.submitDraftCalls, draftID)
	if stub.err != nil {
		return stub.err
	}
	if _, found := stub.drafts[draftID]; !found {
		return mail.ErrNotFound
	}
	return nil
}

func stripOperationIDs(operations []provider.Operation) []provider.Operation {
	result := append([]provider.Operation(nil), operations...)
	for index := range result {
		result[index].ID = ""
	}
	return result
}

// Archive on a generic IMAP account, which has an Archive folder and no All Mail,
// moves to the Archive folder.
func TestMutationSemanticResolverArchivesToTheArchiveFolderWithoutAllMail(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 12)
	message := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 3}, RawID: "11"}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 4}
	store := &mutationResolutionStoreStub{
		messages:     map[string]provider.ProviderMessageRef{"message-001": message},
		destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseArchive: archive},
	}
	resolver, err := newMutationSemanticResolver(store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "resolver-generic-archive", OperationVariant{Kind: "archive", MessageIDs: []string{"message-001"}})
	got, err := resolver.ResolveSignedOperation(context.Background(), principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)})
	if err != nil {
		t.Fatalf("ResolveSignedOperation() = %v", err)
	}
	want := []provider.Operation{{Kind: provider.OperationMove, Move: &provider.MoveOperation{Ref: message, Destination: archive, Archive: true}}}
	if !reflect.DeepEqual(stripOperationIDs(got.Operations), want) || !reflect.DeepEqual(store.specialCalls, []provider.SpecialUse{provider.SpecialUseAll, provider.SpecialUseArchive}) {
		t.Fatalf("operations = %#v, special-use calls = %v", got.Operations, store.specialCalls)
	}
}

// A save_draft whose Drafts mailbox the Node has not observed yet (just
// imported, its first sync still running) is unavailable, asked again
// shortly, not a durable conflict for the operation's idempotency key.
func TestMutationSemanticResolverSaveDraftWaitsForAnUnobservedDraftsMailbox(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 13)
	store := &mutationResolutionStoreStub{err: fmt.Errorf("%w: %w", mail.ErrNotFound, mail.ErrMailboxNotObserved)}
	resolver, err := newMutationSemanticResolver(store, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	rfc5322 := []byte("Message-ID: <unobserved@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody")
	_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "resolver-unobserved", OperationVariant{Kind: "save_draft", DraftID: "unobserved", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))})
	_, err = resolver.ResolveSignedOperation(context.Background(), principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)})
	if !errors.Is(err, mutation.ErrProviderUnavailable) || errors.Is(err, mail.ErrNotFound) {
		t.Fatalf("save_draft to an unobserved Drafts mailbox = %v; want ErrProviderUnavailable (retry), not ErrNotFound (durable conflict)", err)
	}
}

// An archive or move whose destination exists but is not observed yet (its
// first sync is running) is unavailable, asked again shortly: not a durable
// conflict, and not a missing archive (no Archive folder is set up for it).
func TestMutationSemanticResolverArchiveAndMoveWaitForAnUnobservedDestination(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 14)
	message := provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, ExpectedUIDValidity: 3}, RawID: "11"}
	archive := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "Archive", Epoch: 1}, ExpectedUIDValidity: 4}
	tests := []struct {
		name    string
		store   *mutationResolutionStoreStub
		variant OperationVariant
	}{
		{"gmail_all_mail", &mutationResolutionStoreStub{unobserved: map[provider.SpecialUse]bool{provider.SpecialUseAll: true}, destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseArchive: archive}}, OperationVariant{Kind: "archive", MessageIDs: []string{"message-001"}}},
		{"archive_folder", &mutationResolutionStoreStub{unobserved: map[provider.SpecialUse]bool{provider.SpecialUseArchive: true}}, OperationVariant{Kind: "archive", MessageIDs: []string{"message-001"}}},
		{"move", &mutationResolutionStoreStub{unobservedPaths: map[string]bool{"Projects": true}}, OperationVariant{Kind: "move", MessageIDs: []string{"message-001"}, DestinationMailboxPath: "Projects"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			test.store.messages = map[string]provider.ProviderMessageRef{"message-001": message}
			resolver, err := newMutationSemanticResolver(test.store, time.Now)
			if err != nil {
				t.Fatal(err)
			}
			starter := &archiveFolderStarterStub{answer: archivefolder.ErrRefused}
			resolver.archiveFolders = starter
			_, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "resolver-unobserved-"+test.name, test.variant)
			_, err = resolver.ResolveOperationOrdinal(context.Background(), principal, Operation{Unsigned: unsigned, Signature: make([]byte, 64)}, 0)
			if !errors.Is(err, mutation.ErrProviderUnavailable) || errors.Is(err, mail.ErrNotFound) {
				t.Fatalf("%s to an unobserved destination = %v; want ErrProviderUnavailable (retry), not ErrNotFound (durable conflict)", test.name, err)
			}
			if len(starter.begun) != 0 {
				t.Fatalf("an unobserved destination began an Archive folder: %v", starter.begun)
			}
		})
	}
}
