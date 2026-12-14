package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	stdmail "net/mail"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/internal/node/authz"
	"github.com/allhappy-labs/plainpost/services/internal/node/mutation"
	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/activity"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const maxDraftHeaderBytes = 96 << 10

// MutationAuthority is deliberately only a verification capability:
// currentauthority keeps the accepted client public key private and binds it
// to the freshly authenticated outer request. Production callers may supply a
// Fence but cannot access a public key or construct a bypass verifier.
type MutationAuthority interface {
	VerifyNodeSyncMutation(context.Context, sessionauth.Principal, []byte, []byte) error
}

type mutationTranscriptAuthority = MutationAuthority

// mutationSemanticResolver accepts signed semantic identifiers and returns
// exactly one unresolved ordinal. Every provider reference is derived from
// durable projection state inside this seam.
type mutationOrdinalResolver interface {
	ResolveOperationOrdinal(context.Context, sessionauth.Principal, Operation, int) (mutation.ResolvedChild, error)
}

type mutationVerifier struct {
	authority mutationTranscriptAuthority
	resolver  mutationOrdinalResolver
}

func newMutationVerifier(authority mutationTranscriptAuthority, resolver mutationOrdinalResolver) (*mutationVerifier, error) {
	if authority == nil || resolver == nil {
		return nil, mutation.ErrInvalidRequest
	}
	return &mutationVerifier{authority: authority, resolver: resolver}, nil
}

// Preflight authenticates the canonical envelope and recreates only signed
// parent metadata. It intentionally performs no durable semantic lookup, so
// a terminal parent receipt can replay after a delete/archive removed the
// original projection reference.
func (verifier *mutationVerifier) Preflight(ctx context.Context, principal sessionauth.Principal, canonical []byte) (mutation.VerifiedParent, error) {
	if verifier == nil || verifier.authority == nil || ctx == nil || !validMutationPrincipal(principal) {
		return mutation.VerifiedParent{}, mutation.ErrUnauthorized
	}
	operation, err := decodeCanonicalMutationOperation(canonical)
	if err != nil {
		return mutation.VerifiedParent{}, err
	}
	parent, err := mutationParentFromOperation(principal, operation)
	if err != nil {
		return mutation.VerifiedParent{}, err
	}
	transcript, err := OperationTranscriptV2(operation.Unsigned)
	if err != nil {
		return mutation.VerifiedParent{}, mutation.ErrInvalidRequest
	}
	if err := verifier.authority.VerifyNodeSyncMutation(ctx, principal, transcript, operation.Signature); err != nil {
		return mutation.VerifiedParent{}, mutation.ErrUnauthorized
	}
	return parent, nil
}

// PreflightRecorded recreates the signed parent exactly as Preflight does but without the
// signature check, which needs the signer's live session. mutation.RunRecorded calls it only
// for bytes whose durable child receipt proves Preflight already accepted them for this
// signer.
func (verifier *mutationVerifier) PreflightRecorded(ctx context.Context, principal sessionauth.Principal, canonical []byte) (mutation.VerifiedParent, error) {
	if verifier == nil || ctx == nil || !validMutationPrincipal(principal) {
		return mutation.VerifiedParent{}, mutation.ErrUnauthorized
	}
	operation, err := decodeCanonicalMutationOperation(canonical)
	if err != nil {
		return mutation.VerifiedParent{}, err
	}
	return mutationParentFromOperation(principal, operation)
}

var _ mutation.RecordedPreflighter = (*mutationVerifier)(nil)

// RecordedSignerAuthority says whether a recorded mutation's signer is still a member of
// the current trust head at the epoch it signed under (the local trust
// Authorizer). It verifies no signature: the durable receipt proves that was done.
type RecordedSignerAuthority interface {
	CurrentMutationSigner(context.Context, sessionauth.Principal) (bool, error)
}

// CurrentRecordedSigner: a revoked device's recorded mutation is never run. An authority
// without the check can't say, so nothing recorded runs under it.
func (verifier *mutationVerifier) CurrentRecordedSigner(ctx context.Context, principal sessionauth.Principal) (bool, error) {
	if verifier == nil || ctx == nil || !validMutationPrincipal(principal) {
		return false, nil
	}
	authority, ok := verifier.authority.(RecordedSignerAuthority)
	if !ok {
		return false, mutation.ErrUnauthorized
	}
	return authority.CurrentMutationSigner(ctx, principal)
}

var _ mutation.RecordedSignerChecker = (*mutationVerifier)(nil)

// recordedSignerAuthority is the trust Authorizer's RecordedMutationSigner.
type recordedSignerAuthority interface {
	RecordedMutationSigner(context.Context, sessionauth.Principal) (sessionauth.Principal, bool, error)
}

// RecordedSigner answers a recorded mutation's signer with its person and role from
// the current head, so its activity entries name the person a live request would.
func (verifier *mutationVerifier) RecordedSigner(ctx context.Context, principal sessionauth.Principal) (sessionauth.Principal, bool, error) {
	if verifier == nil || ctx == nil || !validMutationPrincipal(principal) {
		return principal, false, nil
	}
	authority, ok := verifier.authority.(recordedSignerAuthority)
	if !ok {
		return principal, false, nil
	}
	return authority.RecordedMutationSigner(ctx, principal)
}

var _ mutation.RecordedSignerResolver = (*mutationVerifier)(nil)

// Resolve performs the durable semantic lookup only for an ordinal that the
// mutation service has established is not already terminal.
func (verifier *mutationVerifier) Resolve(ctx context.Context, principal sessionauth.Principal, canonical []byte, parent mutation.VerifiedParent, ordinal int) (mutation.ResolvedChild, error) {
	if verifier == nil || verifier.resolver == nil || ctx == nil || !validMutationPrincipal(principal) || ordinal < 0 || ordinal >= parent.ChildCount {
		return mutation.ResolvedChild{}, mutation.ErrInvalidRequest
	}
	operation, err := decodeCanonicalMutationOperation(canonical)
	if err != nil {
		return mutation.ResolvedChild{}, err
	}
	recreated, err := mutationParentFromOperation(principal, operation)
	if err != nil || recreated != parent {
		return mutation.ResolvedChild{}, mutation.ErrUnauthorized
	}
	child, err := verifier.resolver.ResolveOperationOrdinal(ctx, principal, operation, ordinal)
	if err != nil {
		return mutation.ResolvedChild{}, err
	}
	if child.Ordinal != ordinal || (child.Draft == nil && child.Operation.Kind == "") || (child.Draft != nil && child.Operation.Kind != "") {
		return mutation.ResolvedChild{}, mutation.ErrConflict
	}
	return child, nil
}

func decodeCanonicalMutationOperation(canonical []byte) (Operation, error) {
	operation, err := DecodeOperationV2(canonical)
	if err != nil {
		return Operation{}, mutation.ErrInvalidRequest
	}
	reencoded, err := EncodeOperationV2(operation)
	if err != nil || !bytes.Equal(reencoded, canonical) {
		return Operation{}, mutation.ErrInvalidRequest
	}
	return operation, nil
}

func mutationParentFromOperation(principal sessionauth.Principal, operation Operation) (mutation.VerifiedParent, error) {
	unsigned := operation.Unsigned
	accountID, err := identity.ParseAccountID(unsigned.AccountID)
	if err != nil || accountID != principal.AccountID {
		return mutation.VerifiedParent{}, mutation.ErrUnauthorized
	}
	clientID, err := identity.ParseDeviceID(unsigned.ClientID)
	if err != nil || clientID != principal.ClientID {
		return mutation.VerifiedParent{}, mutation.ErrUnauthorized
	}
	nodeID, err := identity.ParseDeviceID(unsigned.NodeID)
	if err != nil || nodeID != principal.NodeID {
		return mutation.VerifiedParent{}, mutation.ErrUnauthorized
	}
	trustEpoch, err := parseMutationUint(unsigned.TrustEpoch, false)
	if err != nil || trustEpoch != principal.TrustEpoch.Uint64() {
		return mutation.VerifiedParent{}, mutation.ErrUnauthorized
	}
	authorityEpoch, err := parseMutationUint(unsigned.AuthorityEpoch, false)
	if err != nil {
		return mutation.VerifiedParent{}, mutation.ErrInvalidRequest
	}
	count, err := mutationChildCount(unsigned.Variant)
	if err != nil {
		return mutation.VerifiedParent{}, err
	}
	actor, err := operationActivityActor(principal, unsigned.Actor)
	if err != nil {
		return mutation.VerifiedParent{}, err
	}
	return mutation.VerifiedParent{LogicalMailbox: unsigned.LogicalMailboxID, AuthorityEpoch: authorityEpoch, IdempotencyKey: unsigned.IdempotencyKey, ChildCount: count, Actor: actor}, nil
}

// operationSigner is the kind of principal that signed a mutation. Every principal the
// mutation lane verifies today is a trusted device (sessionauth); an agent grant's
// requests (TF-15) arrive as authz.KindAgent and are held to origin agent.
func operationSigner(principal authz.Principal) activity.PrincipalKind {
	switch principal.Kind {
	case authz.KindDevice:
		return activity.SignerDevice
	case authz.KindAgent:
		return activity.SignerAgent
	default:
		return 0
	}
}

// authorizeOperationActor is the policy point's check of a signed actor (design §2.7):
// the principal and person come from the verified request, never the body, and the
// body's origin must be one that principal may claim (activity.Permits).
func authorizeOperationActor(principal authz.Principal, actor activity.OperationActor) (activity.Actor, error) {
	if !activity.Permits(operationSigner(principal), actor) {
		return activity.Actor{}, mutation.ErrUnauthorized
	}
	var (
		result activity.Actor
		err    error
	)
	if principal.Kind == authz.KindAgent {
		result, err = activity.AgentActor(principal.GrantID, principal.DeviceID, principal.PersonID, actor)
	} else {
		result, err = activity.DeviceActor(principal.DeviceID, principal.PersonID, actor)
	}
	if err != nil {
		return activity.Actor{}, mutation.ErrUnauthorized
	}
	return result, nil
}

func operationActivityActor(principal sessionauth.Principal, actor activity.OperationActor) (activity.Actor, error) {
	return authorizeOperationActor(authz.Device(principal), actor)
}

func mutationChildCount(variant OperationVariant) (int, error) {
	switch variant.Kind {
	case "set_read", "set_labels", "archive", "delete", "set_flagged", "move":
		// Every message-ID operation's messageIDs has the same bounds (TestGeneratedBoundsAgree).
		if len(variant.MessageIDs) < nodesyncv1.SyncSetReadOperationMessageIDsMinItems || len(variant.MessageIDs) > nodesyncv1.SyncSetReadOperationMessageIDsMaxItems {
			return 0, mutation.ErrInvalidRequest
		}
		return len(variant.MessageIDs), nil
	case "save_draft", "delete_draft", "send":
		return 1, nil
	case "schedule_job", "update_scheduled_job", "cancel_scheduled_job":
		return 1, nil
	default:
		return 0, mutation.ErrInvalidRequest
	}
}

func parseMutationUint(value string, allowZero bool) (uint64, error) {
	parsed, err := strconv.ParseUint(value, 10, 64)
	if err != nil || (!allowZero && parsed == 0) || strconv.FormatUint(parsed, 10) != value {
		return 0, mutation.ErrInvalidRequest
	}
	return parsed, nil
}

func validMutationPrincipal(principal sessionauth.Principal) bool {
	return !principal.AccountID.IsZero() && !principal.ClientID.IsZero() && !principal.NodeID.IsZero() && principal.ClientID != principal.NodeID && principal.TrustEpoch.Uint64() != 0
}

// parseVerifiedDraftV1 is the single RFC5322 parser for durable save_draft.
// Bcc is carried separately as envelope-only data: the signed RFC5322 source
// must never disclose blind recipients, while the provider still receives the
// exact envelope at submit time.
//
// A referenced save arrives here with RFC5322 already read from its draft upload and
// RFC5322Digest still set: the bytes must then be exactly the signed size and digest, so
// the signature binds them as it binds inline bytes, and they are parsed exactly alike.
func parseVerifiedDraftV1(logical identity.LogicalMailboxID, variant OperationVariant, destination provider.MailboxRef, now time.Time) (mutation.VerifiedDraft, error) {
	if logical == (identity.LogicalMailboxID{}) || variant.Kind != "save_draft" || destination.Logical != logical || destination.Validate() != nil || destination.ExpectedUIDValidity == 0 || !validResolvedDraftContent(variant) || now.IsZero() {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	expected, err := parseMutationUint(variant.ExpectedRevision, true)
	if err != nil {
		return mutation.VerifiedDraft{}, err
	}
	if err := mail.ValidateDraftMutationExpectedRevision(mail.DraftMutationSave, expected); err != nil {
		return mutation.VerifiedDraft{}, mail.ErrConflict
	}
	if headerEnd := bytes.Index(variant.RFC5322, []byte("\r\n\r\n")); headerEnd < 0 || headerEnd+4 > maxDraftHeaderBytes {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	message, err := stdmail.ReadMessage(bytes.NewReader(variant.RFC5322))
	if err != nil {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	if headerCount(message.Header, "Message-ID") != 1 || headerCount(message.Header, "From") != 1 || headerCount(message.Header, "Bcc") != 0 {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	messageID := message.Header.Get("Message-ID")
	if !mail.ValidMessageID(messageID) {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	from, err := parseDraftAddresses(message.Header.Get("From"))
	if err != nil || len(from) != 1 {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	to, err := parseDraftAddresses(message.Header.Get("To"))
	if err != nil {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	cc, err := parseDraftAddresses(message.Header.Get("Cc"))
	if err != nil {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	bcc, err := parseDraftEnvelopeValues(variant.BCC)
	if err != nil || len(to)+len(cc)+len(bcc) == 0 || len(to)+len(cc)+len(bcc) > 256 || !uniqueDraftRecipients(to, cc, bcc) {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	subject, err := new(mime.WordDecoder).DecodeHeader(message.Header.Get("Subject"))
	if err != nil || !utf8.ValidString(subject) {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	body, err := io.ReadAll(message.Body)
	if err != nil || !utf8.Valid(body) {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	text := draftTextBody(message.Header, body)
	inReplyTo, err := parseDraftMessageIDList(message.Header.Get("In-Reply-To"))
	if err != nil {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	references, err := parseDraftMessageIDList(message.Header.Get("References"))
	if err != nil {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	digest := sha256.Sum256(variant.RFC5322)
	content := variant.RFC5322
	if variant.RFC5322Digest == nil {
		// Inline bytes belong to the decoded operation; a referenced save's are the
		// resolver's own fresh read of the upload (up to 35 MiB), kept without a copy.
		content = append([]byte(nil), variant.RFC5322...)
	}
	draft := mail.Draft{
		ID:             mail.DraftID(variant.DraftID),
		Revision:       expected + 1,
		Subject:        subject,
		Body:           text,
		UpdatedAt:      now.UTC().Truncate(time.Second),
		LogicalMailbox: logical,
		From:           from,
		To:             to,
		CC:             cc,
		BCC:            bcc,
		MarkdownBody:   string(variant.BodyMarkdown),
		RFCMessageID:   messageID,
		RFC5322:        content,
		ContentDigest:  append([]byte(nil), digest[:]...),
		InReplyTo:      inReplyTo,
		References:     references,
		SyncState:      mail.DraftLocal,
	}
	if err := draft.Validate(expected); err != nil {
		return mutation.VerifiedDraft{}, mutation.ErrInvalidRequest
	}
	return mutation.VerifiedDraft{Action: mutation.DraftSave, Draft: draft, DraftsDestination: destination, ExpectedRevision: expected}, nil
}

// validResolvedDraftContent is validSaveDraftContent for the bytes being parsed: inline
// bytes as signed, or upload bytes that are exactly the signed size and SHA-256.
func validResolvedDraftContent(variant OperationVariant) bool {
	if variant.RFC5322Digest == nil {
		return validSaveDraftContent(variant.RFC5322, variant.RFC5322Bytes, nil, variant.BodyMarkdown)
	}
	if !validSaveDraftContent(nil, variant.RFC5322Bytes, variant.RFC5322Digest, variant.BodyMarkdown) || uint64(len(variant.RFC5322)) != uint64(variant.RFC5322Bytes) {
		return false
	}
	digest := sha256.Sum256(variant.RFC5322)
	return bytes.Equal(digest[:], variant.RFC5322Digest)
}

// draftTextBody is the draft's stored body text (node_drafts.body, bounded at
// mail.MaxTextBytes). It is the whole MIME body exactly as before whenever that fits;
// only a larger draft (attachments) keeps instead its first inline text/plain part,
// decoded, cut at a UTF-8 boundary, or "" when it has none. Nothing reads it as content:
// the exact bytes are RFC5322, and devices read a draft's text from those.
func draftTextBody(header stdmail.Header, body []byte) string {
	if len(body) <= mail.MaxTextBytes {
		return string(body)
	}
	text, _ := firstPlainTextPart(header.Get("Content-Type"), header.Get("Content-Transfer-Encoding"), header.Get("Content-Disposition"), bytes.NewReader(body), 0)
	return truncateUTF8(text, mail.MaxTextBytes)
}

const maxDraftTextPartDepth = 8

// firstPlainTextPart walks a MIME entity depth first for the first text/plain part that
// is not an attachment, and returns its decoded text when that is UTF-8.
func firstPlainTextPart(contentType, transferEncoding, disposition string, body io.Reader, depth int) (string, bool) {
	if depth > maxDraftTextPartDepth {
		return "", false
	}
	mediaType, parameters, err := mime.ParseMediaType(contentType)
	if contentType == "" {
		mediaType, err = "text/plain", nil
	}
	if err != nil {
		return "", false
	}
	if strings.HasPrefix(mediaType, "multipart/") {
		boundary := parameters["boundary"]
		if boundary == "" {
			return "", false
		}
		reader := multipart.NewReader(body, boundary)
		for {
			part, err := reader.NextRawPart()
			if err != nil {
				return "", false
			}
			if text, ok := firstPlainTextPart(part.Header.Get("Content-Type"), part.Header.Get("Content-Transfer-Encoding"), part.Header.Get("Content-Disposition"), part, depth+1); ok {
				return text, true
			}
		}
	}
	if mediaType != "text/plain" {
		return "", false
	}
	if kind, _, err := mime.ParseMediaType(disposition); err == nil && strings.EqualFold(kind, "attachment") {
		return "", false
	}
	if charset := strings.ToLower(parameters["charset"]); charset != "" && charset != "utf-8" && charset != "us-ascii" {
		return "", false
	}
	var decoded io.Reader = body
	switch strings.ToLower(strings.TrimSpace(transferEncoding)) {
	case "", "7bit", "8bit", "binary":
	case "quoted-printable":
		decoded = quotedprintable.NewReader(body)
	case "base64":
		decoded = base64.NewDecoder(base64.StdEncoding, newBase64Stripper(body))
	default:
		return "", false
	}
	text, err := io.ReadAll(io.LimitReader(decoded, mail.MaxTextBytes+utf8.UTFMax))
	if err != nil || !utf8.Valid(truncateUTF8Bytes(text, mail.MaxTextBytes)) {
		return "", false
	}
	return string(text), true
}

// truncateUTF8 cuts value to at most limit bytes without splitting a character.
func truncateUTF8(value string, limit int) string {
	return string(truncateUTF8Bytes([]byte(value), limit))
}

func truncateUTF8Bytes(value []byte, limit int) []byte {
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// base64Stripper drops the CR, LF, space and tab a MIME base64 body is wrapped with.
type base64Stripper struct{ source io.Reader }

func newBase64Stripper(source io.Reader) io.Reader { return base64Stripper{source: source} }

func (s base64Stripper) Read(buffer []byte) (int, error) {
	for {
		count, err := s.source.Read(buffer)
		kept := 0
		for _, value := range buffer[:count] {
			if value != '\r' && value != '\n' && value != ' ' && value != '\t' {
				buffer[kept] = value
				kept++
			}
		}
		if kept > 0 || err != nil {
			return kept, err
		}
	}
}

func headerCount(header stdmail.Header, name string) int {
	count := 0
	for key, values := range header {
		if strings.EqualFold(key, name) {
			count += len(values)
		}
	}
	return count
}

func parseDraftAddresses(raw string) ([]mail.Address, error) {
	if raw == "" {
		return nil, nil
	}
	parsed, err := stdmail.ParseAddressList(raw)
	if err != nil || len(parsed) == 0 || len(parsed) > 256 {
		return nil, mutation.ErrInvalidRequest
	}
	result := make([]mail.Address, 0, len(parsed))
	for _, address := range parsed {
		if address == nil || !strings.Contains(address.Address, "@") {
			return nil, mutation.ErrInvalidRequest
		}
		mailbox, ok := canonicalDraftEnvelope(address.Address)
		if !ok {
			return nil, mutation.ErrInvalidRequest
		}
		result = append(result, mail.Address{DisplayName: address.Name, Mailbox: mailbox})
	}
	return result, nil
}

func uniqueDraftRecipients(lists ...[]mail.Address) bool {
	count := 0
	for _, list := range lists {
		count += len(list)
	}
	seen := make(map[string]struct{}, count)
	for _, list := range lists {
		for _, address := range list {
			key, ok := canonicalDraftEnvelope(address.Mailbox)
			if !ok {
				return false
			}
			if _, exists := seen[key]; exists {
				return false
			}
			seen[key] = struct{}{}
		}
	}
	return true
}

func parseDraftEnvelopeValues(values []string) ([]mail.Address, error) {
	if len(values) > nodesyncv1.SyncSaveDraftOperationBccMaxItems {
		return nil, mutation.ErrInvalidRequest
	}
	result := make([]mail.Address, 0, len(values))
	for _, value := range values {
		if strings.TrimSpace(value) != value || value == "" || strings.ContainsAny(value, "\r\n") {
			return nil, mutation.ErrInvalidRequest
		}
		mailbox, ok := canonicalDraftEnvelope(value)
		if !ok {
			return nil, mutation.ErrInvalidRequest
		}
		result = append(result, mail.Address{Mailbox: mailbox})
	}
	return result, nil
}

func validateDraftEnvelopeValues(values []string) error {
	parsed, err := parseDraftEnvelopeValues(values)
	if err != nil || !uniqueDraftRecipients(parsed) {
		return invalid("save draft bcc")
	}
	return nil
}

func parseDraftMessageIDList(raw string) ([]string, error) {
	if raw == "" {
		return nil, nil
	}
	values := strings.Fields(raw)
	if len(values) == 0 || len(values) > 200 {
		return nil, mutation.ErrInvalidRequest
	}
	for _, value := range values {
		if !mail.ValidMessageID(value) {
			return nil, mutation.ErrInvalidRequest
		}
	}
	return values, nil
}

// canonicalDraftEnvelope mirrors provider.validSubmit: local-part spelling is
// preserved for SMTP semantics while only the domain is canonicalized for
// duplicate-recipient comparison.
func canonicalDraftEnvelope(value string) (string, bool) {
	at := strings.LastIndexByte(value, '@')
	if at <= 0 || at == len(value)-1 || strings.Count(value, "@") != 1 || len([]byte(value)) > 320 {
		return "", false
	}
	return value[:at+1] + strings.ToLower(value[at+1:]), true
}
