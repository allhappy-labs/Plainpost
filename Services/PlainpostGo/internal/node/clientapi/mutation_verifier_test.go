package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	nodesession "github.com/allhappy-labs/plainpost/services/internal/node/session"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestMutationVerifierRejectsAlternateWireBeforeAuthorityVerification guards
// the canonical-byte idempotency contract. Accepting a decoded equivalent
// would let one signed semantic operation have multiple receipt digests.
func TestMutationVerifierRejectsAlternateWireBeforeAuthorityVerification(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 1)
	canonical, _ := mutationVerifierOperation(t, principal, logical, "canonical-key")
	authority := &mutationTranscriptAuthorityStub{}
	resolver := &mutationResolverStub{result: mutationVerifierResolvedChild(logical)}
	verifier, err := newMutationVerifier(authority, resolver)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := verifier.Preflight(context.Background(), principal, append(canonical, ' ')); err == nil {
		t.Fatal("noncanonical operation was accepted")
	}
	if len(authority.calls) != 0 || len(resolver.calls) != 0 {
		t.Fatalf("alternate wire reached authority/resolver: %#v / %#v", authority.calls, resolver.calls)
	}
}

// TestMutationVerifierBindsAllPrincipalCoordinates guards against a valid
// client signature being replayed under another account, Node, client, or
// trust epoch before durable semantic resolution.
func TestMutationVerifierBindsAllPrincipalCoordinates(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 2)
	cases := []struct {
		name   string
		mutate func(*UnsignedOperation)
	}{
		{"account", func(value *UnsignedOperation) { value.AccountID = "00000000-0000-4000-8000-000000000099" }},
		{"client", func(value *UnsignedOperation) { value.ClientID = "00000000-0000-4000-8000-000000000098" }},
		{"node", func(value *UnsignedOperation) { value.NodeID = "00000000-0000-4000-8000-000000000097" }},
		{"trust epoch", func(value *UnsignedOperation) { value.TrustEpoch = "2" }},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			canonical, unsigned := mutationVerifierOperation(t, principal, logical, "bound-"+test.name)
			test.mutate(&unsigned)
			signed, err := NewSignedOperationV2(unsigned, make([]byte, 64))
			if err != nil {
				t.Fatal(err)
			}
			canonical, err = EncodeOperationV2(signed)
			if err != nil {
				t.Fatal(err)
			}
			authority := &mutationTranscriptAuthorityStub{}
			resolver := &mutationResolverStub{result: mutationVerifierResolvedChild(logical)}
			verifier, err := newMutationVerifier(authority, resolver)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := verifier.Preflight(context.Background(), principal, canonical); err == nil {
				t.Fatal("principal-mismatched operation was accepted")
			}
			if len(authority.calls) != 0 || len(resolver.calls) != 0 {
				t.Fatalf("mismatched operation reached authority/resolver: %#v / %#v", authority.calls, resolver.calls)
			}
		})
	}
}

// TestMutationVerifierUsesFrozenTranscriptAndPassesOnlySemanticOperationToThe
// Resolver catches transcript substitution and prevents provider references
// from becoming a wire-to-provider bypass.
func TestMutationVerifierUsesFrozenTranscriptAndPassesOnlySemanticOperationToTheResolver(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 3)
	canonical, unsigned := mutationVerifierOperation(t, principal, logical, "semantic-key")
	authority := &mutationTranscriptAuthorityStub{}
	resolved := mutationVerifierResolvedChild(logical)
	resolver := &mutationResolverStub{result: resolved}
	verifier, err := newMutationVerifier(authority, resolver)
	if err != nil {
		t.Fatal(err)
	}

	parent, err := verifier.Preflight(context.Background(), principal, canonical)
	wantActor, actorErr := activity.DeviceActor(principal.ClientID, principal.PersonID, activity.Human())
	if actorErr != nil {
		t.Fatal(actorErr)
	}
	wantParent := mutation.VerifiedParent{LogicalMailbox: logical, AuthorityEpoch: 7, IdempotencyKey: "semantic-key", ChildCount: 1, Actor: wantActor}
	if err != nil || parent != wantParent {
		t.Fatalf("Preflight() = %#v, %v; want %#v, nil", parent, err, wantParent)
	}
	got, err := verifier.Resolve(context.Background(), principal, canonical, parent, 0)
	if err != nil || got != resolved {
		t.Fatalf("Resolve() = %#v, %v; want %#v, nil", got, err, resolved)
	}
	wantTranscript, err := OperationTranscriptV2(unsigned)
	if err != nil {
		t.Fatal(err)
	}
	if len(authority.calls) != 1 || authority.calls[0].principal != principal || !bytes.Equal(authority.calls[0].transcript, wantTranscript) || !bytes.Equal(authority.calls[0].signature, make([]byte, 64)) {
		t.Fatalf("authority call = %#v; want exact principal/frozen transcript/signature", authority.calls)
	}
	if len(resolver.calls) != 1 || resolver.calls[0].principal != principal || !reflect.DeepEqual(resolver.calls[0].operation, Operation{Unsigned: unsigned, Signature: make([]byte, 64)}) || resolver.calls[0].ordinal != 0 {
		t.Fatalf("resolver call = %#v; want exact authenticated semantic operation", resolver.calls)
	}
}

// TestMutationVerifierStopsBeforeResolutionWhenCurrentAuthorityRejects makes
// authority a hard gate: no stale, revoked, or wrong-role signature can read
// durable provider references.
func TestMutationVerifierStopsBeforeResolutionWhenCurrentAuthorityRejects(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 4)
	canonical, _ := mutationVerifierOperation(t, principal, logical, "rejected-key")
	authority := &mutationTranscriptAuthorityStub{err: errors.New("signature rejected")}
	resolver := &mutationResolverStub{result: mutationVerifierResolvedChild(logical)}
	verifier, err := newMutationVerifier(authority, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifier.Preflight(context.Background(), principal, canonical); err == nil {
		t.Fatal("authority rejection was accepted")
	}
	if len(authority.calls) != 1 || len(resolver.calls) != 0 {
		t.Fatalf("rejected operation authority/resolver calls = %#v / %#v", authority.calls, resolver.calls)
	}
}

// TestMutationVerifierDeliversEveryClosedSemanticVariantToDurableResolution
// guards the complete protocol family. Provider references are deliberately
// absent from OperationVariant, so each provider command must be derived by
// the durable resolver from these signed semantic IDs alone.
func TestMutationVerifierDeliversEveryClosedSemanticVariantToDurableResolution(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 7)
	read := true
	rfc5322 := []byte("Message-ID: <draft-001@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: draft\r\n\r\nbody")
	cases := []OperationVariant{
		{Kind: "set_read", MessageIDs: []string{"message-001", "message-002"}, Read: &read},
		{Kind: "set_labels", MessageIDs: []string{"message-001", "message-002"}, AddLabelIDs: []string{"label-001"}, RemoveLabelIDs: []string{"label-002"}},
		{Kind: "archive", MessageIDs: []string{"message-001", "message-002"}},
		{Kind: "delete", MessageIDs: []string{"message-001", "message-002"}},
		{Kind: "save_draft", DraftID: "draft-001", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))},
		{Kind: "delete_draft", DraftID: "draft-001", ExpectedRevision: "1"},
		{Kind: "send", DraftID: "draft-001", ExpectedRevision: "1"},
	}
	authority := &mutationTranscriptAuthorityStub{}
	resolver := &mutationResolverStub{result: mutationVerifierResolvedChild(logical)}
	verifier, err := newMutationVerifier(authority, resolver)
	if err != nil {
		t.Fatal(err)
	}
	for index, variant := range cases {
		canonical, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "semantic-variant-"+string(rune('a'+index)), variant)
		parent, err := verifier.Preflight(context.Background(), principal, canonical)
		if err != nil {
			t.Fatalf("variant %q Preflight() = %v", variant.Kind, err)
		}
		for ordinal := 0; ordinal < parent.ChildCount; ordinal++ {
			if _, err := verifier.Resolve(context.Background(), principal, canonical, parent, ordinal); err != nil {
				t.Fatalf("variant %q Resolve(%d) = %v", variant.Kind, ordinal, err)
			}
			call := resolver.calls[len(resolver.calls)-1]
			if call.principal != principal || !reflect.DeepEqual(call.operation, Operation{Unsigned: unsigned, Signature: make([]byte, 64)}) || call.ordinal != ordinal {
				t.Fatalf("variant %q resolver call = %#v; want exact signed operation/ordinal", variant.Kind, call)
			}
		}
	}
	if len(authority.calls) != len(cases) || len(resolver.calls) != 11 {
		t.Fatalf("semantic variants authority/resolver calls = %d/%d; want %d/11", len(authority.calls), len(resolver.calls), len(cases))
	}
	wireVariant := reflect.TypeOf(OperationVariant{})
	for _, forbidden := range []string{"ProviderID", "ProviderMailboxID", "ProviderEpoch", "ProviderMessageID", "Destination"} {
		if _, exposed := wireVariant.FieldByName(forbidden); exposed {
			t.Fatalf("signed operation variant exposes provider routing field %q", forbidden)
		}
	}
}

// TestParseVerifiedDraftV1BuildsOneBoundedDurableComposition fixes the only
// RFC 5322 parsing boundary. The returned VerifiedDraft carries the resolver's
// durable Drafts destination, while the bytes, Message-ID, and SMTP envelope
// later used for append/send are all copied from this one parse.
func TestParseVerifiedDraftV1BuildsOneBoundedDurableComposition(t *testing.T) {
	logical := mutationVerifierMailbox(t, 8)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 97}, ExpectedUIDValidity: 17}
	rfc5322 := []byte("Message-ID: <draft-parser@example.test>\r\nFrom: Sender <sender@example.test>\r\nTo: Recipient <recipient@example.test>\r\nCc: Copy <copy@example.test>\r\nSubject: exact subject\r\nIn-Reply-To: <parent@example.test>\r\nReferences: <root@example.test> <parent@example.test>\r\n\r\nexact body")
	variant := OperationVariant{Kind: "save_draft", DraftID: "draft-parser", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))}
	parsed, err := parseVerifiedDraftV1(logical, variant, destination, time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256(rfc5322)
	wantDraft := mail.Draft{
		ID:             "draft-parser",
		Revision:       1,
		LogicalMailbox: logical,
		Subject:        "exact subject",
		Body:           "exact body",
		From:           []mail.Address{{DisplayName: "Sender", Mailbox: "sender@example.test"}},
		To:             []mail.Address{{DisplayName: "Recipient", Mailbox: "recipient@example.test"}},
		CC:             []mail.Address{{DisplayName: "Copy", Mailbox: "copy@example.test"}},
		RFCMessageID:   "<draft-parser@example.test>",
		RFC5322:        rfc5322,
		ContentDigest:  digest[:],
		InReplyTo:      []string{"<parent@example.test>"},
		References:     []string{"<root@example.test>", "<parent@example.test>"},
	}
	if parsed.Action != mutation.DraftSave || parsed.DraftsDestination != destination || parsed.ExpectedRevision != 0 || !reflect.DeepEqual(parsed.Draft.ID, wantDraft.ID) || parsed.Draft.Revision != wantDraft.Revision || parsed.Draft.LogicalMailbox != wantDraft.LogicalMailbox || parsed.Draft.Subject != wantDraft.Subject || parsed.Draft.Body != wantDraft.Body || !reflect.DeepEqual(parsed.Draft.From, wantDraft.From) || !reflect.DeepEqual(parsed.Draft.To, wantDraft.To) || !reflect.DeepEqual(parsed.Draft.CC, wantDraft.CC) || len(parsed.Draft.BCC) != 0 || !reflect.DeepEqual(parsed.Draft.InReplyTo, wantDraft.InReplyTo) || !reflect.DeepEqual(parsed.Draft.References, wantDraft.References) || parsed.Draft.RFCMessageID != wantDraft.RFCMessageID || !bytes.Equal(parsed.Draft.RFC5322, wantDraft.RFC5322) || !bytes.Equal(parsed.Draft.ContentDigest, wantDraft.ContentDigest) {
		t.Fatalf("parsed verified draft = %#v; want complete durable RFC composition %#v and destination %v", parsed, wantDraft, destination)
	}
}

func TestParseVerifiedDraftV1RejectsUnsafeRFC5322BeforeAnyDurableProviderWork(t *testing.T) {
	logical := mutationVerifierMailbox(t, 9)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 97}, ExpectedUIDValidity: 17}
	valid := func(rfc5322 []byte) OperationVariant {
		return OperationVariant{Kind: "save_draft", DraftID: "draft-invalid", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))}
	}
	cases := []struct {
		name  string
		value OperationVariant
	}{
		{"malformed headers", valid([]byte("Message-ID: <draft@example.test>\r\ninvalid header\r\n\r\nbody"))},
		{"missing message id", valid([]byte("From: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody"))},
		{"duplicate message id", valid([]byte("Message-ID: <one@example.test>\r\nMessage-ID: <two@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody"))},
		{"multiple at message id", valid([]byte("Message-ID: <a@b@c>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody"))},
		{"unusable from", valid([]byte("Message-ID: <draft@example.test>\r\nFrom: not-an-address\r\nTo: recipient@example.test\r\n\r\nbody"))},
		{"multiple from mailboxes", valid([]byte("Message-ID: <draft@example.test>\r\nFrom: one@example.test, two@example.test\r\nTo: recipient@example.test\r\n\r\nbody"))},
		{"missing recipient", valid([]byte("Message-ID: <draft@example.test>\r\nFrom: sender@example.test\r\n\r\nbody"))},
		{"Bcc cannot be persisted then byte-for-byte submitted", valid([]byte("Message-ID: <draft@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nBcc: blind@example.test\r\n\r\nbody"))},
		{"duplicate canonical recipient", valid([]byte("Message-ID: <draft@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@Example.test, recipient@example.test\r\n\r\nbody"))},
		{"duplicate recipient across To and Cc", valid([]byte("Message-ID: <draft@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nCc: recipient@EXAMPLE.test\r\n\r\nbody"))},
		{"header bound", valid([]byte("Message-ID: <draft@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nX-Bounded: " + strings.Repeat("x", 96<<10) + "\r\n\r\nbody"))},
		{"RFC bound", valid(bytes.Repeat([]byte{'x'}, maxRFC5322Bytes+1))},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			if _, err := parseVerifiedDraftV1(logical, test.value, destination, time.Now().UTC()); err == nil {
				t.Fatal("unsafe RFC 5322 draft was accepted")
			}
		})
	}
}

func TestParseVerifiedDraftV1CarriesBccOnlyInDerivedEnvelope(t *testing.T) {
	logical := mutationVerifierMailbox(t, 89)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 97}, ExpectedUIDValidity: 17}
	rfc5322 := []byte("Message-ID: <bcc-envelope@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody")
	variant := OperationVariant{Kind: "save_draft", DraftID: "bcc-envelope", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322)), BCC: []string{"blind@example.test"}}
	parsed, err := parseVerifiedDraftV1(logical, variant, destination, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if len(parsed.Draft.BCC) != 1 || parsed.Draft.BCC[0].Mailbox != "blind@example.test" {
		t.Fatalf("derived Bcc envelope = %#v; want one blind recipient", parsed.Draft.BCC)
	}
	if bytes.Contains(parsed.Draft.RFC5322, []byte("Bcc:")) {
		t.Fatal("Bcc recipient was disclosed in RFC5322 source")
	}
}

func TestParseVerifiedDraftV1MatchesSharedBccVectors(t *testing.T) {
	var vectors struct {
		Accepted []struct {
			Name               string   `json:"name"`
			RFC                string   `json:"rfc5322"`
			BCC                []string `json:"bcc"`
			EnvelopeRecipients []string `json:"envelopeRecipients"`
		} `json:"accepted"`
		Rejected []struct {
			Name string   `json:"name"`
			RFC  string   `json:"rfc5322"`
			BCC  []string `json:"bcc"`
		} `json:"rejected"`
	}
	loadFixture(t, "bcc-v1.json", &vectors)
	logical := mutationVerifierMailbox(t, 91)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 97}, ExpectedUIDValidity: 17}
	for _, vector := range vectors.Accepted {
		variant := OperationVariant{Kind: "save_draft", DraftID: vector.Name, ExpectedRevision: "0", RFC5322: []byte(vector.RFC), RFC5322Bytes: uint32(len(vector.RFC)), BCC: vector.BCC}
		parsed, err := parseVerifiedDraftV1(logical, variant, destination, time.Now().UTC())
		if err != nil {
			t.Errorf("shared accepted vector %q rejected: %v", vector.Name, err)
			continue
		}
		got := make([]string, 0, len(parsed.Draft.To)+len(parsed.Draft.CC)+len(parsed.Draft.BCC))
		for _, address := range parsed.Draft.To {
			got = append(got, address.Mailbox)
		}
		for _, address := range parsed.Draft.CC {
			got = append(got, address.Mailbox)
		}
		for _, address := range parsed.Draft.BCC {
			got = append(got, address.Mailbox)
		}
		if !reflect.DeepEqual(got, vector.EnvelopeRecipients) {
			t.Errorf("shared accepted vector %q envelope = %#v, want %#v", vector.Name, got, vector.EnvelopeRecipients)
		}
	}
	for _, vector := range vectors.Rejected {
		variant := OperationVariant{Kind: "save_draft", DraftID: vector.Name, ExpectedRevision: "0", RFC5322: []byte(vector.RFC), RFC5322Bytes: uint32(len(vector.RFC)), BCC: vector.BCC}
		if _, err := parseVerifiedDraftV1(logical, variant, destination, time.Now().UTC()); err == nil {
			t.Errorf("shared rejected vector %q was accepted", vector.Name)
		}
	}
	visible := make([]string, 256)
	for index := range visible {
		visible[index] = fmt.Sprintf("recipient%d@example.test", index)
	}
	rfc5322 := []byte("Message-ID: <aggregate-over-limit@example.test>\r\nFrom: sender@example.test\r\nTo: " + strings.Join(visible, ", ") + "\r\nSubject: aggregate\r\n\r\nbody\r\n")
	variant := OperationVariant{Kind: "save_draft", DraftID: "aggregate-over-limit", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322)), BCC: []string{"blind@example.test"}}
	if _, err := parseVerifiedDraftV1(logical, variant, destination, time.Now().UTC()); err == nil {
		t.Fatal("256 visible plus one Bcc recipient exceeded aggregate limit was accepted")
	}

	// The vector file is intentionally decoded through encoding/json here so a
	// malformed or accidentally reshaped fixture cannot silently become a
	// Swift-only contract.
	if raw, err := json.Marshal(vectors); err != nil || len(raw) == 0 {
		t.Fatal("shared Bcc vectors did not round-trip as JSON")
	}
}

func TestDecodeOperationV1RejectsExplicitEmptyBccWhileOmittingLegacyEmpty(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 92)
	rfc5322 := []byte("Message-ID: <explicit-empty@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody\r\n")
	canonical, _ := mutationVerifierOperationWithVariant(t, principal, logical, "explicit-empty", OperationVariant{Kind: "save_draft", DraftID: "explicit-empty", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322)), BCC: []string{"blind@example.test"}})
	if !bytes.Contains(canonical, []byte(`"bcc":["blind@example.test"]`)) {
		t.Fatal("non-empty Bcc was omitted from canonical operation")
	}
	empty := bytes.Replace(canonical, []byte(`"bcc":["blind@example.test"]`), []byte(`"bcc":[]`), 1)
	if _, err := DecodeOperationV2(empty); err == nil {
		t.Fatal("explicit empty Bcc was accepted")
	}
}

// The SMTP provider preserves a local-part exactly while normalizing only the
// domain for duplicate comparison. Draft parsing must derive the same envelope
// so a case-sensitive mailbox is never rewritten before its exact RFC bytes
// are submitted.
func TestParseVerifiedDraftV1PreservesLocalPartCaseInDerivedEnvelope(t *testing.T) {
	logical := mutationVerifierMailbox(t, 90)
	destination := provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "[Gmail]/Drafts", Epoch: 97}, ExpectedUIDValidity: 17}
	rfc5322 := []byte("Message-ID: <case-envelope@example.test>\r\nFrom: Sender <Local.Part@EXAMPLE.test>\r\nTo: First <Rcpt.Local@EXAMPLE.test>, Second <RCPT.Local@example.test>\r\nCc: Copy <Copy.Local@EXAMPLE.test>\r\n\r\nbody")
	variant := OperationVariant{Kind: "save_draft", DraftID: "case-envelope", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))}
	parsed, err := parseVerifiedDraftV1(logical, variant, destination, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := parsed.Draft.From[0].Mailbox, "Local.Part@example.test"; got != want {
		t.Fatalf("derived envelope From = %q; want exact local-part with normalized domain %q", got, want)
	}
	if got, want := []string{parsed.Draft.To[0].Mailbox, parsed.Draft.To[1].Mailbox, parsed.Draft.CC[0].Mailbox}, []string{"Rcpt.Local@example.test", "RCPT.Local@example.test", "Copy.Local@example.test"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("derived recipient envelope = %#v; want %#v", got, want)
	}
	duplicate := variant
	duplicate.RFC5322 = []byte("Message-ID: <case-duplicate@example.test>\r\nFrom: Sender <Local.Part@example.test>\r\nTo: First <Rcpt.Local@EXAMPLE.test>, Duplicate <Rcpt.Local@example.test>\r\n\r\nbody")
	duplicate.RFC5322Bytes = uint32(len(duplicate.RFC5322))
	if _, err := parseVerifiedDraftV1(logical, duplicate, destination, time.Now().UTC()); err == nil {
		t.Fatal("same local-part with domain-only case variation was accepted twice")
	}
}

// The public adapter must not let a malformed signed save reach the child
// journal. This exercises the actual clientapi verifier/parser into the
// mutation service, then repeats the exact canonical request to prove the
// deterministic parent conflict is terminal rather than a pending replay hole.
func TestClientMutationMalformedSaveMessageIDTerminalizesParentBeforeChildJournal(t *testing.T) {
	repository, account, logical := liveClientMutationRepository(t)
	principal := mutationVerifierPrincipal(t)
	if principal.AccountID != account {
		t.Fatalf("test principal account = %s; want repository account %s", principal.AccountID, account)
	}
	rfc5322 := []byte("Message-ID: <a@b@c>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\n\r\nbody")
	canonical, unsigned := mutationVerifierOperationWithVariant(t, principal, logical, "malformed-save-message-id", OperationVariant{Kind: "save_draft", DraftID: "malformed-save", ExpectedRevision: "0", RFC5322: rfc5322, RFC5322Bytes: uint32(len(rfc5322))})
	resolverStore := &mutationResolutionStoreStub{destinations: map[provider.SpecialUse]provider.MailboxRef{provider.SpecialUseDrafts: {Logical: logical, Provider: mail.ProviderMailbox{ID: "DRAFTS", Epoch: 1}, ExpectedUIDValidity: 17}}}
	semantic, err := newMutationSemanticResolver(resolverStore, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	verifier, err := newMutationVerifier(&mutationTranscriptAuthorityStub{}, semantic)
	if err != nil {
		t.Fatal(err)
	}
	providerSession := &malformedDraftFlowProviderSession{}
	owner, err := nodesession.New(logical, providerSession)
	if err != nil {
		t.Fatal(err)
	}
	mutations, err := mutation.New(repository, account, verifier, []*nodesession.Owner{owner}, malformedDraftFlowCleanup{})
	if err != nil {
		t.Fatal(err)
	}
	service := &Service{mutations: mutations}
	for attempt := 0; attempt < 2; attempt++ {
		got, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
		if err != nil || got != (MutationResult{IdempotencyKey: unsigned.IdempotencyKey, State: "conflicted"}) {
			t.Fatalf("ApplyMutation attempt %d = %#v, %v; want terminal conflicted result", attempt+1, got, err)
		}
	}
	if len(resolverStore.specialCalls) != 1 || providerSession.calls != 0 {
		t.Fatalf("malformed save reached resolver/provider after terminal replay: special=%#v provider=%d", resolverStore.specialCalls, providerSession.calls)
	}
	parent, err := repository.RecordOperation(context.Background(), account, mail.Operation{ID: unsigned.IdempotencyKey, Digest: mail.Digest(canonical), SignerDeviceID: principal.ClientID, SignerTrustEpoch: principal.TrustEpoch})
	if err != nil || parent.State != mail.OperationConflicted {
		t.Fatalf("malformed save parent receipt = %#v, %v; want terminal conflicted", parent, err)
	}
}

// TestClientMutationUsesOnlyTheDurableMutationService guards the public
// adapter boundary. The client service may map its safe result, but it must
// forward byte-identical canonical input only to mutation.Service.Apply.
func TestClientMutationUsesOnlyTheDurableMutationService(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 5)
	canonical, unsigned := mutationVerifierOperation(t, principal, logical, "public-adapter-key")
	applier := &mutationApplierStub{outcome: provider.OperationOutcome{State: provider.OutcomeApplied, Code: provider.CodeApplied, SentCopy: provider.SentCopyNotApplicable}}
	service := &Service{mutations: applier}

	result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
	if err != nil || result != (MutationResult{IdempotencyKey: unsigned.IdempotencyKey, State: "applied"}) {
		t.Fatalf("ApplyMutation() = %#v, %v; want applied public result", result, err)
	}
	if len(applier.calls) != 1 || applier.calls[0].principal != principal || !bytes.Equal(applier.calls[0].canonical, canonical) {
		t.Fatalf("mutation apply input = %#v; want byte-identical canonical operation", applier.calls)
	}
	publicResult := reflect.TypeOf(MutationResult{})
	for _, forbidden := range []string{"ProviderReference", "ProviderCode", "ProviderMailbox", "DestinationRawID", "Reconciliation"} {
		if _, exposed := publicResult.FieldByName(forbidden); exposed {
			t.Fatalf("public MutationResult exposes provider detail %q", forbidden)
		}
	}
}

// TestClientMutationPreservesPendingAndTerminalSafeStates prevents provider
// codes, references, and reconciliation detail from crossing the public API.
func TestClientMutationPreservesOnlyFrozenSafeStates(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 6)
	canonical, unsigned := mutationVerifierOperation(t, principal, logical, "state-adapter-key")
	cases := []struct {
		name    string
		outcome provider.OperationOutcome
		err     error
		want    string
		problem NodeSyncProblem
	}{
		{"in progress", provider.OperationOutcome{}, mutation.ErrInProgress, "pending", ""},
		{"reconciling", provider.OperationOutcome{}, mutation.ErrReconciliationRequired, "pending", ""},
		{"unauthorized", provider.OperationOutcome{}, mutation.ErrUnauthorized, "", ProblemUnauthorized},
		{"conflict", provider.OperationOutcome{}, mutation.ErrConflict, "", ProblemConflict},
		{"conflicted", provider.OperationOutcome{State: provider.OutcomeConflicted, Code: provider.CodePreconditionFailed, SentCopy: provider.SentCopyNotApplicable}, nil, "conflicted", ""},
		{"rejected", provider.OperationOutcome{State: provider.OutcomeRejected, Code: provider.CodePermissionDenied, SentCopy: provider.SentCopyNotApplicable}, nil, "rejected", ""},
		{"delivery uncertain", provider.OperationOutcome{State: provider.OutcomeDeliveryUncertain, Code: provider.CodeAcceptanceUnknown, SentCopy: provider.SentCopyUnknown}, nil, "delivery_uncertain", ""},
		{"unavailable", provider.OperationOutcome{}, mutation.ErrProviderUnavailable, "", ProblemUnavailable},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			service := &Service{mutations: &mutationApplierStub{outcome: test.outcome, err: test.err}}
			result, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: canonical})
			if test.problem != "" {
				if ProblemCategory(err) != test.problem {
					t.Fatalf("ApplyMutation() problem = %q, err=%v; want %q", ProblemCategory(err), err, test.problem)
				}
				return
			}
			want := MutationResult{IdempotencyKey: unsigned.IdempotencyKey, State: test.want}
			if err != nil || result != want {
				t.Fatalf("ApplyMutation() = %#v, %v; want %#v, nil", result, err, want)
			}
		})
	}
}

// TestClientMutationRejectsMalformedInputBeforeAnyDurableCall makes the wire
// decoder the first public gate; malformed input cannot create a receipt.
func TestClientMutationRejectsMalformedInputBeforeAnyDurableCall(t *testing.T) {
	principal := mutationVerifierPrincipal(t)
	applier := &mutationApplierStub{}
	service := &Service{mutations: applier}
	if _, err := service.ApplyMutation(context.Background(), principal, MutationRequest{CanonicalOperation: []byte("not a node-sync operation")}); ProblemCategory(err) != ProblemInvalidRequest {
		t.Fatalf("malformed ApplyMutation() = %v / %q; want invalid request", err, ProblemCategory(err))
	}
	if len(applier.calls) != 0 {
		t.Fatalf("malformed operation reached mutation service: %#v", applier.calls)
	}
}

type mutationTranscriptCall struct {
	principal             sessionauth.Principal
	transcript, signature []byte
}

type mutationTranscriptAuthorityStub struct {
	calls []mutationTranscriptCall
	err   error
}

func (stub *mutationTranscriptAuthorityStub) VerifyNodeSyncMutation(_ context.Context, principal sessionauth.Principal, transcript, signature []byte) error {
	stub.calls = append(stub.calls, mutationTranscriptCall{principal: principal, transcript: append([]byte(nil), transcript...), signature: append([]byte(nil), signature...)})
	return stub.err
}

type mutationResolverCall struct {
	principal sessionauth.Principal
	operation Operation
	ordinal   int
}

type mutationResolverStub struct {
	calls  []mutationResolverCall
	result mutation.ResolvedChild
	err    error
}

func (stub *mutationResolverStub) ResolveOperationOrdinal(_ context.Context, principal sessionauth.Principal, operation Operation, ordinal int) (mutation.ResolvedChild, error) {
	stub.calls = append(stub.calls, mutationResolverCall{principal: principal, operation: operation, ordinal: ordinal})
	result := stub.result
	result.Ordinal = ordinal
	return result, stub.err
}

type mutationApplierStub struct {
	calls   []mutationApplyCall
	outcome provider.OperationOutcome
	err     error
}

type mutationApplyCall struct {
	principal sessionauth.Principal
	canonical []byte
}

func (stub *mutationApplierStub) Apply(_ context.Context, principal sessionauth.Principal, canonical []byte) (provider.OperationOutcome, error) {
	stub.calls = append(stub.calls, mutationApplyCall{principal: principal, canonical: append([]byte(nil), canonical...)})
	return stub.outcome, stub.err
}

func mutationVerifierPrincipal(t *testing.T) sessionauth.Principal {
	t.Helper()
	account, err := identity.ParseAccountID("00000000-0000-4000-8000-000000000011")
	if err != nil {
		t.Fatal(err)
	}
	client, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000012")
	if err != nil {
		t.Fatal(err)
	}
	node, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000013")
	if err != nil {
		t.Fatal(err)
	}
	epoch, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	return sessionauth.Principal{AccountID: account, ClientID: client, NodeID: node, TrustEpoch: epoch}
}

func mutationVerifierMailbox(t *testing.T, fill byte) identity.LogicalMailboxID {
	t.Helper()
	raw := bytes.Repeat([]byte{fill}, 32)
	mailbox, err := identity.NewLogicalMailboxID(raw)
	if err != nil {
		t.Fatal(err)
	}
	return mailbox
}

func mutationVerifierOperation(t *testing.T, principal sessionauth.Principal, logical identity.LogicalMailboxID, key string) ([]byte, UnsignedOperation) {
	t.Helper()
	read := true
	return mutationVerifierOperationWithVariant(t, principal, logical, key, OperationVariant{Kind: "set_read", MessageIDs: []string{"message-001"}, Read: &read})
}

func mutationVerifierOperationWithVariant(t *testing.T, principal sessionauth.Principal, logical identity.LogicalMailboxID, key string, variant OperationVariant) ([]byte, UnsignedOperation) {
	t.Helper()
	unsigned, err := NewUnsignedOperationV2(UnsignedOperation{Actor: activity.Human(),
		AccountID: principal.AccountID.String(), AuthorityEpoch: "7", ClientID: principal.ClientID.String(), IdempotencyKey: key,
		IssuedAt: "2026-08-20T12:34:56Z", LogicalMailboxID: logical, NodeID: principal.NodeID.String(), TrustEpoch: "1",
		Variant: variant,
	})
	if err != nil {
		t.Fatal(err)
	}
	signed, err := NewSignedOperationV2(unsigned, make([]byte, 64))
	if err != nil {
		t.Fatal(err)
	}
	canonical, err := EncodeOperationV2(signed)
	if err != nil {
		t.Fatal(err)
	}
	return canonical, unsigned
}

func mutationVerifierResolvedChild(logical identity.LogicalMailboxID) mutation.ResolvedChild {
	return mutation.ResolvedChild{Operation: provider.Operation{ID: "provider-child", Kind: provider.OperationSetFlags, SetFlags: &provider.SetFlagsOperation{
		Ref: provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 99}}, RawID: "raw-provider-only"},
		Add: []provider.MessageFlag{provider.FlagSeen},
	}}}
}

func liveClientMutationRepository(t *testing.T) (*postgres.Repository, identity.AccountID, identity.LogicalMailboxID) {
	t.Helper()
	databaseURL := os.Getenv("TEST_POSTGRES_URL")
	if databaseURL == "" {
		if os.Getenv("PLAINPOST_REQUIRE_LIVE_POSTGRES") == "1" {
			t.Fatal("TEST_POSTGRES_URL is required when PLAINPOST_REQUIRE_LIVE_POSTGRES=1")
		}
		t.Skip("TEST_POSTGRES_URL is required for live PostgreSQL tests")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("clientapi_mutation_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		admin.Close()
		t.Fatal(err)
	}
	parsed, err := url.Parse(databaseURL)
	if err != nil {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	repository, err := postgres.Open(ctx, parsed.String())
	if err != nil {
		_, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
		t.Fatal(err)
	}
	repository.SetContentSealer(contentseal.New(testContentKeys, repository.TenantOf))
	t.Cleanup(func() {
		repository.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if err := repository.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	principal := mutationVerifierPrincipal(t)
	logical := mutationVerifierMailbox(t, 91)
	if err := repository.EnsureAccount(ctx, principal.AccountID); err != nil {
		t.Fatal(err)
	}
	if err := repository.EnsureProviderMailbox(ctx, principal.AccountID, logical, "DRAFTS", 1); err != nil {
		t.Fatal(err)
	}
	return repository, principal.AccountID, logical
}

type malformedDraftFlowCleanup struct{}

func (malformedDraftFlowCleanup) EnsureDraftCleanup(context.Context, identity.AccountID, mail.DraftID, mutation.DraftCleanupExpectation) error {
	return errors.New("malformed save reached draft cleanup")
}

type malformedDraftFlowProviderSession struct{ calls int }

func (*malformedDraftFlowProviderSession) DiscoverMailboxes(context.Context) (provider.MailboxCatalog, error) {
	return provider.MailboxCatalog{}, errors.New("not used")
}
func (*malformedDraftFlowProviderSession) Synchronize(context.Context, provider.SyncRequest) (provider.SyncPage, error) {
	return provider.SyncPage{}, errors.New("not used")
}
func (*malformedDraftFlowProviderSession) FetchPart(context.Context, provider.PartRequest) (provider.FetchedPart, error) {
	return nil, errors.New("not used")
}
func (session *malformedDraftFlowProviderSession) Apply(context.Context, provider.Operation) (provider.OperationOutcome, error) {
	session.calls++
	return provider.OperationOutcome{}, errors.New("malformed save reached provider")
}
func (*malformedDraftFlowProviderSession) WaitForChange(context.Context, provider.ChangeRequest) (provider.ChangeSignal, error) {
	return provider.ChangeSignal{}, errors.New("not used")
}
func (*malformedDraftFlowProviderSession) Capabilities() provider.ProviderCapabilities {
	return provider.ProviderCapabilities{
		Provider: provider.ProviderGmail, Authentication: provider.AuthenticationOAuthBearer,
		IMAPTransport: provider.TransportImplicitTLS, SMTPTransport: provider.TransportImplicitTLS,
		ChangeMode: provider.ChangeIdle, MoveMode: provider.MoveNative, DeleteMode: provider.DeleteGmailTrash,
		LabelMode: provider.LabelGmailLabels, AppendMode: provider.AppendWithUID, SentPolicy: provider.SentProviderManaged,
	}
}
func (*malformedDraftFlowProviderSession) Close() error { return nil }
