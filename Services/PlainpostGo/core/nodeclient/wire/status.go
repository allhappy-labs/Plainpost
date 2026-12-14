package wire

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// StatusRequest is node-sync.status-request.v1 (NodeSyncCodec.encodeStatusRequest), the body of a
// status read where one is posted.
func StatusRequest() []byte { return []byte(`{"kind":"node-sync.status-request.v1"}`) }

// StatusResult is node-sync.status-result.v1 as the device reads it (NodeSyncStatusResult). A legacy
// status has only kind, revision and state: the rich members read "unknown" (assignments empty).
type StatusResult struct {
	Revision         string
	State            string // ready, degraded or unavailable today; a newer state reads as not ready
	Version          string
	Reachability     string
	SyncLag          string
	Storage          string
	ProviderIdentity string // "" when absent
	Assignments      []DiscoveredMailbox
	Backup           string
	Endpoint         string
	UpdateStatus     string
	// TrustHead is the Node account's trust head; nil from a Node with no account yet.
	TrustHead *TrustHead
	// CentralLink is the Central link member as sent, unread (display only, not read by the core yet).
	CentralLink json.RawMessage
	// Hosted is a hosted Node's state (hosted.v1); nil from a self-hosted Node or one whose member
	// doesn't read. Display only.
	Hosted *HostedState
}

// Ready reports the state the client treats as ready.
func (s StatusResult) Ready() bool { return s.State == "ready" }

// DiscoveredMailbox is node-sync's discoveredMailbox (NodeSyncDiscoveredMailbox).
type DiscoveredMailbox struct {
	DisplayName      string
	LogicalMailboxID *identity.LogicalMailboxID
	MailboxHandle    string
	Role             string
	// AuthorityEpoch is set on active assignments (a canonical positive decimal), nil on discovery.
	AuthorityEpoch *uint64
}

// TrustHead is a status result's {commitDigest, epoch, revision}.
type TrustHead struct {
	CommitDigest string
	Epoch        string
	Revision     string
}

// HostedState is status's hosted member (NodeSyncHostedState): active, paused, suspended or unknown,
// and the scheduled pause and erase. A state or reason this app doesn't know is kept as its string.
type HostedState struct {
	State    string
	PausesAt *time.Time
	ErasesAt *time.Time
	// EraseScheduledAt and EraseScheduleReason (start_over) come both or neither.
	EraseScheduledAt    *time.Time
	EraseScheduleReason string
}

// Unknown: the Node answered but couldn't read its tenant's record.
func (h HostedState) Unknown() bool { return h.State == "unknown" }

type statusDiscoveredMailboxWire struct {
	AuthorityEpoch   *string `json:"authorityEpoch,omitempty"`
	DisplayName      string  `json:"displayName"`
	LogicalMailboxID *string `json:"logicalMailboxID,omitempty"`
	MailboxHandle    string  `json:"mailboxHandle"`
	Role             string  `json:"role"`
}

type trustHeadWire struct {
	CommitDigest string `json:"commitDigest"`
	Epoch        string `json:"epoch"`
	Revision     string `json:"revision"`
}

type statusResultWire struct {
	Kind             string                         `json:"kind"`
	Revision         *string                        `json:"revision"`
	State            *string                        `json:"state"`
	Version          *string                        `json:"version,omitempty"`
	Reachability     *string                        `json:"reachability,omitempty"`
	SyncLag          *string                        `json:"syncLag,omitempty"`
	Storage          *string                        `json:"storage,omitempty"`
	ProviderIdentity *string                        `json:"providerIdentity,omitempty"`
	Assignments      *[]statusDiscoveredMailboxWire `json:"assignments,omitempty"`
	Backup           *string                        `json:"backup,omitempty"`
	Endpoint         *string                        `json:"endpoint,omitempty"`
	UpdateStatus     *string                        `json:"updateStatus,omitempty"`
	TrustHead        *trustHeadWire                 `json:"trustHead,omitempty"`
}

// statusKnown is StatusResultWire.knownNames: every member name its wire types use, at any depth.
var statusKnown = names("kind", "revision", "state", "version", "reachability", "syncLag", "storage", "providerIdentity",
	"assignments", "backup", "endpoint", "updateStatus", "displayName", "logicalMailboxID", "mailboxHandle", "role",
	"authorityEpoch", "trustHead", "commitDigest", "epoch")

// statusRichKeys: the legacy shape has none of them and the rich shape all of them.
var statusRichKeys = []string{"assignments", "backup", "endpoint", "reachability", "storage", "syncLag", "updateStatus", "version"}

// DecodeStatusResult is NodeSyncCodec.decodeStatusResult.
func DecodeStatusResult(data []byte) (StatusResult, error) {
	var wire statusResultWire
	if err := readRelaxed(data, statusKnown, &wire); err != nil {
		return StatusResult{}, err
	}
	if wire.Kind != "node-sync.status-result.v1" || wire.Revision == nil || wire.State == nil {
		return StatusResult{}, ErrInvalid
	}
	object, _ := members(data, maxCanonicalFamilyBytes)
	present := 0
	for _, key := range statusRichKeys {
		if _, ok := object[key]; ok {
			present++
		}
	}
	_, hasProvider := object["providerIdentity"]
	if (present == 0 && hasProvider) || (present != 0 && present != len(statusRichKeys)) {
		return StatusResult{}, ErrInvalid
	}
	orUnknown := func(value *string) string {
		if value == nil {
			return "unknown"
		}
		return *value
	}
	result := StatusResult{Revision: *wire.Revision, State: *wire.State, Version: orUnknown(wire.Version), Reachability: orUnknown(wire.Reachability),
		SyncLag: orUnknown(wire.SyncLag), Storage: orUnknown(wire.Storage), Backup: orUnknown(wire.Backup), Endpoint: orUnknown(wire.Endpoint),
		UpdateStatus: orUnknown(wire.UpdateStatus)}
	if wire.ProviderIdentity != nil {
		if !validIdentifier(*wire.ProviderIdentity, maxIdentifierBytes) {
			return StatusResult{}, ErrInvalid
		}
		result.ProviderIdentity = *wire.ProviderIdentity
	}
	if !validDecimal(result.Revision, true) || !validIdentifier(result.State, maxIdentifierBytes) ||
		!validIdentifier(result.Version, maxIdentifierBytes) || !validIdentifier(result.Reachability, maxIdentifierBytes) ||
		!validIdentifier(result.SyncLag, maxIdentifierBytes) || !validIdentifier(result.Storage, maxIdentifierBytes) ||
		!validIdentifier(result.Backup, maxIdentifierBytes) || !validIdentifier(result.Endpoint, nodesyncv1.SyncStatusResultOption1EndpointMaxUTF8Bytes) ||
		!validIdentifier(result.UpdateStatus, maxIdentifierBytes) {
		return StatusResult{}, ErrInvalid
	}
	if wire.Assignments != nil {
		if len(*wire.Assignments) > maxPageSize {
			return StatusResult{}, ErrInvalid
		}
		for _, item := range *wire.Assignments {
			mailbox, err := decodeDiscoveredMailbox(item)
			if err != nil {
				return StatusResult{}, err
			}
			result.Assignments = append(result.Assignments, mailbox)
		}
	}
	if head := wire.TrustHead; head != nil {
		if !validCommitDigest(head.CommitDigest) || !validDecimal(head.Epoch, false) || !validDecimal(head.Revision, false) {
			return StatusResult{}, ErrInvalid
		}
		result.TrustHead = &TrustHead{CommitDigest: head.CommitDigest, Epoch: head.Epoch, Revision: head.Revision}
	}
	// Display only: a member this app can't read is left out, never a failed status.
	if raw, ok := object["centralLink"]; ok {
		result.CentralLink = append(json.RawMessage(nil), raw...)
	}
	if raw, ok := object["hosted"]; ok {
		if hosted, err := decodeHosted(raw); err == nil {
			result.Hosted = &hosted
		}
	}
	return result, nil
}

func decodeDiscoveredMailbox(item statusDiscoveredMailboxWire) (DiscoveredMailbox, error) {
	if !validText(item.DisplayName, nodesyncv1.SyncDiscoveredMailboxDisplayNameMaxUTF8Bytes) || !validIdentifier(item.MailboxHandle, maxIdentifierBytes) ||
		!slices.Contains(nodesyncv1.SyncDiscoveredMailboxRoleValues(), item.Role) {
		return DiscoveredMailbox{}, ErrInvalid
	}
	mailbox := DiscoveredMailbox{DisplayName: item.DisplayName, MailboxHandle: item.MailboxHandle, Role: item.Role}
	if item.LogicalMailboxID != nil {
		logical, err := identity.ParseLogicalMailboxID(*item.LogicalMailboxID)
		if err != nil {
			return DiscoveredMailbox{}, ErrInvalid
		}
		mailbox.LogicalMailboxID = &logical
	}
	if item.AuthorityEpoch != nil {
		if !validDecimal(*item.AuthorityEpoch, false) {
			return DiscoveredMailbox{}, ErrInvalid
		}
		var epoch uint64
		for _, r := range *item.AuthorityEpoch {
			epoch = epoch*10 + uint64(r-'0')
		}
		mailbox.AuthorityEpoch = &epoch
	}
	return mailbox, nil
}

// validCommitDigest: 43 base64url characters (a SHA-256, unpadded).
func validCommitDigest(value string) bool {
	if len(value) != 43 {
		return false
	}
	for _, r := range value {
		if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// decodeHosted is NodeSyncHostedState.decodeStatusMember: an object of at most 1024 bytes with a state;
// a schedule with one of its two members, or one that doesn't read, is read as no schedule.
func decodeHosted(raw json.RawMessage) (HostedState, error) {
	object, err := members(raw, 1024)
	if err != nil {
		return HostedState{}, err
	}
	stringOf := func(name string) (string, bool) {
		value, ok := object[name]
		if !ok {
			return "", false
		}
		var text string
		if json.Unmarshal(value, &text) != nil {
			return "", false
		}
		return text, true
	}
	timeOf := func(name string) (*time.Time, bool, error) {
		if _, ok := object[name]; !ok {
			return nil, false, nil
		}
		text, ok := stringOf(name)
		if !ok {
			return nil, true, ErrInvalid
		}
		parsed, err := parseTimestamp(text)
		if err != nil {
			return nil, true, err
		}
		return &parsed, true, nil
	}
	state, ok := stringOf("state")
	if !ok || !validIdentifier(state, 64) {
		return HostedState{}, ErrInvalid
	}
	hosted := HostedState{State: state}
	if hosted.PausesAt, _, err = timeOf("pausesAt"); err != nil {
		return HostedState{}, err
	}
	if hosted.ErasesAt, _, err = timeOf("erasesAt"); err != nil {
		return HostedState{}, err
	}
	scheduledAt, _, scheduleErr := timeOf("eraseScheduledAt")
	reason, hasReason := stringOf("eraseScheduleReason")
	if scheduleErr == nil && scheduledAt != nil && hasReason && validIdentifier(reason, 64) {
		hosted.EraseScheduledAt, hosted.EraseScheduleReason = scheduledAt, reason
	}
	return hosted, nil
}

// parseTimestamp is AccountWireCodec.parseTimestamp: exactly YYYY-MM-DDTHH:MM:SSZ, a real instant.
func parseTimestamp(text string) (time.Time, error) {
	if len(text) != 20 {
		return time.Time{}, ErrInvalid
	}
	parsed, err := time.Parse("2006-01-02T15:04:05Z", text)
	if err != nil || parsed.UTC().Format("2006-01-02T15:04:05Z") != text {
		return time.Time{}, ErrInvalid
	}
	return parsed.UTC(), nil
}
