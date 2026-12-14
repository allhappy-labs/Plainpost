// Package activity is attribution on the wire (team-foundations design §2.7, #24): the
// actor a signed node-sync operation carries (OperationActor), which principals may
// sign which actor (Permits), and the append-only activity.v1 entry that records who
// did what to which object (Entry, Encode, Decode). It never holds content: no subject,
// body, address or label name. The Node's log (internal/node/activity) and the core's
// (TF-14) both use it. Bounds and enums come from node-sync.schema.json
// (nodesyncv1); the vectors are Protocol/node-sync-v1/fixtures/mutation-v2.json and
// activity-v1.json.
package activity

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// ErrInvalid is every refusal of this package: a value outside the wire's rules.
var ErrInvalid = errors.New("activity: invalid")

// EntryKind is an entry's wire kind.
const EntryKind = "activity.v1"

// Origin is why an action happened: a person's own change, an agent's, a rule's, or a
// schedule's. A signed operation carries human, agent or rule; schedule is the Node's
// own (a job firing).
type Origin string

const (
	OriginHuman    Origin = "human"
	OriginAgent    Origin = "agent"
	OriginRule     Origin = "rule"
	OriginSchedule Origin = "schedule"
)

// Principal is who acted, as the Node verified it: a trusted device, an agent grant,
// the Node itself (its rules and jobs), or the operator.
type Principal string

const (
	PrincipalDevice   Principal = "device"
	PrincipalAgent    Principal = "agent"
	PrincipalNode     Principal = "node"
	PrincipalOperator Principal = "operator"
)

// Result is how an action ended.
type Result string

const (
	ResultApplied    Result = "applied"
	ResultRejected   Result = "rejected"
	ResultConflicted Result = "conflicted"
	ResultUncertain  Result = "uncertain"
)

var (
	runIDPattern           = regexp.MustCompile(`^[!-~]+$`)
	surfacePattern         = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	actionPattern          = regexp.MustCompile(`^[a-z][a-z_]*\.[a-z][a-z_]*$`)
	targetKindPattern      = regexp.MustCompile(`^[a-z][a-z_]*$`)
	conversationKeyPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
)

// OperationActor is the actor of a signed operation (node-sync.operation.v2): who the
// change is for. RunID names an agent run: required for origin agent, absent for
// human, optional for rule. Surface is where it came from (ui, shortcut, agent_chat,
// mcp, cli, local_api, rule, or a later one: any lowercase token). The principal is
// never in it: the Node takes that from the verified request.
type OperationActor struct {
	Origin  Origin
	RunID   string
	Surface string
}

// Human is a person's own change, with no surface named.
func Human() OperationActor { return OperationActor{Origin: OriginHuman} }

// Validate checks the actor's own rules (not who may sign it: Permits).
func (actor OperationActor) Validate() error {
	if !slices.Contains(nodesyncv1.SyncOperationActorOriginValues(), string(actor.Origin)) {
		return ErrInvalid
	}
	return validRunAndSurface(actor.Origin, actor.RunID, actor.Surface)
}

func validRunAndSurface(origin Origin, runID, surface string) error {
	switch {
	case origin == OriginAgent && runID == "":
		return ErrInvalid
	case (origin == OriginHuman || origin == OriginSchedule) && runID != "":
		return ErrInvalid
	case runID != "" && (len(runID) > nodesyncv1.SyncActorRunIDMaxUTF8Bytes || !runIDPattern.MatchString(runID)):
		return ErrInvalid
	case surface != "" && (len(surface) > nodesyncv1.SyncActorSurfaceMaxUTF8Bytes || !surfacePattern.MatchString(surface)):
		return ErrInvalid
	}
	return nil
}

// PrincipalKind is who signs a request at the Node's policy point: a trusted device or
// an agent grant (authz.Kind).
type PrincipalKind uint8

const (
	SignerDevice PrincipalKind = iota + 1
	SignerAgent
)

// Permits reports whether a signer of kind may submit an operation with actor. A
// device acts for its person: their own change, their in-app agent's (Ask Mail, with
// its run) or a rule it ran. A grant's requests are always origin agent (design §2.5):
// nothing in the body lets a grant pass as its person.
func Permits(kind PrincipalKind, actor OperationActor) bool {
	if actor.Validate() != nil {
		return false
	}
	switch kind {
	case SignerDevice:
		return true
	case SignerAgent:
		return actor.Origin == OriginAgent
	default:
		return false
	}
}

// Actor is an entry's actor: the verified principal and the person it acts for, with
// the operation's origin, run and surface. PrincipalID is the device (for an agent,
// the grant's issuing device; for the Node and the operator, the Node's device ID).
type Actor struct {
	Principal   Principal
	PrincipalID identity.DeviceID
	PersonID    [16]byte // zero for the operator only
	Origin      Origin
	RunID       string
	GrantID     [16]byte // agent only
	Surface     string
}

// Validate checks the actor's cross-member rules: a device signs human, agent or rule;
// an agent is always origin agent and names its grant; the Node's rules and jobs name
// the person who created them; the operator acts for no person and is human.
func (actor Actor) Validate() error {
	if actor.PrincipalID.IsZero() || !slices.Contains(nodesyncv1.SyncActivityActorOriginValues(), string(actor.Origin)) {
		return ErrInvalid
	}
	if err := validRunAndSurface(actor.Origin, actor.RunID, actor.Surface); err != nil {
		return err
	}
	hasPerson, hasGrant := actor.PersonID != [16]byte{}, actor.GrantID != [16]byte{}
	switch actor.Principal {
	case PrincipalDevice:
		// A device names its person whenever the Node knows it; a recorded mutation whose
		// signer has left the chain since is refused under its device alone.
		if hasGrant || actor.Origin == OriginSchedule {
			return ErrInvalid
		}
	case PrincipalAgent:
		if !hasPerson || !hasGrant || actor.Origin != OriginAgent {
			return ErrInvalid
		}
	case PrincipalNode:
		if !hasPerson || hasGrant || (actor.Origin != OriginRule && actor.Origin != OriginSchedule) {
			return ErrInvalid
		}
	case PrincipalOperator:
		if hasPerson || hasGrant || actor.Origin != OriginHuman {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return nil
}

// DeviceActor is the actor of an operation a device signed for person.
func DeviceActor(device identity.DeviceID, person [16]byte, operation OperationActor) (Actor, error) {
	if !Permits(SignerDevice, operation) {
		return Actor{}, ErrInvalid
	}
	actor := Actor{Principal: PrincipalDevice, PrincipalID: device, PersonID: person, Origin: operation.Origin, RunID: operation.RunID, Surface: operation.Surface}
	return actor, actor.Validate()
}

// AgentActor is the actor of an operation an agent grant signed; device is the grant's
// issuing device.
func AgentActor(grant [16]byte, device identity.DeviceID, person [16]byte, operation OperationActor) (Actor, error) {
	if !Permits(SignerAgent, operation) {
		return Actor{}, ErrInvalid
	}
	actor := Actor{Principal: PrincipalAgent, PrincipalID: device, PersonID: person, Origin: OriginAgent, RunID: operation.RunID, GrantID: grant, Surface: operation.Surface}
	return actor, actor.Validate()
}

// NodeActor is the actor of a Node-run rule (origin rule) or job (origin schedule),
// naming creator, the person who made the rule or scheduled the job.
func NodeActor(node identity.DeviceID, creator [16]byte, origin Origin, runID, surface string) (Actor, error) {
	actor := Actor{Principal: PrincipalNode, PrincipalID: node, PersonID: creator, Origin: origin, RunID: runID, Surface: surface}
	return actor, actor.Validate()
}

// Target is the object an action changed. Kind is an object kind (message, draft,
// scheduled_job, or a later one); ID its identifier in the account; the logical
// mailbox and the conversation key (#23) are set where the object has them.
type Target struct {
	Kind             string
	ID               string
	LogicalMailboxID identity.LogicalMailboxID // zero: none
	ConversationKey  string
}

// Entry is one activity.v1 entry. Seq orders an account's entries (from 1, gaps
// allowed); At is whole seconds, UTC; OperationID is the signed operation's
// idempotency key when one caused it.
type Entry struct {
	Seq         uint64
	At          time.Time
	Actor       Actor
	Action      string
	Target      Target
	Result      Result
	OperationID string
}

// Validate checks the entry against the wire's rules.
func (entry Entry) Validate() error {
	if entry.Seq == 0 || entry.At.IsZero() || !entry.At.Equal(entry.At.UTC().Truncate(time.Second)) || entry.At.Year() < 1 || entry.At.Year() > 9999 {
		return ErrInvalid
	}
	if err := entry.Actor.Validate(); err != nil {
		return err
	}
	if len(entry.Action) < nodesyncv1.SyncActivityEntryActionMinLength || len(entry.Action) > nodesyncv1.SyncActivityEntryActionMaxUTF8Bytes || !actionPattern.MatchString(entry.Action) {
		return ErrInvalid
	}
	if !slices.Contains(nodesyncv1.SyncActivityEntryResultValues(), string(entry.Result)) {
		return ErrInvalid
	}
	if entry.OperationID != "" && !validIdentifier(entry.OperationID) {
		return ErrInvalid
	}
	return entry.Target.validate()
}

func (target Target) validate() error {
	if len(target.Kind) > nodesyncv1.SyncActivityTargetKindMaxUTF8Bytes || !targetKindPattern.MatchString(target.Kind) || !validIdentifier(target.ID) {
		return ErrInvalid
	}
	if target.ConversationKey != "" && (len(target.ConversationKey) > nodesyncv1.SyncActivityTargetConversationKeyMaxUTF8Bytes || !conversationKeyPattern.MatchString(target.ConversationKey)) {
		return ErrInvalid
	}
	return nil
}

func validIdentifier(value string) bool {
	return len(value) >= nodesyncv1.SyncIdentifierMinLength && len(value) <= nodesyncv1.SyncIdentifierMaxUTF8Bytes && utf8.ValidString(value) && !bytes.ContainsRune([]byte(value), 0)
}

// The wire structs: declaration order is the canonical (lexicographic) order.
type entryWire struct {
	Action      string     `json:"action"`
	Actor       actorWire  `json:"actor"`
	At          string     `json:"at"`
	Kind        string     `json:"kind"`
	OperationID string     `json:"operationID,omitempty"`
	Result      string     `json:"result"`
	Seq         string     `json:"seq"`
	Target      targetWire `json:"target"`
}

type actorWire struct {
	GrantID     string `json:"grantID,omitempty"`
	Origin      string `json:"origin"`
	PersonID    string `json:"personID,omitempty"`
	Principal   string `json:"principal"`
	PrincipalID string `json:"principalID"`
	RunID       string `json:"runID,omitempty"`
	Surface     string `json:"surface,omitempty"`
}

type targetWire struct {
	ConversationKey  string `json:"conversationKey,omitempty"`
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	LogicalMailboxID string `json:"logicalMailboxID,omitempty"`
}

const timestampLayout = "2006-01-02T15:04:05Z"

// Encode writes entry's canonical bytes.
func Encode(entry Entry) ([]byte, error) {
	if err := entry.Validate(); err != nil {
		return nil, err
	}
	wire := entryWire{
		Action: entry.Action, At: entry.At.UTC().Format(timestampLayout), Kind: EntryKind, OperationID: entry.OperationID,
		Result: string(entry.Result), Seq: strconv.FormatUint(entry.Seq, 10),
		Actor: actorWire{Origin: string(entry.Actor.Origin), Principal: string(entry.Actor.Principal), PrincipalID: entry.Actor.PrincipalID.String(),
			RunID: entry.Actor.RunID, Surface: entry.Actor.Surface, PersonID: optionalUUID(entry.Actor.PersonID), GrantID: optionalUUID(entry.Actor.GrantID)},
		Target: targetWire{ConversationKey: entry.Target.ConversationKey, ID: entry.Target.ID, Kind: entry.Target.Kind},
	}
	if entry.Target.LogicalMailboxID != (identity.LogicalMailboxID{}) {
		wire.Target.LogicalMailboxID = identity.EncodeLogicalMailboxID(entry.Target.LogicalMailboxID)
	}
	return canonicalJSON(wire)
}

// Decode reads an entry's exact canonical bytes: an unknown member (content among
// them), a missing one, or bytes that are not the canonical form are refused.
func Decode(raw []byte) (Entry, error) {
	var wire entryWire
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if len(raw) == 0 || !utf8.Valid(raw) || decoder.Decode(&wire) != nil {
		return Entry{}, ErrInvalid
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return Entry{}, ErrInvalid
	}
	if wire.Kind != EntryKind {
		return Entry{}, ErrInvalid
	}
	seq, err := strconv.ParseUint(wire.Seq, 10, 64)
	if err != nil || strconv.FormatUint(seq, 10) != wire.Seq {
		return Entry{}, ErrInvalid
	}
	at, err := time.Parse(timestampLayout, wire.At)
	if err != nil {
		return Entry{}, ErrInvalid
	}
	principalID, err := identity.ParseDeviceID(wire.Actor.PrincipalID)
	if err != nil {
		return Entry{}, ErrInvalid
	}
	person, err := parseOptionalUUID(wire.Actor.PersonID)
	if err != nil {
		return Entry{}, err
	}
	grant, err := parseOptionalUUID(wire.Actor.GrantID)
	if err != nil {
		return Entry{}, err
	}
	entry := Entry{
		Seq: seq, At: at, Action: wire.Action, Result: Result(wire.Result), OperationID: wire.OperationID,
		Actor: Actor{Principal: Principal(wire.Actor.Principal), PrincipalID: principalID, PersonID: person, Origin: Origin(wire.Actor.Origin),
			RunID: wire.Actor.RunID, GrantID: grant, Surface: wire.Actor.Surface},
		Target: Target{Kind: wire.Target.Kind, ID: wire.Target.ID, ConversationKey: wire.Target.ConversationKey},
	}
	if wire.Target.LogicalMailboxID != "" {
		if entry.Target.LogicalMailboxID, err = identity.ParseLogicalMailboxID(wire.Target.LogicalMailboxID); err != nil {
			return Entry{}, ErrInvalid
		}
	}
	canonical, err := Encode(entry)
	if err != nil || !bytes.Equal(canonical, raw) {
		return Entry{}, ErrInvalid
	}
	return entry, nil
}

func optionalUUID(value [16]byte) string {
	if value == [16]byte{} {
		return ""
	}
	return identity.DeviceID(value).String()
}

func parseOptionalUUID(value string) ([16]byte, error) {
	if value == "" {
		return [16]byte{}, nil
	}
	parsed, err := identity.ParseDeviceID(value)
	if err != nil {
		return [16]byte{}, ErrInvalid
	}
	return [16]byte(parsed), nil
}

// canonicalJSON is the node-sync canonical form: declaration order, no HTML escaping,
// no trailing newline.
func canonicalJSON(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, ErrInvalid
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte{'\n'}), nil
}
