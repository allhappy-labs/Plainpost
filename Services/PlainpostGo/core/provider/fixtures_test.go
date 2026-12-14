package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestIMAPTranscriptFixtureSchemaAndConformance catches a missing, duplicate,
// or silently renamed shared IMAP case before any adapter result is trusted.
func TestIMAPTranscriptFixtureSchemaAndConformance(t *testing.T) {
	assertTranscriptFixtureCases(t, "imap-transcripts.json", []string{
		"gmail-special-use-and-labels", "gmail-archive-moves-inbox-to-all-mail", "gmail-delete-adds-trash-without-expunge", "gmail-provider-managed-sent-no-append", "icloud-discovered-sent-append", "generic-uidvalidity-reset-is-empty", "generic-incremental-cursor-page", "generic-duplicate-uids-keep-every-copy", "generic-duplicate-uids-move-every-copy", "generic-duplicate-uids-delete-every-copy", "generic-header-literal-first-field-is-the-sender", "stray-expunge-during-flag-read-keeps-the-page", "idle-change-and-done-handshake", "idle-renewal-and-poll-fallback", "safe-copy-uid-expunge-fallback", "move-without-safe-expunge-is-unsupported", "append-with-and-without-appenduid", "connection-loss-discards-partial-page", "gmail-oauth-refresh-rotation-symbolic", "app-password-over-tls-only", "invalid-certificate-rejected", "cleartext-nonloopback-rejected", "oversized-line-literal-catalog-and-labels",
	})
	for _, operation := range loadTranscriptFixtureDocument(t, "imap-transcripts.json").Operations {
		operation := operation
		t.Run(operation.ID, func(t *testing.T) {
			runSemanticFixtureOperation(t, operation)
		})
	}
}

// TestSMTPTranscriptFixtureSchemaAndConformance catches incomplete coverage of
// the SMTP acceptance boundary and its terminal uncertain state.
func TestSMTPTranscriptFixtureSchemaAndConformance(t *testing.T) {
	assertTranscriptFixtureCases(t, "smtp-transcripts.json", []string{
		"failure-before-data-is-unavailable", "recipient-rejection-never-sends-data", "partial-recipient-rejection-aborts-all", "drop-after-354-is-delivery-uncertain", "drop-while-writing-data-is-delivery-uncertain", "drop-before-final-reply-is-delivery-uncertain", "final-451-is-definitive-rejection", "final-550-is-definitive-rejection", "final-250-then-quit-drop-is-applied", "gmail-accepted-is-provider-managed-sent", "icloud-accepted-append-success", "icloud-accepted-append-rejected-stays-applied", "icloud-accepted-append-uncertain-stays-applied", "smtputf8-required-but-missing-rejects-before-data", "purelymail-no-smtputf8-ascii-encoded-subject-accepted", "gmail-oauth-auth-refresh-once", "password-auth-never-precedes-tls", "oversized-response-and-message-fail-bounded", "cancellation-before-data-preserves-context", "cancellation-after-data-is-delivery-uncertain",
	})
	document := loadSMTPTranscriptFixtureDocument(t)
	caseByID := make(map[string]transcriptFixture, len(document.Cases))
	for _, fixture := range document.Cases {
		caseByID[fixture.ID] = fixture
	}
	for _, operation := range document.Operations {
		operation := operation
		t.Run(operation.ID, func(t *testing.T) {
			binding, err := bindTypedSMTPSemanticOperation(caseByID[operation.ID], operation)
			if err != nil {
				t.Fatal(err)
			}
			runTypedSMTPSemanticOperation(t, binding)
		})
	}
}

// assertTranscriptFixtureCases deliberately uses the strict typed transcript
// decoder used by the executable harness. Keeping the exact-ID inventory on
// that path prevents an outer RawMessage check from accepting unknown nested
// fields which the session runner would never understand.
func assertTranscriptFixtureCases(t *testing.T, filename string, wanted []string) {
	t.Helper()
	fixtures := loadTranscriptFixtures(t, filename)
	if len(fixtures) != len(wanted) {
		t.Fatalf("case count = %d, want %d", len(fixtures), len(wanted))
	}
	seen := make(map[string]bool, len(fixtures))
	for _, fixture := range fixtures {
		if fixture.ID == "" || seen[fixture.ID] {
			t.Fatalf("invalid or duplicate case %q", fixture.ID)
		}
		seen[fixture.ID] = true
	}
	for _, id := range wanted {
		if !seen[id] {
			t.Fatalf("missing case %q", id)
		}
	}
}

// TestMIMECorpusSchemaAndConformance catches a shared MIME corpus that is not
// complete enough to expose divergence between the Go and Swift normalizers.
func TestMIMECorpusSchemaAndConformance(t *testing.T) {
	assertFixtureCases(t, "mime-corpus.json", []string{
		"multipart-alternative-prefers-plain", "encoded-unicode-subject-and-address", "windows-charsets-and-flowed-text", "nested-signed-related-and-inline-rfc822", "attached-rfc822-is-not-display-body", "rfc2231-unicode-filename-sanitized-nfc", "duplicate-filenames-preserve-part-paths", "base64-and-quoted-printable-attachments", "message-id-references-normalized-and-bounded", "missing-content-type-defaults-text-plain-us-ascii", "malformed-base64-rejects-part-bytes", "unsupported-transfer-encoding-rejects-part-bytes", "depth-64-accepted-depth-65-rejected", "parts-2000-accepted-2001-rejected", "header-2mib-accepted-plus-one-rejected", "attachment-50mib-accepted-plus-one-rejected", "aggregate-100mib-accepted-plus-one-rejected", "body-over-1mib-is-explicitly-omitted", "attachments-256-and-metadata-64kib-boundaries", "nul-rejected-other-controls-normalized",
		"iso-8859-1-quoted-printable-soft-breaks", "windows-1252-encoded-words-and-base64-body", "raw-utf8-headers-without-encoded-words", "undeclared-charset-8bit-body", "mislabeled-utf8-body-falls-back", "unknown-charset-falls-back", "unknown-charset-single-part", "related-cid-images-in-mixed", "content-id-without-angle-brackets-or-at", "rfc2231-charset-language-and-encoded-word-filenames", "text-attachment-keeps-charset-bytes", "missing-closing-boundary-keeps-parts", "boundary-whitespace-preamble-and-epilogue", "bare-message-rfc822-shows-inline", "calendar-invite-request-with-ics-attachment", "calendar-reply-single-part", "folded-dkim-h-date-is-not-the-date", "digest-child-without-content-type-is-rfc822",
	})
	contents, err := os.ReadFile(filepath.Join(providerFixturesDir, "mime-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document fixtureDocument
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	sources := make(map[string]string, len(document.Cases))
	skipped := 0
	for _, item := range document.Cases {
		if item.pendingFor(t, "go") {
			skipped++
			continue
		}
		var expected mimeFixtureExpected
		if err := json.Unmarshal(item.Expected, &expected); err != nil {
			t.Fatalf("%s expected: %v", item.ID, err)
		}
		if item.InputBase64 == "" {
			generator, err := decodeMIMEFixtureGenerator(item.Generator)
			if err != nil {
				t.Fatalf("%s generator: %v", item.ID, err)
			}
			if boundaries, err := generator.Boundaries(); err != nil || len(boundaries) == 0 {
				t.Fatalf("%s generator boundaries = %#v, %v", item.ID, boundaries, err)
			}
			if expected.Result != "resource_limit" || expected.Error != ErrResourceLimit.Error() {
				t.Fatalf("%s boundary expectation = %#v", item.ID, expected)
			}
			continue
		}
		if expected.Normalized == nil || !expected.Normalized.hasCompleteShape() {
			t.Fatalf("%s is missing the complete normalized MIME expectation", item.ID)
		}
		if other, duplicate := sources[item.InputBase64]; duplicate {
			t.Fatalf("%s reuses source message from %s", item.ID, other)
		}
		sources[item.InputBase64] = item.ID
		raw, err := base64.StdEncoding.DecodeString(item.InputBase64)
		if err != nil {
			t.Fatalf("%s base64: %v", item.ID, err)
		}
		got, err := NormalizeMIMEMessage(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s NormalizeMIMEMessage() = %v", item.ID, err)
		}
		if expected.Result != "normalized" || !equalMIMENormalized(got, *expected.Normalized) {
			t.Fatalf("%s normalized result = %#v, expected %#v", item.ID, got, expected)
		}
		assertMIMEDecodedParts(t, item.ID, raw, *expected.Normalized)
	}
	t.Logf("MIME corpus: %d case(s) pending for go", skipped)
	// This named cross-language owner must execute the same public session
	// boundary as the sidecar regression. Keeping the call here prevents an
	// inventory/parser-only GREEN while Sync or lazy FetchPart has drifted.
	runLiveMIMEFixtureCorpus(t)
}

// TestMIMEFixtureGeneratorsDescribeBothSidesOfEveryBoundary prevents a case
// name such as "accepted-plus-one-rejected" from standing in for executable
// evidence.  The generator is an input contract: both drivers must construct
// the accepted value and its checked one-byte/one-item successor.
func TestMIMEFixtureGeneratorsDescribeBothSidesOfEveryBoundary(t *testing.T) {
	contents, err := os.ReadFile(filepath.Join(providerFixturesDir, "mime-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	var document fixtureDocument
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	caseCount := 0
	boundaryCount := 0
	for _, item := range document.Cases {
		if len(item.Generator) == 0 {
			continue
		}
		caseCount++
		generator, err := decodeMIMEFixtureGenerator(item.Generator)
		if err != nil {
			t.Fatalf("%s generator: %v", item.ID, err)
		}
		boundaries, err := generator.Boundaries()
		if err != nil {
			t.Fatalf("%s generator boundaries: %v", item.ID, err)
		}
		boundaryCount += len(boundaries)
	}
	if caseCount != 7 || boundaryCount != 8 {
		t.Fatalf("generated cases/boundaries = %d/%d, want 7/8", caseCount, boundaryCount)
	}
}

func TestMIMEFixtureGeneratorRejectsMalformedShapes(t *testing.T) {
	valid := json.RawMessage(`{"kind":"repeated_parts","dimension":"part_count","accepted":2000,"rejected":2001}`)
	for name, raw := range map[string]json.RawMessage{
		"wrong-type":                      json.RawMessage(`"repeated_parts"`),
		"empty":                           json.RawMessage(`{}`),
		"multiple":                        json.RawMessage(`[` + string(valid) + `,` + string(valid) + `]`),
		"unknown":                         json.RawMessage(`{"kind":"repeated_parts","dimension":"part_count","accepted":2000,"rejected":2001,"unexpected":true}`),
		"unknown-kind":                    json.RawMessage(`{"kind":"unknown","dimension":"part_count","accepted":2000,"rejected":2001}`),
		"malformed-attachment-boundaries": json.RawMessage(`{"kind":"repeated_parts","dimension":"attachment_boundaries","attachmentCount":{"accepted":256,"rejected":257},"attachmentMetadataBytes":{"accepted":65536,"rejected":65538}}`),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := decodeMIMEFixtureGenerator(raw); !errors.Is(err, ErrInvalid) {
				t.Fatalf("decodeMIMEFixtureGenerator(%s) = %v, want ErrInvalid", name, err)
			}
		})
	}

	contents, err := os.ReadFile(filepath.Join(providerFixturesDir, "mime-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	legacyPlural := bytes.Replace(contents, []byte(`"generator":`), []byte(`"generators":`), 1)
	var document fixtureDocument
	decoder := json.NewDecoder(bytes.NewReader(legacyPlural))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err == nil {
		t.Fatal("plural generators field decoded successfully")
	}
}

// TestFixtureDocumentsContainNoCredentialValuesOrLiveEndpoints catches an
// accidentally committed usable credential or live endpoint override.
func TestFixtureDocumentsContainNoCredentialValuesOrLiveEndpoints(t *testing.T) {
	for _, name := range []string{"imap-transcripts.json", "smtp-transcripts.json", "mime-corpus.json"} {
		contents, err := os.ReadFile(filepath.Join(providerFixturesDir, name))
		if err != nil {
			t.Fatal(err)
		}
		for _, forbidden := range []string{"accessToken", "refreshToken", `\"password\":`, "authorization", "imap.gmail.com", "smtp.gmail.com", "imap.mail.me.com", "smtp.mail.me.com"} {
			if bytes.Contains(bytes.ToLower(contents), []byte(strings.ToLower(forbidden))) {
				t.Fatalf("%s contains forbidden fixture material", name)
			}
		}
	}
}

const providerFixturesDir = "../../../../Protocol/provider-fixtures"

type fixtureDocument struct {
	SchemaVersion int                        `json:"schemaVersion"`
	Operations    []fixtureSemanticOperation `json:"operations"`
	Cases         []fixtureCase              `json:"cases"`
}
type fixtureCase struct {
	ID              string            `json:"id"`
	Provider        string            `json:"provider"`
	Transport       string            `json:"transport"`
	Authentication  string            `json:"authentication"`
	Script          []json.RawMessage `json:"script"`
	Expected        json.RawMessage   `json:"expected"`
	InputBase64     string            `json:"inputBase64"`
	Generator       json.RawMessage   `json:"generator"`
	BoundarySources []json.RawMessage `json:"boundarySources"`
	Pending         json.RawMessage   `json:"pending"`
}

// pendingFor reports whether a MIME corpus case is pending for one side
// ({"go": "P3-a-1"}, Protocol/README.md); a malformed pending value fails.
func (item fixtureCase) pendingFor(t *testing.T, side string) bool {
	t.Helper()
	if len(item.Pending) == 0 {
		return false
	}
	var pending map[string]string
	if err := json.Unmarshal(item.Pending, &pending); err != nil || len(pending) == 0 {
		t.Fatalf("%s pending = %s, want an object naming go and/or swift", item.ID, item.Pending)
	}
	for key, reason := range pending {
		if (key != "go" && key != "swift") || reason == "" {
			t.Fatalf("%s pending has %q: %q", item.ID, key, reason)
		}
	}
	_, ok := pending[side]
	return ok
}

type mimeFixtureGenerator struct {
	Kind                    string                     `json:"kind"`
	Dimension               string                     `json:"dimension"`
	Accepted                *uint64                    `json:"accepted"`
	Rejected                *uint64                    `json:"rejected"`
	AttachmentCount         *mimeFixtureGeneratorLimit `json:"attachmentCount"`
	AttachmentMetadataBytes *mimeFixtureGeneratorLimit `json:"attachmentMetadataBytes"`
}

type mimeFixtureGeneratorLimit struct {
	Accepted *uint64 `json:"accepted"`
	Rejected *uint64 `json:"rejected"`
}

type mimeFixtureGeneratorBoundary struct {
	Kind      string
	Dimension string
	Accepted  uint64
	Rejected  uint64
}

// mimeFixtureHeaderBoundary is a compact, shared RFC 5322 source recipe for
// limits which would otherwise require checked-in 64 KiB values. It is not an
// expected-result oracle: the fields choose only wire input, while both
// language drivers independently observe the resulting production boundary.
type mimeFixtureHeaderBoundary struct {
	Kind      string `json:"kind"`
	Header    string `json:"header"`
	Dimension string `json:"dimension"`
	Accepted  uint64 `json:"accepted"`
	Rejected  uint64 `json:"rejected"`
}

func (source mimeFixtureHeaderBoundary) Validate() error {
	if source.Rejected != source.Accepted+1 {
		return ErrInvalid
	}
	switch source.Kind {
	case "message_ids":
		if source.Header != "in_reply_to" && source.Header != "references" {
			return ErrInvalid
		}
	case "addresses":
		if source.Header != "to" && source.Header != "cc" {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	switch source.Dimension {
	case "count":
		if source.Accepted != 256 {
			return ErrInvalid
		}
	case "aggregate_bytes":
		if source.Accepted != 64<<10 {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

func (source mimeFixtureHeaderBoundary) Name() string {
	return strings.ReplaceAll(source.Kind, "_", "-") + "-" + strings.ReplaceAll(source.Header, "_", "-") + "-" + strings.ReplaceAll(source.Dimension, "_", "-")
}

func (source mimeFixtureHeaderBoundary) Message(amount uint64) ([]byte, error) {
	if err := source.Validate(); err != nil {
		return nil, err
	}
	if amount != source.Accepted && amount != source.Rejected {
		return nil, ErrInvalid
	}
	var values []string
	switch source.Dimension {
	case "count":
		values = make([]string, int(amount))
		for index := range values {
			values[index] = source.value(16, index)
		}
	case "aggregate_bytes":
		const count = 256
		values = make([]string, count)
		base := int(amount) / count
		remainder := int(amount) % count
		for index := range values {
			length := base
			if index < remainder {
				length++
			}
			values[index] = source.value(length, index)
		}
	default:
		return nil, ErrInvalid
	}
	name, separator, err := source.headerFormatting()
	if err != nil {
		return nil, err
	}
	var message strings.Builder
	message.WriteString(name)
	message.WriteString(": ")
	for index, value := range values {
		if index != 0 {
			message.WriteString(separator)
		}
		message.WriteString(value)
	}
	message.WriteString("\r\nContent-Type: text/plain; charset=utf-8\r\n\r\nbounded header")
	return []byte(message.String()), nil
}

func (source mimeFixtureHeaderBoundary) headerFormatting() (string, string, error) {
	switch source.Header {
	case "in_reply_to":
		return "In-Reply-To", "\r\n ", nil
	case "references":
		return "References", "\r\n ", nil
	case "to":
		return "To", ",\r\n ", nil
	case "cc":
		return "Cc", ",\r\n ", nil
	default:
		return "", "", ErrInvalid
	}
}

func (source mimeFixtureHeaderBoundary) value(length, index int) string {
	if source.Kind == "message_ids" {
		prefix := strconv.Itoa(index)
		return "<" + prefix + strings.Repeat("a", length-len(prefix)-4) + "@x>"
	}
	prefix := "n" + strconv.Itoa(index)
	mailbox := "a@x"
	return prefix + strings.Repeat("a", length-len(prefix)-len(mailbox)) + " <" + mailbox + ">"
}

func loadMIMEHeaderBoundarySources(t *testing.T) []mimeFixtureHeaderBoundary {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(providerFixturesDir, "mime-corpus.json"))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var document fixtureDocument
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	var sources []mimeFixtureHeaderBoundary
	for _, item := range document.Cases {
		for _, raw := range item.BoundarySources {
			var source mimeFixtureHeaderBoundary
			decoder := json.NewDecoder(bytes.NewReader(raw))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&source); err != nil {
				t.Fatalf("%s boundary source decode = %v", item.ID, err)
			}
			if err := decoder.Decode(&struct{}{}); err != io.EOF {
				t.Fatalf("%s boundary source has trailing data: %v", item.ID, err)
			}
			if err := source.Validate(); err != nil {
				t.Fatalf("%s boundary source = %v", item.ID, err)
			}
			sources = append(sources, source)
		}
	}
	return sources
}

func decodeMIMEFixtureGenerator(raw json.RawMessage) (mimeFixtureGenerator, error) {
	if len(raw) == 0 {
		return mimeFixtureGenerator{}, ErrInvalid
	}
	var generator mimeFixtureGenerator
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&generator); err != nil {
		return mimeFixtureGenerator{}, ErrInvalid
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return mimeFixtureGenerator{}, ErrInvalid
	}
	if err := generator.Validate(); err != nil {
		return mimeFixtureGenerator{}, err
	}
	return generator, nil
}

func (generator mimeFixtureGenerator) Validate() error {
	_, err := generator.Boundaries()
	return err
}

func (generator mimeFixtureGenerator) Boundaries() ([]mimeFixtureGeneratorBoundary, error) {
	if generator.Kind == "repeated_parts" && generator.Dimension == "attachment_boundaries" {
		if generator.Accepted != nil || generator.Rejected != nil || generator.AttachmentCount == nil || generator.AttachmentMetadataBytes == nil {
			return nil, ErrInvalid
		}
		attachmentCount, err := generator.AttachmentCount.Boundary(generator.Kind, "attachment_count")
		if err != nil {
			return nil, err
		}
		attachmentMetadata, err := generator.AttachmentMetadataBytes.Boundary(generator.Kind, "attachment_metadata_bytes")
		if err != nil {
			return nil, err
		}
		if attachmentCount.Accepted != 256 || attachmentCount.Rejected != 257 || attachmentMetadata.Accepted != 64<<10 || attachmentMetadata.Rejected != 64<<10+1 {
			return nil, ErrInvalid
		}
		return []mimeFixtureGeneratorBoundary{attachmentCount, attachmentMetadata}, nil
	}
	if generator.Accepted == nil || generator.Rejected == nil || generator.AttachmentCount != nil || generator.AttachmentMetadataBytes != nil {
		return nil, ErrInvalid
	}
	boundary := mimeFixtureGeneratorBoundary{
		Kind:      generator.Kind,
		Dimension: generator.Dimension,
		Accepted:  *generator.Accepted,
		Rejected:  *generator.Rejected,
	}
	if err := boundary.Validate(); err != nil {
		return nil, err
	}
	return []mimeFixtureGeneratorBoundary{boundary}, nil
}

func (limit mimeFixtureGeneratorLimit) Boundary(kind, dimension string) (mimeFixtureGeneratorBoundary, error) {
	if limit.Accepted == nil || limit.Rejected == nil {
		return mimeFixtureGeneratorBoundary{}, ErrInvalid
	}
	boundary := mimeFixtureGeneratorBoundary{
		Kind:      kind,
		Dimension: dimension,
		Accepted:  *limit.Accepted,
		Rejected:  *limit.Rejected,
	}
	if err := boundary.Validate(); err != nil {
		return mimeFixtureGeneratorBoundary{}, err
	}
	return boundary, nil
}

func (boundary mimeFixtureGeneratorBoundary) Validate() error {
	if boundary.Accepted == 0 || boundary.Rejected != boundary.Accepted+1 {
		return ErrInvalid
	}
	switch boundary.Kind + ":" + boundary.Dimension {
	case "nested_multipart:depth":
		if boundary.Accepted != 64 {
			return ErrInvalid
		}
	case "repeated_parts:part_count":
		if boundary.Accepted != 2000 {
			return ErrInvalid
		}
	case "header_bytes:header_bytes":
		if boundary.Accepted != 2<<20 {
			return ErrInvalid
		}
	case "attachment_bytes:attachment_bytes":
		if boundary.Accepted != 50<<20 {
			return ErrInvalid
		}
	case "aggregate_attachment_bytes:aggregate_attachment_bytes":
		if boundary.Accepted != 100<<20 {
			return ErrInvalid
		}
	case "header_bytes:body_bytes":
		if boundary.Accepted != 1<<20 {
			return ErrInvalid
		}
	case "repeated_parts:attachment_count":
		if boundary.Accepted != 256 {
			return ErrInvalid
		}
	case "repeated_parts:attachment_metadata_bytes":
		if boundary.Accepted != 64<<10 {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

// runMIMEFixtureBoundary deliberately drives the production parser twice from
// the fixture's literal N and N+1 inputs.  It never derives an expectation
// from a fixture result, so changing a limit or accepting an overflow makes
// this test fail.
func runMIMEFixtureBoundary(generator mimeFixtureGeneratorBoundary) error {
	if err := generator.Validate(); err != nil {
		return err
	}
	accepted, err := generatedMIMEMessage(generator, generator.Accepted)
	if err != nil {
		return err
	}
	if normalized, err := NormalizeMIMEMessage(bytes.NewReader(accepted)); err != nil {
		return fmt.Errorf("accepted: %w", err)
	} else if generator.Dimension == "body_bytes" && normalized.TextBody.State != BodyComplete {
		return fmt.Errorf("accepted body state = %s", normalized.TextBody.State)
	}
	rejected, err := generatedMIMEMessage(generator, generator.Rejected)
	if err != nil {
		return err
	}
	normalized, err := NormalizeMIMEMessage(bytes.NewReader(rejected))
	switch generator.Dimension {
	case "body_bytes":
		if err != nil || normalized.TextBody.State != BodyOmittedOversized || normalized.TextBody.Value != "" {
			return fmt.Errorf("rejected body = %#v, %v", normalized.TextBody, err)
		}
		return nil
	case "attachment_bytes", "aggregate_attachment_bytes":
		if err != nil {
			return fmt.Errorf("lazy attachment metadata = %w", err)
		}
		return nil
	default:
		if !errors.Is(err, ErrResourceLimit) {
			return fmt.Errorf("rejected error = %v", err)
		}
		return nil
	}
}

func generatedMIMEMessage(generator mimeFixtureGeneratorBoundary, amount uint64) ([]byte, error) {
	if amount > uint64(^uint(0)>>1) {
		return nil, ErrResourceLimit
	}
	n := int(amount)
	switch generator.Dimension {
	case "body_bytes":
		return append([]byte("Content-Type: text/plain; charset=utf-8\r\n\r\n"), bytes.Repeat([]byte("b"), n)...), nil
	case "header_bytes":
		const framing = "Subject: \r\n\r\n"
		if n < len(framing) {
			return nil, ErrInvalid
		}
		return append(append([]byte("Subject: "), bytes.Repeat([]byte("h"), n-len(framing))...), []byte("\r\n\r\nbody")...), nil
	case "attachment_bytes":
		var message bytes.Buffer
		message.WriteString("Content-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=fixture.bin\r\nContent-Transfer-Encoding: base64\r\n\r\n")
		message.Write(generatedBase64AttachmentBody(n))
		message.WriteString("\r\n")
		return message.Bytes(), nil
	case "aggregate_attachment_bytes":
		// Three sub-50 MiB leaves isolate the message aggregate boundary. Two
		// halves would make the +1 source fail the per-part cap first and never
		// exercise the 100 MiB cross-reader accounting contract.
		first := n / 3
		second := (n - first) / 2
		third := n - first - second
		var message bytes.Buffer
		message.WriteString("Content-Type: multipart/mixed; boundary=fixture\r\n\r\n")
		for _, size := range []int{first, second, third} {
			message.WriteString("--fixture\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=fixture.bin\r\nContent-Transfer-Encoding: binary\r\n\r\n")
			message.Write(bytes.Repeat([]byte("a"), size))
			message.WriteString("\r\n")
		}
		message.WriteString("--fixture--\r\n")
		return message.Bytes(), nil
	case "attachment_count":
		var message bytes.Buffer
		message.WriteString("Content-Type: multipart/mixed; boundary=fixture\r\n\r\n")
		for index := 0; index < n; index++ {
			fmt.Fprintf(&message, "--fixture\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=%d.bin\r\n\r\nx\r\n", index)
		}
		message.WriteString("--fixture--\r\n")
		return message.Bytes(), nil
	case "attachment_metadata_bytes":
		filenames, err := generatedAttachmentMetadataFilenames(n)
		if err != nil {
			return nil, err
		}
		var message bytes.Buffer
		message.WriteString("Content-Type: multipart/mixed; boundary=fixture\r\n\r\n")
		for _, filename := range filenames {
			fmt.Fprintf(&message, "--fixture\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=\"%s\"\r\n\r\nx\r\n", filename)
		}
		message.WriteString("--fixture--\r\n")
		return message.Bytes(), nil
	case "part_count":
		var message bytes.Buffer
		message.WriteString("Content-Type: multipart/mixed; boundary=fixture\r\n\r\n")
		for index := 0; index < n; index++ {
			fmt.Fprintf(&message, "--fixture\r\nContent-Type: application/x-fixture-%d\r\n\r\nx\r\n", index)
		}
		message.WriteString("--fixture--\r\n")
		return message.Bytes(), nil
	case "depth":
		var message bytes.Buffer
		for index := 0; index < n; index++ {
			fmt.Fprintf(&message, "Content-Type: multipart/mixed; boundary=b%d\r\n\r\n--b%d\r\n", index, index)
		}
		message.WriteString("Content-Type: text/plain\r\n\r\nx\r\n")
		for index := n - 1; index >= 0; index-- {
			fmt.Fprintf(&message, "--b%d--\r\n", index)
		}
		return message.Bytes(), nil
	default:
		return nil, ErrInvalid
	}
}

func generatedBase64AttachmentBody(decodedBytes int) []byte {
	result := bytes.Repeat([]byte("YWFh"), decodedBytes/3)
	switch decodedBytes % 3 {
	case 1:
		return append(result, "YQ=="...)
	case 2:
		return append(result, "YWE="...)
	default:
		return result
	}
}

// generatedAttachmentMetadataFilenames mirrors the frozen descriptor
// accounting inputs, not a normalizer result: 256 attachment paths, MIME type
// and disposition tokens have fixed byte lengths, while bounded filenames fill
// the exact shared 64 KiB N/N+1 target.
func generatedAttachmentMetadataFilenames(total int) ([]string, error) {
	const count = maxMIMEAttachments
	fixedPerPart := len("application/octet-stream") + len("attachment")
	fixed := 0
	for index := 1; index <= count; index++ {
		fixed += len(strconv.Itoa(index)) + fixedPerPart
	}
	minimum := fixed + count
	maximum := fixed + count*255
	if total < minimum || total > maximum {
		return nil, ErrInvalid
	}
	remaining := total - minimum
	filenames := make([]string, 0, count)
	for range count {
		extra := remaining
		if extra > 254 {
			extra = 254
		}
		remaining -= extra
		filenames = append(filenames, strings.Repeat("a", extra+1))
	}
	return filenames, nil
}

type mimeFixtureExpected struct {
	Result     string                 `json:"result"`
	Error      string                 `json:"error"`
	Normalized *mimeFixtureNormalized `json:"normalized"`
}
type mimeFixtureNormalized struct {
	Subject       string                `json:"subject"`
	RFCMessageID  string                `json:"rfcMessageID"`
	Date          string                `json:"date"`
	From          []fixtureAddress      `json:"from"`
	Sender        *fixtureAddress       `json:"sender"`
	ReplyTo       []fixtureAddress      `json:"replyTo"`
	To            []fixtureAddress      `json:"to"`
	CC            []fixtureAddress      `json:"cc"`
	BCC           []fixtureAddress      `json:"bcc"`
	InReplyTo     []string              `json:"inReplyTo"`
	References    []string              `json:"references"`
	TextBody      BodyValue             `json:"textBody"`
	HTMLBody      BodyValue             `json:"htmlBody"`
	Parts         []fixturePart         `json:"parts"`
	CalendarParts []fixtureCalendarPart `json:"calendarParts"`
}

type fixtureCalendarPart struct {
	Path   string `json:"path"`
	Method string `json:"method"`
}

type fixtureAddress struct {
	DisplayName string `json:"displayName"`
	Mailbox     string `json:"mailbox"`
}
type fixturePart struct {
	Path         string            `json:"path"`
	Filename     string            `json:"filename"`
	MediaType    string            `json:"mediaType"`
	Disposition  string            `json:"disposition"`
	ContentID    string            `json:"contentID"`
	DeclaredSize uint64            `json:"declaredSize"`
	Bytes        *fixturePartBytes `json:"bytes"`
	BytesError   string            `json:"bytesError"`
}

type fixturePartBytes struct {
	Base64 string `json:"base64"`
	Size   int    `json:"size"`
	SHA256 string `json:"sha256"`
}

func (value mimeFixtureNormalized) hasCompleteShape() bool {
	return value.Subject != "" || value.RFCMessageID != "" || value.Date != "" || value.From != nil || value.ReplyTo != nil || value.To != nil || value.CC != nil || value.BCC != nil || value.InReplyTo != nil || value.References != nil || value.Parts != nil
}

func equalMIMENormalized(got NormalizedMessage, want mimeFixtureNormalized) bool {
	addresses := func(values []Address) []fixtureAddress {
		result := make([]fixtureAddress, len(values))
		for i, value := range values {
			result[i] = fixtureAddress{DisplayName: value.DisplayName, Mailbox: value.Mailbox}
		}
		return result
	}
	var sender *fixtureAddress
	if got.Sender != nil {
		sender = &fixtureAddress{DisplayName: got.Sender.DisplayName, Mailbox: got.Sender.Mailbox}
	}
	date := ""
	if got.SentAt != nil {
		date = got.SentAt.UTC().Format(time.RFC3339)
	}
	parts := make([]fixturePart, len(got.Parts))
	for i, part := range got.Parts {
		parts[i] = fixturePart{Path: part.Path, Filename: part.Filename, MediaType: part.MIMEType, Disposition: string(part.Disposition), ContentID: part.ContentID, DeclaredSize: part.DeclaredSize}
	}
	same := func(left, right []string) bool {
		if len(left) != len(right) {
			return false
		}
		for i := range left {
			if left[i] != right[i] {
				return false
			}
		}
		return true
	}
	sameAddresses := func(left, right []fixtureAddress) bool {
		if len(left) != len(right) {
			return false
		}
		for i := range left {
			if left[i] != right[i] {
				return false
			}
		}
		return true
	}
	sameParts := func(left, right []fixturePart) bool {
		if len(left) != len(right) {
			return false
		}
		for i := range left {
			if left[i].Path != right[i].Path ||
				left[i].Filename != right[i].Filename ||
				left[i].MediaType != right[i].MediaType ||
				left[i].Disposition != right[i].Disposition ||
				left[i].ContentID != right[i].ContentID ||
				left[i].DeclaredSize != right[i].DeclaredSize {
				return false
			}
		}
		return true
	}
	if want.CalendarParts == nil || len(got.CalendarParts) != len(want.CalendarParts) {
		return false
	}
	for i, part := range got.CalendarParts {
		if part.Path != want.CalendarParts[i].Path || part.Method != want.CalendarParts[i].Method {
			return false
		}
	}
	return got.Subject == want.Subject && got.RFCMessageID == want.RFCMessageID && date == want.Date && sameAddresses(addresses(got.From), want.From) && ((sender == nil && want.Sender == nil) || (sender != nil && want.Sender != nil && *sender == *want.Sender)) && sameAddresses(addresses(got.ReplyTo), want.ReplyTo) && sameAddresses(addresses(got.To), want.To) && sameAddresses(addresses(got.CC), want.CC) && sameAddresses(addresses(got.BCC), want.BCC) && same(got.InReplyTo, want.InReplyTo) && same(got.References, want.References) && got.TextBody == want.TextBody && got.HTMLBody == want.HTMLBody && sameParts(parts, want.Parts)
}

func assertFixtureCases(t *testing.T, filename string, wanted []string) {
	t.Helper()
	contents, err := os.ReadFile(filepath.Join(providerFixturesDir, filename))
	if err != nil {
		t.Fatal(err)
	}
	decoder := json.NewDecoder(bytes.NewReader(contents))
	decoder.DisallowUnknownFields()
	var document fixtureDocument
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	if document.SchemaVersion != 1 {
		t.Fatalf("schemaVersion = %d, want 1", document.SchemaVersion)
	}
	if len(document.Cases) != len(wanted) {
		t.Fatalf("case count = %d, want %d", len(document.Cases), len(wanted))
	}
	seen := make(map[string]bool, len(document.Cases))
	for _, item := range document.Cases {
		if item.ID == "" || seen[item.ID] || item.Provider == "" || item.Transport == "" || item.Authentication == "" || len(item.Script) == 0 || len(item.Expected) == 0 {
			t.Fatalf("invalid or duplicate case %q", item.ID)
		}
		if filename == "mime-corpus.json" {
			var expected struct {
				Result string `json:"result"`
			}
			if err := json.Unmarshal(item.Expected, &expected); err != nil || expected.Result == "" || expected.Result == "fixture" {
				t.Fatalf("%s has no MIME expected result", item.ID)
			}
		} else {
			var expected struct {
				Normalized map[string]any `json:"normalized"`
			}
			if err := json.Unmarshal(item.Expected, &expected); err != nil || expected.Normalized == nil || expected.Normalized["result"] == "fixture" {
				t.Fatalf("%s has no transcript expected result", item.ID)
			}
		}
		seen[item.ID] = true
	}
	for _, id := range wanted {
		if !seen[id] {
			t.Fatalf("missing case %q", id)
		}
	}
}

// assertMIMEDecodedParts checks the hydration and calendar decoders against
// the same expectation as NormalizeMIMEMessage: DecodeMIMEAttachments yields
// each part's bytes (or the protocol error the corpus names), and
// DecodeCalendarParts finds the same calendar leaves.
func assertMIMEDecodedParts(t *testing.T, id string, raw []byte, want mimeFixtureNormalized) {
	t.Helper()
	decoded, err := DecodeMIMEAttachments(bytes.NewReader(raw))
	failing := false
	for _, part := range want.Parts {
		failing = failing || part.BytesError != ""
	}
	if failing {
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("%s DecodeMIMEAttachments() = %v, want a protocol error", id, err)
		}
	} else {
		if err != nil || len(decoded) != len(want.Parts) {
			t.Fatalf("%s DecodeMIMEAttachments() = %d parts, %v; want %d", id, len(decoded), err, len(want.Parts))
		}
		for i, part := range decoded {
			expected := want.Parts[i]
			if expected.Bytes == nil || part.Descriptor.Path != expected.Path || part.Descriptor.Filename != expected.Filename || part.Descriptor.MIMEType != expected.MediaType || string(part.Descriptor.Disposition) != expected.Disposition || part.Descriptor.ContentID != expected.ContentID {
				t.Fatalf("%s decoded part %d = %#v, want %#v", id, i, part.Descriptor, expected)
			}
			if base64.StdEncoding.EncodeToString(part.Bytes) != expected.Bytes.Base64 || len(part.Bytes) != expected.Bytes.Size {
				t.Fatalf("%s decoded part %s bytes = %q, want %s", id, expected.Path, part.Bytes, expected.Bytes.Base64)
			}
		}
	}
	calendar, err := DecodeCalendarParts(bytes.NewReader(raw))
	if err != nil || len(calendar) != len(want.CalendarParts) {
		t.Fatalf("%s DecodeCalendarParts() = %#v, %v; want %#v", id, calendar, err, want.CalendarParts)
	}
	for i, part := range calendar {
		if part.Path != want.CalendarParts[i].Path || part.Method != want.CalendarParts[i].Method || len(part.Bytes) == 0 {
			t.Fatalf("%s calendar part %d = %#v, want %#v", id, i, part, want.CalendarParts[i])
		}
	}
}
