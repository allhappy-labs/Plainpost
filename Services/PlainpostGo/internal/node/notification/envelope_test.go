package notification

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// TestNotificationEnvelopeRoundTrip pins the deep cryptographic module: callers
// provide bounded domain values and obtain a self-authenticating opaque wire
// value.  A change to the canonical transcript, ECDH context, or signature
// encoding must make this fail before it can affect a relay.
func TestNotificationEnvelopeRoundTrip(t *testing.T) {
	recipientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	recipientID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	nodeID, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	var routing, head, message, replay, collapse [32]byte
	copy(routing[:], "notification-route-test-000000000")
	head = sha256.Sum256([]byte("trust head"))
	message = sha256.Sum256([]byte("stable message"))
	replay = sha256.Sum256([]byte("replay"))
	collapse = sha256.Sum256([]byte("collapse"))
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)

	wire, err := SealEnvelope(context.Background(), rand.Reader, EnvelopeInput{
		Account:   account,
		Recipient: Recipient{DeviceID: recipientID, RoutingHandle: routing, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)},
		NodeID:    nodeID, LogicalMailboxID: identity.LogicalMailboxID([32]byte{4}), ProducerAssignmentGeneration: 1, TrustEpoch: 3, TrustRevision: 7, TrustHead: head, PolicyVersion: 1,
		MessageDigest: message, ReplayID: replay, CollapseDigest: collapse, IssuedAt: now,
		Content: Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message-token", Sender: "A Sender", Subject: "A subject", Preview: "A preview", Badge: 1},
	}, NewP256Signer(nodeID, nodeKey))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenEnvelope(wire, recipientKey, nodeKey.PublicKey, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if opened.Content.Sender != "A Sender" || opened.Content.Subject != "A subject" || opened.Header.RecipientDeviceID != recipientID || opened.Header.NodeID != nodeID {
		t.Fatalf("opened envelope field contract failed")
	}
	if bytes.Contains(wire, []byte("A Sender")) || bytes.Contains(wire, []byte("A subject")) || bytes.Contains(wire, []byte("A preview")) {
		t.Fatal("envelope leaks plaintext")
	}
}

func TestNotificationEnvelopeCarriesIndependentOpaqueIdentityCoordinates(t *testing.T) {
	recipientKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	nodeKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	recipientID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	nodeID, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	logical, _ := identity.NewLogicalMailboxID(bytes.Repeat([]byte{4}, 32))
	identities := DeriveIdentityTokens(logical, "message-42", "thread-7")
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	var route, head, message, replay, collapse [32]byte
	route[0], head[0], message[0], replay[0], collapse[0] = 1, 2, 3, 4, 5
	wire, err := SealEnvelope(context.Background(), rand.Reader, EnvelopeInput{
		Account:   account,
		Recipient: Recipient{DeviceID: recipientID, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)},
		NodeID:    nodeID, LogicalMailboxID: identity.LogicalMailboxID([32]byte{4}), ProducerAssignmentGeneration: 1, TrustEpoch: 1, TrustRevision: 1, TrustHead: head, PolicyVersion: 1,
		MessageDigest: message, ReplayID: replay, CollapseDigest: collapse, IssuedAt: now,
		Content: Content{MailboxToken: identities.Mailbox, ThreadToken: identities.Thread, MessageToken: identities.Message, Sender: "sender", Subject: "subject"},
	}, NewP256Signer(nodeID, nodeKey))
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenEnvelope(wire, recipientKey, nodeKey.PublicKey, now.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if opened.Content.MailboxToken != identities.Mailbox || opened.Content.ThreadToken != identities.Thread || opened.Content.MessageToken != identities.Message || opened.Content.MessageToken == "message-42" {
		t.Fatalf("independent opaque identity coordinates were not preserved: %+v", opened.Content)
	}
}

func TestNotificationEnvelopeBindsProducerMailboxAndAssignmentGeneration(t *testing.T) {
	input, recipientKey, producerKey := fixtureEnvelopeInput(t)
	input.LogicalMailboxID = identity.LogicalMailboxID([32]byte{9, 8, 7, 6})
	input.ProducerAssignmentGeneration = 27
	wire, err := SealEnvelope(context.Background(), bytes.NewReader(bytes.Repeat([]byte{1}, 76)), input, fixtureSigner{nodeID: input.NodeID, key: producerKey, nonce: 4})
	if err != nil {
		t.Fatal(err)
	}
	header, err := ParseOpaqueHeader(wire)
	if err != nil || header.LogicalMailboxID != input.LogicalMailboxID || header.ProducerAssignmentGeneration != 27 || header.ProducerDeviceID != input.NodeID {
		t.Fatalf("producer authority coordinates were not preserved: err=%v header=%+v", err, header)
	}
	mutated := append([]byte(nil), wire...)
	mutated[69] ^= 1
	if _, err := VerifyOpaqueEnvelope(mutated, producerKey.PublicKey, input.IssuedAt.Add(time.Minute)); err == nil {
		t.Fatal("mailbox coordinate mutation passed signature verification")
	}
	_ = recipientKey
}

func TestNotificationEnvelopeRejectsLegacyPPN1Framing(t *testing.T) {
	input, _, producerKey := fixtureEnvelopeInput(t)
	wire, err := SealEnvelope(context.Background(), bytes.NewReader(bytes.Repeat([]byte{1}, 76)), input, fixtureSigner{nodeID: input.NodeID, key: producerKey, nonce: 4})
	if err != nil {
		t.Fatal(err)
	}
	wire[0], wire[1], wire[2], wire[3] = 'P', 'P', 'N', '1'
	if _, err := ParseOpaqueHeader(wire); err == nil {
		t.Fatal("legacy PPN1 envelope accepted")
	}
}

func TestPPN2UsesAuthoritativeProtocolVersionTwo(t *testing.T) {
	content := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview", Badge: 1}
	replay := [32]byte{9}
	issued := time.Unix(1_800_000_000, 0).UTC()
	plaintext, err := marshalContent(content, replay, issued, issued.Add(envelopeLifetime))
	if err != nil {
		t.Fatal(err)
	}
	if plaintext[0] != 2 {
		t.Fatalf("plaintext version=%d want 2", plaintext[0])
	}
	if _, _, _, _, err := unmarshalContent(append([]byte{1}, plaintext[1:]...)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("legacy plaintext version accepted: %v", err)
	}
	wire := fixtureNotificationWire(t)
	if len(wire) < 5 || wire[4] != 2 {
		t.Fatalf("outer PPN2 version=%d want 2", wire[4])
	}
}

func TestPPN2RejectsUnassignedMailboxOrGeneration(t *testing.T) {
	input, _, producerKey := fixtureEnvelopeInput(t)
	input.LogicalMailboxID = identity.LogicalMailboxID{}
	if _, err := SealEnvelope(context.Background(), rand.Reader, input, fixtureSigner{nodeID: input.NodeID, key: producerKey, nonce: 4}); !errors.Is(err, ErrConflict) {
		t.Fatalf("zero mailbox accepted: %v", err)
	}
	input, _, producerKey = fixtureEnvelopeInput(t)
	input.ProducerAssignmentGeneration = 0
	if _, err := SealEnvelope(context.Background(), rand.Reader, input, fixtureSigner{nodeID: input.NodeID, key: producerKey, nonce: 4}); !errors.Is(err, ErrConflict) {
		t.Fatalf("zero assignment generation accepted: %v", err)
	}
}

func TestNotificationOpaqueVerificationRejectsMalformedWire(t *testing.T) {
	if _, err := VerifyOpaqueEnvelope(nil, ecdsa.PublicKey{}, time.Now()); err == nil {
		t.Fatal("malformed opaque envelope was accepted")
	}
}

// TestNotificationPlaintextBindsReplayAndHeaderTimes pins the required
// duplicated plaintext coordinates. A recipient must reject an encrypted
// payload that does not independently agree with the authenticated header.
func TestNotificationPlaintextBindsReplayAndHeaderTimes(t *testing.T) {
	var replay [32]byte
	copy(replay[:], "replay-coordinate-test")
	issued := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	expires := issued.Add(envelopeLifetime)
	content := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview", Badge: 7}
	plaintext, err := marshalContent(content, replay, issued, expires)
	if err != nil {
		t.Fatal(err)
	}
	got, gotReplay, gotIssued, gotExpires, err := unmarshalContent(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if got != content || gotReplay != replay || !gotIssued.Equal(issued) || !gotExpires.Equal(expires) {
		t.Fatalf("plaintext coordinate contract failed")
	}
}

// TestNotificationContentAllowsEmptyPreview pins the Sender and Subject
// privacy mode. The empty value is represented by its canonical zero-length
// fourth field; the deep-link token, sender, and subject remain required.
func TestNotificationContentAllowsEmptyPreview(t *testing.T) {
	content := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Badge: 7}
	plaintext, err := marshalContent(content, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime))
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(plaintext)
	previewLengthOffset := 1 + 1 + 2 + len(content.MailboxToken) + 2 + len(content.ThreadToken) + 2 + len(content.MessageToken) + 2 + len(content.Sender) + 2 + len(content.Subject)
	if len(plaintext) < previewLengthOffset+2 || binary.BigEndian.Uint16(plaintext[previewLengthOffset:previewLengthOffset+2]) != 0 {
		t.Fatal("empty preview was not encoded as the canonical zero-length fourth field")
	}
	opened, _, _, _, err := unmarshalContent(plaintext)
	if err != nil {
		t.Fatal(err)
	}
	if opened.Preview != "" || opened.MessageToken != content.MessageToken || opened.Sender != content.Sender || opened.Subject != content.Subject {
		t.Fatal("empty preview did not round trip canonically")
	}
}

func TestNotificationContentUsesSwiftGraphemeBoundsAndPreservesJoiners(t *testing.T) {
	valid := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "👨‍👩‍👧‍👦", Subject: "a\u200cb\u200dc"}
	if err := ValidateContent(valid); err != nil {
		t.Fatalf("joiners/family grapheme should be accepted: %v", err)
	}
	tooMany := valid
	tooMany.Sender = strings.Repeat("👨‍👩‍👧‍👦", 161)
	if err := ValidateContent(tooMany); err == nil {
		t.Fatal("grapheme bound accepted too many clusters")
	}
	unsafe := valid
	unsafe.Subject = "line\nfeed"
	if err := ValidateContent(unsafe); err == nil {
		t.Fatal("unsafe control accepted")
	}
}

func TestNotificationContentRejectsUnicodeFormatControlsButPreservesJoiners(t *testing.T) {
	base := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview"}
	for _, field := range []struct {
		name string
		set  func(*Content, string)
	}{
		{name: "sender", set: func(content *Content, value string) { content.Sender = value }},
		{name: "subject", set: func(content *Content, value string) { content.Subject = value }},
		{name: "preview", set: func(content *Content, value string) { content.Preview = value }},
	} {
		for _, control := range []string{"\u202e", "\u2066", "\u2067", "\u2068", "\u2069"} {
			t.Run(field.name+"/"+control, func(t *testing.T) {
				content := base
				field.set(&content, "safe"+control+"text")
				if err := ValidateContent(content); err == nil {
					t.Fatalf("accepted Unicode format control %U in %s", []rune(control)[0], field.name)
				}
			})
		}
	}
	base.Subject = "a\u200cb\u200dc"
	if err := ValidateContent(base); err != nil {
		t.Fatalf("accepted ZWNJ/ZWJ joiners: %v", err)
	}
}

func TestNotificationEnvelopeV1SenderAndSubjectFixture(t *testing.T) {
	input, recipientKey, nodeKey := fixtureEnvelopeInput(t)
	input.Content.Preview = ""
	wire, err := SealEnvelope(
		context.Background(),
		bytes.NewReader(bytes.Repeat([]byte{1}, 76)),
		input,
		fixtureSigner{nodeID: input.NodeID, key: nodeKey, nonce: 4},
	)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenEnvelope(wire, recipientKey, nodeKey.PublicKey, input.IssuedAt.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	fixtureBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-notification-v1", "fixtures", "envelope-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		SenderAndSubjectNoPreviewWireBase64 string `json:"sender_subject_no_preview_wire_base64"`
	}
	if err := json.Unmarshal(fixtureBytes, &fixture); err != nil {
		t.Fatal(err)
	}
	expected, err := base64.StdEncoding.DecodeString(fixture.SenderAndSubjectNoPreviewWireBase64)
	if err != nil || fixture.SenderAndSubjectNoPreviewWireBase64 == "" {
		t.Fatalf("sender-and-subject fixture is missing or malformed: %v", err)
	}
	if !bytes.Equal(wire, expected) {
		t.Fatal("sender-and-subject fixture wire differs")
	}
	opened, err := OpenEnvelope(expected, recipientKey, nodeKey.PublicKey, input.IssuedAt.Add(time.Minute))
	if err != nil || opened.Content.Preview != "" || opened.Content.Sender != "sender" || opened.Content.Subject != "subject" {
		t.Fatalf("sender-and-subject fixture open contract err=%v", err)
	}
}

func TestNotificationSealRejectsNilSignerWithoutPanic(t *testing.T) {
	defer func() {
		if recovered := recover(); recovered != nil {
			t.Fatalf("SealEnvelope panicked with nil signer: %v", recovered)
		}
	}()
	recipientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	recipientID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	nodeID, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	var route, head, message, replay, collapse [32]byte
	copy(route[:], "notification-route-test-000000000")
	head = sha256.Sum256([]byte("trust head"))
	message = sha256.Sum256([]byte("stable message"))
	replay = sha256.Sum256([]byte("replay"))
	collapse = sha256.Sum256([]byte("collapse"))
	_, err = SealEnvelope(context.Background(), rand.Reader, EnvelopeInput{Account: account, Recipient: Recipient{DeviceID: recipientID, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)}, NodeID: nodeID, TrustEpoch: 2, TrustRevision: 3, TrustHead: head, PolicyVersion: 1, MessageDigest: message, ReplayID: replay, CollapseDigest: collapse, IssuedAt: time.Now().UTC().Truncate(time.Second), Content: Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview", Badge: 1}}, nil)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("nil signer error = %v", err)
	}
}

func TestNotificationEnvelopeV1DeterministicFixtureParsesAndOpens(t *testing.T) {
	fixtureBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-notification-v1", "fixtures", "envelope-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		WireBase64 string `json:"wire_base64"`
	}
	if err := json.Unmarshal(fixtureBytes, &fixture); err != nil {
		t.Fatal(err)
	}
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	recipientID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	nodeID, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	recipientKey := fixtureP256Key(2)
	nodeKey := fixtureP256Key(3)
	var route, head, message, replay, collapse [32]byte
	copy(route[:], "notification-route-test-000000000")
	head = sha256.Sum256([]byte("trust head"))
	message = sha256.Sum256([]byte("stable message"))
	replay = sha256.Sum256([]byte("replay"))
	collapse = sha256.Sum256([]byte("collapse"))
	now := time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
	wire, err := SealEnvelope(context.Background(), bytes.NewReader(bytes.Repeat([]byte{1}, 76)), EnvelopeInput{Account: account, Recipient: Recipient{DeviceID: recipientID, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)}, NodeID: nodeID, ProducerDeviceID: nodeID, LogicalMailboxID: identity.LogicalMailboxID([32]byte{4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4}), ProducerAssignmentGeneration: 1, TrustEpoch: 2, TrustRevision: 3, TrustHead: head, PolicyVersion: 1, MessageDigest: message, ReplayID: replay, CollapseDigest: collapse, IssuedAt: now, Content: Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview", Badge: 1}}, fixtureSigner{nodeID: nodeID, key: nodeKey, nonce: 4})
	if err != nil {
		t.Fatal(err)
	}
	if fixture.WireBase64 == "" {
		t.Fatal("fixture wire_base64 is missing")
	}
	expected, err := base64.StdEncoding.DecodeString(fixture.WireBase64)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(wire, expected) {
		t.Fatalf("fixture wire differs")
	}
	header, err := ParseOpaqueHeader(expected)
	if err != nil || header.ReplayID != replay || !header.IssuedAt.Equal(now) || !header.ExpiresAt.Equal(now.Add(envelopeLifetime)) {
		t.Fatalf("fixture header contract err=%v", err)
	}
	opened, err := OpenEnvelope(expected, recipientKey, nodeKey.PublicKey, now.Add(time.Minute))
	if err != nil || opened.Content.Subject != "subject" || opened.Header != header {
		t.Fatalf("fixture open contract err=%v", err)
	}
}

func TestNotificationEnvelopeRejectsMalformedAuthorityTable(t *testing.T) {
	fixtureBytes, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-notification-v1", "fixtures", "envelope-v1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		WireBase64 string `json:"wire_base64"`
	}
	if err := json.Unmarshal(fixtureBytes, &fixture); err != nil {
		t.Fatal(err)
	}
	wire, err := base64.StdEncoding.DecodeString(fixture.WireBase64)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 20, 12, 1, 0, 0, time.UTC)
	wrongNode := fixtureP256Key(9)
	highS := append([]byte(nil), wire...)
	s := new(big.Int).SetBytes(highS[len(highS)-32:])
	s.Sub(elliptic.P256().Params().N, s)
	s.FillBytes(highS[len(highS)-32:])
	mutatedRoute := append([]byte(nil), wire...)
	mutatedRoute[5] ^= 1
	for _, test := range []struct {
		name string
		wire []byte
		key  ecdsa.PublicKey
		now  time.Time
	}{
		{"wrong-node-key", wire, wrongNode.PublicKey, now},
		{"before-issued", wire, fixtureP256Key(3).PublicKey, now.Add(-2 * time.Minute)},
		{"at-expiry", wire, fixtureP256Key(3).PublicKey, now.Add(14 * time.Minute)},
		{"truncated", wire[:len(wire)-1], fixtureP256Key(3).PublicKey, now},
		{"trailing", append(append([]byte(nil), wire...), 0), fixtureP256Key(3).PublicKey, now},
		{"high-s", highS, fixtureP256Key(3).PublicKey, now},
		{"aad-route", mutatedRoute, fixtureP256Key(3).PublicKey, now},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := VerifyOpaqueEnvelope(test.wire, test.key, test.now); err == nil {
				t.Fatal("malformed authority wire accepted")
			}
		})
	}
	if _, err := OpenEnvelope(wire, fixtureP256Key(8), fixtureP256Key(3).PublicKey, now); err == nil {
		t.Fatal("wrong recipient key opened envelope")
	}
}

// TestNotificationEnvelopeRejectsStructuredWireMutations exercises every
// independently bounded header coordinate against the deterministic valid
// vector.  It deliberately calls the unauthenticated parser where a malformed
// coordinate is structural, and the verifier for otherwise well-framed AAD
// mutations: neither entry point may turn a mutated wire into authority.
func TestNotificationEnvelopeRejectsStructuredWireMutations(t *testing.T) {
	wire := fixtureNotificationWire(t)
	nodeKey := fixtureP256Key(3)
	now := time.Date(2026, 8, 20, 12, 1, 0, 0, time.UTC)
	const (
		routeOffset      = 5
		recipientOffset  = routeOffset + routingHandleBytes
		nodeOffset       = recipientOffset + 16
		mailboxOffset    = nodeOffset + 16
		epochOffset      = mailboxOffset + 32
		revisionOffset   = epochOffset + 8
		generationOffset = revisionOffset + 8
		headOffset       = generationOffset + 8
		policyOffset     = headOffset + 32
		messageOffset    = policyOffset + 2
		replayOffset     = messageOffset + 32
		issuedOffset     = replayOffset + 32
		expiresOffset    = issuedOffset + 8
		collapseOffset   = expiresOffset + 8
		ephemeralOffset  = collapseOffset + 32
		saltOffset       = ephemeralOffset + p256PublicKeyBytes
		nonceOffset      = saltOffset + hkdfSaltBytes
		ciphertextLenOff = nonceOffset + gcmNonceBytes
	)
	clone := func() []byte { return append([]byte(nil), wire...) }
	zero := func(offset, length int) []byte {
		mutated := clone()
		clear(mutated[offset : offset+length])
		return mutated
	}
	maxSigned := uint64(^uint64(0) >> 1)
	overSigned := func(offset int) []byte {
		mutated := clone()
		binary.BigEndian.PutUint64(mutated[offset:offset+8], maxSigned+1)
		return mutated
	}
	overSignedTimes := clone()
	binary.BigEndian.PutUint64(overSignedTimes[issuedOffset:issuedOffset+8], maxSigned+1)
	binary.BigEndian.PutUint64(overSignedTimes[expiresOffset:expiresOffset+8], maxSigned+1+uint64(envelopeLifetime/time.Second))
	zeroIssuedTime := clone()
	binary.BigEndian.PutUint64(zeroIssuedTime[issuedOffset:issuedOffset+8], 0)
	binary.BigEndian.PutUint64(zeroIssuedTime[expiresOffset:expiresOffset+8], uint64(envelopeLifetime/time.Second))
	shortCiphertext := clone()
	binary.BigEndian.PutUint16(shortCiphertext[ciphertextLenOff:ciphertextLenOff+2], 15)
	oversizedCiphertext := clone()
	binary.BigEndian.PutUint16(oversizedCiphertext[ciphertextLenOff:ciphertextLenOff+2], maxCiphertextBytes+1)
	wrongLength := clone()
	binary.BigEndian.PutUint16(wrongLength[ciphertextLenOff:ciphertextLenOff+2], binary.BigEndian.Uint16(wrongLength[ciphertextLenOff:ciphertextLenOff+2])-1)
	badEphemeral := clone()
	badEphemeral[ephemeralOffset] = 0
	badMagic := clone()
	badMagic[0] ^= 1
	badVersion := clone()
	badVersion[4]++
	truncated := clone()
	truncated = truncated[:len(truncated)-1]
	trailing := append(clone(), 0)

	for _, test := range []struct {
		name        string
		wire        []byte
		parseReject bool
	}{
		{"magic", badMagic, true},
		{"version", badVersion, true},
		{"route", zero(routeOffset, routingHandleBytes), true},
		{"recipient-device", zero(recipientOffset, 16), true},
		{"node", zero(nodeOffset, 16), true},
		{"trust-epoch-zero", zero(epochOffset, 8), true},
		{"trust-epoch-over-signed-bound", overSigned(epochOffset), true},
		{"trust-revision-zero", zero(revisionOffset, 8), true},
		{"trust-revision-over-signed-bound", overSigned(revisionOffset), true},
		{"trust-head", zero(headOffset, 32), true},
		{"policy", zero(policyOffset, 2), true},
		{"message", zero(messageOffset, 32), true},
		{"replay", zero(replayOffset, 32), true},
		{"issued-zero", zeroIssuedTime, true},
		{"times-over-signed-bound", overSignedTimes, true},
		{"collapse", zero(collapseOffset, 32), true},
		{"ephemeral-point", badEphemeral, true},
		{"ciphertext-under-minimum", shortCiphertext, true},
		{"ciphertext-over-maximum", oversizedCiphertext, true},
		{"ciphertext-length-mismatch", wrongLength, true},
		{"truncated", truncated, true},
		{"trailing", trailing, true},
		// Salt and nonce may legitimately contain zero bytes. They remain AAD
		// and must therefore be rejected by signature verification if changed.
		{"salt-aad", zero(saltOffset, hkdfSaltBytes), false},
		{"nonce-aad", zero(nonceOffset, gcmNonceBytes), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, parseErr := ParseOpaqueHeader(test.wire)
			if test.parseReject && parseErr == nil {
				t.Fatal("structurally malformed wire parsed")
			}
			if !test.parseReject && parseErr != nil {
				t.Fatalf("well-framed AAD mutation did not parse: %v", parseErr)
			}
			if _, err := VerifyOpaqueEnvelope(test.wire, nodeKey.PublicKey, now); err == nil {
				t.Fatal("mutated wire verified")
			}
		})
	}
}

func TestNotificationEnvelopeRejectsSignatureCoordinates(t *testing.T) {
	wire := fixtureNotificationWire(t)
	nodeKey := fixtureP256Key(3)
	now := time.Date(2026, 8, 20, 12, 1, 0, 0, time.UTC)
	signatureOffset := len(wire) - signatureBytes
	zeroR := append([]byte(nil), wire...)
	clear(zeroR[signatureOffset : signatureOffset+32])
	zeroS := append([]byte(nil), wire...)
	clear(zeroS[signatureOffset+32:])
	outOfRangeR := append([]byte(nil), wire...)
	elliptic.P256().Params().N.FillBytes(outOfRangeR[signatureOffset : signatureOffset+32])
	outOfRangeS := append([]byte(nil), wire...)
	elliptic.P256().Params().N.FillBytes(outOfRangeS[signatureOffset+32:])
	highS := append([]byte(nil), wire...)
	s := new(big.Int).SetBytes(highS[signatureOffset+32:])
	s.Sub(elliptic.P256().Params().N, s)
	s.FillBytes(highS[signatureOffset+32:])
	tampered := append([]byte(nil), wire...)
	tampered[signatureOffset+7] ^= 1
	for _, test := range []struct {
		name string
		wire []byte
	}{
		{"r-zero", zeroR},
		{"s-zero", zeroS},
		{"r-out-of-range", outOfRangeR},
		{"s-out-of-range", outOfRangeS},
		{"high-s", highS},
		{"signature-tamper", tampered},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := VerifyOpaqueEnvelope(test.wire, nodeKey.PublicKey, now); err == nil {
				t.Fatal("noncanonical signature verified")
			}
		})
	}
}

// TestNotificationEnvelopeRejectsCryptographicallyValidPlaintextMismatches
// proves that a valid recipient, AEAD, and Node signature are insufficient:
// each plaintext duplicate remains bound to the signed header. The helper
// below returns only the opaque wire, never the constructed plaintext.
func TestNotificationEnvelopeRejectsCryptographicallyValidPlaintextMismatches(t *testing.T) {
	input, recipientKey, nodeKey := fixtureEnvelopeInput(t)
	for _, test := range []struct {
		name    string
		replay  [32]byte
		issued  time.Time
		expires time.Time
	}{
		{"replay", sha256.Sum256([]byte("different replay")), input.IssuedAt, input.IssuedAt.Add(envelopeLifetime)},
		{"issued", input.ReplayID, input.IssuedAt.Add(time.Second), input.IssuedAt.Add(envelopeLifetime + time.Second)},
		{"expires", input.ReplayID, input.IssuedAt.Add(-time.Second), input.IssuedAt.Add(envelopeLifetime - time.Second)},
	} {
		t.Run(test.name, func(t *testing.T) {
			wire, err := sealFixtureWithPlaintextCoordinates(input, recipientKey, nodeKey, test.replay, test.issued, test.expires)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := VerifyOpaqueEnvelope(wire, nodeKey.PublicKey, input.IssuedAt.Add(time.Minute)); err != nil {
				t.Fatalf("opaque verifier rejected cryptographically valid test wire: %v", err)
			}
			if _, err := OpenEnvelope(wire, recipientKey, nodeKey.PublicKey, input.IssuedAt.Add(time.Minute)); !errors.Is(err, ErrMalformed) {
				t.Fatalf("OpenEnvelope mismatch error = %v, want ErrMalformed", err)
			}
		})
	}
}

func TestNotificationContentBoundsAreExactAndPrivate(t *testing.T) {
	base := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: "s", Subject: "u", Preview: "p", Badge: maxBadge}
	for _, test := range []struct {
		name  string
		limit int
		set   func(*Content, string)
	}{
		{"deep-link", maxDeepLinkBytes, func(content *Content, value string) { content.MessageToken = value }},
		{"sender", maxSenderBytes, func(content *Content, value string) { content.Sender = value }},
		{"subject", maxSubjectBytes, func(content *Content, value string) { content.Subject = value }},
		{"preview", maxPreviewBytes, func(content *Content, value string) { content.Preview = value }},
	} {
		t.Run(test.name+"-maximum-accepted", func(t *testing.T) {
			content := base
			test.set(&content, strings.Repeat("x", test.limit))
			encoded, err := marshalContent(content, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime))
			if err != nil {
				t.Fatal(err)
			}
			defer wipe(encoded)
			opened, _, _, _, err := unmarshalContent(encoded)
			if err != nil || opened != content {
				t.Fatalf("maximum content round trip err=%v", err)
			}
		})
	}

	for _, test := range []struct {
		name    string
		content Content
	}{
		{"empty-deep-link", Content{Sender: "s", Subject: "u", Preview: "p"}},
		{"empty-sender", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Subject: "u", Preview: "p"}},
		{"empty-subject", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: "s", Preview: "p"}},
		{"deep-link-over-limit", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: strings.Repeat("x", maxDeepLinkBytes+1), Sender: "s", Subject: "u", Preview: "p"}},
		{"sender-over-limit", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: strings.Repeat("x", maxSenderBytes+1), Subject: "u", Preview: "p"}},
		{"subject-over-limit", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: "s", Subject: strings.Repeat("x", maxSubjectBytes+1), Preview: "p"}},
		{"preview-over-limit", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: "s", Subject: "u", Preview: strings.Repeat("x", maxPreviewBytes+1)}},
		{"invalid-utf8", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: string([]byte{0xff}), Sender: "s", Subject: "u", Preview: "p"}},
		{"nul", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: "s\x00LEAK-CANARY", Subject: "u", Preview: "p"}},
		{"badge-over-limit", Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: "s", Subject: "u", Preview: "p", Badge: maxBadge + 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := marshalContent(test.content, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime))
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("marshalContent error = %v, want ErrConflict", err)
			}
			if strings.Contains(err.Error(), "LEAK-CANARY") {
				t.Fatal("content validation diagnostic leaked plaintext")
			}
		})
	}
}

func TestNotificationContentLimitsUseUTF8Bytes(t *testing.T) {
	base := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "d", Sender: "s", Subject: "u", Preview: "p", Badge: 1}
	base.Sender = strings.Repeat("🙂", maxSenderBytes/len("🙂"))
	if _, err := marshalContent(base, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime)); err != nil {
		t.Fatalf("sender at the byte limit rejected: %v", err)
	}
	base.Sender += "🙂"
	if _, err := marshalContent(base, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime)); !errors.Is(err, ErrConflict) {
		t.Fatalf("sender over the byte limit error = %v", err)
	}
	base.Sender = "s"
	base.Subject = strings.Repeat("é", maxSubjectBytes/len("é"))
	if _, err := marshalContent(base, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime)); err != nil {
		t.Fatalf("subject at the byte limit rejected: %v", err)
	}
	base.Preview = strings.Repeat("é", maxPreviewBytes/len("é"))
	if _, err := marshalContent(base, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime)); err != nil {
		t.Fatalf("preview at the byte limit rejected: %v", err)
	}
}

func TestNotificationContentRejectsMalformedFraming(t *testing.T) {
	content := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "deep", Sender: "sender", Subject: "subject", Preview: "preview", Badge: 1}
	plaintext, err := marshalContent(content, fixtureReplayID(), fixtureIssuedAt(), fixtureIssuedAt().Add(envelopeLifetime))
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(plaintext)
	clone := func() []byte { return append([]byte(nil), plaintext...) }
	firstLengthOffset := 1
	lastTimeOffset := len(plaintext) - 16
	badVersion := clone()
	badVersion[0]++
	zeroLength := clone()
	binary.BigEndian.PutUint16(zeroLength[firstLengthOffset:firstLengthOffset+2], 0)
	overLength := clone()
	binary.BigEndian.PutUint16(overLength[firstLengthOffset:firstLengthOffset+2], 0xffff)
	badBadge := clone()
	binary.BigEndian.PutUint16(badBadge[lastTimeOffset-32-2:lastTimeOffset-32], maxBadge+1)
	badTimes := clone()
	binary.BigEndian.PutUint64(badTimes[lastTimeOffset+8:], uint64(fixtureIssuedAt().Unix()))
	overSignedTimes := clone()
	maxSigned := uint64(^uint64(0) >> 1)
	binary.BigEndian.PutUint64(overSignedTimes[lastTimeOffset:lastTimeOffset+8], maxSigned+1)
	binary.BigEndian.PutUint64(overSignedTimes[lastTimeOffset+8:], maxSigned+1+uint64(envelopeLifetime/time.Second))
	for _, test := range []struct {
		name      string
		plaintext []byte
	}{
		{"empty", nil},
		{"version", badVersion},
		{"zero-length", zeroLength},
		{"length-overrun", overLength},
		{"truncated", plaintext[:len(plaintext)-1]},
		{"trailing", append(clone(), 0)},
		{"badge", badBadge},
		{"times", badTimes},
		{"times-over-signed-bound", overSignedTimes},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, _, _, _, err := unmarshalContent(test.plaintext)
			if !errors.Is(err, ErrMalformed) {
				t.Fatalf("unmarshalContent error = %v, want ErrMalformed", err)
			}
			if err != nil && strings.Contains(err.Error(), "LEAK-CANARY") {
				t.Fatal("content parser diagnostic leaked plaintext")
			}
		})
	}
}

func TestNotificationEnvelopeRejectsResignedCiphertextTamperAtAEAD(t *testing.T) {
	wire := fixtureNotificationWire(t)
	input, recipientKey, nodeKey := fixtureEnvelopeInput(t)
	_, _, _, _, ciphertext, _, unsigned, err := parseEnvelope(wire)
	if err != nil {
		t.Fatal(err)
	}
	defer wipe(ciphertext)
	tamperedUnsigned := append([]byte(nil), unsigned...)
	tamperedUnsigned[fixedHeaderBytes+2] ^= 1
	signature, err := (fixtureSigner{nodeID: input.NodeID, key: nodeKey, nonce: 4}).SignDigest(context.Background(), signatureDigest(tamperedUnsigned))
	if err != nil {
		t.Fatal(err)
	}
	tamperedWire := append(tamperedUnsigned, signature[:]...)
	if _, err := VerifyOpaqueEnvelope(tamperedWire, nodeKey.PublicKey, input.IssuedAt.Add(time.Minute)); err != nil {
		t.Fatalf("re-signed ciphertext tamper did not reach AEAD: %v", err)
	}
	if _, err := OpenEnvelope(tamperedWire, recipientKey, nodeKey.PublicKey, input.IssuedAt.Add(time.Minute)); !errors.Is(err, ErrMalformed) {
		t.Fatalf("OpenEnvelope tamper error = %v, want ErrMalformed", err)
	}
}

func TestNotificationEnvelopePrivacyCanariesStayCiphertextOnly(t *testing.T) {
	recipientKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	nodeKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	account, _ := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	recipientID, _ := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	nodeID, _ := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	var route, head, message, replay, collapse [32]byte
	copy(route[:], "notification-route-test-000000000")
	head, message, replay, collapse = sha256.Sum256([]byte("head")), sha256.Sum256([]byte("message")), sha256.Sum256([]byte("replay")), sha256.Sum256([]byte("collapse"))
	canaries := []string{"SENDER-CANARY", "SUBJECT-CANARY", "PREVIEW-CANARY", "BODY-CANARY", "PROVIDER-CANARY", "ENDPOINT-CANARY", "CREDENTIAL-CANARY"}
	now := time.Now().UTC().Truncate(time.Second)
	deepLinkCanaries := strings.Join(canaries[3:], "|")
	wire, err := SealEnvelope(context.Background(), rand.Reader, EnvelopeInput{Account: account, Recipient: Recipient{DeviceID: recipientID, RoutingHandle: route, AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y)}, NodeID: nodeID, LogicalMailboxID: identity.LogicalMailboxID([32]byte{4}), ProducerAssignmentGeneration: 1, TrustEpoch: 1, TrustRevision: 1, TrustHead: head, PolicyVersion: 1, MessageDigest: message, ReplayID: replay, CollapseDigest: collapse, IssuedAt: now, Content: Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: deepLinkCanaries, Sender: canaries[0], Subject: canaries[1], Preview: canaries[2], Badge: 1}}, NewP256Signer(nodeID, nodeKey))
	if err != nil {
		t.Fatal(err)
	}
	for _, canary := range canaries {
		if bytes.Contains(wire, []byte(canary)) || strings.Contains("New mail is available.", canary) {
			t.Fatal("privacy canary escaped opaque envelope")
		}
	}
	opened, err := OpenEnvelope(wire, recipientKey, nodeKey.PublicKey, now)
	if err != nil || opened.Content.Sender != canaries[0] || opened.Content.MessageToken != deepLinkCanaries {
		t.Fatalf("decrypted canary contract err=%v", err)
	}
}

type fixtureSigner struct {
	nodeID identity.DeviceID
	key    *ecdsa.PrivateKey
	nonce  int64
}

func (signer fixtureSigner) NodeID() identity.DeviceID { return signer.nodeID }

func (signer fixtureSigner) SignDigest(_ context.Context, digest [sha256.Size]byte) ([64]byte, error) {
	var signature [64]byte
	curve := elliptic.P256()
	order := curve.Params().N
	k := big.NewInt(signer.nonce)
	x, _ := curve.ScalarBaseMult(k.Bytes())
	r := new(big.Int).Mod(x, order)
	s := new(big.Int).Mul(r, signer.key.D)
	s.Add(s, new(big.Int).SetBytes(digest[:]))
	s.Mul(s, new(big.Int).ModInverse(k, order))
	s.Mod(s, order)
	if s.Cmp(new(big.Int).Rsh(new(big.Int).Set(order), 1)) > 0 {
		s.Sub(order, s)
	}
	r.FillBytes(signature[:32])
	s.FillBytes(signature[32:])
	return signature, nil
}

func fixtureP256Key(scalar int64) *ecdsa.PrivateKey {
	curve := elliptic.P256()
	d := big.NewInt(scalar)
	x, y := curve.ScalarBaseMult(d.Bytes())
	return &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: curve, X: x, Y: y}, D: d}
}

func fixtureNotificationWire(t *testing.T) []byte {
	t.Helper()
	wire, err := loadFixtureNotificationWire()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func loadFixtureNotificationWire() ([]byte, error) {
	fixture, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "Protocol", "node-notification-v1", "fixtures", "envelope-v1.json"))
	if err != nil {
		return nil, err
	}
	var vector struct {
		WireBase64 string `json:"wire_base64"`
	}
	if err := json.Unmarshal(fixture, &vector); err != nil {
		return nil, err
	}
	wire, err := base64.StdEncoding.DecodeString(vector.WireBase64)
	if err != nil {
		return nil, err
	}
	return wire, nil
}

func fixtureReplayID() [32]byte {
	return sha256.Sum256([]byte("replay"))
}

func fixtureIssuedAt() time.Time {
	return time.Date(2026, 8, 20, 12, 0, 0, 0, time.UTC)
}

func fixtureEnvelopeInput(t *testing.T) (EnvelopeInput, *ecdsa.PrivateKey, *ecdsa.PrivateKey) {
	t.Helper()
	account, err := identity.ParseAccountID("10000000-0000-4000-8000-000000000001")
	if err != nil {
		t.Fatal(err)
	}
	recipientID, err := identity.ParseDeviceID("20000000-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	nodeID, err := identity.ParseDeviceID("30000000-0000-4000-8000-000000000003")
	if err != nil {
		t.Fatal(err)
	}
	recipientKey := fixtureP256Key(2)
	nodeKey := fixtureP256Key(3)
	var route [routingHandleBytes]byte
	copy(route[:], "notification-route-test-000000000")
	return EnvelopeInput{
		Account: account,
		Recipient: Recipient{
			DeviceID:           recipientID,
			RoutingHandle:      route,
			AgreementPublicKey: elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y),
		},
		NodeID:                       nodeID,
		ProducerDeviceID:             nodeID,
		LogicalMailboxID:             identity.LogicalMailboxID([32]byte{4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4, 4}),
		ProducerAssignmentGeneration: 1,
		TrustEpoch:                   2,
		TrustRevision:                3,
		TrustHead:                    sha256.Sum256([]byte("trust head")),
		PolicyVersion:                1,
		MessageDigest:                sha256.Sum256([]byte("stable message")),
		ReplayID:                     fixtureReplayID(),
		CollapseDigest:               sha256.Sum256([]byte("collapse")),
		IssuedAt:                     fixtureIssuedAt(),
		Content:                      Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview", Badge: 1},
	}, recipientKey, nodeKey
}

// sealFixtureWithPlaintextCoordinates creates a wire with exactly the same
// framing and cryptographic primitives as SealEnvelope while intentionally
// choosing one duplicated plaintext coordinate different from the signed
// header. It is test-only and returns no plaintext or key material.
func sealFixtureWithPlaintextCoordinates(input EnvelopeInput, recipientKey, nodeKey *ecdsa.PrivateKey, replay [32]byte, issuedAt, expiresAt time.Time) ([]byte, error) {
	header := headerFromInput(input)
	plaintext, err := marshalContent(input.Content, replay, issuedAt, expiresAt)
	if err != nil {
		return nil, err
	}
	defer wipe(plaintext)
	recipient, err := ecdh.P256().NewPublicKey(elliptic.Marshal(elliptic.P256(), recipientKey.X, recipientKey.Y))
	if err != nil {
		return nil, err
	}
	ephemeralBytes := bytes.Repeat([]byte{1}, 32)
	ephemeral, err := ecdh.P256().NewPrivateKey(ephemeralBytes)
	wipe(ephemeralBytes)
	if err != nil {
		return nil, err
	}
	shared, err := ephemeral.ECDH(recipient)
	if err != nil {
		return nil, err
	}
	defer wipe(shared)
	var salt [hkdfSaltBytes]byte
	var nonce [gcmNonceBytes]byte
	for index := range salt {
		salt[index] = 1
	}
	for index := range nonce {
		nonce[index] = 1
	}
	aad, err := marshalHeader(header, ephemeral.PublicKey().Bytes(), salt, nonce)
	if err != nil {
		return nil, err
	}
	key, err := deriveKey(shared, salt[:], aad)
	if err != nil {
		return nil, err
	}
	defer wipe(key)
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	ciphertext := gcm.Seal(nil, nonce[:], plaintext, aad)
	defer wipe(ciphertext)
	unsigned := make([]byte, 0, len(aad)+2+len(ciphertext))
	unsigned = append(unsigned, aad...)
	var length [2]byte
	binary.BigEndian.PutUint16(length[:], uint16(len(ciphertext)))
	unsigned = append(unsigned, length[:]...)
	unsigned = append(unsigned, ciphertext...)
	signature, err := (fixtureSigner{nodeID: input.NodeID, key: nodeKey, nonce: 4}).SignDigest(context.Background(), signatureDigest(unsigned))
	if err != nil {
		return nil, err
	}
	return append(unsigned, signature[:]...), nil
}

func FuzzNotificationOpaqueEnvelope(f *testing.F) {
	wire, err := loadFixtureNotificationWire()
	if err != nil {
		f.Fatal(err)
	}
	badMagic := append([]byte(nil), wire...)
	badMagic[0] ^= 1
	badVersion := append([]byte(nil), wire...)
	badVersion[4]++
	zeroRoute := append([]byte(nil), wire...)
	clear(zeroRoute[5 : 5+routingHandleBytes])
	zeroSignature := append([]byte(nil), wire...)
	clear(zeroSignature[len(zeroSignature)-signatureBytes : len(zeroSignature)-signatureBytes+32])
	truncated := append([]byte(nil), wire[:len(wire)-1]...)
	ciphertextTamper := append([]byte(nil), wire...)
	ciphertextTamper[fixedHeaderBytes+2] ^= 1
	lengthMismatch := append([]byte(nil), wire...)
	lengthOffset := fixedHeaderBytes
	binary.BigEndian.PutUint16(lengthMismatch[lengthOffset:lengthOffset+2], binary.BigEndian.Uint16(lengthMismatch[lengthOffset:lengthOffset+2])-1)
	highS := append([]byte(nil), wire...)
	signatureOffset := len(highS) - signatureBytes
	s := new(big.Int).SetBytes(highS[signatureOffset+32:])
	s.Sub(elliptic.P256().Params().N, s)
	s.FillBytes(highS[signatureOffset+32:])
	overSignedTimes := append([]byte(nil), wire...)
	issuedOffset := 5 + routingHandleBytes + 16 + 16 + 8 + 8 + 32 + 2 + 32 + 32
	maxSigned := uint64(^uint64(0) >> 1)
	binary.BigEndian.PutUint64(overSignedTimes[issuedOffset:issuedOffset+8], maxSigned+1)
	binary.BigEndian.PutUint64(overSignedTimes[issuedOffset+8:issuedOffset+16], maxSigned+1+uint64(envelopeLifetime/time.Second))
	zeroEpoch := append([]byte(nil), wire...)
	clear(zeroEpoch[5+routingHandleBytes+16+16 : 5+routingHandleBytes+16+16+8])
	badEphemeral := append([]byte(nil), wire...)
	badEphemeral[fixedHeaderBytes-p256PublicKeyBytes-hkdfSaltBytes-gcmNonceBytes] = 0
	trailing := append(append([]byte(nil), wire...), 0)
	zeroNonce := append([]byte(nil), wire...)
	clear(zeroNonce[fixedHeaderBytes-gcmNonceBytes : fixedHeaderBytes])
	zeroSalt := append([]byte(nil), wire...)
	clear(zeroSalt[fixedHeaderBytes-gcmNonceBytes-hkdfSaltBytes : fixedHeaderBytes-gcmNonceBytes])
	seeds := [][]byte{
		[]byte("PPN1"), make([]byte, 4097), wire,
		badMagic, badVersion, zeroRoute, zeroSignature, truncated,
		ciphertextTamper, lengthMismatch, highS, overSignedTimes, zeroEpoch,
		badEphemeral, trailing, zeroNonce, zeroSalt,
	}
	const expectedFuzzSeedCount = 17
	if len(seeds) != expectedFuzzSeedCount {
		f.Fatalf("structured fuzz seed count = %d, want %d", len(seeds), expectedFuzzSeedCount)
	}
	for _, seed := range seeds {
		f.Add(seed)
	}
	recipientKey := fixtureP256Key(2)
	nodePublic := fixtureP256Key(3).PublicKey
	now := fixtureIssuedAt().Add(time.Minute)
	f.Fuzz(func(t *testing.T, wire []byte) {
		if _, err := VerifyOpaqueEnvelope(wire, nodePublic, now); err == nil {
			_, _ = OpenEnvelope(wire, recipientKey, nodePublic, now)
		}
	})
}
