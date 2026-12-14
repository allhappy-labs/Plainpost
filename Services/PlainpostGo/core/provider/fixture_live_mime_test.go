package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestMIMECorpusUsesLiveSynchronizeAndLazyFetchPart is intentionally separate
// from the parser conformance test: every literal corpus source must cross the
// public TLS session boundary before its frozen normalized projection or part
// bytes can be accepted.
func TestMIMECorpusUsesLiveSynchronizeAndLazyFetchPart(t *testing.T) {
	runLiveMIMEFixtureCorpus(t)
}

// TestMIMEGeneratedBoundaryCasesCrossLiveSynchronizeAndFetchPart closes the
// old parser-only escape hatch. Every deterministic N/N+1 source must cross
// the same authenticated Sync and lazy-hydration boundary as a literal corpus
// message; attachment limits are not accepted from metadata alone.
func TestMIMEGeneratedBoundaryCasesCrossLiveSynchronizeAndFetchPart(t *testing.T) {
	boundaries := loadMIMEFixtureGenerators(t)
	if len(boundaries) != 8 {
		t.Fatalf("generated MIME boundary count = %d, want 8", len(boundaries))
	}
	for _, boundary := range boundaries {
		boundary := boundary
		t.Run(boundary.id, func(t *testing.T) {
			runLiveMIMEGeneratedBoundary(t, boundary)
		})
	}
}

// TestMIMEHeaderBoundarySourcesCrossLiveSynchronizeAndFetchPart makes the
// compact shared address and Message-ID boundary recipes real RFC 5322 input
// before the runtime decides whether their metadata can be committed. The
// accepted side must also hydrate its ordinary text leaf, so this cannot
// regress into a normalizer-only assertion.
func TestMIMEHeaderBoundarySourcesCrossLiveSynchronizeAndFetchPart(t *testing.T) {
	sources := loadMIMEHeaderBoundarySources(t)
	if len(sources) != 4 {
		t.Fatalf("MIME header boundary source count = %d, want 4", len(sources))
	}
	for _, source := range sources {
		source := source
		t.Run(source.Name(), func(t *testing.T) {
			runLiveMIMEHeaderBoundary(t, source)
		})
	}
}

// TestMIMELazyAggregateLimitCrossesSynchronizeAndFetchPart proves the
// message-wide attachment budget at the public boundary. Each lazy body is
// independently under its per-part limit, but the second crosses the shared
// decoded budget by exactly one byte after a real Synchronize published both
// descriptors. Base64 makes the distinction load-bearing: the wire literals
// are four bytes each while their decoded attachment values are three bytes.
func TestMIMELazyAggregateLimitCrossesSynchronizeAndFetchPart(t *testing.T) {
	previousLimit := runtimeMIMEAggregateBytes
	runtimeMIMEAggregateBytes = 5
	t.Cleanup(func() { runtimeMIMEAggregateBytes = previousLimit })
	raw := []byte("Content-Type: multipart/mixed; boundary=aggregate\r\n\r\n" +
		"--aggregate\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=one.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nYWJj\r\n" +
		"--aggregate\r\nContent-Type: application/octet-stream\r\nContent-Disposition: attachment; filename=two.bin\r\nContent-Transfer-Encoding: base64\r\n\r\nZGVm\r\n" +
		"--aggregate--\r\n")
	fixture, err := newLiveMIMEFixture(raw)
	if err != nil {
		t.Fatal(err)
	}
	server := startLiveMIMEFixtureServer(t, fixture)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: server.roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, _ := identity.ParseAccountID("85858585-8585-4585-8585-858585858585")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x85}, 32))
	opened, err := Open(context.Background(), SessionConfig{Account: account, Logical: logical, Provider: ProviderGeneric, IMAPUsername: "user", SMTPUsername: "user", Generic: &GenericProfile{Authentication: AuthenticationAppPassword, IMAP: Endpoint{Host: "localhost", Port: server.port(), Security: TransportImplicitTLS}, SMTP: Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS}, SentPolicy: SentDisabled}}, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	mailbox := MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil || len(page.Changes[0].Message.Parts) != 2 {
		t.Fatalf("Synchronize() = %#v, %v", page, err)
	}
	for index, want := range []string{"abc", "def"} {
		path := strconv.Itoa(index + 1)
		part, fetchErr := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: path})
		if fetchErr != nil {
			t.Fatalf("FetchPart(%q) = %v", path, fetchErr)
		}
		got, readErr := io.ReadAll(part)
		if index == 0 {
			closeErr := part.Close()
			if readErr != nil || closeErr != nil || string(got) != want {
				t.Fatalf("first FetchPart() = %q, %v / %v", got, readErr, closeErr)
			}
		}
		if index == 1 && (!errors.Is(readErr, ErrResourceLimit) || string(got) != want) {
			t.Fatalf("aggregate +1 FetchPart() = %q, %v", got, readErr)
		}
	}
	// The aggregate reader manufactures its own limit error after decoded
	// bytes cross the budget, so this check catches the old caller-Close-only
	// release path. The overflow itself must close the real IMAP literal and
	// release the runtime's one ownership entry.
	concrete, ok := opened.(*session)
	if !ok {
		t.Fatalf("opened session = %T, want *session", opened)
	}
	runtime, ok := concrete.runtime.(*liveRuntime)
	if !ok {
		t.Fatalf("runtime = %T, want *liveRuntime", concrete.runtime)
	}
	runtime.mu.Lock()
	held := len(runtime.partSessions)
	runtime.mu.Unlock()
	if held != 0 {
		t.Fatalf("aggregate overflow retained %d IMAP part sessions without caller Close", held)
	}
}

// liveMIMEFixture is a test IMAP peer input, derived only from the literal
// RFC 5322 source. It deliberately does not read fixture expectations: the
// public runtime must produce those independently after it sees these server
// values through BODYSTRUCTURE, header, and lazy BODY.PEEK[path] fetches.
type liveMIMEFixture struct {
	header        []byte
	bodyStructure string
	leaves        map[string]liveMIMEFixtureLeaf
}

type liveMIMEFixtureLeaf struct {
	body []byte
}

type liveMIMEFixtureCase struct {
	id       string
	expected mimeFixtureExpected
	fixture  liveMIMEFixture
}

type liveMIMEGeneratorFixture struct {
	id        string
	generator mimeFixtureGeneratorBoundary
}

// runLiveMIMEFixtureCorpus serves every literal case twice: once with the
// BODYSTRUCTURE parameters decoded, as Gmail answers, and once as the header
// wrote them, as Dovecot answers (RFC 2231 continuations and charsets, RFC
// 2047 encoded words left to the client).
func runLiveMIMEFixtureCorpus(t *testing.T) {
	t.Helper()
	for _, peer := range []struct {
		name          string
		rawParameters bool
	}{{"decoded-parameters", false}, {"raw-parameters", true}} {
		cases := loadLiveMIMEFixtureCases(t, peer.rawParameters)
		if len(cases) != 31 {
			t.Fatalf("literal MIME fixture count = %d, want 31", len(cases))
		}
		for _, fixture := range cases {
			fixture := fixture
			t.Run(peer.name+"/"+fixture.id, func(t *testing.T) {
				runLiveMIMEFixtureCase(t, fixture)
			})
		}
	}
}

func loadLiveMIMEFixtureCases(t *testing.T, rawParameters bool) []liveMIMEFixtureCase {
	t.Helper()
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
	result := make([]liveMIMEFixtureCase, 0, len(document.Cases))
	for _, item := range document.Cases {
		if item.InputBase64 == "" || item.pendingFor(t, "go") {
			continue
		}
		var expected mimeFixtureExpected
		if err := json.Unmarshal(item.Expected, &expected); err != nil {
			t.Fatalf("%s expected: %v", item.ID, err)
		}
		if expected.Result != "normalized" || expected.Normalized == nil || !expected.Normalized.hasCompleteShape() {
			t.Fatalf("%s has no normalized literal expectation", item.ID)
		}
		raw, err := base64.StdEncoding.DecodeString(item.InputBase64)
		if err != nil {
			t.Fatalf("%s base64: %v", item.ID, err)
		}
		serverInput, err := newLiveMIMEFixtureWith(raw, rawParameters)
		if err != nil {
			t.Fatalf("%s IMAP source: %v", item.ID, err)
		}
		result = append(result, liveMIMEFixtureCase{id: item.ID, expected: expected, fixture: serverInput})
	}
	return result
}

func loadMIMEFixtureGenerators(t *testing.T) []liveMIMEGeneratorFixture {
	t.Helper()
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
	result := make([]liveMIMEGeneratorFixture, 0, len(document.Cases))
	for _, item := range document.Cases {
		if len(item.Generator) == 0 {
			continue
		}
		generator, err := decodeMIMEFixtureGenerator(item.Generator)
		if err != nil {
			t.Fatalf("%s generator: %v", item.ID, err)
		}
		boundaries, err := generator.Boundaries()
		if err != nil {
			t.Fatalf("%s generator boundaries: %v", item.ID, err)
		}
		for _, boundary := range boundaries {
			result = append(result, liveMIMEGeneratorFixture{
				id:        item.ID + "/" + boundary.Dimension,
				generator: boundary,
			})
		}
	}
	return result
}

func runLiveMIMEGeneratedBoundary(t *testing.T, fixture liveMIMEGeneratorFixture) {
	t.Helper()
	t.Run("accepted", func(t *testing.T) {
		runLiveMIMEGeneratedSource(t, fixture, fixture.generator.Accepted, true)
	})
	t.Run("rejected", func(t *testing.T) {
		runLiveMIMEGeneratedSource(t, fixture, fixture.generator.Rejected, false)
	})
}

func runLiveMIMEHeaderBoundary(t *testing.T, source mimeFixtureHeaderBoundary) {
	t.Helper()
	accepted, err := source.Message(source.Accepted)
	if err != nil {
		t.Fatal(err)
	}
	acceptedFixture, err := newLiveMIMEFixture(accepted)
	if err != nil {
		t.Fatal(err)
	}
	opened, mailbox, _ := openLiveMIMEFixtureSession(t, acceptedFixture)
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
		t.Fatalf("accepted Synchronize() = %#v, %v", page, err)
	}
	if !source.matches(*page.Changes[0].Message, source.Accepted) {
		t.Fatalf("accepted projection does not retain %s = %d", source.Name(), source.Accepted)
	}
	if err := fetchGeneratedMIMEParts(opened, mailbox, *page.Changes[0].Message, false); err != nil {
		t.Fatalf("accepted FetchPart() = %v", err)
	}
	if err := opened.Close(); err != nil {
		t.Fatalf("accepted Close() = %v", err)
	}

	rejected, err := source.Message(source.Rejected)
	if err != nil {
		t.Fatal(err)
	}
	rejectedFixture, err := newLiveMIMEFixture(rejected)
	if err != nil {
		t.Fatal(err)
	}
	opened, mailbox, _ = openLiveMIMEFixtureSession(t, rejectedFixture)
	page, err = opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	// A list one past its bound keeps the leading entries that fit; the
	// message, and its mailbox, are not lost to a long header.
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
		t.Fatalf("rejected Synchronize() = %#v, %v; want the message kept", page, err)
	}
	if !source.within(*page.Changes[0].Message) {
		t.Fatalf("rejected projection keeps %s past its bound", source.Name())
	}
}

// within reports whether the message's list for this source stays inside
// both bounds after the list one past them was read.
func (source mimeFixtureHeaderBoundary) within(message NormalizedMessage) bool {
	count, used := 0, 0
	switch source.Header {
	case "in_reply_to", "references":
		values := message.InReplyTo
		if source.Header == "references" {
			values = message.References
		}
		count = len(values)
		for _, value := range values {
			used += len(value)
		}
	case "to", "cc":
		values := message.To
		if source.Header == "cc" {
			values = message.CC
		}
		count = len(values)
		for _, value := range values {
			used += len(value.DisplayName) + len(value.Mailbox)
		}
	default:
		return false
	}
	return count > 0 && count <= maxMIMEAddressEntries && used <= maxMIMEAddressBytes
}

func (source mimeFixtureHeaderBoundary) matches(message NormalizedMessage, amount uint64) bool {
	var count int
	var bytes int
	switch source.Header {
	case "in_reply_to":
		count = len(message.InReplyTo)
		for _, value := range message.InReplyTo {
			bytes += len(value)
		}
	case "references":
		count = len(message.References)
		for _, value := range message.References {
			bytes += len(value)
		}
	case "to":
		count = len(message.To)
		for _, value := range message.To {
			bytes += len(value.DisplayName) + len(value.Mailbox)
		}
	case "cc":
		count = len(message.CC)
		for _, value := range message.CC {
			bytes += len(value.DisplayName) + len(value.Mailbox)
		}
	default:
		return false
	}
	if source.Dimension == "count" {
		return count == int(amount)
	}
	return count == maxMIMEMessageIDs && uint64(bytes) == amount
}

func runLiveMIMEGeneratedSource(t *testing.T, fixture liveMIMEGeneratorFixture, amount uint64, accepted bool) {
	t.Helper()
	raw, err := generatedMIMEMessage(fixture.generator, amount)
	if err != nil {
		t.Fatal(err)
	}
	serverInput, err := newLiveMIMEFixture(raw)
	if err != nil {
		t.Fatalf("newLiveMIMEFixture(%d) = %v", amount, err)
	}
	opened, mailbox, _ := openLiveMIMEFixtureSession(t, serverInput)
	page, syncErr := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if accepted {
		if syncErr != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
			t.Fatalf("accepted Synchronize(%d) = %#v, %v", amount, page, syncErr)
		}
		message := page.Changes[0].Message
		if fixture.generator.Dimension == "body_bytes" && message.TextBody.State != BodyComplete {
			t.Fatalf("accepted body state = %#v", message.TextBody)
		}
		if err := fetchGeneratedMIMEParts(opened, mailbox, *message, generatedFetchesAllParts(fixture.generator)); err != nil {
			t.Fatalf("accepted lazy FetchPart(%d) = %v", amount, err)
		}
		return
	}

	switch fixture.generator.Dimension {
	case "attachment_bytes", "aggregate_attachment_bytes":
		if syncErr != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil {
			t.Fatalf("rejected attachment Synchronize(%d) = %#v, %v", amount, page, syncErr)
		}
		if err := fetchGeneratedMIMEParts(opened, mailbox, *page.Changes[0].Message, true); !errors.Is(err, ErrResourceLimit) {
			t.Fatalf("rejected attachment lazy FetchPart(%d) = %v, want resource limit", amount, err)
		}
	case "body_bytes":
		if syncErr != nil || len(page.Changes) != 1 || page.Changes[0].Message == nil || page.Changes[0].Message.TextBody.State != BodyOmittedOversized {
			t.Fatalf("rejected body Synchronize(%d) = %#v, %v", amount, page, syncErr)
		}
		if err := fetchGeneratedMIMEParts(opened, mailbox, *page.Changes[0].Message, false); err != nil {
			t.Fatalf("rejected body lazy FetchPart(%d) = %v", amount, err)
		}
	default:
		// One message past a structural bound is kept as a minimal message:
		// identity and metadata, no parts, its body omitted_oversized.
		if syncErr != nil || len(page.Changes) != 1 || page.Changes[0].Kind != ChangeUpsert || page.Changes[0].Message == nil {
			t.Fatalf("rejected Synchronize(%d) = %#v, %v; want the message kept minimal", amount, page, syncErr)
		}
		message := page.Changes[0].Message
		if message.TextBody.State != BodyOmittedOversized || message.HTMLBody.State != BodyAbsent || len(message.Parts) != 0 || message.ReceivedAt.IsZero() || message.ProviderStableID == "" {
			t.Fatalf("rejected minimal message(%d) = %#v", amount, message)
		}
	}
}

func generatedFetchesAllParts(generator mimeFixtureGeneratorBoundary) bool {
	switch generator.Dimension {
	case "attachment_bytes", "aggregate_attachment_bytes", "attachment_count":
		return true
	default:
		return false
	}
}

func fetchGeneratedMIMEParts(opened ProviderSession, mailbox MailboxRef, message NormalizedMessage, all bool) error {
	if len(message.partDescriptors) == 0 {
		return errors.New("synchronization exposed no lazy MIME descriptor")
	}
	count := len(message.partDescriptors)
	if !all {
		count = 1
	}
	var first error
	for _, descriptor := range message.partDescriptors[:count] {
		part, err := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: descriptor.Path})
		if err != nil {
			if first == nil {
				first = err
			}
			continue
		}
		_, readErr := io.Copy(io.Discard, part)
		closeErr := part.Close()
		if first == nil && readErr != nil {
			first = readErr
		}
		if first == nil && closeErr != nil {
			first = closeErr
		}
	}
	return first
}

func runLiveMIMEFixtureCase(t *testing.T, fixture liveMIMEFixtureCase) {
	t.Helper()
	opened, mailbox, server := openLiveMIMEFixtureSession(t, fixture.fixture)
	page, err := opened.Synchronize(context.Background(), SyncRequest{Mailbox: mailbox, Mode: SyncBaseline, PageSize: 1})
	if err != nil || len(page.Changes) != 1 || page.Changes[0].Kind != ChangeUpsert || page.Changes[0].Message == nil {
		t.Fatalf("Synchronize() = %#v, %v", page, err)
	}
	message := page.Changes[0].Message
	if !equalMIMENormalized(*message, *fixture.expected.Normalized) {
		t.Fatalf("Synchronize() normalized message = %#v, want %#v", message, fixture.expected.Normalized)
	}
	assertLiveMIMEFetchedParts(t, opened, mailbox, *message, fixture.expected.Normalized.Parts)
	for _, command := range server.commands() {
		if strings.Contains(command, " RFC822") {
			t.Fatalf("runtime eagerly fetched RFC822: %q", command)
		}
	}
}

// openLiveMIMEFixtureSession is the one test-only bridge from an RFC 5322
// source-derived IMAP peer to the public provider API. Literal and generated
// corpus cases share it so neither route can bypass Synchronize or FetchPart.
func openLiveMIMEFixtureSession(t *testing.T, fixture liveMIMEFixture) (ProviderSession, MailboxRef, *liveMIMEFixtureServer) {
	t.Helper()
	server := startLiveMIMEFixtureServer(t, fixture)
	previousTLS := runtimeTLSConfig
	runtimeTLSConfig = func(host string) *tls.Config {
		return &tls.Config{MinVersion: tls.VersionTLS12, ServerName: host, RootCAs: server.roots}
	}
	t.Cleanup(func() { runtimeTLSConfig = previousTLS })
	account, _ := identity.ParseAccountID("83838383-8383-4383-8383-838383838383")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x83}, 32))
	opened, err := Open(context.Background(), SessionConfig{
		Account:      account,
		Logical:      logical,
		Provider:     ProviderGeneric,
		IMAPUsername: "user",
		SMTPUsername: "user",
		Generic: &GenericProfile{
			Authentication: AuthenticationAppPassword,
			IMAP:           Endpoint{Host: "localhost", Port: server.port(), Security: TransportImplicitTLS},
			SMTP:           Endpoint{Host: "localhost", Port: 1, Security: TransportSTARTTLS},
			SentPolicy:     SentDisabled,
		},
	}, &recordingSecretStore{value: []byte("synthetic-password")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	return opened, MailboxRef{Logical: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}}, server
}

// assertLiveMIMEFetchedParts fetches every synchronized leaf, which makes a
// text-only literal exercise the same lazy session ownership as an attachment
// literal. Frozen bytes/errors are asserted for every published attachment.
func assertLiveMIMEFetchedParts(t *testing.T, opened ProviderSession, mailbox MailboxRef, message NormalizedMessage, expected []fixturePart) {
	t.Helper()
	wants := make(map[string]fixturePart, len(expected))
	for _, part := range expected {
		wants[part.Path] = part
	}
	if len(message.partDescriptors) == 0 {
		t.Fatal("Synchronize() exposed no fetchable MIME leaves")
	}
	seen := make(map[string]bool, len(message.partDescriptors))
	for _, descriptor := range message.partDescriptors {
		if seen[descriptor.Path] {
			t.Fatalf("duplicate synchronized descriptor path %q", descriptor.Path)
		}
		seen[descriptor.Path] = true
		part, err := opened.FetchPart(context.Background(), PartRequest{Ref: ProviderMessageRef{Mailbox: mailbox, RawID: "1"}, Path: descriptor.Path})
		if err != nil {
			t.Fatalf("FetchPart(%q) = %v", descriptor.Path, err)
		}
		if got := part.Descriptor(); got != descriptor {
			_ = part.Close()
			t.Fatalf("FetchPart(%q) descriptor = %#v, want %#v", descriptor.Path, got, descriptor)
		}
		value, readErr := io.ReadAll(part)
		closeErr := part.Close()
		want, attachment := wants[descriptor.Path]
		if !attachment {
			if readErr != nil || closeErr != nil {
				t.Fatalf("FetchPart(%q) = %q, %v / %v", descriptor.Path, value, readErr, closeErr)
			}
			continue
		}
		if want.BytesError == "protocol" {
			if !errors.Is(readErr, ErrProtocol) {
				t.Fatalf("FetchPart(%q) = %q, %v; want ErrProtocol", descriptor.Path, value, readErr)
			}
			continue
		}
		if readErr != nil || closeErr != nil || want.Bytes == nil {
			t.Fatalf("FetchPart(%q) = %q, %v / %v; want bytes", descriptor.Path, value, readErr, closeErr)
		}
		wantBytes, err := base64.StdEncoding.DecodeString(want.Bytes.Base64)
		if err != nil {
			t.Fatalf("FetchPart(%q) expected bytes: %v", descriptor.Path, err)
		}
		digest := sha256.Sum256(value)
		if !bytes.Equal(value, wantBytes) || len(value) != want.Bytes.Size || fmt.Sprintf("%x", digest) != want.Bytes.SHA256 {
			t.Fatalf("FetchPart(%q) = %x (%d, %x), want %x (%d, %s)", descriptor.Path, value, len(value), digest, wantBytes, want.Bytes.Size, want.Bytes.SHA256)
		}
	}
	if len(seen) < len(wants) {
		t.Fatalf("synchronized descriptors = %v, missing fixture attachments %#v", seen, expected)
	}
	for path := range wants {
		if !seen[path] {
			t.Fatalf("FetchPart never received published attachment path %q", path)
		}
	}
}

// newLiveMIMEFixture adapts literal MIME source into an IMAP server response.
// This is transport-fixture plumbing, not a second normalized-message parser:
// it keeps raw transfer bytes and reports only MIME's structural wire fields.
func newLiveMIMEFixture(raw []byte) (liveMIMEFixture, error) {
	return newLiveMIMEFixtureWith(raw, false)
}

// newLiveMIMEFixtureWith serves the BODYSTRUCTURE parameters decoded (Gmail)
// or, with rawParameters, as the header wrote them (Dovecot).
func newLiveMIMEFixtureWith(raw []byte, rawParameters bool) (liveMIMEFixture, error) {
	header, body, err := splitLiveMIMEHeader(raw)
	if err != nil {
		return liveMIMEFixture{}, err
	}
	headers := parseLiveMIMEHeaders(header)
	structure, leaves, err := buildLiveMIMEBodyStructure(headers, body, nil, rawParameters)
	if err != nil {
		return liveMIMEFixture{}, err
	}
	return liveMIMEFixture{header: header, bodyStructure: structure, leaves: leaves}, nil
}

func splitLiveMIMEHeader(raw []byte) ([]byte, []byte, error) {
	if boundary := bytes.Index(raw, []byte("\r\n\r\n")); boundary >= 0 {
		return raw[:boundary+4], raw[boundary+4:], nil
	}
	if boundary := bytes.Index(raw, []byte("\n\n")); boundary >= 0 {
		return raw[:boundary+2], raw[boundary+2:], nil
	}
	return nil, nil, fmt.Errorf("missing MIME header boundary")
}

type liveMIMEHeaders map[string]string

func (headers liveMIMEHeaders) Get(name string) string {
	return headers[strings.ToLower(name)]
}

// parseLiveMIMEHeaders accepts the literal corpus's raw header bytes. The
// production normalizer intentionally turns control characters in display
// headers into spaces, so the test peer cannot use net/textproto's stricter
// parser for this transport-only structural view.
func parseLiveMIMEHeaders(source []byte) liveMIMEHeaders {
	result := make(liveMIMEHeaders)
	current := ""
	for _, raw := range strings.Split(strings.ReplaceAll(string(source), "\r\n", "\n"), "\n") {
		if raw == "" {
			break
		}
		if (strings.HasPrefix(raw, " ") || strings.HasPrefix(raw, "\t")) && current != "" {
			result[current] += " " + strings.TrimSpace(raw)
			continue
		}
		name, value, found := strings.Cut(raw, ":")
		if !found {
			continue
		}
		current = strings.ToLower(strings.TrimSpace(name))
		result[current] = strings.TrimSpace(value)
	}
	return result
}

func liveMIMEHeadersFromPart(headers textproto.MIMEHeader) liveMIMEHeaders {
	result := make(liveMIMEHeaders, len(headers))
	for name, values := range headers {
		if len(values) != 0 {
			result[strings.ToLower(name)] = values[0]
		}
	}
	return result
}

func buildLiveMIMEBodyStructure(headers liveMIMEHeaders, body []byte, path []int, rawParameters bool) (string, map[string]liveMIMEFixtureLeaf, error) {
	mediaType, parameters := liveMIMEContentType(headers, rawParameters)
	major, minor, found := strings.Cut(mediaType, "/")
	if !found || major == "" || minor == "" {
		return "", nil, fmt.Errorf("invalid media type %q", mediaType)
	}
	if strings.EqualFold(major, "multipart") {
		boundary := parameters["boundary"]
		if boundary == "" {
			return "", nil, fmt.Errorf("multipart %q has no boundary", mediaType)
		}
		reader := multipart.NewReader(bytes.NewReader(body), boundary)
		children := make([]string, 0)
		leaves := make(map[string]liveMIMEFixtureLeaf)
		for index := 0; ; index++ {
			part, err := reader.NextRawPart()
			if err == io.EOF || (err != nil && index > 0 && strings.Contains(err.Error(), "EOF")) {
				// A multipart without its closing delimiter ends at the data's end.
				break
			}
			if err != nil {
				return "", nil, err
			}
			payload, err := io.ReadAll(part)
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
				return "", nil, err
			}
			childPath := append(append([]int(nil), path...), index)
			childHeaders := liveMIMEHeadersFromPart(part.Header)
			if strings.EqualFold(mediaType, "multipart/digest") && childHeaders.Get("Content-Type") == "" {
				// A server reports a digest part without a type as
				// message/rfc822, its RFC 2046 default.
				childHeaders["content-type"] = "message/rfc822"
			}
			structure, childLeaves, err := buildLiveMIMEBodyStructure(childHeaders, payload, childPath, rawParameters)
			if err != nil {
				return "", nil, err
			}
			children = append(children, structure)
			for key, leaf := range childLeaves {
				if _, duplicate := leaves[key]; duplicate {
					return "", nil, fmt.Errorf("duplicate MIME path %q", key)
				}
				leaves[key] = leaf
			}
		}
		if len(children) == 0 {
			return "", nil, fmt.Errorf("multipart %q has no children", mediaType)
		}
		return "(" + strings.Join(children, " ") + " " + liveIMAPQuoted(strings.ToUpper(minor)) + " " + liveIMAPParameters(parameters) + " NIL NIL)", leaves, nil
	}
	pathValue := partPathString(path)
	transferEncoding := headers.Get("Content-Transfer-Encoding")
	if transferEncoding == "" {
		transferEncoding = "8bit"
	}
	declaredSize := declaredPartSize(headers.Get("Content-Length"))
	disposition, dispositionParameters := liveMIMEDisposition(headers, rawParameters)
	leaves := map[string]liveMIMEFixtureLeaf{pathValue: liveMIMEFixtureLeaf{body: body}}
	// A message/rfc822 leaf carries its envelope, body structure and line
	// count (RFC 3501), and its parts are served at the encapsulated
	// message's IMAP paths.
	rfc822Fields := []string{}
	if strings.EqualFold(mediaType, "message/rfc822") {
		innerStructure, innerLeaves, err := buildLiveMIMEEncapsulated(body, path, rawParameters)
		if err != nil {
			return "", nil, err
		}
		for key, leaf := range innerLeaves {
			leaves[key] = leaf
		}
		rfc822Fields = []string{"(NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL)", innerStructure, "1"}
	}
	structure := "(" + strings.Join([]string{
		liveIMAPQuoted(strings.ToUpper(major)),
		liveIMAPQuoted(strings.ToUpper(minor)),
		liveIMAPParameters(parameters),
		liveIMAPOptional(headers.Get("Content-ID")),
		"NIL",
		liveIMAPQuoted(transferEncoding),
		strconv.FormatUint(declaredSize, 10),
	}, " ")
	if len(rfc822Fields) > 0 {
		structure += " " + strings.Join(rfc822Fields, " ")
	}
	structure += " " + strings.Join([]string{
		"NIL",
		liveIMAPDisposition(disposition, dispositionParameters),
		"NIL",
		"NIL",
	}, " ") + ")"
	return structure, leaves, nil
}

// buildLiveMIMEEncapsulated is the body structure of the message a
// message/rfc822 part at path carries, numbered as IMAP numbers it: P.1, P.2,
// … for a multipart message, P.1 for a single body.
func buildLiveMIMEEncapsulated(source []byte, path []int, rawParameters bool) (string, map[string]liveMIMEFixtureLeaf, error) {
	header, body, err := splitLiveMIMEHeader(source)
	if err != nil {
		return "", nil, err
	}
	headers := parseLiveMIMEHeaders(header)
	innerPath := append([]int(nil), path...)
	if len(innerPath) == 0 {
		innerPath = []int{0}
	}
	if mediaType, _ := liveMIMEContentType(headers, rawParameters); !strings.HasPrefix(mediaType, "multipart/") {
		innerPath = append(innerPath, 0)
	}
	return buildLiveMIMEBodyStructure(headers, body, innerPath, rawParameters)
}

func liveMIMEContentType(headers liveMIMEHeaders, rawParameters bool) (string, map[string]string) {
	value := headers.Get("Content-Type")
	if value == "" {
		return "text/plain", map[string]string{"charset": "us-ascii"}
	}
	// The peer answers BODYSTRUCTURE with decoded parameters, as Gmail does,
	// or raw ones, as Dovecot does, read with the production grammar so a
	// case's filename survives.
	mediaType, parameters := liveMIMEStructuredHeader(value, rawParameters)
	if mediaType == "" {
		return "text/plain", map[string]string{"charset": "us-ascii"}
	}
	return mediaType, parameters
}

func liveMIMEDisposition(headers liveMIMEHeaders, rawParameters bool) (string, map[string]string) {
	value := headers.Get("Content-Disposition")
	if value == "" {
		return "", nil
	}
	return liveMIMEStructuredHeader(value, rawParameters)
}

func liveMIMEStructuredHeader(value string, rawParameters bool) (string, map[string]string) {
	if rawParameters {
		return parseMIMEStructuredHeaderRaw(value)
	}
	return parseMIMEStructuredHeader(value)
}

func liveIMAPParameters(parameters map[string]string) string {
	if len(parameters) == 0 {
		return "NIL"
	}
	keys := make([]string, 0, len(parameters))
	for key := range parameters {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	values := make([]string, 0, len(keys)*2)
	for _, key := range keys {
		values = append(values, liveIMAPQuoted(key), liveIMAPQuoted(parameters[key]))
	}
	return "(" + strings.Join(values, " ") + ")"
}

func liveIMAPDisposition(disposition string, parameters map[string]string) string {
	if disposition == "" {
		return "NIL"
	}
	return "(" + liveIMAPQuoted(disposition) + " " + liveIMAPParameters(parameters) + ")"
}

func liveIMAPOptional(value string) string {
	if value == "" {
		return "NIL"
	}
	return liveIMAPQuoted(value)
}

func liveIMAPQuoted(value string) string {
	return `"` + strings.NewReplacer(`\\`, `\\\\`, `"`, `\\"`).Replace(value) + `"`
}

type liveMIMEFixtureServer struct {
	listener net.Listener
	roots    *x509.CertPool
	fixture  liveMIMEFixture

	mu       sync.Mutex
	served   []string
	clients  sync.WaitGroup
	accepted chan struct{}
}

func startLiveMIMEFixtureServer(t *testing.T, fixture liveMIMEFixture) *liveMIMEFixtureServer {
	t.Helper()
	certificate, roots := localCertificate(t, "localhost")
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
	if err != nil {
		t.Fatal(err)
	}
	server := &liveMIMEFixtureServer{listener: listener, roots: roots, fixture: fixture, accepted: make(chan struct{})}
	go func() {
		defer close(server.accepted)
		for {
			connection, err := listener.Accept()
			if err != nil {
				return
			}
			server.clients.Add(1)
			go func(connection *tls.Conn) {
				defer server.clients.Done()
				server.serve(connection)
			}(connection.(*tls.Conn))
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-server.accepted
		server.clients.Wait()
	})
	return server
}

func (server *liveMIMEFixtureServer) port() uint16 {
	return uint16(server.listener.Addr().(*net.TCPAddr).Port)
}

func (server *liveMIMEFixtureServer) record(command string) {
	server.mu.Lock()
	defer server.mu.Unlock()
	server.served = append(server.served, command)
}

func (server *liveMIMEFixtureServer) commands() []string {
	server.mu.Lock()
	defer server.mu.Unlock()
	return append([]string(nil), server.served...)
}

func (server *liveMIMEFixtureServer) serve(connection *tls.Conn) {
	defer connection.Close()
	if err := connection.Handshake(); err != nil {
		return
	}
	reader := bufio.NewReader(connection)
	if _, err := io.WriteString(connection, "* OK MIME fixture\r\n"); err != nil {
		return
	}
	if !server.respondCapability(reader, connection) || !server.respondLogin(reader, connection) || !server.respondCapability(reader, connection) {
		return
	}
	for {
		command, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		server.record(command)
		fields := strings.Fields(command)
		if len(fields) == 0 {
			continue
		}
		tag := fields[0]
		upper := strings.ToUpper(command)
		switch {
		case strings.Contains(upper, " LIST "):
			_, _ = io.WriteString(connection, "* LIST (\\Inbox) \"/\" \"INBOX\"\r\n"+tag+" OK listed\r\n")
		case strings.Contains(upper, " SELECT "):
			_, _ = io.WriteString(connection, "* OK [UIDVALIDITY 1] stable\r\n"+tag+" OK selected\r\n")
		case strings.Contains(upper, "UID SEARCH ALL"):
			_, _ = io.WriteString(connection, "* SEARCH 1\r\n"+tag+" OK searched\r\n")
		case strings.Contains(upper, "BODYSTRUCTURE"):
			server.writeBodyStructure(connection, tag)
		case strings.Contains(upper, "UID FETCH") && strings.Contains(upper, "INTERNALDATE"):
			_, _ = io.WriteString(connection, "* 1 FETCH (UID 1 FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\")\r\n"+tag+" OK fetched metadata\r\n")
		case strings.Contains(upper, "BODY.PEEK[HEADER.FIELDS"):
			server.writeLiteral(connection, tag, "HEADER.FIELDS (DATE FROM SUBJECT MESSAGE-ID IN-REPLY-TO REFERENCES)", liveMIMEHeaderFields(server.fixture.header, "Date", "From", "Subject", "Message-ID", "In-Reply-To", "References"))
		case strings.Contains(upper, "BODY.PEEK[HEADER]"):
			server.writeLiteral(connection, tag, "HEADER", server.fixture.header)
		case strings.Contains(upper, "BODY.PEEK["):
			path, ok := liveMIMEFetchPath(upper)
			leaf, present := server.fixture.leaves[path]
			if !ok || !present {
				_, _ = io.WriteString(connection, tag+" NO unknown MIME path\r\n")
				continue
			}
			server.writeLiteral(connection, tag, path, leaf.body)
		default:
			_, _ = io.WriteString(connection, tag+" BAD unexpected\r\n")
		}
	}
}

func (server *liveMIMEFixtureServer) writeBodyStructure(connection *tls.Conn, tag string) {
	const prefix = "* 1 FETCH (UID 1 FLAGS (\\Seen) INTERNALDATE \"10-Aug-2026 12:34:56 +0000\" BODYSTRUCTURE "
	if len(server.fixture.bodyStructure) <= 32<<10 {
		_, _ = io.WriteString(connection, prefix+server.fixture.bodyStructure+")\r\n"+tag+" OK fetched metadata\r\n")
		return
	}
	_, _ = io.WriteString(connection, prefix+"{"+strconv.Itoa(len(server.fixture.bodyStructure))+"}\r\n"+server.fixture.bodyStructure+")\r\n"+tag+" OK fetched metadata\r\n")
}

func (server *liveMIMEFixtureServer) respondCapability(reader *bufio.Reader, connection *tls.Conn) bool {
	command, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(strings.ToUpper(command), " CAPABILITY") {
		return false
	}
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}
	_, err = io.WriteString(connection, "* CAPABILITY IMAP4rev1 UIDPLUS\r\n"+fields[0]+" OK capability\r\n")
	return err == nil
}

func (server *liveMIMEFixtureServer) respondLogin(reader *bufio.Reader, connection *tls.Conn) bool {
	command, err := reader.ReadString('\n')
	if err != nil {
		return false
	}
	fields := strings.Fields(command)
	if len(fields) == 0 || !strings.Contains(strings.ToUpper(command), " LOGIN ") {
		return false
	}
	_, err = io.WriteString(connection, fields[0]+" OK authenticated\r\n")
	return err == nil
}

func (server *liveMIMEFixtureServer) writeLiteral(connection *tls.Conn, tag, path string, payload []byte) {
	_, _ = io.WriteString(connection, "* 1 FETCH (BODY["+path+"] {"+strconv.Itoa(len(payload))+"}\r\n")
	_, _ = connection.Write(payload)
	_, _ = io.WriteString(connection, ")\r\n"+tag+" OK fetched\r\n")
}

// liveMIMEHeaderFields answers HEADER.FIELDS: the named fields, unfolded
// continuation lines included, and the closing blank line.
func liveMIMEHeaderFields(header []byte, names ...string) []byte {
	var result bytes.Buffer
	keep := false
	for _, line := range strings.SplitAfter(string(header), "\n") {
		if strings.TrimRight(line, "\r\n") == "" {
			break
		}
		if line[0] != ' ' && line[0] != '\t' {
			keep = false
			for _, name := range names {
				if len(line) > len(name) && strings.EqualFold(line[:len(name)], name) && line[len(name)] == ':' {
					keep = true
				}
			}
		}
		if keep {
			result.WriteString(line)
		}
	}
	result.WriteString("\r\n")
	return result.Bytes()
}

func liveMIMEFetchPath(command string) (string, bool) {
	const prefix = "BODY.PEEK["
	start := strings.Index(command, prefix)
	if start < 0 {
		return "", false
	}
	start += len(prefix)
	end := strings.IndexByte(command[start:], ']')
	if end < 0 {
		return "", false
	}
	path := command[start : start+end]
	if path == "" || path == "HEADER" {
		return "", false
	}
	return path, true
}
