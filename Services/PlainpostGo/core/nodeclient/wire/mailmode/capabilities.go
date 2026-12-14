package mailmode

import (
	"regexp"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// Feature names a Node lists in GET /v1/capabilities. The mail-mode client
// shows a Node-only feature only when its string is listed (spec D5).
const (
	// MailDeltasWaitCapability: POST /v1/mail/deltas honors waitMilliseconds.
	MailDeltasWaitCapability = "mail_deltas_wait.v1"
	// MailDeltasCalendarCapability: POST /v1/mail/deltas honors calendarFlags,
	// marking each upsert whose message has a calendar part (hasCalendarPart).
	MailDeltasCalendarCapability = "mail_deltas_calendar.v1"
	// GmailAppPasswordCapability: the Node serves the Gmail app-password import.
	GmailAppPasswordCapability = "gmail_app_password.v1"
	// MicrosoftOAuthCapability: the Node serves /v1/mail/providers/microsoft/*.
	MicrosoftOAuthCapability = "microsoft_oauth.v1"
	// ProviderSearchCapability: POST /v1/search answers node-sync.search-request.v2.
	ProviderSearchCapability = "provider_search.v1"
	// MailMailboxPagesCapability: POST /v1/mail/mailbox-page pages one provider mailbox, newest received first.
	MailMailboxPagesCapability = "mail_mailbox_pages.v1"
)

const capabilitiesKind = "node-sync.capabilities.v1"

var featureNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*\.v[0-9]+$`)

// NodeCapabilities is the Node's feature list. An app shows a Node-only
// feature only when its capability string is listed (spec D5).
type NodeCapabilities struct {
	Features []string
	// Protocol is the version handshake's part (protocol/handshake): the Node's level and the lowest level it
	// serves the client that asked. Nil from a Node that predates the handshake.
	Protocol *NodeProtocol
}

// NodeProtocol is `capabilities.protocol`: Minimum is never above Level.
type NodeProtocol struct {
	Level   uint16 `json:"level"`
	Minimum uint16 `json:"minimum"`
}

type capabilitiesWire struct {
	Features []string      `json:"features"`
	Kind     string        `json:"kind"`
	Protocol *NodeProtocol `json:"protocol,omitempty"`
}

func (value NodeCapabilities) validate() error {
	if value.Features == nil || len(value.Features) > nodesyncv1.PlatformCapabilitiesFeaturesMaxItems {
		return invalid("capabilities")
	}
	for index, feature := range value.Features {
		if len(feature) > nodesyncv1.PlatformFeatureMaxUTF8Bytes || !featureNamePattern.MatchString(feature) || (index > 0 && value.Features[index-1] >= feature) {
			return invalid("capability feature")
		}
	}
	// A Node cannot ask for a client newer than itself.
	if protocol := value.Protocol; protocol != nil && (protocol.Minimum < nodesyncv1.PlatformProtocolLevelMinimum ||
		protocol.Level > nodesyncv1.PlatformProtocolLevelMaximum || protocol.Minimum > protocol.Level) {
		return invalid("capability protocol")
	}
	return nil
}

func EncodeNodeCapabilitiesV1(value NodeCapabilities) ([]byte, error) {
	if value.Features == nil {
		value.Features = []string{}
	}
	if err := value.validate(); err != nil {
		return nil, err
	}
	return encodePlatformFamily(capabilitiesKind, capabilitiesWire{Features: value.Features, Kind: capabilitiesKind, Protocol: value.Protocol})
}

func DecodeNodeCapabilitiesV1(raw []byte) (NodeCapabilities, error) {
	var w capabilitiesWire
	if err := decodePlatformFamily(raw, capabilitiesKind, &w); err != nil || w.Kind != capabilitiesKind {
		return NodeCapabilities{}, invalid("capabilities")
	}
	value := NodeCapabilities{Features: w.Features, Protocol: w.Protocol}
	return value, value.validate()
}
