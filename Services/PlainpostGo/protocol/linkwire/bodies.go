package linkwire

import (
	"encoding/json"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
	"github.com/allhappy-labs/plainpost/services/protocol/trust"
)

// ---- Central routes ----

// LinkRequest is POST /v1/links (no session): a member device's Sign in with
// Apple token, whose nonce is AppleNonce(challenge payload), and the Node's
// challenge.
type LinkRequest struct {
	AppleIdentityToken string
	Challenge          NodeDocument
}

type linkRequestWire struct {
	AppleIdentityToken string          `json:"appleIdentityToken"`
	Challenge          json.RawMessage `json:"challenge"`
	Kind               string          `json:"kind"`
}

func (value LinkRequest) Encode() ([]byte, error) {
	if value.AppleIdentityToken == "" || len(value.AppleIdentityToken) > MaxAppleIdentityTokenLen || value.Challenge.Kind != ChallengeKind {
		return nil, ErrInvalid
	}
	challenge, err := value.Challenge.Encode()
	if err != nil {
		return nil, err
	}
	return marshal(linkRequestWire{AppleIdentityToken: value.AppleIdentityToken, Challenge: challenge, Kind: LinkRequestKind})
}

func DecodeLinkRequest(wire []byte) (LinkRequest, error) {
	var value linkRequestWire
	if err := strict(wire, &value); err != nil || value.Kind != LinkRequestKind || value.AppleIdentityToken == "" || len(value.AppleIdentityToken) > MaxAppleIdentityTokenLen {
		return LinkRequest{}, ErrInvalid
	}
	challenge, err := DecodeNodeDocument(value.Challenge, ChallengeKind)
	if err != nil {
		return LinkRequest{}, err
	}
	result := LinkRequest{AppleIdentityToken: value.AppleIdentityToken, Challenge: challenge}
	if err := canonical(wire, result.Encode); err != nil {
		return LinkRequest{}, err
	}
	return result, nil
}

// EncodeCredentialRequest is POST /v1/links/self/credential's body.
func EncodeCredentialRequest() ([]byte, error) {
	return marshal(struct {
		Kind string `json:"kind"`
	}{CredentialRequestKind})
}

func DecodeCredentialRequest(wire []byte) error {
	return decodeKindOnly(wire, CredentialRequestKind)
}

func decodeKindOnly(wire []byte, kind string) error {
	var value struct {
		Kind string `json:"kind"`
	}
	if err := strict(wire, &value); err != nil || value.Kind != kind {
		return ErrInvalid
	}
	return canonical(wire, func() ([]byte, error) {
		return marshal(struct {
			Kind string `json:"kind"`
		}{kind})
	})
}

// LinkResult answers POST /v1/links.
type LinkResult struct {
	Link             CentralDocument
	SealedCredential SealedCredential
}

type linkResultWire struct {
	Kind             string               `json:"kind"`
	Link             json.RawMessage      `json:"link"`
	SealedCredential sealedCredentialWire `json:"sealedCredential"`
}

func (value LinkResult) Encode() ([]byte, error) {
	if value.Link.Kind != LinkDocumentKind {
		return nil, ErrInvalid
	}
	link, err := value.Link.Encode()
	if err != nil {
		return nil, err
	}
	sealed, err := value.SealedCredential.wire()
	if err != nil {
		return nil, err
	}
	return marshal(linkResultWire{Kind: LinkResultKind, Link: link, SealedCredential: sealed})
}

func DecodeLinkResult(wire []byte) (LinkResult, error) {
	var value linkResultWire
	if err := strict(wire, &value); err != nil || value.Kind != LinkResultKind {
		return LinkResult{}, ErrInvalid
	}
	link, err := DecodeCentralDocument(value.Link, LinkDocumentKind)
	if err != nil {
		return LinkResult{}, err
	}
	sealed, err := value.SealedCredential.value()
	if err != nil {
		return LinkResult{}, err
	}
	result := LinkResult{Link: link, SealedCredential: sealed}
	if err := canonical(wire, result.Encode); err != nil {
		return LinkResult{}, err
	}
	return result, nil
}

// EncodeCredentialResult answers POST /v1/links/self/credential.
func EncodeCredentialResult(sealed SealedCredential) ([]byte, error) {
	wire, err := sealed.wire()
	if err != nil {
		return nil, err
	}
	return marshal(struct {
		Kind             string               `json:"kind"`
		SealedCredential sealedCredentialWire `json:"sealedCredential"`
	}{CredentialResultKind, wire})
}

func DecodeCredentialResult(document []byte) (SealedCredential, error) {
	var value struct {
		Kind             string               `json:"kind"`
		SealedCredential sealedCredentialWire `json:"sealedCredential"`
	}
	if err := strict(document, &value); err != nil || value.Kind != CredentialResultKind {
		return SealedCredential{}, ErrInvalid
	}
	sealed, err := value.SealedCredential.value()
	if err != nil {
		return SealedCredential{}, err
	}
	if err := canonical(document, func() ([]byte, error) { return EncodeCredentialResult(sealed) }); err != nil {
		return SealedCredential{}, err
	}
	return sealed, nil
}

// Recipient is one entry of PUT /v1/links/self/recipients, the Node's whole
// current recipient list: either a push route the Node holds (Transport,
// Token, and for APNs Topic and Environment) or, for a link Central mapped
// from an existing installation, the routing handle the device registered at
// Central itself (RoutingHandle). Recipients the list leaves out are dropped
// at Central.
type Recipient struct {
	DeviceID      identity.DeviceID
	Environment   string
	RoutingHandle *[32]byte
	Token         []byte
	Topic         string
	Transport     Transport
}

type recipientWire struct {
	DeviceID      string `json:"deviceID"`
	Environment   string `json:"environment,omitempty"`
	RoutingHandle string `json:"routingHandle,omitempty"`
	Token         string `json:"token,omitempty"`
	Topic         string `json:"topic,omitempty"`
	Transport     string `json:"transport,omitempty"`
}

func validTopic(topic string) bool {
	if topic == "" || len(topic) > MaxTopicBytes {
		return false
	}
	for _, character := range topic {
		if !(character >= 'a' && character <= 'z' || character >= 'A' && character <= 'Z' || character >= '0' && character <= '9' || character == '.' || character == '-' || character == '_') {
			return false
		}
	}
	return true
}

func validEnvironment(environment string) bool {
	return environment == "production" || environment == "sandbox"
}

func (value Recipient) valid() bool {
	if value.DeviceID.IsZero() {
		return false
	}
	if value.RoutingHandle != nil {
		return *value.RoutingHandle != [32]byte{} && value.Transport == "" && len(value.Token) == 0 && value.Topic == "" && value.Environment == ""
	}
	return validRoute(value.Transport, value.Token, value.Topic, value.Environment)
}

func (value Recipient) wire() recipientWire {
	wire := recipientWire{DeviceID: value.DeviceID.String()}
	if value.RoutingHandle != nil {
		wire.RoutingHandle = b64(value.RoutingHandle[:])
	} else {
		wire.Transport, wire.Token, wire.Topic, wire.Environment = string(value.Transport), b64(value.Token), value.Topic, value.Environment
	}
	return wire
}

func validRecipientOrder(devices []identity.DeviceID) bool {
	for index := 1; index < len(devices); index++ {
		if devices[index].String() <= devices[index-1].String() {
			return false
		}
	}
	return true
}

// RecipientList is the PUT /v1/links/self/recipients body. OrdersNotBefore,
// when set, is the time of the Node's last trust change that removed a
// device: Central refuses a deletion order issued before it, so a device the
// Node removed can't use an order it got while it was a member.
type RecipientList struct {
	OrdersNotBefore *time.Time
	Recipients      []Recipient
}

type recipientListWire struct {
	Kind            string          `json:"kind"`
	OrdersNotBefore string          `json:"ordersNotBefore,omitempty"`
	Recipients      []recipientWire `json:"recipients"`
}

// EncodeRecipients is the PUT body without OrdersNotBefore.
func EncodeRecipients(recipients []Recipient) ([]byte, error) {
	return EncodeRecipientList(RecipientList{Recipients: recipients})
}

// EncodeRecipientList is the PUT body; recipients are ordered by device ID,
// one each.
func EncodeRecipientList(list RecipientList) ([]byte, error) {
	if len(list.Recipients) > MaxRecipients {
		return nil, ErrInvalid
	}
	wires := make([]recipientWire, 0, len(list.Recipients))
	devices := make([]identity.DeviceID, 0, len(list.Recipients))
	for _, recipient := range list.Recipients {
		if !recipient.valid() {
			return nil, ErrInvalid
		}
		wires = append(wires, recipient.wire())
		devices = append(devices, recipient.DeviceID)
	}
	if !validRecipientOrder(devices) {
		return nil, ErrInvalid
	}
	wire := recipientListWire{Kind: RecipientsKind, Recipients: wires}
	if list.OrdersNotBefore != nil {
		if list.OrdersNotBefore.IsZero() {
			return nil, ErrInvalid
		}
		wire.OrdersNotBefore = formatTime(*list.OrdersNotBefore)
	}
	return marshal(wire)
}

// DecodeRecipients returns the recipients of a PUT body.
func DecodeRecipients(document []byte) ([]Recipient, error) {
	list, err := DecodeRecipientList(document)
	return list.Recipients, err
}

func DecodeRecipientList(document []byte) (RecipientList, error) {
	var value recipientListWire
	if err := strict(document, &value); err != nil || value.Kind != RecipientsKind || value.Recipients == nil || len(value.Recipients) > MaxRecipients {
		return RecipientList{}, ErrInvalid
	}
	result := RecipientList{Recipients: make([]Recipient, 0, len(value.Recipients))}
	if value.OrdersNotBefore != "" {
		parsed, err := parseTime(value.OrdersNotBefore)
		if err != nil {
			return RecipientList{}, err
		}
		result.OrdersNotBefore = &parsed
	}
	for _, wire := range value.Recipients {
		device, err := identity.ParseDeviceID(wire.DeviceID)
		if err != nil {
			return RecipientList{}, ErrInvalid
		}
		recipient := Recipient{DeviceID: device, Topic: wire.Topic, Environment: wire.Environment, Transport: Transport(wire.Transport)}
		if wire.RoutingHandle != "" {
			handle, err := unb64(wire.RoutingHandle, 32)
			if err != nil {
				return RecipientList{}, err
			}
			recipient.RoutingHandle = new([32]byte)
			copy(recipient.RoutingHandle[:], handle)
		}
		if wire.Token != "" {
			token, err := unb64(wire.Token, -1)
			if err != nil {
				return RecipientList{}, err
			}
			recipient.Token = token
		}
		if !recipient.valid() {
			return RecipientList{}, ErrInvalid
		}
		result.Recipients = append(result.Recipients, recipient)
	}
	if err := canonical(document, func() ([]byte, error) { return EncodeRecipientList(result) }); err != nil {
		return RecipientList{}, err
	}
	return result, nil
}

// RecipientRoute is one entry of the recipients result: the routing handle
// Central relays the device's pushes to.
type RecipientRoute struct {
	DeviceID      identity.DeviceID
	RoutingHandle [32]byte
}

func EncodeRecipientsResult(routes []RecipientRoute) ([]byte, error) {
	type routeWire struct {
		DeviceID      string `json:"deviceID"`
		RoutingHandle string `json:"routingHandle"`
	}
	wires := make([]routeWire, 0, len(routes))
	devices := make([]identity.DeviceID, 0, len(routes))
	for _, route := range routes {
		if route.DeviceID.IsZero() || route.RoutingHandle == [32]byte{} {
			return nil, ErrInvalid
		}
		wires = append(wires, routeWire{DeviceID: route.DeviceID.String(), RoutingHandle: b64(route.RoutingHandle[:])})
		devices = append(devices, route.DeviceID)
	}
	if len(routes) > MaxRecipients || !validRecipientOrder(devices) {
		return nil, ErrInvalid
	}
	return marshal(struct {
		Kind       string      `json:"kind"`
		Recipients []routeWire `json:"recipients"`
	}{RecipientsResultKind, wires})
}

func DecodeRecipientsResult(document []byte) ([]RecipientRoute, error) {
	var value struct {
		Kind       string `json:"kind"`
		Recipients []struct {
			DeviceID      string `json:"deviceID"`
			RoutingHandle string `json:"routingHandle"`
		} `json:"recipients"`
	}
	if err := strict(document, &value); err != nil || value.Kind != RecipientsResultKind || value.Recipients == nil {
		return nil, ErrInvalid
	}
	result := make([]RecipientRoute, 0, len(value.Recipients))
	for _, wire := range value.Recipients {
		device, err := identity.ParseDeviceID(wire.DeviceID)
		if err != nil {
			return nil, ErrInvalid
		}
		handle, err := unb64(wire.RoutingHandle, 32)
		if err != nil {
			return nil, err
		}
		route := RecipientRoute{DeviceID: device}
		copy(route.RoutingHandle[:], handle)
		result = append(result, route)
	}
	if err := canonical(document, func() ([]byte, error) { return EncodeRecipientsResult(result) }); err != nil {
		return nil, err
	}
	return result, nil
}

// LinkDeleteRequest is POST /v1/links/delete (no session): a device carries
// the Node's signed deletion order after an erase the Node couldn't report.
func EncodeLinkDeleteRequest(order NodeDocument) ([]byte, error) {
	if order.Kind != DeletionOrderKind {
		return nil, ErrInvalid
	}
	encoded, err := order.Encode()
	if err != nil {
		return nil, err
	}
	return marshal(struct {
		Kind  string          `json:"kind"`
		Order json.RawMessage `json:"order"`
	}{LinkDeleteRequestKind, encoded})
}

func DecodeLinkDeleteRequest(document []byte) (NodeDocument, error) {
	var value struct {
		Kind  string          `json:"kind"`
		Order json.RawMessage `json:"order"`
	}
	if err := strict(document, &value); err != nil || value.Kind != LinkDeleteRequestKind {
		return NodeDocument{}, ErrInvalid
	}
	order, err := DecodeNodeDocument(value.Order, DeletionOrderKind)
	if err != nil {
		return NodeDocument{}, err
	}
	if err := canonical(document, func() ([]byte, error) { return EncodeLinkDeleteRequest(order) }); err != nil {
		return NodeDocument{}, err
	}
	return order, nil
}

// Problem is every Central link route failure:
// {"code","kind":"central.link-problem.v1"}; the Node routes answer
// {"code","kind":"node.central-link-problem.v1"}.
func EncodeProblem(kind, code string) []byte {
	document, _ := marshal(struct {
		Code string `json:"code"`
		Kind string `json:"kind"`
	}{code, kind})
	return document
}

// Problem codes.
const (
	ProblemInvalid         = "invalid"
	ProblemUnauthorized    = "unauthorized"
	ProblemExpired         = "expired"
	ProblemNotFound        = "not-found"
	ProblemUnavailable     = "unavailable"
	ProblemAppleRefused    = "apple-refused"
	ProblemCentralMismatch = "central-mismatch"
	ProblemPlatform        = "platform"
	ProblemNoLink          = "no-link"
	ProblemReplay          = "replay"
)

// ---- Node routes ----

// ChallengeResult answers POST /v1/central/link-challenge. CentralOrigin is
// set when the Node is configured with a Central: the device must link
// there.
type ChallengeResult struct {
	CentralOrigin string
	Challenge     NodeDocument
}

func (value ChallengeResult) Encode() ([]byte, error) {
	challenge, err := value.Challenge.Encode()
	if err != nil || value.Challenge.Kind != ChallengeKind {
		return nil, ErrInvalid
	}
	return marshal(struct {
		CentralOrigin string          `json:"centralOrigin,omitempty"`
		Challenge     json.RawMessage `json:"challenge"`
		Kind          string          `json:"kind"`
	}{value.CentralOrigin, challenge, ChallengeResultKind})
}

func DecodeChallengeResult(document []byte) (ChallengeResult, error) {
	var value struct {
		CentralOrigin string          `json:"centralOrigin,omitempty"`
		Challenge     json.RawMessage `json:"challenge"`
		Kind          string          `json:"kind"`
	}
	if err := strict(document, &value); err != nil || value.Kind != ChallengeResultKind {
		return ChallengeResult{}, ErrInvalid
	}
	challenge, err := DecodeNodeDocument(value.Challenge, ChallengeKind)
	if err != nil {
		return ChallengeResult{}, err
	}
	result := ChallengeResult{CentralOrigin: value.CentralOrigin, Challenge: challenge}
	if err := canonical(document, result.Encode); err != nil {
		return ChallengeResult{}, err
	}
	return result, nil
}

// LinkInstall is PUT /v1/central/link: the device hands the Node Central's
// answer. CentralKey is Central's document key as the device found it in
// its own root-authenticated manifests; a Node with mounted Central
// manifests ignores it and uses those.
type LinkInstall struct {
	CentralKey       PinnedKey
	Link             CentralDocument
	Origin           string
	SealedCredential SealedCredential
}

type pinnedKeyWire struct {
	PublicKey   string `json:"publicKey"`
	ServerKeyID string `json:"serverKeyID"`
}

type linkInstallWire struct {
	CentralKey       pinnedKeyWire        `json:"centralKey"`
	Kind             string               `json:"kind"`
	Link             json.RawMessage      `json:"link"`
	Origin           string               `json:"origin"`
	SealedCredential sealedCredentialWire `json:"sealedCredential"`
}

func (value LinkInstall) Encode() ([]byte, error) {
	if !ValidOrigin(value.Origin) || !validP256(value.CentralKey.PublicKey) || value.CentralKey.ServerKeyID == "" || len(value.CentralKey.ServerKeyID) > 128 || value.Link.Kind != LinkDocumentKind {
		return nil, ErrInvalid
	}
	link, err := value.Link.Encode()
	if err != nil {
		return nil, err
	}
	sealed, err := value.SealedCredential.wire()
	if err != nil {
		return nil, err
	}
	return marshal(linkInstallWire{CentralKey: pinnedKeyWire{PublicKey: b64(value.CentralKey.PublicKey), ServerKeyID: value.CentralKey.ServerKeyID}, Kind: LinkInstallKind, Link: link, Origin: value.Origin, SealedCredential: sealed})
}

func DecodeLinkInstall(document []byte) (LinkInstall, error) {
	var value linkInstallWire
	if err := strict(document, &value); err != nil || value.Kind != LinkInstallKind {
		return LinkInstall{}, ErrInvalid
	}
	key, err := unb64(value.CentralKey.PublicKey, 65)
	if err != nil {
		return LinkInstall{}, err
	}
	link, err := DecodeCentralDocument(value.Link, LinkDocumentKind)
	if err != nil {
		return LinkInstall{}, err
	}
	sealed, err := value.SealedCredential.value()
	if err != nil {
		return LinkInstall{}, err
	}
	result := LinkInstall{CentralKey: PinnedKey{PublicKey: key, ServerKeyID: value.CentralKey.ServerKeyID}, Link: link, Origin: value.Origin, SealedCredential: sealed}
	if err := canonical(document, result.Encode); err != nil {
		return LinkInstall{}, err
	}
	return result, nil
}

// ValidOrigin is an https origin with no path, query, fragment or user.
func ValidOrigin(origin string) bool {
	if len(origin) < len("https://a") || len(origin) > 2048 || origin[:8] != "https://" {
		return false
	}
	for _, character := range origin[8:] {
		if character == '/' || character == '?' || character == '#' || character == '@' || character <= ' ' || character > '~' {
			return false
		}
	}
	return true
}

// LinkState is the Node's report of its link: the answer to PUT and DELETE
// /v1/central/link, and (without kind) /v1/status's optional "centralLink".
// Features and ExpiresAt are the last entitlements the Node verified; apps
// only display them.
type LinkState struct {
	ExpiresAt *time.Time
	Features  []string
	// Reason says why Features is empty when the Node knows, as no signed list could be
	// either not fetched yet or refused.
	Reason string
	State  string
}

// LinkReasonNotEntitled is Central's relay having refused this link's push.
const LinkReasonNotEntitled = "not-entitled"

type linkStateWire struct {
	ExpiresAt string   `json:"expiresAt,omitempty"`
	Features  []string `json:"features"`
	Kind      string   `json:"kind,omitempty"`
	Reason    string   `json:"reason,omitempty"`
	State     string   `json:"state"`
}

func (value LinkState) wire(kind string) (linkStateWire, error) {
	if value.State != StateOn && value.State != StateOff && value.State != StateTurningOff && value.State != StateStopped {
		return linkStateWire{}, ErrInvalid
	}
	features := value.Features
	if features == nil {
		features = []string{}
	}
	if !validFeatures(features) || (value.Reason != "" && value.Reason != LinkReasonNotEntitled) {
		return linkStateWire{}, ErrInvalid
	}
	wire := linkStateWire{Features: features, Kind: kind, Reason: value.Reason, State: value.State}
	if value.ExpiresAt != nil {
		wire.ExpiresAt = formatTime(*value.ExpiresAt)
	}
	return wire, nil
}

// EncodeLinkState is the route answer (with kind).
func EncodeLinkState(value LinkState) ([]byte, error) {
	wire, err := value.wire(LinkStateKind)
	if err != nil {
		return nil, err
	}
	return marshal(wire)
}

// StatusObject is /v1/status's "centralLink" member (no kind).
func StatusObject(value LinkState) (json.RawMessage, error) {
	wire, err := value.wire("")
	if err != nil {
		return nil, err
	}
	return marshal(wire)
}

func decodeLinkState(document []byte, kind string) (LinkState, error) {
	var wire linkStateWire
	if err := strict(document, &wire); err != nil || wire.Kind != kind || wire.Features == nil {
		return LinkState{}, ErrInvalid
	}
	value := LinkState{Features: wire.Features, Reason: wire.Reason, State: wire.State}
	if wire.ExpiresAt != "" {
		expires, err := parseTime(wire.ExpiresAt)
		if err != nil {
			return LinkState{}, err
		}
		value.ExpiresAt = &expires
	}
	again, err := value.wire(kind)
	if err != nil {
		return LinkState{}, err
	}
	if err := canonical(document, func() ([]byte, error) { return marshal(again) }); err != nil {
		return LinkState{}, err
	}
	return value, nil
}

func DecodeLinkState(document []byte) (LinkState, error) {
	return decodeLinkState(document, LinkStateKind)
}

func DecodeStatusObject(document []byte) (LinkState, error) { return decodeLinkState(document, "") }

// PushToken is PUT /v1/devices/self/push-token, a member device's signed
// request: its push route (Transport, Token, and for APNs Topic and
// Environment), its notification agreement key (envelopes are sealed to it),
// and the trust head it will check envelopes against.
// DELETE /v1/devices/self/push-token (empty body) removes it.
type PushToken struct {
	AgreementPublicKey []byte
	Environment        string
	Token              []byte
	Topic              string
	Transport          Transport
	TrustHead          trust.TrustCheckpoint
}

type pushTokenWire struct {
	AgreementPublicKey string          `json:"agreementPublicKey"`
	Environment        string          `json:"environment,omitempty"`
	Kind               string          `json:"kind"`
	Token              string          `json:"token"`
	Topic              string          `json:"topic,omitempty"`
	Transport          string          `json:"transport"`
	TrustHead          json.RawMessage `json:"trustHead"`
}

func (value PushToken) Encode() ([]byte, error) {
	if !validP256(value.AgreementPublicKey) || !validRoute(value.Transport, value.Token, value.Topic, value.Environment) {
		return nil, ErrInvalid
	}
	head, err := trust.EncodeTrustCheckpointWire(value.TrustHead)
	if err != nil {
		return nil, ErrInvalid
	}
	return marshal(pushTokenWire{AgreementPublicKey: b64(value.AgreementPublicKey), Environment: value.Environment, Kind: PushTokenKind, Token: b64(value.Token), Topic: value.Topic, Transport: string(value.Transport), TrustHead: head})
}

func DecodePushToken(document []byte) (PushToken, error) {
	var wire pushTokenWire
	if err := strict(document, &wire); err != nil || wire.Kind != PushTokenKind {
		return PushToken{}, ErrInvalid
	}
	agreement, err := unb64(wire.AgreementPublicKey, 65)
	if err != nil {
		return PushToken{}, err
	}
	token, err := unb64(wire.Token, -1)
	if err != nil {
		return PushToken{}, err
	}
	head, err := trust.DecodeTrustCheckpointWire(wire.TrustHead)
	if err != nil {
		return PushToken{}, ErrInvalid
	}
	value := PushToken{AgreementPublicKey: agreement, Environment: wire.Environment, Token: token, Topic: wire.Topic, Transport: Transport(wire.Transport), TrustHead: head}
	if err := canonical(document, value.Encode); err != nil {
		return PushToken{}, err
	}
	return value, nil
}

// EncodePushTokenResult answers the PUT: registered once Central holds the
// route, waiting while the Node has no link or Central can't be reached
// (the Node registers it later by itself).
func EncodePushTokenResult(state string) ([]byte, error) {
	if state != PushTokenRegistered && state != PushTokenWaiting {
		return nil, ErrInvalid
	}
	return marshal(struct {
		Kind  string `json:"kind"`
		State string `json:"state"`
	}{PushTokenResultKind, state})
}

func DecodePushTokenResult(document []byte) (string, error) {
	var value struct {
		Kind  string `json:"kind"`
		State string `json:"state"`
	}
	if err := strict(document, &value); err != nil || value.Kind != PushTokenResultKind {
		return "", ErrInvalid
	}
	if err := canonical(document, func() ([]byte, error) { return EncodePushTokenResult(value.State) }); err != nil {
		return "", err
	}
	return value.State, nil
}

// DeletionOrderResult answers POST /v1/central/link/deletion-order: the order
// and the Central origin to carry it to.
type DeletionOrderResult struct {
	Order  NodeDocument
	Origin string
}

func (value DeletionOrderResult) Encode() ([]byte, error) {
	if value.Order.Kind != DeletionOrderKind || !ValidOrigin(value.Origin) {
		return nil, ErrInvalid
	}
	order, err := value.Order.Encode()
	if err != nil {
		return nil, err
	}
	return marshal(struct {
		Kind   string          `json:"kind"`
		Order  json.RawMessage `json:"order"`
		Origin string          `json:"origin"`
	}{DeletionOrderResultKind, order, value.Origin})
}

func DecodeDeletionOrderResult(document []byte) (DeletionOrderResult, error) {
	var value struct {
		Kind   string          `json:"kind"`
		Order  json.RawMessage `json:"order"`
		Origin string          `json:"origin"`
	}
	if err := strict(document, &value); err != nil || value.Kind != DeletionOrderResultKind {
		return DeletionOrderResult{}, ErrInvalid
	}
	order, err := DecodeNodeDocument(value.Order, DeletionOrderKind)
	if err != nil {
		return DeletionOrderResult{}, err
	}
	result := DeletionOrderResult{Order: order, Origin: value.Origin}
	if err := canonical(document, result.Encode); err != nil {
		return DeletionOrderResult{}, err
	}
	return result, nil
}
