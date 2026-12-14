package provider

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/provider/failure"
)

// smtpSubmitCase is one stateless SubmitSMTP transcript
// (smtp-transcripts.json "submitCases"): a request, the byte script a local
// peer plays, the normalized outcome both languages observe and the facts the
// Go core reports (Spec A phase 3).
type smtpSubmitCase struct {
	ID      string          `json:"id"`
	Doc     string          `json:"doc"`
	Pending json.RawMessage `json:"pending,omitempty"`
	Request struct {
		Security         SMTPSecurity      `json:"security"`
		Mechanism        SMTPAuthMechanism `json:"mechanism"`
		SMTPUTF8Required bool              `json:"smtpUTF8Required,omitempty"`
		Credential       string            `json:"credential,omitempty"`
	} `json:"request"`
	Script   []transcriptStep `json:"script"`
	Expected struct {
		Normalized transcriptNormalized `json:"normalized"`
		Facts      *smtpSubmitFacts     `json:"facts,omitempty"`
	} `json:"expected"`
}

type smtpSubmitFacts struct {
	Phase        string `json:"phase"`
	SMTPCode     int    `json:"smtpCode,omitempty"`
	EnhancedCode string `json:"enhancedCode,omitempty"`
	Address      string `json:"address,omitempty"`
}

// pendingFor reports whether a case's pending marker (Protocol/README.md)
// skips it for side ("go" or "swift"), refusing a malformed marker.
func pendingFor(t *testing.T, raw json.RawMessage, side string) (bool, string) {
	t.Helper()
	if len(raw) == 0 {
		return false, ""
	}
	var whole string
	if json.Unmarshal(raw, &whole) == nil {
		if whole == "" {
			t.Fatal("empty pending marker")
		}
		return true, whole
	}
	var sides map[string]string
	if err := json.Unmarshal(raw, &sides); err != nil || len(sides) == 0 {
		t.Fatalf("malformed pending marker %s", raw)
	}
	for key, value := range sides {
		if (key != "go" && key != "swift") || value == "" {
			t.Fatalf("malformed pending marker %s", raw)
		}
	}
	reason, ok := sides[side]
	return ok, reason
}

// TestVectorSMTPSubmitTranscripts replays every submit case against a local
// peer through the stateless SubmitSMTP (the apps' entry point, on the same
// smtpwire submission as the Node's session) and compares the normalized
// outcome and the failure facts.
func TestVectorSMTPSubmitTranscripts(t *testing.T) {
	document := loadSMTPTranscriptFixtureDocument(t)
	if len(document.SubmitCases) == 0 {
		t.Fatal("smtp-transcripts.json has no submitCases")
	}
	seen := map[string]bool{}
	ran, skipped := 0, 0
	for _, fixture := range document.SubmitCases {
		if fixture.ID == "" || seen[fixture.ID] || fixture.Doc == "" {
			t.Fatalf("invalid or duplicate submit case %q", fixture.ID)
		}
		seen[fixture.ID] = true
		fixture := fixture
		t.Run(fixture.ID, func(t *testing.T) {
			if pending, reason := pendingFor(t, fixture.Pending, "go"); pending {
				skipped++
				t.Skipf("pending %s", reason)
			}
			ran++
			report := replaySMTPSubmitCase(t, fixture)
			if !reflect.DeepEqual(report.normalized.mapValue(), fixture.Expected.Normalized.mapValue()) {
				t.Fatalf("normalized = %#v\nwant %#v", report.normalized.mapValue(), fixture.Expected.Normalized.mapValue())
			}
			if !reflect.DeepEqual(report.facts, fixture.Expected.Facts) {
				t.Fatalf("facts = %+v, want %+v", report.facts, fixture.Expected.Facts)
			}
		})
	}
	t.Logf("submit cases: %d ran, %d pending for go", ran, skipped)
	if ran == 0 {
		t.Fatal("no submit case ran")
	}
}

// submitCaseByID replays one submit case by id (provider-failure-v1 reads
// transcript outcomes through it).
func submitCaseByID(t *testing.T, id string) smtpSubmitCase {
	t.Helper()
	for _, fixture := range loadSMTPTranscriptFixtureDocument(t).SubmitCases {
		if fixture.ID == id {
			return fixture
		}
	}
	t.Fatalf("no submit case %q", id)
	return smtpSubmitCase{}
}

type smtpSubmitReplay struct {
	normalized transcriptNormalized
	facts      *smtpSubmitFacts
	failure    *failure.ProviderFailure
}

func replaySMTPSubmitCase(t *testing.T, fixture smtpSubmitCase) smtpSubmitReplay {
	t.Helper()
	from, to, message := mustScriptedMessage(t, fixture.Script)
	certificate := submitVectorCertificate(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	peer := make(chan scriptedSMTPPeerRecord, 1)
	secret := submitCaseSecret(t, fixture.Request.Credential)
	go func() { peer <- playSMTPScript(listener, fixture.Script, certificate, secret) }()
	port, _ := strconv.Atoi(strings.Split(listener.Addr().String(), ":")[1])
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, providerFailure := SubmitSMTP(ctx, SMTPSubmitRequest{
		Host: "127.0.0.1", Port: uint16(port), Security: fixture.Request.Security,
		Mechanism: fixture.Request.Mechanism, Username: "synthetic-user", Secret: secret,
		From: from, To: to, Message: message, SMTPUTF8Required: fixture.Request.SMTPUTF8Required,
		CommandTimeout: 5 * time.Second, FinalReplyTimeout: 5 * time.Second,
		TrustAnchorsDER: [][]byte{certificate.Certificate[0]},
	})
	record := <-peer
	if record.err != nil {
		t.Fatalf("peer: %v (client failure %+v)", record.err, providerFailure)
	}
	normalized := transcriptNormalized{Capabilities: record.capabilities, Result: submitResultName(result, providerFailure)}
	if record.envelope != nil {
		normalized.Envelope = record.envelope
	}
	if record.data != nil {
		sum := sha256.Sum256(record.data)
		normalized.Message = &transcriptMessageObservation{SHA256: hex.EncodeToString(sum[:]), Size: strconv.Itoa(len(record.data))}
	}
	replay := smtpSubmitReplay{normalized: normalized, failure: providerFailure}
	if providerFailure != nil {
		replay.facts = &smtpSubmitFacts{Phase: string(providerFailure.Phase), SMTPCode: providerFailure.SMTPCode, EnhancedCode: providerFailure.EnhancedCode, Address: providerFailure.Address}
	}
	return replay
}

// submitResultName is the normalized result both replays report: Swift's
// harness maps every error but these two to "rejected".
func submitResultName(result SMTPSubmitResult, providerFailure *failure.ProviderFailure) string {
	switch {
	case providerFailure == nil && result.Accepted:
		return "applied"
	case providerFailure != nil && providerFailure.Kind == failure.Uncertain:
		return "delivery_uncertain"
	case providerFailure != nil && providerFailure.Kind == failure.SMTPUTF8Unavailable:
		return "unsupported"
	default:
		return "rejected"
	}
}

type scriptedSMTPPeerRecord struct {
	capabilities []string
	envelope     *transcriptEnvelope
	data         []byte
	err          error
}

// playSMTPScript serves one connection from script, the Go twin of the Swift
// harness's scripted server, and then requires the client to have sent
// nothing more (it hangs up, or the script already ended with QUIT).
func playSMTPScript(listener net.Listener, script []transcriptStep, certificate tls.Certificate, secret string) (record scriptedSMTPPeerRecord) {
	_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(15 * time.Second))
	raw, err := listener.Accept()
	if err != nil {
		record.err = err
		return record
	}
	var conn net.Conn = raw
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	reader := bufio.NewReader(conn)
	capabilities := map[string]bool{}
	envelope := transcriptEnvelope{}
	fail := func(format string, values ...any) scriptedSMTPPeerRecord {
		record.err = fmt.Errorf(format, values...)
		return record
	}
	for index, step := range script {
		switch step.Kind {
		case "message":
		case "wire":
			expected, err := decodedFixtureBytes(step)
			if err != nil {
				return fail("step %d: %v", index, err)
			}
			if step.Direction == "server" {
				for _, line := range strings.Split(string(expected), "\r\n") {
					if strings.HasPrefix(line, "250") && len(line) > 4 {
						value := strings.ToUpper(strings.TrimSpace(line[4:]))
						if value == "STARTTLS" || value == "SMTPUTF8" || strings.HasPrefix(value, "AUTH ") {
							capabilities[value] = true
						}
					}
				}
				if _, err := conn.Write(expected); err != nil {
					return fail("step %d write: %v", index, err)
				}
				continue
			}
			actual, err := reader.ReadString('\n')
			if err != nil {
				return fail("step %d: client sent nothing (want %q): %v", index, expected, err)
			}
			if actual != string(expected) {
				return fail("step %d: client sent %q, want %q", index, actual, expected)
			}
			if address, ok := strings.CutPrefix(strings.TrimSpace(actual), "MAIL FROM:<"); ok {
				envelope.From, _, _ = strings.Cut(address, ">")
			}
			if address, ok := strings.CutPrefix(strings.TrimSpace(actual), "RCPT TO:<"); ok {
				value, _, _ := strings.Cut(address, ">")
				envelope.To = append(envelope.To, value)
			}
		case "auth":
			actual, err := reader.ReadString('\n')
			if err != nil || !exactSyntheticSMTPAuth(actual, secret) {
				return fail("step %d: auth line %q did not use the synthetic credential (%v)", index, actual, err)
			}
		case "tls":
			secured := tls.Server(conn, &tls.Config{Certificates: []tls.Certificate{certificate}, MinVersion: tls.VersionTLS12})
			if err := secured.Handshake(); err != nil {
				return fail("step %d handshake: %v", index, err)
			}
			conn, reader = secured, bufio.NewReader(secured)
		case "data":
			var data []byte
			for !bytes.HasSuffix(data, []byte("\r\n.\r\n")) {
				value, err := reader.ReadByte()
				if err != nil {
					return fail("step %d DATA: %v", index, err)
				}
				data = append(data, value)
			}
			sum := sha256.Sum256(data)
			if step.MessageSHA256 != hex.EncodeToString(sum[:]) || step.MessageSize != strconv.Itoa(len(data)) {
				return fail("step %d: DATA %q did not match the script", index, data)
			}
			record.data = data
		case "disconnect":
			return finishSMTPRecord(record, capabilities, envelope)
		default:
			return fail("step %d: unknown kind %q", index, step.Kind)
		}
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if extra, err := reader.ReadString('\n'); extra != "" || (err != nil && !errors.Is(err, io.EOF) && !isClosedOrTimeout(err)) {
		return fail("client sent %q after the script ended (%v)", extra, err)
	}
	return finishSMTPRecord(record, capabilities, envelope)
}

func isClosedOrTimeout(err error) bool {
	var netErr net.Error
	return errors.Is(err, net.ErrClosed) || (errors.As(err, &netErr) && netErr.Timeout()) || strings.Contains(err.Error(), "connection reset")
}

func finishSMTPRecord(record scriptedSMTPPeerRecord, capabilities map[string]bool, envelope transcriptEnvelope) scriptedSMTPPeerRecord {
	for value := range capabilities {
		record.capabilities = append(record.capabilities, value)
	}
	sort.Strings(record.capabilities)
	if envelope.From != "" && len(envelope.To) > 0 {
		record.envelope = &envelope
	}
	return record
}

func exactSyntheticSMTPAuth(line, secret string) bool {
	line = strings.TrimRight(line, "\r\n")
	if encoded, ok := strings.CutPrefix(line, "AUTH PLAIN "); ok {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		return err == nil && string(decoded) == "\x00synthetic-user\x00"+secret
	}
	if encoded, ok := strings.CutPrefix(line, "AUTH XOAUTH2 "); ok {
		decoded, err := base64.StdEncoding.DecodeString(encoded)
		return err == nil && string(decoded) == "user=synthetic-user\x01auth=Bearer "+secret+"\x01\x01"
	}
	return false
}

// submitCaseSecret is the secret a submit case's request.credential names
// (smtp-transcripts.schema.json): synthetic-v1 (the default) is
// "synthetic-secret"; long-token-v1 a 2,560-byte JWT-shaped access token, the
// size of a Microsoft one; angle-password-v1 the password "ab<cd>12".
func submitCaseSecret(t *testing.T, credential string) string {
	t.Helper()
	switch credential {
	case "", "synthetic-v1":
		return "synthetic-secret"
	case "long-token-v1":
		return syntheticLongToken()
	case "angle-password-v1":
		return "ab<cd>12"
	}
	t.Fatalf("unknown credential %q", credential)
	return ""
}

// syntheticLongToken is long-token-v1: "eyJ0eXAiOiJKV1QifQ", ".", 100 times
// "c3ludGhldGljLXRva2Vu", ".", 45 times "c2lnbmF0dXJl" (2,560 bytes).
func syntheticLongToken() string {
	return "eyJ0eXAiOiJKV1QifQ." + strings.Repeat("c3ludGhldGljLXRva2Vu", 100) + "." + strings.Repeat("c2lnbmF0dXJl", 45)
}

func submitVectorCertificate(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"localhost"},
		KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}
