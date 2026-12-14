package wire

import (
	"regexp"
	"slices"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// The capability features the Swift client checks (NodeSyncCapabilities and its extensions).
const (
	// FeatureMailDeltasWait: the Node holds POST /v1/mail/deltas while its page is empty, for up to the
	// request's waitMilliseconds (NodeSyncPlatformCodec.swift:21).
	FeatureMailDeltasWait = "mail_deltas_wait.v1"
	// FeatureMailUnreadCounts: GET /v1/mail/unread-counts (NodeSyncMailUnreadCounts.swift:56).
	FeatureMailUnreadCounts = "mail_unread_counts.v1"
	// FeatureSearchSettings and FeatureProviderSearch (NodeSyncPlatformCodec.swift:359, :362).
	FeatureSearchSettings = "search_settings.v1"
	FeatureProviderSearch = "provider_search.v1"
	// The hosted Node's features (NodeSyncHostedCapabilities.swift:6–17).
	FeatureGmailAppPassword   = "gmail_app_password.v1"
	FeatureMicrosoftOAuth     = "microsoft_oauth.v1"
	FeatureHosted             = "hosted.v1"
	FeatureDataExport         = "data_export.v1"
	FeatureEraseAuthorization = "erase_authorization.v1"
	FeatureEraseSchedule      = "erase_schedule.v1"
	// FeatureUserRecordsCAS: a user-record put or delete may carry expectedRevision and scope, and a changes request
	// scope (NodeSyncCapabilities.userRecordsCAS). An older Node refuses those members, so a device sends them only to
	// a Node that lists this.
	FeatureUserRecordsCAS = "user_records_cas.v1"
)

// Capabilities is node-sync.capabilities.v1 (GET /v1/capabilities, NodeSyncCapabilities): at most 64
// features, sorted by bytes and unique, each a name.vN.
type Capabilities struct {
	Features []string
	// Protocol is the version handshake's part (protocol/handshake): the Node's level and the lowest level it
	// serves this client. Nil from a Node that predates the handshake.
	Protocol *CapabilitiesProtocol
}

// CapabilitiesProtocol is `capabilities.protocol`: Minimum is never above Level.
type CapabilitiesProtocol struct {
	Level   uint16 `json:"level"`
	Minimum uint16 `json:"minimum"`
}

// Has reports whether the Node lists feature.
func (c Capabilities) Has(feature string) bool {
	_, found := slices.BinarySearch(c.Features, feature)
	return found
}

var featurePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*\.v[0-9]+$`)

func validFeature(value string) bool {
	return len(value) >= nodesyncv1.PlatformFeatureMinLength && len(value) <= nodesyncv1.PlatformFeatureMaxUTF8Bytes && featurePattern.MatchString(value)
}

type capabilitiesWire struct {
	Features *[]string             `json:"features"`
	Kind     string                `json:"kind"`
	Protocol *CapabilitiesProtocol `json:"protocol,omitempty"`
}

// validProtocol: the levels are within the schema's bounds, and a Node does not ask for a client newer than itself.
func validProtocol(protocol *CapabilitiesProtocol) bool {
	return protocol == nil || protocol.Minimum >= nodesyncv1.PlatformProtocolLevelMinimum &&
		protocol.Level <= nodesyncv1.PlatformProtocolLevelMaximum && protocol.Minimum <= protocol.Level
}

// DecodeCapabilities is NodeSyncPlatformCodec.decodeCapabilities: read forward-compatibly (a newer Node
// may add members).
func DecodeCapabilities(data []byte) (Capabilities, error) {
	var wire capabilitiesWire
	if err := readRelaxed(data, names("features", "kind", "protocol", "level", "minimum"), &wire); err != nil {
		return Capabilities{}, err
	}
	if wire.Kind != "node-sync.capabilities.v1" || wire.Features == nil || !validProtocol(wire.Protocol) {
		return Capabilities{}, ErrInvalid
	}
	features := *wire.Features
	if len(features) > nodesyncv1.PlatformCapabilitiesFeaturesMaxItems {
		return Capabilities{}, ErrInvalid
	}
	for index, feature := range features {
		if !validFeature(feature) || (index > 0 && features[index-1] >= feature) {
			return Capabilities{}, ErrInvalid
		}
	}
	return Capabilities{Features: append([]string{}, features...), Protocol: wire.Protocol}, nil
}

// EncodeCapabilities is NodeSyncPlatformCodec.encodeCapabilities (canonical).
func EncodeCapabilities(c Capabilities) ([]byte, error) {
	features := c.Features
	if features == nil {
		features = []string{}
	}
	if len(features) > nodesyncv1.PlatformCapabilitiesFeaturesMaxItems || !validProtocol(c.Protocol) {
		return nil, ErrInvalid
	}
	for index, feature := range features {
		if !validFeature(feature) || (index > 0 && features[index-1] >= feature) {
			return nil, ErrInvalid
		}
	}
	return canonical(capabilitiesWire{Features: &features, Kind: "node-sync.capabilities.v1", Protocol: c.Protocol})
}
