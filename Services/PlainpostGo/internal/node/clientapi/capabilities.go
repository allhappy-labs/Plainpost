package clientapi

import (
	"context"
	"regexp"
	"sort"

	"github.com/allhappy-labs/plainpost/services/internal/node/sessionauth"
	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

const capabilitiesKind = "node-sync.capabilities.v1"

var featureNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_]*\.v[0-9]+$`)

// NodeCapabilities is the Node's feature list. An app shows a Node-only
// feature only when its capability string is listed (spec D5).
type NodeCapabilities struct {
	Features []string
	// Protocol is the version handshake's part (handshake): the Node's level and the lowest level it serves the
	// client that asked. Nil in an answer read from a Node that predates the handshake.
	Protocol *NodeProtocol
}

// NodeProtocol is `capabilities.protocol`: Minimum is never above Level.
type NodeProtocol struct {
	Level   uint16 `json:"level"`
	Minimum uint16 `json:"minimum"`
}

// CapabilitiesService is optional on HTTPService; a service without it
// answers /v1/capabilities unavailable.
type CapabilitiesService interface {
	Capabilities(context.Context, sessionauth.Principal) (NodeCapabilities, error)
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

// Capabilities reports the assembled feature list. It reads no account
// state: every authenticated client of this Node sees the same list.
func (service *Service) Capabilities(_ context.Context, principal sessionauth.Principal) (NodeCapabilities, error) {
	if err := validatePrincipal(principal); err != nil {
		return NodeCapabilities{}, err
	}
	if service == nil {
		return NodeCapabilities{}, serviceProblem(ProblemUnavailable)
	}
	features := append([]string{}, service.features...)
	sort.Strings(features)
	// The HTTP handler adds Protocol: the minimum depends on the client that asked.
	return NodeCapabilities{Features: features}, nil
}

var _ CapabilitiesService = (*Service)(nil)
