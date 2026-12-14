package linkwire

import (
	"bytes"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

const (
	vectorsPath = "../../../../Protocol/account-v1/fixtures/central-link-v1.json"
	// vectorsOrigin is Central's one origin, the one every vector is made under.
	vectorsOrigin = "https://api.plainpost.dev"
)

type testNode struct {
	id        identity.DeviceID
	signing   *ecdsa.PrivateKey
	agreement *ecdh.PrivateKey
}

func newTestNode(t *testing.T) testNode {
	t.Helper()
	signing, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	agreement, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, _ := identity.ParseDeviceID("56924b6c-0000-4000-8000-000000000001")
	return testNode{id: id, signing: signing, agreement: agreement}
}

func (node testNode) signingPublic() []byte {
	return elliptic.Marshal(elliptic.P256(), node.signing.X, node.signing.Y)
}

func (node testNode) sign(message []byte) ([]byte, error) { return signLowS(node.signing, message) }

func (node testNode) scalar() [32]byte { return [32]byte(node.agreement.Bytes()) }

func testAccount(t *testing.T) identity.AccountID {
	accountID, err := identity.ParseAccountID("f0f38818-0000-4000-8000-000000000002")
	if err != nil {
		t.Fatal(err)
	}
	return accountID
}

func testCentralKey(t *testing.T, now time.Time) account.ManifestKey {
	t.Helper()
	private, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return account.ManifestKey{ID: "pagination-2026", Purpose: account.PurposeTrustPagination, PublicKey: elliptic.Marshal(elliptic.P256(), private.X, private.Y), NotBefore: now.Add(-time.Hour), ExpiresAt: now.Add(365 * 24 * time.Hour), Status: account.KeyActive, PrivateKey: private}
}

func signedChallenge(t *testing.T, node testNode, accountID identity.AccountID, now time.Time) (Challenge, NodeDocument) {
	t.Helper()
	challenge := Challenge{AccountID: accountID, ExpiresAt: now.Add(ChallengeLifetime), NodeAgreementPublicKey: node.agreement.PublicKey().Bytes(), NodeID: node.id, NodeSigningPublicKey: node.signingPublic()}
	_, _ = rand.Read(challenge.Nonce[:])
	payload, err := challenge.Encode()
	if err != nil {
		t.Fatal(err)
	}
	document, err := SignNodeDocument(ChallengeKind, payload, node.sign)
	if err != nil {
		t.Fatal(err)
	}
	return challenge, document
}

func TestChallengeVerifiesOnlyWhenSignedByItsKeyAndCurrent(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	node := newTestNode(t)
	challenge, document := signedChallenge(t, node, testAccount(t), now)
	wire, err := document.Encode()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeNodeDocument(wire, ChallengeKind)
	if err != nil {
		t.Fatal(err)
	}
	verified, err := VerifiedChallenge(decoded, now)
	if err != nil || verified.Nonce != challenge.Nonce || verified.NodeID != node.id {
		t.Fatalf("verify = %v %v", verified, err)
	}
	if _, err := VerifiedChallenge(decoded, now.Add(ChallengeLifetime)); !errors.Is(err, ErrExpired) {
		t.Fatalf("expired challenge accepted: %v", err)
	}
	// A challenge signed by another key than the one it names.
	other := newTestNode(t)
	forged, _ := SignNodeDocument(ChallengeKind, decoded.Payload, other.sign)
	if _, err := VerifiedChallenge(forged, now); err == nil {
		t.Fatal("challenge signed by another key accepted")
	}
	tampered := decoded
	tampered.Payload = bytes.Replace(decoded.Payload, []byte(node.id.String()), []byte(other.id.String()[:35]+"9"), 1)
	if _, err := VerifiedChallenge(tampered, now); err == nil {
		t.Fatal("tampered challenge accepted")
	}
	// A far-future expiry is refused too.
	long := challenge
	long.ExpiresAt = now.Add(24 * time.Hour)
	payload, _ := long.Encode()
	longDocument, _ := SignNodeDocument(ChallengeKind, payload, node.sign)
	if _, err := VerifiedChallenge(longDocument, now); !errors.Is(err, ErrExpired) {
		t.Fatalf("long-lived challenge accepted: %v", err)
	}
}

func TestSealedCredentialOpensOnlyForItsBindingAndKey(t *testing.T) {
	node := newTestNode(t)
	binding := SealBinding{AccountID: testAccount(t), ExpiresAt: time.Now().Add(CredentialLifetime), LinkID: [16]byte{1, 2, 3}, NodeID: node.id}
	var credential [32]byte
	_, _ = rand.Read(credential[:])
	sealed, err := SealCredential(rand.Reader, credential, node.agreement.PublicKey().Bytes(), binding)
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenCredential(sealed, node.scalar(), binding)
	if err != nil || opened != credential {
		t.Fatalf("open = %v", err)
	}
	for name, mutate := range map[string]func(*SealBinding){
		"link":    func(value *SealBinding) { value.LinkID[0] ^= 1 },
		"account": func(value *SealBinding) { value.AccountID[0] ^= 1 },
		"node":    func(value *SealBinding) { value.NodeID[0] ^= 1 },
	} {
		other := binding
		mutate(&other)
		if _, err := OpenCredential(sealed, node.scalar(), other); err == nil {
			t.Fatalf("%s binding not enforced", name)
		}
	}
	expiry := sealed
	expiry.CredentialExpiresAt = expiry.CredentialExpiresAt.Add(time.Second)
	if _, err := OpenCredential(expiry, node.scalar(), binding); err == nil {
		t.Fatal("expiry not bound")
	}
	if _, err := OpenCredential(sealed, newTestNode(t).scalar(), binding); err == nil {
		t.Fatal("another Node's key opened the credential")
	}
}

func TestRequestProofBindsRequestCredentialAndTime(t *testing.T) {
	node := newTestNode(t)
	now := time.Now().UTC().Truncate(time.Second)
	link := [16]byte{9}
	credential := []byte("0123456789abcdef0123456789abcdef")
	body := []byte(`{"kind":"x"}`)
	proof, err := SignRequestProof(rand.Reader, link, "PUT", "/v1/links/self/recipients", body, credential, now, node.sign)
	if err != nil {
		t.Fatal(err)
	}
	header, _ := proof.Encode()
	decoded, err := DecodeRequestProof(header)
	if err != nil {
		t.Fatal(err)
	}
	if err := decoded.Verify(node.signingPublic(), "PUT", "/v1/links/self/recipients", body, credential, now); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func() error{
		"method": func() error {
			return decoded.Verify(node.signingPublic(), "POST", "/v1/links/self/recipients", body, credential, now)
		},
		"target": func() error {
			return decoded.Verify(node.signingPublic(), "PUT", "/v1/links/self", body, credential, now)
		},
		"body": func() error {
			return decoded.Verify(node.signingPublic(), "PUT", "/v1/links/self/recipients", []byte("{}"), credential, now)
		},
		"credential": func() error {
			return decoded.Verify(node.signingPublic(), "PUT", "/v1/links/self/recipients", body, nil, now)
		},
		"key": func() error {
			return decoded.Verify(newTestNode(t).signingPublic(), "PUT", "/v1/links/self/recipients", body, credential, now)
		},
		"late": func() error {
			return decoded.Verify(node.signingPublic(), "PUT", "/v1/links/self/recipients", body, credential, now.Add(ProofClockSkew+time.Second))
		},
	}
	for name, check := range cases {
		if check() == nil {
			t.Fatalf("%s not bound", name)
		}
	}
	other := decoded
	other.LinkID[0] ^= 1
	if other.Verify(node.signingPublic(), "PUT", "/v1/links/self/recipients", body, credential, now) == nil {
		t.Fatal("link not bound")
	}
	for _, bad := range []string{"", "a.b.c.d", header + ".x", strings.Replace(header, ".", "..", 1)} {
		if _, err := DecodeRequestProof(bad); err == nil {
			t.Fatalf("decoded %q", bad)
		}
	}
	credentialValue := [32]byte(credential)
	if got, err := DecodeAuthorization(EncodeAuthorization(&credentialValue)); err != nil || *got != credentialValue {
		t.Fatal("authorization round trip")
	}
	if got, err := DecodeAuthorization(EncodeAuthorization(nil)); err != nil || got != nil {
		t.Fatal("none round trip")
	}
	if _, err := DecodeAuthorization("Bearer x"); err == nil {
		t.Fatal("bearer accepted")
	}
}

func TestCentralDocumentVerifiesWithTheRightKeyOnly(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	key := testCentralKey(t, now)
	payload, _ := Entitlements{ExpiresAt: now.Add(time.Hour), Features: []string{FeaturePush}, LinkID: [16]byte{7}, NodeID: newTestNode(t).id}.Encode()
	document, err := SignCentralDocument(key, EntitlementsKind, payload, now)
	if err != nil {
		t.Fatal(err)
	}
	wire, _ := document.Encode()
	decoded, err := DecodeCentralDocument(wire, EntitlementsKind)
	if err != nil {
		t.Fatal(err)
	}
	if !decoded.VerifyWithKey(key) || !decoded.VerifyWithPinnedKey(PinnedKey{PublicKey: key.PublicKey, ServerKeyID: key.ID}) {
		t.Fatal("valid document refused")
	}
	if _, err := DecodeCentralDocument(wire, LinkDocumentKind); err == nil {
		t.Fatal("kind not checked")
	}
	other := testCentralKey(t, now)
	other.ID = key.ID
	if decoded.VerifyWithKey(other) || decoded.VerifyWithPinnedKey(PinnedKey{PublicKey: other.PublicKey, ServerKeyID: key.ID}) {
		t.Fatal("another key verified the document")
	}
	revoked := key
	revoked.Status = account.KeyRevoked
	if decoded.VerifyWithKey(revoked) {
		t.Fatal("revoked key accepted")
	}
	tampered := decoded
	tampered.Payload = append([]byte(nil), decoded.Payload...)
	tampered.Payload[len(tampered.Payload)-3] ^= 1
	if tampered.VerifyWithKey(key) {
		t.Fatal("tampered payload accepted")
	}
	entitlements, err := DecodeEntitlements(decoded.Payload)
	if err != nil || !entitlements.Has(FeaturePush, now) || entitlements.Has(FeaturePush, now.Add(time.Hour)) || entitlements.Has("hosted-node", now) {
		t.Fatalf("entitlements = %+v %v", entitlements, err)
	}
}

func TestDecodersAreCanonical(t *testing.T) {
	node := newTestNode(t)
	now := time.Now().UTC().Truncate(time.Second)
	_, challenge := signedChallenge(t, node, testAccount(t), now)
	request, err := LinkRequest{AppleIdentityToken: "header.payload.signature", Challenge: challenge}.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeLinkRequest(request); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]byte{
		bytes.Replace(request, []byte(`{"appleIdentityToken"`), []byte(`{ "appleIdentityToken"`), 1),
		bytes.Replace(request, []byte(`"kind":"central.link-request.v1"`), []byte(`"kind":"central.link-request.v1","extra":1`), 1),
		bytes.Replace(request, []byte(`"kind":"central.link-request.v1"`), []byte(`"kind":"central.link-request.v2"`), 1),
	} {
		if _, err := DecodeLinkRequest(bad); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	handle := [32]byte{5}
	recipients := []Recipient{{DeviceID: mustDevice("10000000-0000-4000-8000-000000000001"), Transport: TransportAPNs, Token: []byte{1, 2, 3}, Topic: "com.marynavdovenko.Plainpost", Environment: "production"}, {DeviceID: mustDevice("20000000-0000-4000-8000-000000000001"), RoutingHandle: &handle}}
	encoded, err := EncodeRecipients(recipients)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := DecodeRecipients(encoded)
	if err != nil || len(decoded) != 2 || *decoded[1].RoutingHandle != handle {
		t.Fatalf("recipients = %v %v", decoded, err)
	}
	notBefore := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	listed, err := EncodeRecipientList(RecipientList{OrdersNotBefore: &notBefore, Recipients: recipients})
	if err != nil {
		t.Fatal(err)
	}
	if list, err := DecodeRecipientList(listed); err != nil || list.OrdersNotBefore == nil || !list.OrdersNotBefore.Equal(notBefore) || len(list.Recipients) != 2 {
		t.Fatalf("recipient list = %+v %v", list, err)
	}
	if _, err := EncodeRecipients([]Recipient{recipients[1], recipients[0]}); err == nil {
		t.Fatal("unordered recipients accepted")
	}
	if _, err := EncodeRecipients([]Recipient{{DeviceID: recipients[0].DeviceID, Transport: TransportAPNs, Token: []byte{1}, Topic: "t", Environment: "production", RoutingHandle: &handle}}); err == nil {
		t.Fatal("recipient with both a token and a handle accepted")
	}
	// Only a served transport encodes: the reserved ones, an unknown one, or
	// none at all are refused on the way out as on the way in.
	for _, transport := range []Transport{TransportFCM, TransportWNS, "webpush", ""} {
		recipient := recipients[0]
		recipient.Transport = transport
		if _, err := EncodeRecipients([]Recipient{recipient}); err == nil {
			t.Fatalf("recipient on transport %q accepted", transport)
		}
		if _, err := EncodeRecipients([]Recipient{{DeviceID: recipient.DeviceID, Transport: transport, Token: []byte{1}}}); err == nil {
			t.Fatalf("bare recipient on transport %q accepted", transport)
		}
	}
	if _, err := EncodeRecipients([]Recipient{{DeviceID: recipients[1].DeviceID, Transport: TransportAPNs, RoutingHandle: &handle}}); err == nil {
		t.Fatal("routing handle with a transport accepted")
	}
	state, _ := EncodeLinkState(LinkState{Features: []string{FeaturePush}, State: StateOn})
	if value, err := DecodeLinkState(state); err != nil || value.State != StateOn {
		t.Fatal(err)
	}
	if _, err := DecodeStatusObject(state); err == nil {
		t.Fatal("status object with a kind accepted")
	}
}

func mustDevice(value string) identity.DeviceID {
	parsed, err := identity.ParseDeviceID(value)
	if err != nil {
		panic(err)
	}
	return parsed
}

// TestCentralLinkVectors pins the wires the apps build and check
// (Tests/PlainpostAccountRuntimeTests/CentralLinkVectorTests.swift). With
// PLAINPOST_WRITE_CENTRAL_LINK_VECTORS=1 it rewrites the file; otherwise it
// checks the stored vectors still verify and decode here.
func TestCentralLinkVectors(t *testing.T) {
	if os.Getenv("PLAINPOST_WRITE_CENTRAL_LINK_VECTORS") == "1" {
		writeCentralLinkVectors(t)
	}
	origin := vectorsOrigin
	raw, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var vectors centralLinkVectors
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	decode := func(value string) []byte {
		decoded, err := base64.RawURLEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		return decoded
	}
	challengeResult, err := DecodeChallengeResult([]byte(vectors.ChallengeResult))
	if err != nil {
		t.Fatal(err)
	}
	challenge, err := DecodeChallenge(challengeResult.Challenge.Payload)
	if err != nil || !challengeResult.Challenge.Verify(challenge.NodeSigningPublicKey) {
		t.Fatalf("challenge: %v", err)
	}
	nonce := AppleNonce(challengeResult.Challenge.Payload)
	if base64.RawURLEncoding.EncodeToString(nonce[:]) != vectors.AppleNonce {
		t.Fatal("apple nonce drifted")
	}
	result, err := DecodeLinkResult([]byte(vectors.LinkResult))
	if err != nil {
		t.Fatal(err)
	}
	pinned := PinnedKey{PublicKey: decode(vectors.CentralKey.PublicKey), ServerKeyID: vectors.CentralKey.ServerKeyID}
	if !result.Link.VerifyWithPinnedKey(pinned) {
		t.Fatal("link document doesn't verify")
	}
	link, err := DecodeLinkDocument(result.Link.Payload)
	if err != nil || link.ChallengeNonce == nil || *link.ChallengeNonce != challenge.Nonce || link.NodeSigningKeyDigest != NodeSigningKeyDigest(challenge.NodeSigningPublicKey) {
		t.Fatalf("link document: %v", err)
	}
	credential, err := OpenCredential(result.SealedCredential, [32]byte(decode(vectors.NodeAgreementScalar)), SealBinding{AccountID: link.AccountID, LinkID: link.LinkID, NodeID: link.NodeID})
	if err != nil || base64.RawURLEncoding.EncodeToString(credential[:]) != vectors.Credential {
		t.Fatalf("credential: %v", err)
	}
	install, err := DecodeLinkInstall([]byte(vectors.LinkInstall))
	if err != nil || install.Origin != vectors.Origin || vectors.Origin != origin {
		t.Fatalf("install: %v (origin %q, want %q)", err, vectors.Origin, origin)
	}
	entitlements, err := DecodeCentralDocument([]byte(vectors.Entitlements), EntitlementsKind)
	if err != nil || !entitlements.VerifyWithPinnedKey(pinned) {
		t.Fatalf("entitlements: %v", err)
	}
	if _, err := DecodeEntitlements(entitlements.Payload); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodePushToken([]byte(vectors.PushToken)); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeLinkState([]byte(vectors.LinkState)); err != nil {
		t.Fatal(err)
	}
	if _, err := DecodeStatusObject([]byte(vectors.StatusCentralLink)); err != nil {
		t.Fatal(err)
	}
	order, err := DecodeDeletionOrderResult([]byte(vectors.DeletionOrderResult))
	if err != nil || !order.Order.Verify(challenge.NodeSigningPublicKey) || order.Origin != origin {
		t.Fatalf("deletion order: %v (origin %q)", err, order.Origin)
	}
	if _, err := DecodeLinkDeleteRequest([]byte(vectors.LinkDeleteRequest)); err != nil {
		t.Fatal(err)
	}
	if state, err := DecodePushTokenResult([]byte(vectors.PushTokenResult)); err != nil || state != PushTokenRegistered {
		t.Fatal(err)
	}
	checkTransportVectors(t, vectors)
}

// checkTransportVectors reads the transport cases (team-foundations design
// §3.3, §4.3): every route names its transport, APNs is the one served, and
// an unknown or reserved transport is refused by both bodies that carry one.
func checkTransportVectors(t *testing.T, vectors centralLinkVectors) {
	t.Helper()
	var served, reserved []string
	for _, transport := range Transports() {
		if transport.Served() {
			served = append(served, string(transport))
		} else {
			reserved = append(reserved, string(transport))
		}
	}
	if !slices.Equal(served, vectors.Transports.Served) || !slices.Equal(reserved, vectors.Transports.Reserved) {
		t.Fatalf("transports = %v %v, vectors say %+v", served, reserved, vectors.Transports)
	}
	ids := map[string]bool{}
	for _, item := range vectors.TransportCases {
		if ids[item.ID] {
			t.Fatalf("case %s listed twice", item.ID)
		}
		ids[item.ID] = true
		var transport Transport
		var err error
		switch item.Reader {
		case "recipients":
			var list RecipientList
			if list, err = DecodeRecipientList([]byte(item.Wire)); err == nil {
				transport = list.Recipients[0].Transport
			}
		case "pushToken":
			var token PushToken
			if token, err = DecodePushToken([]byte(item.Wire)); err == nil {
				transport = token.Transport
			}
		default:
			t.Fatalf("case %s: reader %q", item.ID, item.Reader)
		}
		switch item.Expect {
		case "accepted":
			if err != nil || transport != TransportAPNs {
				t.Fatalf("case %s: %v (transport %q)", item.ID, err, transport)
			}
		case "refused":
			if err == nil {
				t.Fatalf("case %s accepted", item.ID)
			}
		default:
			t.Fatalf("case %s: expect %q", item.ID, item.Expect)
		}
	}
	for _, id := range []string{"recipient-transport-apns", "recipient-unknown-transport-refused", "recipient-reserved-transport-refused", "push-token-transport-apns", "push-token-unknown-transport-refused", "push-token-reserved-transport-refused"} {
		if !ids[id] {
			t.Fatalf("case %s is missing", id)
		}
	}
	if !slices.ContainsFunc(vectors.TransportCases, func(item transportCase) bool {
		return item.ID == "push-token-transport-apns" && item.Wire == vectors.PushToken
	}) {
		t.Fatal("push-token-transport-apns is not the pushToken vector")
	}
}

type transportCase struct {
	ID     string `json:"id"`
	Doc    string `json:"doc"`
	Reader string `json:"reader"`
	Wire   string `json:"wire"`
	Expect string `json:"expect"`
}

// transportCases derives the cases from the canonical APNs wires: each
// refused case is one member changed, so it fails for that reason alone.
func transportCases(t *testing.T, recipients, pushToken string) []transportCase {
	t.Helper()
	edit := func(wire, old, replacement string) string {
		if !strings.Contains(wire, old) {
			t.Fatalf("%q not in %s", old, wire)
		}
		return strings.Replace(wire, old, replacement, 1)
	}
	var recipient struct {
		Recipients []recipientWire `json:"recipients"`
	}
	var push pushTokenWire
	if json.Unmarshal([]byte(recipients), &recipient) != nil || json.Unmarshal([]byte(pushToken), &push) != nil {
		t.Fatal("vector wires don't parse")
	}
	route := recipient.Recipients[0]
	apnsRecipient := `"environment":"` + route.Environment + `","token":"` + route.Token + `","topic":"` + route.Topic + `","transport":"apns"`
	apnsPush := `"environment":"` + push.Environment + `","kind":"` + PushTokenKind + `","token":"` + push.Token + `","topic":"` + push.Topic + `","transport":"apns"`
	legacyPush := `"apnsToken":"` + push.Token + `","environment":"` + push.Environment + `","kind":"` + PushTokenKind + `","topic":"` + push.Topic
	return []transportCase{
		{"recipient-transport-apns", "An APNs route names its transport, token, topic and environment.", "recipients", recipients, "accepted"},
		{"recipient-unknown-transport-refused", "A transport the wire doesn't know is refused: the recipient list is a request Central decodes, so it stays closed.", "recipients", edit(recipients, `"transport":"apns"`, `"transport":"webpush"`), "refused"},
		{"recipient-reserved-transport-refused", "A reserved transport (fcm) is refused until a release defines its route and Central serves it.", "recipients", edit(recipients, apnsRecipient, `"token":"`+route.Token+`","transport":"fcm"`), "refused"},
		{"recipient-apns-without-topic-refused", "An APNs route without its topic is refused.", "recipients", edit(recipients, `,"topic":"`+route.Topic+`"`, ""), "refused"},
		{"recipient-apns-token-member-refused", "The pre-transport member apnsToken is gone (clean break, design §4.6).", "recipients", edit(recipients, apnsRecipient, `"apnsToken":"`+route.Token+`","environment":"`+route.Environment+`","topic":"`+route.Topic+`"`), "refused"},
		{"push-token-transport-apns", "A device's APNs route names its transport, token, topic and environment.", "pushToken", pushToken, "accepted"},
		{"push-token-unknown-transport-refused", "A transport the wire doesn't know is refused: the push token is a request the Node decodes.", "pushToken", edit(pushToken, `"transport":"apns"`, `"transport":"webpush"`), "refused"},
		{"push-token-reserved-transport-refused", "A reserved transport (wns) is refused until a release defines its route and the Node serves it.", "pushToken", edit(pushToken, apnsPush, `"kind":"`+PushTokenKind+`","token":"`+push.Token+`","transport":"wns"`), "refused"},
		{"push-token-apns-without-environment-refused", "An APNs route without its environment is refused.", "pushToken", edit(pushToken, `"environment":"`+push.Environment+`",`, ""), "refused"},
		{"push-token-apns-token-member-refused", "The pre-transport member apnsToken is gone (clean break, design §4.6).", "pushToken", edit(pushToken, apnsPush, legacyPush), "refused"},
	}
}

type centralLinkVectors struct {
	Description string `json:"description"`
	AppleNonce  string `json:"appleNonce"`
	CentralKey  struct {
		PublicKey   string `json:"publicKey"`
		ServerKeyID string `json:"serverKeyID"`
	} `json:"centralKey"`
	ChallengeResult     string `json:"challengeResult"`
	Credential          string `json:"credential"`
	DeletionOrderResult string `json:"deletionOrderResult"`
	Entitlements        string `json:"entitlements"`
	LinkDeleteRequest   string `json:"linkDeleteRequest"`
	LinkInstall         string `json:"linkInstall"`
	LinkRequest         string `json:"linkRequest"`
	LinkResult          string `json:"linkResult"`
	LinkState           string `json:"linkState"`
	NodeAgreementScalar string `json:"nodeAgreementScalar"`
	Origin              string `json:"origin"`
	PushToken           string `json:"pushToken"`
	PushTokenResult     string `json:"pushTokenResult"`
	StatusCentralLink   string `json:"statusCentralLink"`
	// Transports and TransportCases pin the push transport field: Go reads
	// every case, Swift (PlainpostAccountProtocolTests/CentralLinkTransportVectorTests)
	// the pushToken ones, since only the Node and Central decode recipients.
	Transports struct {
		Served   []string `json:"served"`
		Reserved []string `json:"reserved"`
	} `json:"transports"`
	TransportCases []transportCase `json:"transportCases"`
}

func writeCentralLinkVectors(t *testing.T) {
	t.Helper()
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	node := newTestNode(t)
	accountID := testAccount(t)
	key := testCentralKey(t, now)
	challenge, challengeDocument := signedChallenge(t, node, accountID, now)
	origin := vectorsOrigin
	challengeResult, _ := ChallengeResult{Challenge: challengeDocument}.Encode()
	request, _ := LinkRequest{AppleIdentityToken: "eyJhbGciOiJSUzI1NiJ9.eyJub25jZSI6IngifQ.c2ln", Challenge: challengeDocument}.Encode()
	linkID := [16]byte(mustDevice("4c1e0000-0000-4000-8000-00000000000a"))
	nonce := challenge.Nonce
	linkPayload, _ := LinkDocument{AccountID: accountID, ChallengeNonce: &nonce, LinkID: linkID, NodeID: node.id, NodeSigningKeyDigest: NodeSigningKeyDigest(node.signingPublic())}.Encode()
	linkDocument, err := SignCentralDocument(key, LinkDocumentKind, linkPayload, now)
	if err != nil {
		t.Fatal(err)
	}
	var credential [32]byte
	_, _ = rand.Read(credential[:])
	sealed, err := SealCredential(rand.Reader, credential, node.agreement.PublicKey().Bytes(), SealBinding{AccountID: accountID, ExpiresAt: now.Add(CredentialLifetime), LinkID: linkID, NodeID: node.id})
	if err != nil {
		t.Fatal(err)
	}
	result, _ := LinkResult{Link: linkDocument, SealedCredential: sealed}.Encode()
	install, _ := LinkInstall{CentralKey: PinnedKey{PublicKey: key.PublicKey, ServerKeyID: key.ID}, Link: linkDocument, Origin: origin, SealedCredential: sealed}.Encode()
	entitlementsPayload, _ := Entitlements{ExpiresAt: now.AddDate(1, 0, 0), Features: []string{FeaturePush}, LinkID: linkID, NodeID: node.id}.Encode()
	entitlements, _ := SignCentralDocument(key, EntitlementsKind, entitlementsPayload, now)
	entitlementsWire, _ := entitlements.Encode()
	agreement, _ := ecdh.P256().GenerateKey(rand.Reader)
	epoch, _ := identity.NewTrustEpoch(8)
	pushToken, _ := PushToken{AgreementPublicKey: agreement.PublicKey().Bytes(), Transport: TransportAPNs, Token: bytes.Repeat([]byte{0xab}, 32), Environment: "production", Topic: "com.marynavdovenko.Plainpost", TrustHead: trust.TrustCheckpoint{Epoch: epoch, Revision: 14, CommitDigest: sha256.Sum256([]byte("head"))}}.Encode()
	pushTokenResult, _ := EncodePushTokenResult(PushTokenRegistered)
	recipients, err := EncodeRecipients([]Recipient{{DeviceID: mustDevice("10000000-0000-4000-8000-000000000001"), Transport: TransportAPNs, Token: bytes.Repeat([]byte{0xcd}, 32), Topic: "com.marynavdovenko.Plainpost", Environment: "production"}})
	if err != nil || pushToken == nil {
		t.Fatalf("transport wires: %v", err)
	}
	expires := now.AddDate(1, 0, 0)
	linkState, _ := EncodeLinkState(LinkState{ExpiresAt: &expires, Features: []string{FeaturePush}, State: StateOn})
	statusObject, _ := StatusObject(LinkState{ExpiresAt: &expires, Features: []string{FeaturePush}, State: StateOn})
	orderPayload, _ := DeletionOrder{IssuedAt: now, LinkID: linkID, NodeID: node.id}.Encode()
	order, _ := SignNodeDocument(DeletionOrderKind, orderPayload, node.sign)
	orderResult, _ := DeletionOrderResult{Order: order, Origin: origin}.Encode()
	deleteRequest, _ := EncodeLinkDeleteRequest(order)
	appleNonce := AppleNonce(challengeDocument.Payload)
	vectors := centralLinkVectors{
		Description:         "Central link (design §5, Batch 7; push transport, team-foundations design §4.3). Written by Go linkwire TestCentralLinkVectors with PLAINPOST_WRITE_CENTRAL_LINK_VECTORS=1; checked by Swift CentralLinkVectorTests (macOS) and CentralLinkTransportVectorTests (macOS and iOS, the pushToken transport cases).",
		AppleNonce:          base64.RawURLEncoding.EncodeToString(appleNonce[:]),
		ChallengeResult:     string(challengeResult),
		Credential:          base64.RawURLEncoding.EncodeToString(credential[:]),
		DeletionOrderResult: string(orderResult),
		Entitlements:        string(entitlementsWire),
		LinkDeleteRequest:   string(deleteRequest),
		LinkInstall:         string(install),
		LinkRequest:         string(request),
		LinkResult:          string(result),
		LinkState:           string(linkState),
		NodeAgreementScalar: base64.RawURLEncoding.EncodeToString(node.agreement.Bytes()),
		Origin:              origin,
		PushToken:           string(pushToken),
		PushTokenResult:     string(pushTokenResult),
		StatusCentralLink:   string(statusObject),
	}
	for _, transport := range Transports() {
		if transport.Served() {
			vectors.Transports.Served = append(vectors.Transports.Served, string(transport))
		} else {
			vectors.Transports.Reserved = append(vectors.Transports.Reserved, string(transport))
		}
	}
	vectors.TransportCases = transportCases(t, string(recipients), string(pushToken))
	vectors.CentralKey.PublicKey = base64.RawURLEncoding.EncodeToString(key.PublicKey)
	vectors.CentralKey.ServerKeyID = key.ID
	document, err := json.MarshalIndent(vectors, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(vectorsPath, append(document, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}
