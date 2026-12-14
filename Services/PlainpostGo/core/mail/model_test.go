package mail

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail/vocabulary"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestDeliveryUncertainRequiresExplicitReconciliation(t *testing.T) {
	if OperationPending.CanTransition(OperationApplied, true) {
		t.Fatal("initial transition accepted reconciliation marker")
	}
	if OperationDeliveryUncertain.CanTransition(OperationApplied, false) {
		t.Fatal("delivery uncertainty became retryable without reconciliation")
	}
	if !OperationDeliveryUncertain.CanTransition(OperationApplied, true) {
		t.Fatal("explicit reconciliation could not resolve delivery uncertainty")
	}
}

func TestPendingOperationTransitionValidationRejectsReconciliation(t *testing.T) {
	if err := ValidateOperationTransition(OperationApplied, true, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("pending -> applied with reconciled=true = %v, want ErrConflict", err)
	}
}

// Recovery evidence is durable typed data, not a delimiter-encoded string.
// Its exact RFC Message-ID acceptance is shared with Task 4's provider
// contract, while mailbox/raw provider identities retain their full bounded
// identifier range without being squeezed through a synthetic prefix cap.
func TestRecoveryEvidenceUsesClosedStructuredTask4BoundedCoordinates(t *testing.T) {
	maxMessageID := "<" + strings.Repeat("m", 994) + "@d>"
	message := RecoveryEvidence{Kind: RecoveryEvidenceKindMessageID, MessageID: maxMessageID}
	if err := message.Validate(); err != nil {
		t.Fatalf("maximal message recovery evidence = %v", err)
	}
	encoded, err := EncodeRecoveryEvidence(message)
	if err != nil {
		t.Fatalf("EncodeRecoveryEvidence(message) = %v", err)
	}
	if encoded.Kind != RecoveryEvidenceKindMessageID || encoded.MessageID == nil || *encoded.MessageID != maxMessageID || encoded.ProviderMailboxID != nil || encoded.RawID != nil {
		t.Fatalf("encoded message evidence = %#v, want closed message-id shape", encoded)
	}
	decoded, err := DecodeRecoveryEvidence(encoded)
	if err != nil || decoded != message {
		t.Fatalf("DecodeRecoveryEvidence(message) = %#v, %v; want %#v", decoded, err, message)
	}

	membership := RecoveryEvidence{
		Kind:              RecoveryEvidenceKindMembership,
		ProviderMailboxID: strings.Repeat("I", maxIdentifierBytes),
		ProviderEpoch:     17,
		RawID:             strings.Repeat("R", maxIdentifierBytes),
	}
	if err := membership.Validate(); err != nil {
		t.Fatalf("maximal membership recovery evidence = %v", err)
	}
	encoded, err = EncodeRecoveryEvidence(membership)
	if err != nil {
		t.Fatalf("EncodeRecoveryEvidence(membership) = %v", err)
	}
	if encoded.Kind != RecoveryEvidenceKindMembership || encoded.MessageID != nil || encoded.ProviderMailboxID == nil || encoded.ProviderEpoch == nil || encoded.RawID == nil || *encoded.ProviderMailboxID != membership.ProviderMailboxID || *encoded.ProviderEpoch != membership.ProviderEpoch || *encoded.RawID != membership.RawID {
		t.Fatalf("encoded membership evidence = %#v, want closed membership shape", encoded)
	}
	decoded, err = DecodeRecoveryEvidence(encoded)
	if err != nil || decoded != membership {
		t.Fatalf("DecodeRecoveryEvidence(membership) = %#v, %v; want %#v", decoded, err, membership)
	}

	for _, evidence := range []RecoveryEvidence{
		{},
		{Kind: RecoveryEvidenceKind("unknown"), MessageID: "<valid@example.test>"},
		{Kind: RecoveryEvidenceKindMessageID, MessageID: "message-id:<valid@example.test>"},
		{Kind: RecoveryEvidenceKindMessageID, MessageID: "<a@b@c>"},
		{Kind: RecoveryEvidenceKindMessageID, MessageID: "<valid@example.test>", RawID: "forbidden"},
		{Kind: RecoveryEvidenceKindMembership, MessageID: "<forbidden@example.test>", ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: "42"},
		{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", RawID: "42"},
		{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: strings.Repeat("I", maxIdentifierBytes+1), ProviderEpoch: 1, RawID: "42"},
		{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 1, RawID: strings.Repeat("R", maxIdentifierBytes+1)},
	} {
		if !errors.Is(evidence.Validate(), ErrConflict) {
			t.Fatalf("RecoveryEvidence(%#v).Validate() = %v, want ErrConflict", evidence, evidence.Validate())
		}
	}

	for _, fields := range []RecoveryEvidenceFields{
		{Kind: RecoveryEvidenceKindMessageID},
		{Kind: RecoveryEvidenceKindMessageID, MessageID: stringPointer("<valid@example.test>"), RawID: stringPointer("forbidden")},
		{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: stringPointer("INBOX"), ProviderEpoch: uint64Pointer(1)},
		{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: stringPointer("INBOX"), RawID: stringPointer("42")},
		{Kind: RecoveryEvidenceKind("unknown"), MessageID: stringPointer("<valid@example.test>")},
	} {
		if _, err := DecodeRecoveryEvidence(fields); !errors.Is(err, ErrConflict) {
			t.Fatalf("DecodeRecoveryEvidence(%#v) = %v, want ErrConflict", fields, err)
		}
	}
}

func stringPointer(value string) *string { return &value }
func uint64Pointer(value uint64) *uint64 { return &value }

func TestProviderMailboxValidationNormalizesInvalidInputs(t *testing.T) {
	for _, provider := range []ProviderMailbox{
		{},
		{ID: "inbox", Epoch: 0},
		{ID: string(make([]byte, 513)), Epoch: 1},
	} {
		if !errors.Is(provider.Validate(), ErrConflict) {
			t.Fatalf("ProviderMailbox(%+v).Validate() must normalize to ErrConflict", provider)
		}
	}
}

func TestDraftPreservesFullVersionedCompositionAndRejectsUnsafeStates(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	rfc5322 := []byte("Message-ID: <draft@example.test>\r\nFrom: sender@example.test\r\nTo: recipient@example.test\r\nSubject: draft\r\n\r\nexact persisted body")
	contentDigest := Digest(rfc5322)
	attachmentDigest := Digest([]byte("blob"))
	draft := Draft{
		ID: "draft", Revision: 2, Subject: "draft", Body: "exact persisted body", MarkdownBody: "**exact persisted body**", UpdatedAt: time.Now().UTC(),
		LogicalMailbox: logical,
		From:           []Address{{Mailbox: "sender@example.test"}},
		To:             []Address{{DisplayName: "Recipient", Mailbox: "recipient@example.test"}},
		RFCMessageID:   "<draft@example.test>",
		RFC5322:        rfc5322,
		ContentDigest:  contentDigest[:],
		SourceThreadID: "thread",
		InReplyTo:      []string{"<parent@example.test>"},
		References:     []string{"<root@example.test>", "<parent@example.test>"},
		ProviderRef: &DraftProviderReference{
			Mailbox: ProviderMailbox{ID: "Drafts", Epoch: 3}, RawID: "77",
		},
		SyncState:   DraftAppended,
		Attachments: []Attachment{{PartID: "1", Filename: "note.txt", MIME: "text/plain", Size: 4, ContentDigest: attachmentDigest[:], Hydrated: true}},
	}
	if err := draft.Validate(1); err != nil {
		t.Fatalf("full Draft.Validate() = %v", err)
	}
	bad := draft
	differentDigest := Digest([]byte("different"))
	bad.ContentDigest = differentDigest[:]
	if !errors.Is(bad.Validate(1), ErrConflict) {
		t.Fatal("Draft.Validate() accepted mismatched RFC5322 content digest")
	}
	bad = draft
	bad.ProviderRef = &DraftProviderReference{Mailbox: ProviderMailbox{ID: "Other", Epoch: 0}, RawID: "77"}
	if !errors.Is(bad.Validate(1), ErrConflict) {
		t.Fatal("Draft.Validate() accepted an invalid provider authority epoch")
	}
	bad = draft
	bad.SyncState = DraftDeleted
	if !errors.Is(bad.Validate(1), ErrConflict) {
		t.Fatal("Draft.Validate() accepted deleted state without a durable tombstone timestamp")
	}
}

func TestDraftValidateUsesAggregateEnvelopeRecipientContract(t *testing.T) {
	base := Draft{ID: "draft", Revision: 1, UpdatedAt: time.Now().UTC()}
	for _, tc := range []struct {
		name string
		to   int
		bcc  int
		want bool
	}{
		{name: "bcc-only", bcc: 1, want: true},
		{name: "empty", want: false},
		{name: "aggregate-over-limit", to: maxRecipients, bcc: 1, want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			draft := base
			draft.To = make([]Address, tc.to)
			draft.BCC = make([]Address, tc.bcc)
			for index := range draft.To {
				draft.To[index].Mailbox = fmt.Sprintf("to-%d@example.test", index)
			}
			for index := range draft.BCC {
				draft.BCC[index].Mailbox = fmt.Sprintf("bcc-%d@example.test", index)
			}
			if got := draft.Validate(0); (got == nil) != tc.want {
				t.Fatalf("Draft.Validate() = %v, want accepted=%t", got, tc.want)
			}
		})
	}
}

func TestTextProjectionValuesRejectPostgreSQLIncompatibleEncoding(t *testing.T) {
	invalidUTF8 := string([]byte{0xff})
	for _, provider := range []ProviderMailbox{
		{ID: "inbox\x00archive", Epoch: 1},
		{ID: invalidUTF8, Epoch: 1},
	} {
		if !errors.Is(provider.Validate(), ErrConflict) {
			t.Fatalf("ProviderMailbox(%q).Validate() = %v, want ErrConflict", provider.ID, provider.Validate())
		}
	}
	for _, message := range []Message{
		{ID: "message", ThreadID: "thread", Subject: "subject\x00", ReceivedAt: time.Now().UTC()},
		{ID: "message", ThreadID: "thread", Body: invalidUTF8, ReceivedAt: time.Now().UTC()},
	} {
		if !errors.Is(message.Validate(), ErrConflict) {
			t.Fatalf("Message.Validate() = %v, want ErrConflict for PostgreSQL-incompatible text", message.Validate())
		}
	}
}

func TestMessageSearchDocumentBoundsEveryRequiredField(t *testing.T) {
	message := Message{
		ID:         "message",
		ThreadID:   "thread",
		Sender:     "senderneedle " + strings.Repeat("s", maxAddressBytes-len("senderneedle ")),
		Recipients: []string{"recipientneedle " + strings.Repeat("r", maxAddressBytes-len("recipientneedle "))},
		Subject:    "subjectneedle " + strings.Repeat("u", maxTextBytes-len("subjectneedle ")),
		Body:       denseSearchWords(maxTextBytes),
		ReceivedAt: time.Now().UTC(),
		Attachments: []Attachment{{
			PartID:   "1.2",
			Filename: "filenameneedle " + strings.Repeat("f", 512-len("filenameneedle ")),
			MIME:     "application/mimeneedle",
			Size:     7,
		}},
	}
	if err := message.Validate(); err != nil {
		t.Fatalf("Message.Validate() = %v for a model-valid FTS boundary message", err)
	}
	document := searchFieldsText(message.SearchFieldsFor(SearchFull))
	if len(document) >= 1<<20 {
		t.Fatalf("SearchDocument() length = %d, want less than PostgreSQL's 1 MiB tsvector limit", len(document))
	}
	for _, token := range strings.Fields(document) {
		if len(token) >= 2<<10 {
			t.Fatalf("SearchDocument() token length = %d, want less than PostgreSQL's 2 KiB lexeme limit", len(token))
		}
	}
	for _, needle := range []string{"senderneedle", "recipientneedle", "subjectneedle", "bodyneedle", "filenameneedle", "mimeneedle"} {
		if !strings.Contains(document, needle) {
			t.Fatalf("SearchDocument() omitted required indexed field marker %q", needle)
		}
	}
}

// A maximal valid address set must not consume the fixed document budget before
// subject, body, and attachment metadata get their own bounded search space.
// This catches a regression where each address (and then each display/mailbox
// half) received the entire aggregate budget rather than sharing its field's
// allocation.
func TestMessageSearchDocumentReservesEveryNormalizedFieldUnderSaturatedAddresses(t *testing.T) {
	addresses := func(marker string) []Address {
		values := make([]Address, maxRecipients)
		for index := range values {
			values[index] = Address{
				DisplayName: fmt.Sprintf("%s-display-marker-%03d %s", marker, index, strings.Repeat("n", maxAddressBytes-len(marker)-26)),
				Mailbox:     fmt.Sprintf("%s-mailbox-marker-%03d@example.test", marker, index),
			}
		}
		return values
	}
	message := Message{
		ID: "message", ThreadID: "thread", ReceivedAt: time.Now().UTC(),
		Sender:        "legacy-sender-marker " + strings.Repeat("s", maxAddressBytes-len("legacy-sender-marker ")),
		Recipients:    []string{"legacy-recipient-marker " + strings.Repeat("r", maxAddressBytes-len("legacy-recipient-marker "))},
		From:          addresses("from"),
		SenderAddress: &Address{DisplayName: "sender-address-display-marker", Mailbox: "sender-address-mailbox-marker@example.test"},
		ReplyTo:       addresses("reply-to"),
		To:            addresses("to"),
		CC:            addresses("cc"),
		BCC:           addresses("bcc"),
		Subject:       "subject-marker " + strings.Repeat("u", maxTextBytes-len("subject-marker ")),
		TextBody:      BodyValue{State: BodyComplete, Value: "text-body-marker " + strings.Repeat("t", maxTextBytes-len("text-body-marker "))},
		HTMLBody:      BodyValue{State: BodyComplete, Value: "html-body-marker " + strings.Repeat("h", maxTextBytes-len("html-body-marker "))},
		Attachments: []Attachment{{
			PartID: "1", Filename: "attachment-filename-marker.txt", MIME: "application/attachment-mime-marker", Size: 1,
		}},
	}
	if err := message.Validate(); err != nil {
		t.Fatalf("Message.Validate() = %v for saturated valid addresses", err)
	}
	fields := message.SearchFieldsFor(SearchFull)
	document := searchFieldsText(fields)
	if len(document) > maxSearchDocumentBytes {
		t.Fatalf("SearchDocument() length = %d, want at most %d", len(document), maxSearchDocumentBytes)
	}
	for _, marker := range []string{
		"legacy-sender-marker", "legacy-recipient-marker", "from-display-marker", "from-mailbox-marker",
		"sender-address-display-marker", "sender-address-mailbox-marker", "reply-to-display-marker", "reply-to-mailbox-marker",
		"to-display-marker", "to-mailbox-marker", "cc-display-marker", "cc-mailbox-marker", "bcc-display-marker", "bcc-mailbox-marker", "subject-marker", "text-body-marker",
		"attachment-filename-marker", "attachment-mime-marker",
	} {
		if !strings.Contains(document, marker) {
			t.Fatalf("SearchDocument() omitted bounded field marker %q from saturated input", marker)
		}
	}
}

func denseSearchWords(maximum int) string {
	var body strings.Builder
	body.Grow(maximum)
	body.WriteString("bodyneedle")
	for index := 0; ; index++ {
		token := fmt.Sprintf("term%08x", index)
		if body.Len()+1+len(token) > maximum {
			return body.String()
		}
		body.WriteByte(' ')
		body.WriteString(token)
	}
}

func TestMessageBoundsAttachmentAggregateMetadata(t *testing.T) {
	message := Message{ID: "message", ThreadID: "thread", ReceivedAt: time.Now().UTC()}
	for index := 0; index < 129; index++ {
		message.Attachments = append(message.Attachments, Attachment{
			PartID:   fmt.Sprintf("part-%03d-%s", index, strings.Repeat("p", 500)),
			Filename: strings.Repeat("f", 512),
			MIME:     strings.Repeat("m", 255),
		})
	}
	if !errors.Is(message.Validate(), ErrConflict) {
		t.Fatal("Message.Validate() accepted attachment metadata beyond the aggregate projection bound")
	}
}

func TestAttachmentsBindStablePartIdentityAndHydrationState(t *testing.T) {
	message := Message{
		ID: "message", ThreadID: "thread", ReceivedAt: time.Now().UTC(),
		Attachments: []Attachment{
			{PartID: "1.2", Filename: "same.pdf", MIME: "application/pdf", Size: 7},
			{PartID: "1.3", Filename: "same.pdf", MIME: "application/pdf", Size: 7},
		},
	}
	if err := message.Validate(); err != nil {
		t.Fatalf("Message.Validate() equal-metadata sibling parts = %v", err)
	}
	message.Attachments[1].PartID = "1.2"
	if !errors.Is(message.Validate(), ErrConflict) {
		t.Fatal("Message.Validate() accepted duplicate attachment part IDs")
	}
	for _, attachment := range []Attachment{
		{PartID: "1.2", Filename: "same.pdf", MIME: "application/pdf", Hydrated: true},
		{PartID: "1.2", Filename: "same.pdf", MIME: "application/pdf", ContentDigest: make([]byte, 32)},
	} {
		if !errors.Is(attachment.Validate(), ErrConflict) {
			t.Fatalf("Attachment.Validate(%+v) accepted an inconsistent hydration state", attachment)
		}
	}
}

func TestProviderDeltaValidationRequiresTheNextRevision(t *testing.T) {
	logical, err := identity.NewLogicalMailboxID(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	delta := ProviderDelta{
		LogicalMailbox: logical,
		Provider:       ProviderMailbox{ID: "inbox", Epoch: 1},
		Revision:       2,
	}
	if !errors.Is(delta.Validate(), ErrConflict) {
		t.Fatalf("ProviderDelta.Validate() = %v, want ErrConflict for a skipped revision", delta.Validate())
	}
	delta.Revision = 1
	if err := delta.Validate(); err != nil {
		t.Fatalf("ProviderDelta.Validate() = %v for initial revision", err)
	}
	delta.ExpectedRevision = math.MaxUint64
	delta.Revision = 0
	if !errors.Is(delta.Validate(), ErrConflict) {
		t.Fatal("ProviderDelta.Validate() accepted uint64 rollover")
	}
}

func TestProviderDeltaCarriesCursorAndRevisionPreconditions(t *testing.T) {
	if (ProviderDelta{}).ExpectedRevision != 0 || (ProviderDelta{}).ExpectedCursor != "" {
		t.Fatal("delta preconditions have non-zero defaults")
	}
}

func TestDraftChildEvidenceReservesEveryRequiredFinalizationRevision(t *testing.T) {
	for _, test := range []struct {
		name     string
		kind     vocabulary.OperationKind
		evidence DraftChildEvidence
		maximum  uint64
	}{
		{"save", vocabulary.OperationAppend, DraftChildEvidence{DraftID: "draft", Action: DraftMutationSave, AppendDestination: ProviderMailbox{ID: "DRAFTS", Epoch: 1}}, MaxCounter - 2},
		{"delete", vocabulary.OperationDelete, DraftChildEvidence{DraftID: "draft", Action: DraftMutationDelete}, MaxCounter - 2},
		{"send", vocabulary.OperationSubmit, DraftChildEvidence{DraftID: "draft", Action: DraftMutationSend}, MaxCounter - 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			atBoundary := test.evidence
			atBoundary.ExpectedRevision = test.maximum
			if err := atBoundary.ValidateForOperation(test.kind); err != nil {
				t.Fatalf("maximum evidence = %v", err)
			}
			overflow := atBoundary
			overflow.ExpectedRevision++
			if !errors.Is(overflow.ValidateForOperation(test.kind), ErrConflict) {
				t.Fatalf("overflow evidence = %v, want ErrConflict", overflow.ValidateForOperation(test.kind))
			}
		})
	}
}

// Draft-child recovery is a signed, closed union. Match the 0018 constraint
// before a malformed internal entry can reach PostgreSQL and turn a semantic
// conflict into a late storage failure.
func TestDraftChildJournalRequiresActionEvidenceAndSignerCoordinates(t *testing.T) {
	logical := identity.LogicalMailboxID(bytes.Repeat([]byte{0x71}, 32))
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000091")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	entry := func(kind vocabulary.OperationKind, recovery RecoveryEvidence, child DraftChildEvidence) OperationJournal {
		canonical := []byte("draft-child-" + string(child.Action))
		return OperationJournal{
			ID: "draft-child-" + string(child.Action), Digest: Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1,
			Kind: kind, Canonical: canonical, RecoveryEvidence: recovery, DraftChild: child,
			SignerDeviceID: signer, SignerTrustEpoch: trust,
		}
	}
	for _, test := range []struct {
		name          string
		kind          vocabulary.OperationKind
		validRecovery RecoveryEvidence
		wrongRecovery RecoveryEvidence
		child         DraftChildEvidence
	}{
		{
			name: "save", kind: vocabulary.OperationAppend,
			validRecovery: RecoveryEvidence{Kind: RecoveryEvidenceKindMessageID, MessageID: "<save@example.test>"},
			wrongRecovery: RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "DRAFTS", RawID: "1"},
			child:         DraftChildEvidence{DraftID: "save", Action: DraftMutationSave, ExpectedRevision: 0, AppendDestination: ProviderMailbox{ID: "DRAFTS", Epoch: 1}},
		},
		{
			name: "delete", kind: vocabulary.OperationDelete,
			validRecovery: RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "DRAFTS", ProviderEpoch: 1, RawID: "2"},
			wrongRecovery: RecoveryEvidence{Kind: RecoveryEvidenceKindMessageID, MessageID: "<delete@example.test>"},
			child:         DraftChildEvidence{DraftID: "delete", Action: DraftMutationDelete, ExpectedRevision: 1},
		},
		{
			name: "send", kind: vocabulary.OperationSubmit,
			validRecovery: RecoveryEvidence{Kind: RecoveryEvidenceKindMessageID, MessageID: "<send@example.test>"},
			wrongRecovery: RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "DRAFTS", ProviderEpoch: 1, RawID: "3"},
			child:         DraftChildEvidence{DraftID: "send", Action: DraftMutationSend, ExpectedRevision: 1},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			valid := entry(test.kind, test.validRecovery, test.child)
			if err := valid.ValidateForJournalRecord(); err != nil {
				t.Fatalf("valid signed draft child = %v", err)
			}
			wrongEvidence := valid
			wrongEvidence.RecoveryEvidence = test.wrongRecovery
			if !errors.Is(wrongEvidence.ValidateForJournalRecord(), ErrConflict) {
				t.Fatalf("wrong %s recovery evidence = %v; want ErrConflict", test.name, wrongEvidence.ValidateForJournalRecord())
			}
			unsigned := valid
			unsigned.SignerDeviceID, unsigned.SignerTrustEpoch = identity.DeviceID{}, 0
			if !errors.Is(unsigned.ValidateForJournalRecord(), ErrConflict) {
				t.Fatalf("unsigned %s draft child = %v; want ErrConflict", test.name, unsigned.ValidateForJournalRecord())
			}
		})
	}
}

// A Move can mutate both a source UID namespace and a destination mailbox.
// Its durable receipt must retain both independently resolved local provider
// generations, while every non-Move operation keeps the target absent.
func TestOperationJournalClosesMoveProviderGenerationShape(t *testing.T) {
	logical := identity.LogicalMailboxID(bytes.Repeat([]byte{0x72}, 32))
	signer, err := identity.ParseDeviceID("00000000-0000-4000-8000-000000000092")
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrustEpoch(1)
	if err != nil {
		t.Fatal(err)
	}
	canonical := []byte("move-provider-generation")
	entry := OperationJournal{
		ID: "move-provider-generation", Digest: Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1,
		Kind: vocabulary.OperationMove, Canonical: canonical,
		RecoveryEvidence: RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", ProviderEpoch: 7, RawID: "42"},
		MoveDestination:  ProviderMailbox{ID: "All Mail", Epoch: 9},
		SignerDeviceID:   signer, SignerTrustEpoch: trust,
	}
	if err := entry.ValidateForJournalRecord(); err != nil {
		t.Fatalf("valid move provider generations = %v", err)
	}
	missingTarget := entry
	missingTarget.MoveDestination = ProviderMailbox{}
	if !errors.Is(missingTarget.ValidateForJournalRecord(), ErrConflict) {
		t.Fatalf("move without target generation = %v; want ErrConflict", missingTarget.ValidateForJournalRecord())
	}
	nonMove := entry
	nonMove.Kind = vocabulary.OperationDelete
	if !errors.Is(nonMove.ValidateForJournalRecord(), ErrConflict) {
		t.Fatalf("delete with move target generation = %v; want ErrConflict", nonMove.ValidateForJournalRecord())
	}
}

// Rows settled before 0018 can lack provider generations that cannot safely
// be reconstructed. They are sealed historical receipts only: hydration may
// represent that fact explicitly, but no current journal writer can create or
// revive such a receipt for provider admission.
func TestOperationJournalLegacyGenerationUnfencedHydrationIsSealed(t *testing.T) {
	logical := identity.LogicalMailboxID(bytes.Repeat([]byte{0x73}, 32))
	legacy := func(kind vocabulary.OperationKind, evidence RecoveryEvidence) OperationJournal {
		canonical := []byte("sealed-generation-unfenced-legacy-" + string(kind))
		return OperationJournal{
			ID: "sealed-generation-unfenced-legacy-" + string(kind), Digest: Digest(canonical), LogicalMailbox: logical, AuthorityEpoch: 1,
			Kind: kind, Canonical: canonical, State: OperationConflicted, Result: []byte{1},
			RecoveryEvidence: evidence, LegacyGenerationUnfenced: true,
		}
	}
	for _, entry := range []OperationJournal{
		legacy(vocabulary.OperationDelete, RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", RawID: "42"}),
		legacy(vocabulary.OperationMove, RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", RawID: "43"}),
	} {
		if err := entry.ValidateLegacyGenerationUnfencedHydration(); err != nil {
			t.Fatalf("sealed legacy hydration %#v = %v", entry, err)
		}
		if err := entry.ValidateForJournalRecord(); !errors.Is(err, ErrConflict) {
			t.Fatalf("Record generation-unfenced legacy %#v = %v; want ErrConflict", entry, err)
		}
	}
	invalid := legacy(vocabulary.OperationDelete, RecoveryEvidence{Kind: RecoveryEvidenceKindMembership, ProviderMailboxID: "INBOX", RawID: "44"})
	for _, change := range []func(*OperationJournal){
		func(entry *OperationJournal) { entry.State = OperationPending; entry.Result = nil },
		func(entry *OperationJournal) {
			entry.SignerDeviceID, _ = identity.ParseDeviceID("00000000-0000-4000-8000-000000000096")
		},
		func(entry *OperationJournal) {
			entry.DraftChild = DraftChildEvidence{DraftID: "draft", Action: DraftMutationDelete, ExpectedRevision: 1}
		},
		func(entry *OperationJournal) { entry.RecoveryEvidence.ProviderEpoch = 1 },
		func(entry *OperationJournal) { entry.MoveDestination = ProviderMailbox{ID: "Archive", Epoch: 1} },
		func(entry *OperationJournal) { entry.Digest = Digest([]byte("different-sealed-legacy-canonical")) },
		func(entry *OperationJournal) {
			expires := time.Now().UTC().Add(time.Minute)
			entry.LeaseOwner, entry.LeaseExpiresAt = "legacy-active-owner", &expires
		},
	} {
		candidate := invalid
		change(&candidate)
		if err := candidate.ValidateLegacyGenerationUnfencedHydration(); !errors.Is(err, ErrConflict) {
			t.Fatalf("invalid sealed legacy hydration %#v = %v; want ErrConflict", candidate, err)
		}
	}
}

// Recovery transitions may change one draft field after taking a snapshot, so
// every reference-bearing field must be independent. In particular an
// attachment's digest is nested beneath its slice and must not retain a shared
// backing array after the outer Attachment slice is copied.
func TestDraftCloneDeepCopiesAllReferenceFields(t *testing.T) {
	deletedAt := time.Date(2026, 8, 21, 2, 0, 0, 0, time.UTC)
	draft := Draft{
		ID: "deep-copy", Revision: 7, Subject: "subject", Body: "body", UpdatedAt: deletedAt,
		From:          []Address{{DisplayName: "From", Mailbox: "from@example.test"}},
		To:            []Address{{DisplayName: "To", Mailbox: "to@example.test"}},
		CC:            []Address{{DisplayName: "CC", Mailbox: "cc@example.test"}},
		BCC:           []Address{{DisplayName: "BCC", Mailbox: "bcc@example.test"}},
		RFC5322:       []byte("Message-ID: <deep-copy@example.test>\r\n\r\nbody"),
		ContentDigest: []byte{1, 2, 3},
		InReplyTo:     []string{"<reply@example.test>"},
		References:    []string{"<reference@example.test>"},
		Attachments: []Attachment{{
			PartID: "part", Filename: "file", MIME: "text/plain", Size: 3, Hydrated: true,
			ContentDigest: []byte{4, 5, 6}, Disposition: DispositionAttachment,
		}},
		ProviderRef:         &DraftProviderReference{Mailbox: ProviderMailbox{ID: "DRAFTS", Epoch: 3}, RawID: "current"},
		PreviousProviderRef: &DraftProviderReference{Mailbox: ProviderMailbox{ID: "DRAFTS", Epoch: 2}, RawID: "previous"},
		DeletedAt:           &deletedAt,
	}
	want := draft
	clone := draft.Clone()
	if !reflect.DeepEqual(clone, want) {
		t.Fatalf("Clone() = %#v; want exact draft value %#v", clone, want)
	}
	for _, mutate := range []struct {
		name string
		fn   func(*Draft)
	}{
		{"from", func(value *Draft) { value.From[0].Mailbox = "changed-from@example.test" }},
		{"to", func(value *Draft) { value.To[0].Mailbox = "changed-to@example.test" }},
		{"cc", func(value *Draft) { value.CC[0].Mailbox = "changed-cc@example.test" }},
		{"bcc", func(value *Draft) { value.BCC[0].Mailbox = "changed-bcc@example.test" }},
		{"rfc5322", func(value *Draft) { value.RFC5322[0] = 'X' }},
		{"content digest", func(value *Draft) { value.ContentDigest[0] = 9 }},
		{"in reply to", func(value *Draft) { value.InReplyTo[0] = "<changed-reply@example.test>" }},
		{"references", func(value *Draft) { value.References[0] = "<changed-reference@example.test>" }},
		{"attachments", func(value *Draft) { value.Attachments[0].Filename = "changed-file" }},
		{"attachment digest", func(value *Draft) { value.Attachments[0].ContentDigest[0] = 9 }},
		{"provider ref", func(value *Draft) { value.ProviderRef.RawID = "changed-current" }},
		{"previous provider ref", func(value *Draft) { value.PreviousProviderRef.RawID = "changed-previous" }},
		{"deleted at", func(value *Draft) { *value.DeletedAt = value.DeletedAt.Add(time.Hour) }},
	} {
		t.Run(mutate.name, func(t *testing.T) {
			clone := draft.Clone()
			mutate.fn(&clone)
			if !reflect.DeepEqual(draft, want) {
				t.Fatalf("Clone() retained alias after %s mutation: source=%#v want=%#v", mutate.name, draft, want)
			}
		})
	}
}

func TestProjectionValueValidationCoversIdentifiersBytesEnumsAndUint64(t *testing.T) {
	message := Message{ID: MessageID(strings.Repeat("m", 513)), ThreadID: "thread", ReceivedAt: time.Now()}
	if !errors.Is(message.Validate(), ErrConflict) {
		t.Fatal("Message.Validate() accepted an overlong message identifier")
	}
	message = Message{ID: "message", ThreadID: "thread", Sender: strings.Repeat("s", 4097), ReceivedAt: time.Now()}
	if !errors.Is(message.Validate(), ErrConflict) {
		t.Fatal("Message.Validate() accepted an overlong sender")
	}
	message = Message{ID: "message", ThreadID: "thread", Body: strings.Repeat("b", 1048577), ReceivedAt: time.Now()}
	if !errors.Is(message.Validate(), ErrConflict) {
		t.Fatal("Message.Validate() accepted an overlong body")
	}
	message = Message{ID: "message", ThreadID: "thread"}
	if !errors.Is(message.Validate(), ErrConflict) {
		t.Fatal("Message.Validate() accepted an absent received time")
	}
	if !errors.Is((Attachment{PartID: "part", Filename: "file", MIME: strings.Repeat("m", 256)}).Validate(), ErrConflict) {
		t.Fatal("Attachment.Validate() accepted an overlong MIME value")
	}
	if !errors.Is((Membership{Provider: ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: strings.Repeat("r", 513), MessageID: "message"}).Validate(), ErrConflict) {
		t.Fatal("Membership.Validate() accepted an overlong raw provider ID")
	}
	if !errors.Is((Draft{ID: "draft", Revision: 2, UpdatedAt: time.Now()}).Validate(0), ErrConflict) {
		t.Fatal("Draft.Validate() accepted a skipped create revision")
	}
	if !errors.Is((Draft{ID: "draft", Revision: 0, UpdatedAt: time.Now()}).Validate(math.MaxUint64), ErrConflict) {
		t.Fatal("Draft.Validate() accepted uint64 revision rollover")
	}
	if !errors.Is(ValidateOperationTransition(OperationState("unknown"), false, nil), ErrConflict) {
		t.Fatal("ValidateOperationTransition() accepted an unknown enum")
	}
	if !errors.Is((Operation{ID: "operation", State: OperationApplied}).ValidateForRecord(), ErrConflict) {
		t.Fatal("Operation.ValidateForRecord() accepted a non-pending initial state")
	}
	if !errors.Is((Client{ID: "client", Revision: 0}).ValidateCAS(math.MaxUint64), ErrConflict) {
		t.Fatal("Client.ValidateCAS() accepted uint64 rollover")
	}
}

func TestTombstoneValidationBoundsRetentionAndProviderDeadline(t *testing.T) {
	now := time.Now().UTC()
	for _, tombstone := range []Tombstone{
		{MessageID: "message", PurgeAt: now, RetainedUntil: now.Add(-time.Second)},
		{MessageID: "message", PurgeAt: now, RetainedUntil: now.Add(91 * 24 * time.Hour)},
		{MessageID: "message", PurgeAt: now.Add(24*time.Hour + time.Second), ProviderConfirmed: true, RetainedUntil: now.Add(48 * time.Hour)},
	} {
		if !errors.Is(tombstone.Validate(now), ErrConflict) {
			t.Fatalf("Tombstone.Validate(%+v) did not enforce retention/deadline", tombstone)
		}
	}
}

func TestTombstoneValidationBoundsUnconfirmedExpiryFromNow(t *testing.T) {
	now := time.Now().UTC()
	tombstone := Tombstone{
		MessageID:     "message",
		PurgeAt:       now.Add(91 * 24 * time.Hour),
		RetainedUntil: now.Add(91 * 24 * time.Hour),
	}
	if !errors.Is(tombstone.Validate(now), ErrConflict) {
		t.Fatalf("Tombstone.Validate(%+v) accepted an unconfirmed expiry beyond its creation-time bound", tombstone)
	}
}

func TestHeaderSearchDocumentHasOnlyHeaderFields(t *testing.T) {
	message := Message{
		ID: "message", ThreadID: "thread", ReceivedAt: time.Now().UTC(),
		From:     []Address{{DisplayName: "Ada", Mailbox: "ada@example.test"}},
		To:       []Address{{Mailbox: "bob@example.test"}},
		Subject:  "Quarterly",
		TextBody: BodyValue{State: BodyComplete, Value: "zebra"},
		HTMLBody: BodyValue{State: BodyComplete, Value: "<p>zebra</p>"},
		Attachments: []Attachment{{
			PartID: "2", Filename: "llama.pdf", MIME: "application/pdf", Size: 3,
		}},
	}
	if err := message.Validate(); err != nil {
		t.Fatalf("Message.Validate() = %v", err)
	}
	headers := message.SearchFieldsFor(SearchHeaders)
	document := searchFieldsText(headers)
	for _, want := range []string{"Quarterly", "ada@example.test", "bob@example.test"} {
		if !strings.Contains(document, want) {
			t.Fatalf("SearchFieldsFor(SearchHeaders) = %q, want it to contain %q", document, want)
		}
	}
	for _, forbidden := range []string{"zebra", "llama", "application/pdf"} {
		if strings.Contains(document, forbidden) {
			t.Fatalf("SearchFieldsFor(SearchHeaders) = %q, want no %q", document, forbidden)
		}
	}
	full := message.SearchFieldsFor(SearchFull)
	if full.Subject != headers.Subject || full.Sender != headers.Sender || !strings.HasPrefix(full.Recipients, headers.Recipients) {
		t.Fatalf("SearchFieldsFor(SearchFull) = %+v, want the headers %+v in it", full, headers)
	}
	if full.Subject != "Quarterly" || full.Sender != "Ada ada@example.test example.test" || full.Recipients != "bob@example.test example.test llama.pdf" ||
		full.Body != "zebra application/pdf 3" {
		t.Fatalf("SearchFieldsFor(SearchFull) = %+v, want each part in its class", full)
	}
}

func TestSearchFieldsIndexALegacyBody(t *testing.T) {
	message := Message{
		ID: "message", ThreadID: "thread", ReceivedAt: time.Now().UTC(),
		Sender: "Ada", Subject: "Quarterly", Body: "zebra",
		Attachments: []Attachment{{PartID: "2", Filename: "llama.pdf", MIME: "application/pdf", Size: 3}},
	}
	if got := message.SearchFieldsFor(SearchFull).Body; !strings.HasPrefix(got, "zebra ") {
		t.Fatalf("SearchFieldsFor(SearchFull).Body = %q, want the legacy body first", got)
	}
}

// Counters, epochs and provider coordinates are PostgreSQL BIGINT (0097):
// a value above MaxCounter is refused before it reaches SQL, and a counter at
// MaxCounter does not advance.
func TestStoredCountersStopAtBigint(t *testing.T) {
	if MaxCounter != math.MaxInt64 {
		t.Fatalf("MaxCounter = %d, want BIGINT's maximum", MaxCounter)
	}
	if err := (ProviderMailbox{ID: "inbox", Epoch: MaxCounter}).Validate(); err != nil {
		t.Fatalf("epoch MaxCounter = %v", err)
	}
	if !errors.Is((ProviderMailbox{ID: "inbox", Epoch: MaxCounter + 1}).Validate(), ErrConflict) {
		t.Fatal("epoch above BIGINT accepted")
	}
	at := MaxCounter
	over := MaxCounter + 1
	membership := Membership{Provider: ProviderMailbox{ID: "inbox", Epoch: 1}, RawID: "1", MessageID: "message", ModSequence: &at}
	if err := membership.Validate(); err != nil {
		t.Fatalf("mod-sequence 2^63-1 = %v", err)
	}
	membership.ModSequence = &over
	if !errors.Is(membership.Validate(), ErrConflict) {
		t.Fatal("mod-sequence above 2^63-1 accepted")
	}
	if !errors.Is((Draft{ID: "draft", Revision: MaxCounter + 1, UpdatedAt: time.Now()}).Validate(MaxCounter), ErrConflict) {
		t.Fatal("draft revision advanced past BIGINT")
	}
	if !errors.Is((Client{ID: "client", Revision: MaxCounter + 1}).ValidateCAS(MaxCounter), ErrConflict) {
		t.Fatal("client revision advanced past BIGINT")
	}
	delta := ProviderDelta{LogicalMailbox: identity.LogicalMailboxID(bytes.Repeat([]byte{1}, 32)), Provider: ProviderMailbox{ID: "inbox", Epoch: 1}, ExpectedRevision: MaxCounter, Revision: MaxCounter + 1}
	if !errors.Is(delta.Validate(), ErrConflict) {
		t.Fatal("projection revision advanced past BIGINT")
	}
}

// searchFieldsText is the fields as one text, for the budget and marker checks.
func searchFieldsText(fields SearchFields) string {
	return strings.Join([]string{fields.Subject, fields.Sender, fields.Recipients, fields.Body}, " ")
}

// The HTML part is indexed as its text when there is no plain part; diacritics fold in every class.
func TestSearchFieldsIndexHTMLAsTextAndFoldDiacritics(t *testing.T) {
	message := Message{ID: "m", ThreadID: "t", ReceivedAt: time.Now().UTC(), Subject: "Réunion au café",
		From:     []Address{{DisplayName: "José Müller", Mailbox: "jose@example.test"}},
		TextBody: BodyValue{State: BodyAbsent},
		HTMLBody: BodyValue{State: BodyComplete, Value: `<div style="font-family:Arial"><p>Voilà&nbsp;the <b>crème</b> brûlée</p></div>`}}
	fields := message.SearchFieldsFor(SearchFull)
	if fields.Subject != "Reunion au cafe" || fields.Sender != "Jose Muller jose@example.test example.test" {
		t.Fatalf("fields = %+v, want folded subject and sender", fields)
	}
	for _, markup := range []string{"div", "style", "font-family", "nbsp", "<p>"} {
		if strings.Contains(fields.Body, markup) {
			t.Fatalf("body %q holds markup %q", fields.Body, markup)
		}
	}
	for _, word := range []string{"Voila", "creme", "brulee"} {
		if !strings.Contains(fields.Body, word) {
			t.Fatalf("body %q lacks %q", fields.Body, word)
		}
	}
}
