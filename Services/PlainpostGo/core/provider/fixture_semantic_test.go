package provider

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	imapwire "github.com/allhappy-labs/plainpost/services/core/provider/imap/wire"
	smtpwire "github.com/allhappy-labs/plainpost/services/core/provider/smtp/wire"
)

func replayIMAPFixture(conn net.Conn, script []transcriptStep, record *transcriptRecord) error {
	for _, step := range script {
		switch step.Kind {
		case "wire":
			expected, err := decodedFixtureBytes(step)
			if err != nil {
				return err
			}
			if step.Direction == "server" {
				if _, err := conn.Write(expected); err != nil {
					return err
				}
				record.server = append(record.server, append([]byte(nil), expected...))
				continue
			}
			actual, err := readExpectedWire(conn, expected)
			if err != nil {
				return err
			}
			record.client = append(record.client, actual)
			if !bytes.Equal(actual, expected) {
				return fmt.Errorf("client wire = %q, want %q", actual, expected)
			}
		case "auth":
			actual, err := readIMAPLine(conn)
			if err != nil {
				return err
			}
			record.client = append(record.client, []byte(actual))
			if !validSyntheticAuth(actual) {
				return fmt.Errorf("symbolic IMAP auth did not use runtime synthetic credential")
			}
		case "disconnect":
			return nil
		case "message", "data", "tls":
			return fmt.Errorf("IMAP transcript has invalid %q step", step.Kind)
		default:
			return fmt.Errorf("unknown IMAP transcript step %q", step.Kind)
		}
	}
	return nil
}

// TestIMAPTranscriptReplayRejectsMutatedClientWire proves a fixture's client
// bytes are executable transport assertions, rather than labels consumed by a
// synthetic server.
func TestIMAPTranscriptReplayRejectsMutatedClientWire(t *testing.T) {
	fixture := loadTranscriptFixtures(t, "imap-transcripts.json")[0]
	script := cloneScript(fixture.Script)
	for index := range script {
		if script[index].Kind == "wire" && script[index].Direction == "client" {
			script[index].BytesBase64 = base64.StdEncoding.EncodeToString([]byte("A0001 NOOP\r\n"))
			break
		}
	}
	clientConn, serverConn := net.Pipe()
	done := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		done <- replayIMAPFixture(serverConn, script, &transcriptRecord{})
	}()
	client, _ := imapwire.Authenticate(context.Background(), clientConn, "synthetic-user", "synthetic-secret", true)
	if client != nil {
		defer client.Close()
	}
	if err := <-done; err == nil {
		t.Fatal("mutated client wire was accepted by transcript replay")
	} else if !strings.Contains(err.Error(), "client wire") {
		t.Fatalf("mutated client wire failed for an unrelated reason: %v", err)
	}
}

// TestSMTPTranscriptReplayRejectsMutatedClientWire proves SMTP client wire
// phases are compared before any normalized observation is built.
func TestSMTPTranscriptReplayRejectsMutatedClientWire(t *testing.T) {
	fixture := loadTranscriptFixtures(t, "smtp-transcripts.json")[0]
	script := cloneScript(fixture.Script)
	for index := range script {
		if script[index].Kind == "wire" && script[index].Direction == "client" {
			script[index].BytesBase64 = base64.StdEncoding.EncodeToString([]byte("EHLO altered.invalid\r\n"))
			break
		}
	}
	certificate, roots := localCertificate(t, "fixture.local")
	clientConn, serverConn := net.Pipe()
	done := make(chan error, 1)
	go func() {
		defer serverConn.Close()
		done <- replaySMTPFixture(serverConn, script, certificate, &transcriptRecord{})
	}()
	from, recipients, message := mustScriptedMessage(t, script)
	_, _ = smtpwire.Submit(
		context.Background(), smtpwire.Endpoint{Host: "fixture.local", Port: 587},
		"synthetic-user", "synthetic-secret", false, from, recipients, message,
		smtpwire.Options{
			DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
			TLSConfig:   func(string) *tls.Config { return &tls.Config{RootCAs: roots} },
		},
	)
	if err := <-done; err == nil {
		t.Fatal("mutated SMTP client wire was accepted by transcript replay")
	} else if !strings.Contains(err.Error(), "client wire") {
		t.Fatalf("mutated SMTP client wire failed for an unrelated reason: %v", err)
	}
}

// TestSMTPTranscriptFixtureDrivesProductionWireAdapter executes every STARTTLS
// transcript through smtp/wire.Submit. Server behavior comes exclusively from
// scripted bytes; auth and message values are runtime-generated symbols.
func TestSMTPTranscriptFixtureDrivesProductionWireAdapter(t *testing.T) {
	certificate, roots := localCertificate(t, "fixture.local")
	for _, fixture := range loadTranscriptFixtures(t, "smtp-transcripts.json") {
		t.Run(fixture.ID, func(t *testing.T) {
			from, recipients, message := mustScriptedMessage(t, fixture.Script)
			clientConn, serverConn := net.Pipe()
			record := &transcriptRecord{}
			done := make(chan error, 1)
			go func() {
				defer serverConn.Close()
				done <- replaySMTPFixture(serverConn, fixture.Script, certificate, record)
			}()
			got, _ := smtpwire.Submit(
				context.Background(), smtpwire.Endpoint{Host: "fixture.local", Port: 587},
				"synthetic-user", "synthetic-secret", fixture.Authentication == "oauth_bearer", from, recipients, message,
				smtpwire.Options{
					DialContext: func(context.Context, string, string) (net.Conn, error) { return clientConn, nil },
					TLSConfig:   func(string) *tls.Config { return &tls.Config{RootCAs: roots} },
				},
			)
			if err := <-done; err != nil && fixture.ID != "oversized-response-and-message-fail-bounded" {
				t.Fatal(err)
			}
			actual := smtpObservation(record, smtpResult(got))
			if !reflect.DeepEqual(actual, fixture.Expected.Normalized.mapValue()) {
				t.Fatalf("observed normalized = %#v, expected %#v", actual, fixture.Expected.Normalized.mapValue())
			}
		})
	}
}

func replaySMTPFixture(raw net.Conn, script []transcriptStep, certificate tls.Certificate, record *transcriptRecord) error {
	var conn net.Conn = raw
	for _, step := range script {
		switch step.Kind {
		case "wire":
			expected, err := decodedFixtureBytes(step)
			if err != nil {
				return err
			}
			if step.Direction == "server" {
				if _, err := conn.Write(expected); err != nil {
					return err
				}
				record.server = append(record.server, append([]byte(nil), expected...))
				continue
			}
			actual, err := readExpectedWire(conn, expected)
			if err != nil {
				return err
			}
			record.client = append(record.client, actual)
			if !bytes.Equal(actual, expected) {
				return fmt.Errorf("client wire = %q, want %q", actual, expected)
			}
		case "tls":
			secured := tls.Server(raw, &tls.Config{Certificates: []tls.Certificate{certificate}})
			if err := secured.Handshake(); err != nil {
				return err
			}
			conn = secured
		case "auth":
			actual, err := readIMAPLine(conn)
			if err != nil {
				return err
			}
			record.client = append(record.client, []byte(actual))
			if !validSyntheticAuth(actual) {
				return fmt.Errorf("symbolic SMTP auth did not use runtime synthetic credential")
			}
		case "data":
			actual, err := readFixtureData(conn, step)
			if err != nil {
				return err
			}
			record.data = append(record.data, actual)
		case "message":
			// Message inputs are explicit symbolic values consumed by the client,
			// never server outcome controls.
		case "disconnect":
			return nil
		default:
			return fmt.Errorf("unknown SMTP transcript step %q", step.Kind)
		}
	}
	return nil
}

func readFixtureData(conn net.Conn, step transcriptStep) ([]byte, error) {
	if prefix := step.PrefixSize; prefix != "" {
		var length int
		if _, err := fmt.Sscanf(prefix, "%d", &length); err != nil || length <= 0 {
			return nil, ErrInvalid
		}
		return readExact(conn, length)
	}
	value, err := readSMTPData(conn)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(value)
	if step.MessageSHA256 != hex.EncodeToString(digest[:]) || step.MessageSize != fmt.Sprintf("%d", len(value)) {
		return nil, fmt.Errorf("DATA bytes did not match runtime marker")
	}
	return value, nil
}

type transcriptRecord struct {
	client [][]byte
	server [][]byte
	data   [][]byte
}

type transcriptFixture struct {
	ID             string             `json:"id"`
	Provider       string             `json:"provider"`
	Transport      string             `json:"transport"`
	Authentication string             `json:"authentication"`
	Script         []transcriptStep   `json:"script"`
	Expected       transcriptExpected `json:"expected"`
}

// fixtureSemanticOperation is the typed semantic stimulus for a shared IMAP
// case. It lives outside the byte script so changing a final expected client
// line can never alter the public ProviderSession call being exercised.
type fixtureSemanticOperation struct {
	ID       string                           `json:"id"`
	Input    fixtureSemanticOperationInput    `json:"input"`
	Expected fixtureSemanticOperationExpected `json:"expected"`
}

// fixtureSemanticOperationInput is a closed tagged union.  The common
// provider/peer context is shared, while every action owns a concrete payload
// type containing only the fields that action accepts.  It intentionally has
// no all-action property bag and no decoded-field-map escape hatch.
type fixtureSemanticOperationInput struct {
	value fixtureSemanticActionInput
}

type fixtureSemanticActionInput interface {
	action() string
	common() fixtureSemanticOperationCommon
	validateForAction() error
}

type fixtureSemanticOperationCommon struct {
	Provider       string                  `json:"provider"`
	Transport      string                  `json:"transport"`
	Authentication string                  `json:"authentication"`
	Peer           fixtureSemanticIMAPPeer `json:"peer"`
}

type fixtureSemanticInputBase struct {
	Action string `json:"action"`
	fixtureSemanticOperationCommon
}

func (input fixtureSemanticInputBase) common() fixtureSemanticOperationCommon {
	return input.fixtureSemanticOperationCommon
}

type fixtureSemanticDiscoverInput struct {
	fixtureSemanticInputBase
}

type fixtureSemanticSyncBaselineInput struct {
	fixtureSemanticInputBase
	Mailbox  string `json:"mailbox"`
	PageSize uint16 `json:"pageSize"`
	SyncMode string `json:"syncMode"`
}

type fixtureSemanticSyncIncrementalInput struct {
	fixtureSemanticInputBase
	Mailbox  string `json:"mailbox"`
	PageSize uint16 `json:"pageSize"`
	SyncMode string `json:"syncMode"`
	Cursor   string `json:"cursor"`
}

type fixtureSemanticSyncReconcileInput struct {
	fixtureSemanticInputBase
	Mailbox     string   `json:"mailbox"`
	PageSize    uint16   `json:"pageSize"`
	SyncMode    string   `json:"syncMode"`
	Cursor      string   `json:"cursor"`
	KnownRawIDs []string `json:"knownRawIDs"`
}

type fixtureSemanticWaitInput struct {
	fixtureSemanticInputBase
	Mailbox                 string `json:"mailbox"`
	MaximumWaitMilliseconds uint32 `json:"maximumWaitMilliseconds"`
}

type fixtureSemanticSetFlagsInput struct {
	fixtureSemanticInputBase
	Mailbox             string   `json:"mailbox"`
	RawID               string   `json:"rawID"`
	AddFlags            []string `json:"addFlags"`
	RemoveFlags         []string `json:"removeFlags"`
	ExpectedModSequence *uint64  `json:"expectedModSequence,omitempty"`
}

type fixtureSemanticSetLabelsInput struct {
	fixtureSemanticInputBase
	Mailbox      string                 `json:"mailbox"`
	RawID        string                 `json:"rawID"`
	AddLabels    []fixtureSemanticLabel `json:"addLabels"`
	RemoveLabels []fixtureSemanticLabel `json:"removeLabels"`
}

type fixtureSemanticMoveInput struct {
	fixtureSemanticInputBase
	Mailbox     string `json:"mailbox"`
	RawID       string `json:"rawID"`
	Destination string `json:"destination"`
	// DuplicateRawIDs are rawID's other copies (one Message-ID, more UIDs);
	// optional, and when present they move too.
	DuplicateRawIDs []string `json:"duplicateRawIDs,omitempty"`
}

type fixtureSemanticDeleteInput struct {
	fixtureSemanticInputBase
	Mailbox         string   `json:"mailbox"`
	RawID           string   `json:"rawID"`
	DuplicateRawIDs []string `json:"duplicateRawIDs,omitempty"`
}

type fixtureSemanticAppendInput struct {
	fixtureSemanticInputBase
	Mailbox        string   `json:"mailbox"`
	Destination    *string  `json:"destination"`
	Flags          []string `json:"flags"`
	MessageID      string   `json:"messageID"`
	AppendPurpose  string   `json:"appendPurpose"`
	AppendAttempts uint8    `json:"appendAttempts"`
}

type fixtureSemanticFetchPartInput struct {
	fixtureSemanticInputBase
	Mailbox  string `json:"mailbox"`
	RawID    string `json:"rawID"`
	Path     string `json:"path"`
	PageSize uint16 `json:"pageSize"`
}

func (input fixtureSemanticDiscoverInput) action() string        { return input.Action }
func (input fixtureSemanticSyncBaselineInput) action() string    { return input.Action }
func (input fixtureSemanticSyncIncrementalInput) action() string { return input.Action }
func (input fixtureSemanticSyncReconcileInput) action() string   { return input.Action }
func (input fixtureSemanticWaitInput) action() string            { return input.Action }
func (input fixtureSemanticSetFlagsInput) action() string        { return input.Action }
func (input fixtureSemanticSetLabelsInput) action() string       { return input.Action }
func (input fixtureSemanticMoveInput) action() string            { return input.Action }
func (input fixtureSemanticDeleteInput) action() string          { return input.Action }
func (input fixtureSemanticAppendInput) action() string          { return input.Action }
func (input fixtureSemanticFetchPartInput) action() string       { return input.Action }

func (input fixtureSemanticOperationInput) action() string {
	return input.value.action()
}

func (input fixtureSemanticOperationInput) common() fixtureSemanticOperationCommon {
	return input.value.common()
}

func (input fixtureSemanticOperationInput) validateForAction() error {
	if input.value == nil {
		return fmt.Errorf("missing action input")
	}
	return input.value.validateForAction()
}

func (input fixtureSemanticOperationInput) appendAttempts() uint8 {
	if appendInput, ok := input.value.(fixtureSemanticAppendInput); ok {
		return appendInput.AppendAttempts
	}
	return 0
}

func newFixtureSemanticSetFlagsInput(common fixtureSemanticOperationCommon, mailbox, rawID string, add, remove []string, expectedModSequence *uint64) fixtureSemanticOperationInput {
	return fixtureSemanticOperationInput{value: fixtureSemanticSetFlagsInput{
		fixtureSemanticInputBase: fixtureSemanticInputBase{Action: "set_flags", fixtureSemanticOperationCommon: common},
		Mailbox:                  mailbox, RawID: rawID, AddFlags: add, RemoveFlags: remove, ExpectedModSequence: expectedModSequence,
	}}
}

func newFixtureSemanticSetLabelsInput(common fixtureSemanticOperationCommon, mailbox, rawID string, add, remove []fixtureSemanticLabel) fixtureSemanticOperationInput {
	return fixtureSemanticOperationInput{value: fixtureSemanticSetLabelsInput{
		fixtureSemanticInputBase: fixtureSemanticInputBase{Action: "set_labels", fixtureSemanticOperationCommon: common},
		Mailbox:                  mailbox, RawID: rawID, AddLabels: add, RemoveLabels: remove,
	}}
}

func (input *fixtureSemanticOperationInput) UnmarshalJSON(data []byte) error {
	var discriminator struct {
		Action   string `json:"action"`
		SyncMode string `json:"syncMode"`
	}
	if err := json.Unmarshal(data, &discriminator); err != nil {
		return err
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	var value fixtureSemanticActionInput
	switch discriminator.Action {
	case "discover":
		var decoded fixtureSemanticDiscoverInput
		if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields(), &decoded); err != nil {
			return err
		}
		value = decoded
	case "sync":
		switch discriminator.SyncMode {
		case "baseline":
			var decoded fixtureSemanticSyncBaselineInput
			if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields("mailbox", "pageSize", "syncMode"), &decoded); err != nil {
				return err
			}
			value = decoded
		case "incremental":
			var decoded fixtureSemanticSyncIncrementalInput
			if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields("mailbox", "pageSize", "syncMode", "cursor"), &decoded); err != nil {
				return err
			}
			value = decoded
		case "reconcile":
			var decoded fixtureSemanticSyncReconcileInput
			if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields("mailbox", "pageSize", "syncMode", "cursor", "knownRawIDs"), &decoded); err != nil {
				return err
			}
			value = decoded
		default:
			return fmt.Errorf("unknown sync mode")
		}
	case "wait":
		var decoded fixtureSemanticWaitInput
		if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields("mailbox", "maximumWaitMilliseconds"), &decoded); err != nil {
			return err
		}
		value = decoded
	case "set_flags":
		var decoded fixtureSemanticSetFlagsInput
		fields := fixtureSemanticActionFields("mailbox", "rawID", "addFlags", "removeFlags")
		if _, present := raw["expectedModSequence"]; present {
			fields = append(fields, "expectedModSequence")
		}
		if err := decodeFixtureSemanticActionInput(data, fields, &decoded); err != nil {
			return err
		}
		value = decoded
	case "set_labels":
		var decoded fixtureSemanticSetLabelsInput
		if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields("mailbox", "rawID", "addLabels", "removeLabels"), &decoded); err != nil {
			return err
		}
		value = decoded
	case "move":
		var decoded fixtureSemanticMoveInput
		fields := fixtureSemanticActionFields("mailbox", "rawID", "destination")
		if _, present := raw["duplicateRawIDs"]; present {
			fields = append(fields, "duplicateRawIDs")
		}
		if err := decodeFixtureSemanticActionInput(data, fields, &decoded); err != nil {
			return err
		}
		value = decoded
	case "delete":
		var decoded fixtureSemanticDeleteInput
		fields := fixtureSemanticActionFields("mailbox", "rawID")
		if _, present := raw["duplicateRawIDs"]; present {
			fields = append(fields, "duplicateRawIDs")
		}
		if err := decodeFixtureSemanticActionInput(data, fields, &decoded); err != nil {
			return err
		}
		value = decoded
	case "append":
		var decoded fixtureSemanticAppendInput
		if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields("mailbox", "destination", "flags", "messageID", "appendPurpose", "appendAttempts"), &decoded); err != nil {
			return err
		}
		value = decoded
	case "fetch_part":
		var decoded fixtureSemanticFetchPartInput
		if err := decodeFixtureSemanticActionInput(data, fixtureSemanticActionFields("mailbox", "rawID", "path", "pageSize"), &decoded); err != nil {
			return err
		}
		value = decoded
	default:
		return fmt.Errorf("unknown operation action")
	}
	input.value = value
	return nil
}

func fixtureSemanticActionFields(actionFields ...string) []string {
	fields := []string{"action", "provider", "transport", "authentication", "peer"}
	return append(fields, actionFields...)
}

func decodeFixtureSemanticActionInput(data []byte, fields []string, destination any) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	if len(raw) != len(fields) {
		return fmt.Errorf("action input is not an exact action shape")
	}
	for _, field := range fields {
		if _, present := raw[field]; !present {
			return fmt.Errorf("action input is not an exact action shape")
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		return fmt.Errorf("action input has trailing JSON: %w", err)
	}
	return nil
}

// fixtureSemanticIMAPPeer is an independently typed, closed description of
// the local provider peer.  It deliberately contains the behavior that used
// to be inferred from a stable fixture ID: changing an oracle or an ID cannot
// change the network stimulus supplied to the public ProviderSession.
type fixtureSemanticIMAPPeer struct {
	Capabilities     []string                 `json:"capabilities"`
	Mailboxes        []fixtureSemanticMailbox `json:"mailboxes"`
	UIDValidity      uint32                   `json:"uidValidity"`
	IdleBehavior     string                   `json:"idleBehavior"`
	AppendResponses  []string                 `json:"appendResponses"`
	Disconnect       string                   `json:"disconnect"`
	CatalogBehavior  string                   `json:"catalogBehavior"`
	MetadataBehavior string                   `json:"metadataBehavior"`
	Security         string                   `json:"security"`
	OAuthBehavior    string                   `json:"oauthBehavior"`
}

type fixtureSemanticMailbox struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
	Selectable  bool   `json:"selectable"`
	SpecialUse  string `json:"specialUse"`
}

// fixtureSemanticOperationExpected contains exactly one complete result
// union.  The expectation is deliberately not an input to the local peer or
// the public call under test: runners build the same value from the returned
// catalog/page/part/signal/outcome/error, then compare the whole union.
type fixtureSemanticOperationExpected struct {
	Result fixtureSemanticResult `json:"result"`
}

// fixtureSemanticResult is the language-neutral, action-result union.  It
// mirrors every field returned by the ProviderSession public seam instead of
// reducing a page to a count or an operation to a state string.
type fixtureSemanticResult struct {
	Kind     string                   `json:"kind"`
	Catalog  *fixtureSemanticCatalog  `json:"catalog"`
	Page     *fixtureSemanticPage     `json:"page"`
	Part     *fixtureSemanticPart     `json:"part"`
	Wait     *fixtureSemanticWait     `json:"wait"`
	Mutation *fixtureSemanticMutation `json:"mutation"`
	Error    *fixtureSemanticError    `json:"error"`
}

type fixtureSemanticMailboxRef struct {
	ID    string `json:"id"`
	Epoch uint64 `json:"epoch"`
}

type fixtureSemanticCatalog struct {
	Mailboxes []fixtureSemanticMailbox `json:"mailboxes"`
}

// fixtureSemanticCursor exposes the decoded, stable cursor facts for a
// shared oracle while keeping the actual ProviderCursor opaque to callers.
// It includes the checkpoint scan position so retry/restart semantics cannot
// be hidden behind a raw base64 token comparison.
type fixtureSemanticCursor struct {
	Provider    string `json:"provider"`
	MailboxID   string `json:"mailboxID"`
	Epoch       uint64 `json:"epoch"`
	UIDValidity uint32 `json:"uidValidity"`
	LastUID     uint32 `json:"lastUID"`
	ScanUID     uint32 `json:"scanUID"`
}

type fixtureSemanticPage struct {
	Mailbox             fixtureSemanticMailboxRef `json:"mailbox"`
	Changes             []fixtureSemanticChange   `json:"changes"`
	NextCursor          *fixtureSemanticCursor    `json:"nextCursor"`
	HasMore             bool                      `json:"hasMore"`
	ObservedUIDValidity uint32                    `json:"observedUIDValidity"`
	EpochReset          bool                      `json:"epochReset"`
}

type fixtureSemanticChange struct {
	Kind    string                    `json:"kind"`
	Ref     fixtureSemanticMessageRef `json:"ref"`
	Message *fixtureSemanticMessage   `json:"message"`
}

type fixtureSemanticMessageRef struct {
	Mailbox fixtureSemanticMailboxRef `json:"mailbox"`
	RawID   string                    `json:"rawID"`
}

type fixtureSemanticAddress struct {
	DisplayName string `json:"displayName"`
	Mailbox     string `json:"mailbox"`
}

type fixtureSemanticLabel struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

type fixtureSemanticBody struct {
	State string `json:"state"`
	Value string `json:"value"`
}

type fixtureSemanticPartDescriptor struct {
	Path         string `json:"path"`
	Filename     string `json:"filename"`
	MIMEType     string `json:"mimeType"`
	Disposition  string `json:"disposition"`
	ContentID    string `json:"contentID"`
	DeclaredSize uint64 `json:"declaredSize"`
}

type fixtureSemanticMessage struct {
	RFCMessageID     string                          `json:"rfcMessageID"`
	ProviderStableID string                          `json:"providerStableID"`
	ProviderThreadID string                          `json:"providerThreadID"`
	InReplyTo        []string                        `json:"inReplyTo"`
	References       []string                        `json:"references"`
	From             []fixtureSemanticAddress        `json:"from"`
	Sender           *fixtureSemanticAddress         `json:"sender"`
	ReplyTo          []fixtureSemanticAddress        `json:"replyTo"`
	To               []fixtureSemanticAddress        `json:"to"`
	CC               []fixtureSemanticAddress        `json:"cc"`
	BCC              []fixtureSemanticAddress        `json:"bcc"`
	Subject          string                          `json:"subject"`
	ReceivedAt       string                          `json:"receivedAt"`
	SentAt           *string                         `json:"sentAt"`
	Flags            []string                        `json:"flags"`
	Labels           []fixtureSemanticLabel          `json:"labels"`
	TextBody         fixtureSemanticBody             `json:"textBody"`
	HTMLBody         fixtureSemanticBody             `json:"htmlBody"`
	Parts            []fixtureSemanticPartDescriptor `json:"parts"`
}

type fixtureSemanticPart struct {
	Ref         fixtureSemanticMessageRef     `json:"ref"`
	Descriptor  fixtureSemanticPartDescriptor `json:"descriptor"`
	BytesBase64 string                        `json:"bytesBase64"`
	BytesRead   uint64                        `json:"bytesRead"`
	SHA256      string                        `json:"sha256"`
	Complete    bool                          `json:"complete"`
}

type fixtureSemanticWait struct {
	Mailbox fixtureSemanticMailboxRef `json:"mailbox"`
	Kind    string                    `json:"kind"`
}

type fixtureSemanticMutation struct {
	Outcomes []fixtureSemanticOperationOutcome `json:"outcomes"`
}

type fixtureSemanticOperationOutcome struct {
	State             string `json:"state"`
	Code              string `json:"code"`
	ProviderReference string `json:"providerReference"`
	DestinationRawID  string `json:"destinationRawID"`
	SentCopy          string `json:"sentCopy"`
}

type fixtureSemanticError struct {
	Tag   string `json:"tag"`
	Retry string `json:"retry"`
	Cause string `json:"cause"`
}

type transcriptFixtureDocument struct {
	SchemaVersion int                        `json:"schemaVersion"`
	Operations    []fixtureSemanticOperation `json:"operations"`
	Cases         []transcriptFixture        `json:"cases"`
}

// smtpTranscriptFixtureDocument intentionally has its own operation type.
// SMTP submission has an envelope, RFC 5322 source, delivery phase, and
// Sent-copy policy; accepting the IMAP operation shape here would silently
// discard those load-bearing fields.
type smtpTranscriptFixtureDocument struct {
	SchemaVersion int                            `json:"schemaVersion"`
	Operations    []fixtureSMTPSemanticOperation `json:"operations"`
	Cases         []transcriptFixture            `json:"cases"`
	// SubmitCases are the stateless SubmitSMTP transcripts
	// (TestVectorSMTPSubmitTranscripts); they have no semantic operation.
	SubmitCases []smtpSubmitCase `json:"submitCases"`
}

type fixtureSMTPSemanticOperation struct {
	ID       string                            `json:"id"`
	Input    fixtureSMTPSemanticOperationInput `json:"input"`
	Expected fixtureSMTPSemanticExpected       `json:"expected"`
}

type fixtureSMTPSemanticOperationInput struct {
	Action         string   `json:"action"`
	Provider       string   `json:"provider"`
	Transport      string   `json:"transport"`
	Authentication string   `json:"authentication"`
	EnvelopeFrom   string   `json:"envelopeFrom"`
	Recipients     []string `json:"recipients"`
	MessageID      string   `json:"messageID"`
	MessageBase64  string   `json:"messageBase64"`
	Scenario       string   `json:"scenario"`
	Capabilities   []string `json:"capabilities"`
	SentBehavior   string   `json:"sentBehavior"`
	Cancellation   string   `json:"cancellation"`
	AuthRejections uint8    `json:"authRejections"`
}

// fixtureSMTPSemanticExpected keeps submit outcomes and tagged pre-delivery
// failures in the same exact result union as IMAP mutations.  SMTP has no
// catalog/page payload, but its outcome must still retain every Sent and
// provider-reference field.
type fixtureSMTPSemanticExpected struct {
	Result fixtureSMTPSemanticResult `json:"result"`
}

type fixtureSMTPSemanticResult struct {
	Kind    string                           `json:"kind"`
	Outcome *fixtureSemanticOperationOutcome `json:"outcome"`
	Error   *fixtureSemanticError            `json:"error"`
}

type transcriptStep struct {
	Kind                 string   `json:"kind"`
	Direction            string   `json:"direction,omitempty"`
	BytesBase64          string   `json:"bytesBase64,omitempty"`
	CredentialGeneration string   `json:"credentialGeneration,omitempty"`
	From                 string   `json:"from,omitempty"`
	To                   []string `json:"to,omitempty"`
	MessageSHA256        string   `json:"messageSHA256,omitempty"`
	MessageSize          string   `json:"messageSize,omitempty"`
	PrefixSize           string   `json:"prefixSize,omitempty"`
}

type transcriptExpected struct {
	Normalized transcriptNormalized `json:"normalized"`
}

type transcriptNormalized struct {
	Capabilities []string                      `json:"capabilities,omitempty"`
	Action       string                        `json:"action,omitempty"`
	Envelope     *transcriptEnvelope           `json:"envelope,omitempty"`
	Message      *transcriptMessageObservation `json:"message,omitempty"`
	Result       string                        `json:"result"`
}

type transcriptEnvelope struct {
	From string   `json:"from"`
	To   []string `json:"to"`
}

type transcriptMessageObservation struct {
	SHA256 string `json:"sha256"`
	Size   string `json:"size"`
}

func (n transcriptNormalized) mapValue() map[string]any {
	result := map[string]any{"result": n.Result}
	if n.Capabilities != nil {
		result["capabilities"] = stringsToAny(n.Capabilities)
	}
	if n.Action != "" {
		result["action"] = n.Action
	}
	if n.Envelope != nil {
		result["envelope"] = map[string]any{"from": n.Envelope.From, "to": stringsToAny(n.Envelope.To)}
	}
	if n.Message != nil {
		result["message"] = map[string]any{"sha256": n.Message.SHA256, "size": n.Message.Size}
	}
	return result
}

func (f transcriptFixture) validate() error {
	if f.ID == "" || (f.Provider != "gmail" && f.Provider != "icloud" && f.Provider != "generic") || f.Transport == "" || f.Authentication == "" || f.Expected.Normalized.Result == "" || len(f.Script) < 4 {
		return fmt.Errorf("missing required field")
	}
	for _, step := range f.Script {
		switch step.Kind {
		case "wire":
			if (step.Direction != "client" && step.Direction != "server") || step.BytesBase64 == "" || step.CredentialGeneration != "" || step.From != "" || len(step.To) != 0 || step.MessageSHA256 != "" || step.MessageSize != "" || step.PrefixSize != "" {
				return fmt.Errorf("invalid wire step")
			}
			if value, err := base64.StdEncoding.DecodeString(step.BytesBase64); err != nil || len(value) == 0 {
				return fmt.Errorf("invalid wire bytes")
			}
		case "auth":
			if step.Direction != "client" || step.CredentialGeneration != "synthetic-v1" || step.BytesBase64 != "" || step.From != "" || len(step.To) != 0 || step.MessageSHA256 != "" || step.MessageSize != "" || step.PrefixSize != "" {
				return fmt.Errorf("invalid auth step")
			}
		case "tls", "disconnect":
			if (step.Kind == "tls" && step.Direction != "client") || (step.Kind == "disconnect" && step.Direction != "server") {
				return fmt.Errorf("invalid direction")
			}
			if step.BytesBase64 != "" || step.CredentialGeneration != "" || step.From != "" || len(step.To) != 0 || step.MessageSHA256 != "" || step.MessageSize != "" || step.PrefixSize != "" {
				return fmt.Errorf("invalid control step")
			}
		case "message":
			if step.Direction != "" || step.From == "" || len(step.To) == 0 || step.BytesBase64 == "" || step.CredentialGeneration != "" || step.MessageSHA256 != "" || step.MessageSize != "" || step.PrefixSize != "" {
				return fmt.Errorf("invalid message step")
			}
		case "data":
			hasDigest := step.MessageSHA256 != "" && step.MessageSize != ""
			hasPrefix := step.PrefixSize != ""
			if step.Direction != "" || step.BytesBase64 != "" || step.CredentialGeneration != "" || step.From != "" || len(step.To) != 0 || hasDigest == hasPrefix {
				return fmt.Errorf("invalid data step")
			}
		default:
			return fmt.Errorf("unknown step")
		}
	}
	return nil
}

func (operation fixtureSemanticOperation) validate() error {
	if operation.ID == "" {
		return fmt.Errorf("missing semantic operation ID")
	}
	if err := operation.Input.validateForAction(); err != nil {
		return err
	}
	common := operation.Input.common()
	if _, err := semanticProvider(common.Provider); err != nil {
		return err
	}
	if common.Transport != "loopback_fixture" {
		return fmt.Errorf("semantic operations require loopback transport")
	}
	if _, err := semanticAuthentication(common.Authentication); err != nil {
		return err
	}
	switch operation.Input.action() {
	case "discover", "sync", "wait", "set_flags", "set_labels", "move", "delete", "append", "fetch_part":
	default:
		return fmt.Errorf("unknown operation action")
	}
	if err := common.Peer.validate(); err != nil {
		return err
	}
	if common.Peer.MetadataBehavior == "oversized_gmail_labels_literal" && (common.Provider != string(ProviderGmail) || !semanticPeerHasCapability(common.Peer.Capabilities, "X-GM-EXT-1")) {
		return fmt.Errorf("oversized labels literal requires Gmail X-GM-EXT-1")
	}
	return operation.Expected.Result.validateForAction(operation.Input.action(), operation.Input.appendAttempts())
}

func semanticPeerHasCapability(capabilities []string, wanted string) bool {
	for _, capability := range capabilities {
		if capability == wanted {
			return true
		}
	}
	return false
}

func validateFixtureSemanticAction(input fixtureSemanticInputBase, action string) error {
	if input.Action != action {
		return fmt.Errorf("unexpected action %q", input.Action)
	}
	return nil
}

func validateFixtureSemanticMailbox(mailbox string) error {
	if !bounded(mailbox, maxIdentifierBytes, true) {
		return fmt.Errorf("missing canonical mailbox")
	}
	return nil
}

func validateFixtureSemanticRawID(rawID string) error {
	if !canonicalSyncUID(rawID) {
		return fmt.Errorf("missing canonical raw ID")
	}
	return nil
}

func validateFixtureSemanticPageSize(pageSize uint16) error {
	if pageSize == 0 || pageSize > maxPageChanges {
		return fmt.Errorf("invalid page size")
	}
	return nil
}

func validateFixtureSemanticFlags(flags []string) error {
	for _, flag := range flags {
		switch flag {
		case "seen", "answered", "flagged", "draft", "deleted":
		default:
			return fmt.Errorf("unknown operation flag")
		}
	}
	return nil
}

func (input fixtureSemanticDiscoverInput) validateForAction() error {
	return validateFixtureSemanticAction(input.fixtureSemanticInputBase, "discover")
}

func (input fixtureSemanticSyncBaselineInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "sync"); err != nil {
		return err
	}
	if input.SyncMode != "baseline" {
		return fmt.Errorf("unexpected sync mode %q", input.SyncMode)
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	return validateFixtureSemanticPageSize(input.PageSize)
}

func (input fixtureSemanticSyncIncrementalInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "sync"); err != nil {
		return err
	}
	if input.SyncMode != "incremental" || input.Cursor == "" {
		return fmt.Errorf("invalid incremental sync input")
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	return validateFixtureSemanticPageSize(input.PageSize)
}

func (input fixtureSemanticSyncReconcileInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "sync"); err != nil {
		return err
	}
	if input.SyncMode != "reconcile" || input.Cursor == "" || len(input.KnownRawIDs) == 0 {
		return fmt.Errorf("invalid reconcile sync input")
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if err := validateFixtureSemanticPageSize(input.PageSize); err != nil {
		return err
	}
	seen := make(map[string]struct{}, len(input.KnownRawIDs))
	for _, rawID := range input.KnownRawIDs {
		if err := validateFixtureSemanticRawID(rawID); err != nil {
			return fmt.Errorf("invalid reconciliation raw ID")
		}
		if _, duplicate := seen[rawID]; duplicate {
			return fmt.Errorf("duplicate reconciliation raw ID")
		}
		seen[rawID] = struct{}{}
	}
	return nil
}

func (input fixtureSemanticWaitInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "wait"); err != nil {
		return err
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if input.MaximumWaitMilliseconds == 0 || input.MaximumWaitMilliseconds > 1_500_000 {
		return fmt.Errorf("invalid maximum wait")
	}
	return nil
}

func (input fixtureSemanticSetFlagsInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "set_flags"); err != nil {
		return err
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if err := validateFixtureSemanticRawID(input.RawID); err != nil {
		return err
	}
	if err := validateFixtureSemanticFlags(input.AddFlags); err != nil {
		return err
	}
	if err := validateFixtureSemanticFlags(input.RemoveFlags); err != nil {
		return err
	}
	if len(input.AddFlags)+len(input.RemoveFlags) == 0 || !disjointFlags(semanticFixtureFlags(input.AddFlags), semanticFixtureFlags(input.RemoveFlags)) {
		return fmt.Errorf("set_flags add/remove overlap")
	}
	if input.ExpectedModSequence != nil && *input.ExpectedModSequence == 0 {
		return fmt.Errorf("expected mod-sequence must be positive")
	}
	return nil
}

func (input fixtureSemanticSetLabelsInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "set_labels"); err != nil {
		return err
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if err := validateFixtureSemanticRawID(input.RawID); err != nil {
		return err
	}
	if len(input.AddLabels)+len(input.RemoveLabels) == 0 || !validLabels(semanticFixtureLabels(input.AddLabels)) || !validLabels(semanticFixtureLabels(input.RemoveLabels)) || !disjointLabels(semanticFixtureLabels(input.AddLabels), semanticFixtureLabels(input.RemoveLabels)) {
		return fmt.Errorf("invalid set_labels payload")
	}
	return nil
}

func (input fixtureSemanticMoveInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "move"); err != nil {
		return err
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if err := validateFixtureSemanticRawID(input.RawID); err != nil {
		return err
	}
	if !bounded(input.Destination, maxIdentifierBytes, true) {
		return fmt.Errorf("missing move destination")
	}
	return validateFixtureSemanticDuplicates(input.RawID, input.DuplicateRawIDs)
}

// validateFixtureSemanticDuplicates holds duplicateRawIDs, when present, to
// 1..32 canonical UIDs distinct from rawID and each other.
func validateFixtureSemanticDuplicates(rawID string, duplicates []string) error {
	if duplicates == nil {
		return nil
	}
	if len(duplicates) == 0 || !validDuplicates(ProviderMessageRef{RawID: rawID}, duplicates) {
		return fmt.Errorf("invalid duplicate raw IDs")
	}
	return nil
}

func (input fixtureSemanticDeleteInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "delete"); err != nil {
		return err
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if err := validateFixtureSemanticRawID(input.RawID); err != nil {
		return err
	}
	return validateFixtureSemanticDuplicates(input.RawID, input.DuplicateRawIDs)
}

func (input fixtureSemanticAppendInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "append"); err != nil {
		return err
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if err := validateFixtureSemanticFlags(input.Flags); err != nil {
		return err
	}
	if !mail.ValidMessageID(input.MessageID) || (input.AppendPurpose != "draft" && input.AppendPurpose != "sent_copy") || input.AppendAttempts == 0 || input.AppendAttempts > 2 {
		return fmt.Errorf("invalid append input")
	}
	if input.Destination != nil && !bounded(*input.Destination, maxIdentifierBytes, true) {
		return fmt.Errorf("invalid append destination")
	}
	return nil
}

func (input fixtureSemanticFetchPartInput) validateForAction() error {
	if err := validateFixtureSemanticAction(input.fixtureSemanticInputBase, "fetch_part"); err != nil {
		return err
	}
	if err := validateFixtureSemanticMailbox(input.Mailbox); err != nil {
		return err
	}
	if err := validateFixtureSemanticRawID(input.RawID); err != nil {
		return err
	}
	if err := validateFixtureSemanticPageSize(input.PageSize); err != nil {
		return err
	}
	if !canonicalFixturePartPath(input.Path) {
		return fmt.Errorf("invalid part path")
	}
	return nil
}

func (peer fixtureSemanticIMAPPeer) validate() error {
	if len(peer.Capabilities) == 0 || len(peer.Capabilities) > 64 || len(peer.Mailboxes) == 0 || len(peer.Mailboxes) > maxCatalogRows || peer.UIDValidity == 0 || len(peer.AppendResponses) == 0 || len(peer.AppendResponses) > 2 {
		return fmt.Errorf("missing semantic peer stimulus")
	}
	seenCapability := make(map[string]struct{}, len(peer.Capabilities))
	for _, capability := range peer.Capabilities {
		if capability == "" || capability != strings.ToUpper(capability) {
			return fmt.Errorf("invalid semantic capability")
		}
		if _, duplicate := seenCapability[capability]; duplicate {
			return fmt.Errorf("duplicate semantic capability")
		}
		seenCapability[capability] = struct{}{}
	}
	seenMailbox := make(map[string]struct{}, len(peer.Mailboxes))
	for _, mailbox := range peer.Mailboxes {
		if !bounded(mailbox.ID, maxIdentifierBytes, true) || !bounded(mailbox.DisplayName, maxIdentifierBytes, false) || !fixtureSpecialUse(mailbox.SpecialUse) {
			return fmt.Errorf("invalid semantic mailbox")
		}
		if _, duplicate := seenMailbox[mailbox.ID]; duplicate {
			return fmt.Errorf("duplicate semantic mailbox")
		}
		seenMailbox[mailbox.ID] = struct{}{}
	}
	switch peer.IdleBehavior {
	case "changed", "renew", "poll", "disabled":
	default:
		return fmt.Errorf("invalid semantic idle behavior")
	}
	for _, response := range peer.AppendResponses {
		if response != "append_uid" && response != "append_without_uid" {
			return fmt.Errorf("invalid semantic append response")
		}
	}
	if peer.Disconnect != "none" && peer.Disconnect != "metadata" {
		return fmt.Errorf("invalid semantic disconnect phase")
	}
	if peer.CatalogBehavior != "normal" && peer.CatalogBehavior != "oversized" {
		return fmt.Errorf("invalid semantic catalog behavior")
	}
	if peer.MetadataBehavior != "normal" && peer.MetadataBehavior != "oversized_gmail_labels_literal" && peer.MetadataBehavior != "stray_expunge" {
		return fmt.Errorf("invalid semantic metadata behavior")
	}
	if peer.Security != "verified" && peer.Security != "invalid_certificate" && peer.Security != "cleartext_nonloopback" {
		return fmt.Errorf("invalid semantic security")
	}
	if peer.OAuthBehavior != "none" && peer.OAuthBehavior != "refresh_before_connect" {
		return fmt.Errorf("invalid semantic OAuth behavior")
	}
	return nil
}

func fixtureSpecialUse(value string) bool {
	switch SpecialUse(value) {
	case SpecialUseNone, SpecialUseInbox, SpecialUseSent, SpecialUseDrafts, SpecialUseTrash, SpecialUseJunk, SpecialUseArchive, SpecialUseAll:
		return true
	}
	return false
}

func semanticProvider(value string) (ProviderKind, error) {
	switch ProviderKind(value) {
	case ProviderGmail, ProviderICloud, ProviderGeneric:
		return ProviderKind(value), nil
	default:
		return "", fmt.Errorf("unknown semantic provider")
	}
}

func semanticAuthentication(value string) (AuthenticationKind, error) {
	switch AuthenticationKind(value) {
	case AuthenticationOAuthBearer, AuthenticationAppPassword, AuthenticationPassword:
		return AuthenticationKind(value), nil
	default:
		return "", fmt.Errorf("unknown semantic authentication")
	}
}

func canonicalFixturePartPath(value string) bool {
	if value == "" || len(value) > 512 {
		return false
	}
	for _, component := range strings.Split(value, ".") {
		if !canonicalSyncUID(component) {
			return false
		}
	}
	return true
}

func (result fixtureSemanticResult) validateForAction(action string, appendAttempts uint8) error {
	populated := 0
	for _, value := range []any{result.Catalog, result.Page, result.Part, result.Wait, result.Mutation, result.Error} {
		if !isNilSemanticResultValue(value) {
			populated++
		}
	}
	if populated != 1 {
		return fmt.Errorf("semantic result must contain exactly one payload")
	}
	switch result.Kind {
	case "catalog":
		if action != "discover" || result.Catalog == nil || result.Catalog.validate() != nil {
			return fmt.Errorf("invalid complete catalog result")
		}
	case "page":
		if action != "sync" || result.Page == nil || result.Page.validate() != nil {
			return fmt.Errorf("invalid complete sync page result")
		}
	case "part":
		if action != "fetch_part" || result.Part == nil || result.Part.validate() != nil {
			return fmt.Errorf("invalid complete part result")
		}
	case "wait":
		if action != "wait" || result.Wait == nil || result.Wait.validate() != nil {
			return fmt.Errorf("invalid complete wait result")
		}
	case "mutation":
		if (action != "set_flags" && action != "set_labels" && action != "move" && action != "delete" && action != "append") || result.Mutation == nil || result.Mutation.validateForAction(action, appendAttempts) != nil {
			return fmt.Errorf("invalid complete mutation result")
		}
	case "error":
		if result.Error == nil || result.Error.validate() != nil {
			return fmt.Errorf("invalid tagged semantic error")
		}
	default:
		return fmt.Errorf("unknown semantic result kind")
	}
	return nil
}

func isNilSemanticResultValue(value any) bool {
	switch value := value.(type) {
	case *fixtureSemanticCatalog:
		return value == nil
	case *fixtureSemanticPage:
		return value == nil
	case *fixtureSemanticPart:
		return value == nil
	case *fixtureSemanticWait:
		return value == nil
	case *fixtureSemanticMutation:
		return value == nil
	case *fixtureSemanticError:
		return value == nil
	default:
		return true
	}
}

func (catalog fixtureSemanticCatalog) validate() error {
	if len(catalog.Mailboxes) == 0 || len(catalog.Mailboxes) > maxCatalogRows {
		return ErrInvalid
	}
	for _, mailbox := range catalog.Mailboxes {
		if !bounded(mailbox.ID, maxIdentifierBytes, true) || !bounded(mailbox.DisplayName, maxIdentifierBytes, false) || !fixtureSpecialUse(mailbox.SpecialUse) {
			return ErrInvalid
		}
	}
	return nil
}

func (page fixtureSemanticPage) validate() error {
	if page.Mailbox.validate() != nil || len(page.Changes) > maxPageChanges || page.ObservedUIDValidity == 0 {
		return ErrInvalid
	}
	if page.EpochReset {
		if len(page.Changes) != 0 || page.NextCursor != nil || page.HasMore {
			return ErrInvalid
		}
		return nil
	}
	if page.NextCursor == nil || page.NextCursor.validate() != nil {
		return ErrInvalid
	}
	for _, change := range page.Changes {
		if change.validate() != nil {
			return ErrInvalid
		}
	}
	return nil
}

func (mailbox fixtureSemanticMailboxRef) validate() error {
	if !bounded(mailbox.ID, maxIdentifierBytes, true) || mailbox.Epoch == 0 {
		return ErrInvalid
	}
	return nil
}

func (cursor fixtureSemanticCursor) validate() error {
	if !ProviderKind(cursor.Provider).valid() || !bounded(cursor.MailboxID, maxIdentifierBytes, true) || cursor.Epoch == 0 || cursor.UIDValidity == 0 {
		return ErrInvalid
	}
	return nil
}

func (change fixtureSemanticChange) validate() error {
	if change.Ref.validate() != nil {
		return ErrInvalid
	}
	switch change.Kind {
	case string(ChangeUpsert):
		if change.Message == nil || change.Message.validate() != nil {
			return ErrInvalid
		}
	case string(ChangeMembershipRemoved):
		if change.Message != nil {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

func (ref fixtureSemanticMessageRef) validate() error {
	if ref.Mailbox.validate() != nil || !canonicalSyncUID(ref.RawID) {
		return ErrInvalid
	}
	return nil
}

func (message fixtureSemanticMessage) validate() error {
	if !bounded(message.RFCMessageID, 998, false) || !bounded(message.ProviderStableID, maxIdentifierBytes, false) || !bounded(message.ProviderThreadID, maxIdentifierBytes, false) || !bounded(message.Subject, maxTextBytes, false) || message.ReceivedAt == "" || message.TextBody.validate() != nil || message.HTMLBody.validate() != nil {
		return ErrInvalid
	}
	for _, addressList := range [][]fixtureSemanticAddress{message.From, message.ReplyTo, message.To, message.CC, message.BCC} {
		for _, address := range addressList {
			if !bounded(address.DisplayName, maxIdentifierBytes, false) || !bounded(address.Mailbox, maxIdentifierBytes, false) {
				return ErrInvalid
			}
		}
	}
	if message.Sender != nil && (!bounded(message.Sender.DisplayName, maxIdentifierBytes, false) || !bounded(message.Sender.Mailbox, maxIdentifierBytes, false)) {
		return ErrInvalid
	}
	for _, label := range message.Labels {
		if !bounded(label.ID, maxIdentifierBytes, true) || !bounded(label.DisplayName, maxIdentifierBytes, false) {
			return ErrInvalid
		}
	}
	for _, part := range message.Parts {
		if part.validate() != nil {
			return ErrInvalid
		}
	}
	return nil
}

func (body fixtureSemanticBody) validate() error {
	if body.State != string(BodyComplete) && body.State != string(BodyAbsent) && body.State != string(BodyMalformed) && body.State != string(BodyOmittedOversized) || !bounded(body.Value, maxTextBytes, false) {
		return ErrInvalid
	}
	return nil
}

func (part fixtureSemanticPartDescriptor) validate() error {
	if !canonicalFixturePartPath(part.Path) || !bounded(part.Filename, maxIdentifierBytes, false) || !bounded(part.MIMEType, maxIdentifierBytes, false) || !bounded(part.ContentID, maxIdentifierBytes, false) {
		return ErrInvalid
	}
	switch PartDisposition(part.Disposition) {
	case DispositionNone, DispositionInline, DispositionAttachment:
		return nil
	}
	return ErrInvalid
}

func (part fixtureSemanticPart) validate() error {
	if part.Ref.validate() != nil || part.Descriptor.validate() != nil || part.BytesRead > maxPartBytes || !part.Complete {
		return ErrInvalid
	}
	bytes, err := base64.StdEncoding.DecodeString(part.BytesBase64)
	if err != nil || uint64(len(bytes)) != part.BytesRead || len(bytes) == 0 || len(part.SHA256) != sha256.Size*2 {
		return ErrInvalid
	}
	return nil
}

func (wait fixtureSemanticWait) validate() error {
	if wait.Mailbox.validate() != nil {
		return ErrInvalid
	}
	switch ChangeSignalKind(wait.Kind) {
	case SignalProviderChange, SignalPollDue, SignalEpochMayHaveChanged:
		return nil
	}
	return ErrInvalid
}

func (mutation fixtureSemanticMutation) validateForAction(action string, attempts uint8) error {
	if len(mutation.Outcomes) == 0 || len(mutation.Outcomes) > 2 || len(mutation.Outcomes) != int(attempts) && len(mutation.Outcomes) != 1 {
		return ErrInvalid
	}
	for _, outcome := range mutation.Outcomes {
		if outcome.validate() != nil || outcome.SentCopy != string(SentCopyNotApplicable) {
			return ErrInvalid
		}
	}
	return nil
}

func (outcome fixtureSemanticOperationOutcome) validate() error {
	if (outcome.DestinationRawID != "" && !canonicalSyncUID(outcome.DestinationRawID)) || !bounded(outcome.ProviderReference, maxProviderReference, false) {
		return ErrInvalid
	}
	return OperationOutcome{
		State:             OperationState(outcome.State),
		Code:              OutcomeCode(outcome.Code),
		ProviderReference: outcome.ProviderReference,
		DestinationRawID:  outcome.DestinationRawID,
		SentCopy:          SentCopyState(outcome.SentCopy),
	}.Validate()
}

func (semanticError fixtureSemanticError) validate() error {
	if !validSMTPSemanticErrorTag(semanticError.Tag) || !validSMTPSemanticRetry(semanticError.Retry) {
		return ErrInvalid
	}
	switch semanticError.Cause {
	case "", "context_canceled", "deadline_exceeded":
		return nil
	}
	return ErrInvalid
}

// validate rejects an SMTP operation unless every field that feeds the public
// submit boundary is explicit and canonical.  In particular, the source is
// decoded here rather than borrowed from a transcript message step.
func (operation fixtureSMTPSemanticOperation) validate() error {
	if operation.ID == "" || operation.Input.Action != "submit" {
		return fmt.Errorf("missing canonical submit input")
	}
	if _, err := semanticProvider(operation.Input.Provider); err != nil {
		return err
	}
	if operation.Input.Transport != "starttls" {
		return fmt.Errorf("semantic SMTP requires starttls")
	}
	if _, err := semanticAuthentication(operation.Input.Authentication); err != nil {
		return err
	}
	if operation.Input.AuthRejections > 1 {
		return fmt.Errorf("semantic SMTP permits at most one refresh trigger")
	}
	if operation.Input.AuthRejections != 0 && (operation.Input.Provider != string(ProviderGmail) || operation.Input.Authentication != string(AuthenticationOAuthBearer)) {
		return fmt.Errorf("only Gmail OAuth may trigger semantic refresh")
	}
	message, err := base64.StdEncoding.DecodeString(operation.Input.MessageBase64)
	if err != nil || len(message) == 0 || base64.StdEncoding.EncodeToString(message) != operation.Input.MessageBase64 {
		return fmt.Errorf("invalid canonical submit source")
	}
	if !validSubmit(SubmitOperation{
		EnvelopeFrom: operation.Input.EnvelopeFrom,
		Recipients:   operation.Input.Recipients,
		Message:      message,
		MessageID:    operation.Input.MessageID,
	}) {
		return fmt.Errorf("invalid submit envelope or RFC message")
	}
	switch operation.Input.Scenario {
	case "pre_data_unavailable", "recipient_rejected", "disconnect_after_354", "disconnect_while_writing_data", "disconnect_before_final_reply", "final_451", "final_550", "accepted", "accepted_quit_drop", "smtp_utf8_missing", "oversized_response", "cancel_before_data", "cancel_after_data":
	default:
		return fmt.Errorf("unknown submit scenario")
	}
	if len(operation.Input.Capabilities) == 0 || len(operation.Input.Capabilities) > 64 {
		return fmt.Errorf("missing semantic SMTP capabilities")
	}
	seenCapabilities := make(map[string]struct{}, len(operation.Input.Capabilities))
	for _, capability := range operation.Input.Capabilities {
		switch capability {
		case "STARTTLS", "SMTPUTF8", "AUTH PLAIN", "AUTH XOAUTH2":
		default:
			return fmt.Errorf("unknown semantic SMTP capability")
		}
		if _, duplicate := seenCapabilities[capability]; duplicate {
			return fmt.Errorf("duplicate semantic SMTP capability")
		}
		seenCapabilities[capability] = struct{}{}
	}
	if _, found := seenCapabilities["STARTTLS"]; !found {
		return fmt.Errorf("semantic SMTP requires STARTTLS capability")
	}
	wantAuth := "AUTH PLAIN"
	if operation.Input.Authentication == string(AuthenticationOAuthBearer) {
		wantAuth = "AUTH XOAUTH2"
	}
	if _, found := seenCapabilities[wantAuth]; !found {
		return fmt.Errorf("semantic SMTP capabilities omit selected authentication")
	}
	switch operation.Input.SentBehavior {
	case "not_applicable", "provider_managed", "append_success", "append_rejected", "append_unavailable":
	default:
		return fmt.Errorf("unknown sent behavior")
	}
	switch operation.Input.Cancellation {
	case "none", "before_data", "after_data":
	default:
		return fmt.Errorf("unknown cancellation phase")
	}
	if (operation.Input.Scenario == "cancel_before_data") != (operation.Input.Cancellation == "before_data") || (operation.Input.Scenario == "cancel_after_data") != (operation.Input.Cancellation == "after_data") {
		return fmt.Errorf("cancellation phase does not match scenario")
	}
	if operation.Input.Scenario != "cancel_before_data" && operation.Input.Scenario != "cancel_after_data" && operation.Input.Cancellation != "none" {
		return fmt.Errorf("unexpected cancellation phase")
	}
	return operation.Expected.Result.validate()
}

func validSMTPSemanticOutcomeState(value string) bool {
	return value == "applied" || value == "rejected" || value == "delivery_uncertain"
}

func validSMTPSemanticOutcomeCode(value string) bool {
	return value == "accepted" || value == "provider_rejected" || value == "unsupported" || value == "acceptance_unknown"
}

func validSMTPSemanticSentCopy(value string) bool {
	return value == "not_applicable" || value == "provider_managed" || value == "appended" || value == "missing" || value == "unknown"
}

func validSMTPSemanticErrorTag(value string) bool {
	switch ErrorTag(value) {
	case TagInvalid, TagUnsupported, TagAuthentication, TagPermission, TagNotFound, TagConflict, TagRateLimited, TagUnavailable, TagProtocol, TagTLS, TagResourceLimit, TagClosed:
		return true
	default:
		return false
	}
}

func validSMTPSemanticRetry(value string) bool {
	return RetryDisposition(value) == RetryNever || RetryDisposition(value) == RetrySafe || RetryDisposition(value) == RetryReconcileFirst
}

func (result fixtureSMTPSemanticResult) validate() error {
	switch result.Kind {
	case "outcome":
		if result.Outcome == nil || result.Error != nil || !validSMTPSemanticOutcomeState(result.Outcome.State) || !validSMTPSemanticOutcomeCode(result.Outcome.Code) || !validSMTPSemanticSentCopy(result.Outcome.SentCopy) || result.Outcome.DestinationRawID != "" || !bounded(result.Outcome.ProviderReference, maxProviderReference, false) {
			return fmt.Errorf("invalid complete submit outcome")
		}
	case "error":
		if result.Error == nil || result.Outcome != nil || result.Error.validate() != nil {
			return fmt.Errorf("invalid complete submit error")
		}
	default:
		return fmt.Errorf("unknown submit result")
	}
	return nil
}

func loadTranscriptFixtureDocument(t *testing.T, name string) transcriptFixtureDocument {
	t.Helper()
	raw, err := os.Open(filepath.Join(providerFixturesDir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var document transcriptFixtureDocument
	decoder := json.NewDecoder(raw)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("fixture document has trailing JSON: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Cases) == 0 {
		t.Fatal("fixture document has no cases")
	}
	for index := range document.Cases {
		if err := document.Cases[index].validate(); err != nil {
			t.Fatalf("%s invalid strict transcript fixture: %v", document.Cases[index].ID, err)
		}
	}
	if name == "imap-transcripts.json" {
		if len(document.Operations) != len(document.Cases) {
			t.Fatalf("semantic operation count = %d, want %d", len(document.Operations), len(document.Cases))
		}
		caseByID := make(map[string]transcriptFixture, len(document.Cases))
		for _, fixture := range document.Cases {
			caseByID[fixture.ID] = fixture
		}
		seen := make(map[string]struct{}, len(document.Operations))
		for _, operation := range document.Operations {
			if _, duplicate := seen[operation.ID]; duplicate {
				t.Fatalf("duplicate semantic operation %q", operation.ID)
			}
			seen[operation.ID] = struct{}{}
			fixture, found := caseByID[operation.ID]
			if !found {
				t.Fatalf("semantic operation %q has no transcript case", operation.ID)
			}
			if err := operation.validate(); err != nil {
				t.Fatalf("%s invalid strict semantic operation: %v", operation.ID, err)
			}
			if err := validateIMAPSemanticProviderBinding(fixture, operation); err != nil {
				t.Fatalf("%s invalid provider binding: %v", operation.ID, err)
			}
		}
	}
	return document
}

// validateIMAPSemanticProviderBinding keeps byte-transcript metadata as an
// independently checked duplicate, never as a source of semantic behavior.
// The operation input is the sole source used by the live peer and session.
func validateIMAPSemanticProviderBinding(fixture transcriptFixture, operation fixtureSemanticOperation) error {
	common := operation.Input.common()
	if fixture.Provider != common.Provider || fixture.Transport != common.Transport || fixture.Authentication != common.Authentication {
		return fmt.Errorf("transcript metadata differs from typed operation input")
	}
	return nil
}

func loadSMTPTranscriptFixtureDocument(t *testing.T) smtpTranscriptFixtureDocument {
	t.Helper()
	raw, err := os.Open(filepath.Join(providerFixturesDir, "smtp-transcripts.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var document smtpTranscriptFixtureDocument
	decoder := json.NewDecoder(raw)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&document); err != nil {
		t.Fatal(err)
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("fixture document has trailing JSON: %v", err)
	}
	if document.SchemaVersion != 1 || len(document.Cases) == 0 {
		t.Fatal("fixture document has no cases")
	}
	caseByID := make(map[string]transcriptFixture, len(document.Cases))
	for index := range document.Cases {
		fixture := document.Cases[index]
		if err := fixture.validate(); err != nil {
			t.Fatalf("%s invalid strict transcript fixture: %v", fixture.ID, err)
		}
		if _, duplicate := caseByID[fixture.ID]; duplicate {
			t.Fatalf("duplicate SMTP transcript case %q", fixture.ID)
		}
		caseByID[fixture.ID] = fixture
	}
	if len(document.Operations) != len(document.Cases) {
		t.Fatalf("semantic SMTP operation count = %d, want %d", len(document.Operations), len(document.Cases))
	}
	seen := make(map[string]struct{}, len(document.Operations))
	for _, operation := range document.Operations {
		fixture, found := caseByID[operation.ID]
		if !found {
			t.Fatalf("semantic SMTP operation %q has no transcript case", operation.ID)
		}
		if _, duplicate := seen[operation.ID]; duplicate {
			t.Fatalf("duplicate semantic SMTP operation %q", operation.ID)
		}
		seen[operation.ID] = struct{}{}
		if err := operation.validate(); err != nil {
			t.Fatalf("%s invalid strict semantic SMTP operation: %v", operation.ID, err)
		}
		if err := validateSMTPSemanticProviderBinding(fixture, operation); err != nil {
			t.Fatalf("%s invalid provider/Sent binding: %v", operation.ID, err)
		}
	}
	return document
}

// validateSMTPSemanticProviderBinding keeps provider, authentication, and
// Sent-copy behavior part of the typed fixture contract rather than a
// language-specific expectation inferred from raw SMTP bytes.
func validateSMTPSemanticProviderBinding(fixture transcriptFixture, operation fixtureSMTPSemanticOperation) error {
	if fixture.Provider != operation.Input.Provider || fixture.Transport != operation.Input.Transport || fixture.Authentication != operation.Input.Authentication {
		return fmt.Errorf("transcript metadata differs from typed operation input")
	}
	switch operation.Input.Provider {
	case "gmail":
		if operation.Input.Authentication != "oauth_bearer" || operation.Input.SentBehavior != "provider_managed" {
			return fmt.Errorf("gmail requires oauth_bearer and provider_managed Sent")
		}
	case "icloud":
		if operation.Input.Authentication != "app_password" {
			return fmt.Errorf("icloud requires app_password")
		}
		switch operation.Input.SentBehavior {
		case "append_success", "append_rejected", "append_unavailable":
		default:
			return fmt.Errorf("icloud requires an append Sent behavior")
		}
	case "generic":
		if operation.Input.Authentication != "password" || operation.Input.SentBehavior != "not_applicable" {
			return fmt.Errorf("generic requires password and not_applicable Sent")
		}
	default:
		return fmt.Errorf("unknown provider")
	}
	if operation.Expected.Result.Outcome == nil {
		return nil
	}
	if operation.Expected.Result.Outcome.Code == "acceptance_unknown" {
		if operation.Expected.Result.Outcome.SentCopy != "unknown" {
			return fmt.Errorf("uncertain delivery requires unknown Sent copy")
		}
		return nil
	}
	if operation.Expected.Result.Outcome.Code == "accepted" {
		wantSent := map[string]string{
			"not_applicable":     "not_applicable",
			"provider_managed":   "provider_managed",
			"append_success":     "appended",
			"append_rejected":    "missing",
			"append_unavailable": "unknown",
		}[operation.Input.SentBehavior]
		if operation.Expected.Result.Outcome.SentCopy != wantSent {
			return fmt.Errorf("sent behavior %q expects %q, got %q", operation.Input.SentBehavior, wantSent, operation.Expected.Result.Outcome.SentCopy)
		}
		return nil
	}
	if operation.Expected.Result.Outcome.SentCopy != "not_applicable" {
		return fmt.Errorf("unaccepted delivery must not report a Sent copy")
	}
	return nil
}

func loadTranscriptFixtures(t *testing.T, name string) []transcriptFixture {
	if name == "smtp-transcripts.json" {
		return loadSMTPTranscriptFixtureDocument(t).Cases
	}
	return loadTranscriptFixtureDocument(t, name).Cases
}

func cloneScript(script []transcriptStep) []transcriptStep {
	clone := make([]transcriptStep, len(script))
	copy(clone, script)
	return clone
}

func decodedFixtureBytes(step transcriptStep) ([]byte, error) {
	if step.BytesBase64 == "" {
		return nil, ErrInvalid
	}
	return base64.StdEncoding.DecodeString(step.BytesBase64)
}

func mustScriptedMessage(t *testing.T, script []transcriptStep) (string, []string, []byte) {
	t.Helper()
	for _, step := range script {
		if step.Kind != "message" {
			continue
		}
		if step.From == "" {
			t.Fatal("message input has no sender")
		}
		if len(step.To) == 0 {
			t.Fatal("message input has no recipients")
		}
		to := append([]string(nil), step.To...)
		for _, value := range to {
			if value == "" {
				t.Fatal("message input recipient is invalid")
			}
		}
		if step.BytesBase64 == "" {
			t.Fatal("message input has no bytes")
		}
		message, err := base64.StdEncoding.DecodeString(step.BytesBase64)
		if err != nil || len(message) == 0 {
			t.Fatal("message input bytes are invalid")
		}
		return step.From, to, message
	}
	t.Fatal("transcript has no message input")
	return "", nil, nil
}

func validSyntheticAuth(line string) bool {
	if strings.Contains(line, `"synthetic-user"`) && strings.Contains(line, `"synthetic-secret"`) {
		return true
	}
	parts := strings.Fields(strings.TrimSpace(line))
	if len(parts) == 0 {
		return false
	}
	encoded := parts[len(parts)-1]
	payload, err := base64.StdEncoding.DecodeString(encoded)
	return err == nil && bytes.Contains(payload, []byte("synthetic-user")) && bytes.Contains(payload, []byte("synthetic-secret"))
}

func smtpObservation(record *transcriptRecord, result string) map[string]any {
	capabilities := map[string]struct{}{}
	for _, raw := range record.server {
		for _, line := range strings.Split(string(raw), "\r\n") {
			if !strings.HasPrefix(line, "250") || len(line) < 4 {
				continue
			}
			value := strings.ToUpper(strings.TrimSpace(line[4:]))
			if value == "STARTTLS" || value == "SMTPUTF8" || strings.HasPrefix(value, "AUTH ") {
				capabilities[value] = struct{}{}
			}
		}
	}
	values := make([]string, 0, len(capabilities))
	for value := range capabilities {
		values = append(values, value)
	}
	sort.Strings(values)
	actual := map[string]any{"capabilities": stringsToAny(values), "result": result}
	var from string
	var to []any
	for _, raw := range record.client {
		line := strings.TrimSpace(string(raw))
		upper := strings.ToUpper(line)
		if strings.HasPrefix(upper, "MAIL FROM:<") {
			from = transcriptAddress(line)
		}
		if strings.HasPrefix(upper, "RCPT TO:<") {
			to = append(to, transcriptAddress(line))
		}
	}
	if from != "" && len(to) > 0 {
		actual["envelope"] = map[string]any{"from": from, "to": to}
	}
	if len(record.data) > 0 {
		value := record.data[len(record.data)-1]
		digest := sha256.Sum256(value)
		actual["message"] = map[string]any{"sha256": hex.EncodeToString(digest[:]), "size": fmt.Sprintf("%d", len(value))}
	}
	return actual
}

func smtpResult(result smtpwire.Result) string {
	switch result {
	case smtpwire.Accepted:
		return "applied"
	case smtpwire.DeliveryUncertain:
		return "delivery_uncertain"
	case smtpwire.Unsupported:
		return "unsupported"
	default:
		return "rejected"
	}
}

func transcriptAddress(line string) string {
	start := strings.IndexByte(line, '<')
	if start < 0 {
		return ""
	}
	end := strings.IndexByte(line[start+1:], '>')
	if end < 0 {
		return ""
	}
	return line[start+1 : start+1+end]
}

func stringsToAny(values []string) []any {
	result := make([]any, len(values))
	for index, value := range values {
		result[index] = value
	}
	return result
}

func readExact(conn net.Conn, length int) ([]byte, error) {
	if length < 0 {
		return nil, ErrInvalid
	}
	value := make([]byte, length)
	if _, err := io.ReadFull(conn, value); err != nil {
		return nil, err
	}
	return value, nil
}

func readExpectedWire(conn net.Conn, expected []byte) ([]byte, error) {
	if bytes.HasSuffix(expected, []byte("\r\n")) {
		line, err := readIMAPLine(conn)
		return []byte(line), err
	}
	return readExact(conn, len(expected))
}

func readIMAPLine(conn net.Conn) (string, error) {
	var b []byte
	one := []byte{0}
	for {
		if _, err := conn.Read(one); err != nil {
			return "", err
		}
		b = append(b, one[0])
		if bytes.HasSuffix(b, []byte("\r\n")) {
			return string(b), nil
		}
	}
}

func readSMTPData(conn net.Conn) ([]byte, error) {
	var b []byte
	one := []byte{0}
	for {
		if _, err := conn.Read(one); err != nil {
			return nil, err
		}
		b = append(b, one[0])
		if bytes.HasSuffix(b, []byte("\r\n.\r\n")) {
			return b, nil
		}
	}
}

// TestSharedTranscriptFixturesRequireOrderedWireAndExpectedObjects prevents
// the language-neutral corpus from regressing to state/semantic declarations.
func TestSharedTranscriptFixturesRequireOrderedWireAndExpectedObjects(t *testing.T) {
	for _, name := range []string{"imap-transcripts.json", "smtp-transcripts.json"} {
		for _, fixture := range loadTranscriptFixtures(t, name) {
			if len(fixture.Script) < 4 || fixture.Script[0].Kind != "wire" || fixture.Script[0].Direction != "server" {
				t.Fatalf("%s/%s is not an ordered byte transcript", name, fixture.ID)
			}
			for index, step := range fixture.Script {
				switch step.Kind {
				case "state", "semantic":
					t.Fatalf("%s/%s has forbidden control step %d", name, fixture.ID, index)
				case "wire":
					value, err := decodedFixtureBytes(step)
					if err != nil || len(value) == 0 || step.Direction == "" {
						t.Fatalf("%s/%s invalid wire step %d", name, fixture.ID, index)
					}
				case "auth", "tls", "message", "data", "disconnect":
				default:
					t.Fatalf("%s/%s unknown step %d", name, fixture.ID, index)
				}
			}
			if fixture.Expected.Normalized.Result == "" {
				t.Fatalf("%s/%s missing exact normalized expectation", name, fixture.ID)
			}
		}
	}
}

func TestNonGmailIMAPFixturesNeverAdvertiseGmailExtensions(t *testing.T) {
	for _, fixture := range loadTranscriptFixtures(t, "imap-transcripts.json") {
		if strings.HasPrefix(fixture.ID, "gmail-") {
			continue
		}
		for _, step := range fixture.Script {
			if step.Kind != "wire" || step.Direction != "server" {
				continue
			}
			decoded, err := decodedFixtureBytes(step)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Contains(decoded, []byte("X-GM-EXT-1")) {
				t.Fatalf("%s advertises Gmail extension in raw server bytes", fixture.ID)
			}
		}
	}
}
