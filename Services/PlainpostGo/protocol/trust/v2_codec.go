package trust

// The account.trust-state.v2 and account.trust-checkpoint.v2 wires
// (Protocol/account-v1/trust-transcript.md, "Trust v2"). Both are canonical
// JSON: keys sorted, no whitespace. A decoder rebuilds the canonical bytes and
// compares, so an unknown, duplicate or differently cased key, a
// non-canonical value or any whitespace is refused.

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/base64"
	"encoding/json"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The kinds of the v2 documents, and the v1 kinds a v2 decoder names as such.
const (
	TrustStateV2Kind      = "account.trust-state.v2"
	TrustCheckpointV2Kind = "account.trust-checkpoint.v2"
)

var v1TrustKinds = map[string]bool{"account.trust-state-commit.v1": true, "account.trust-history-entry.v1": true}

type recordV2Wire struct {
	AccountID      string `json:"accountID"`
	AgreementKey   string `json:"agreementKey"`
	DeviceID       string `json:"deviceID"`
	Epoch          string `json:"epoch"`
	Kind           string `json:"kind"`
	PersonID       string `json:"personID"`
	Platform       string `json:"platform"`
	Revision       string `json:"revision"`
	Role           string `json:"role"`
	Signature      string `json:"signature"`
	SignerDeviceID string `json:"signerDeviceID"`
	SigningKey     string `json:"signingKey"`
	Suite          string `json:"suite"`
}

type policyV2Wire struct {
	Audience            string `json:"audience"`
	NoOperatorAdmission bool   `json:"noOperatorAdmission"`
}

type priorV2Wire struct {
	DeviceID     string `json:"deviceID"`
	RecordDigest string `json:"recordDigest"`
}

type transitionV2Wire struct {
	EvidenceDigest     *string       `json:"evidenceDigest"`
	Kind               string        `json:"kind"`
	PriorRecordDigests []priorV2Wire `json:"priorRecordDigests"`
	TargetDeviceIDs    []string      `json:"targetDeviceIDs"`
}

type stateV2Wire struct {
	AccountID            string            `json:"accountID"`
	Epoch                string            `json:"epoch"`
	Kind                 string            `json:"kind"`
	Members              []json.RawMessage `json:"members"`
	Policy               policyV2Wire      `json:"policy"`
	PreviousCommitDigest *string           `json:"previousCommitDigest"`
	Revision             string            `json:"revision"`
	Signature            string            `json:"signature"`
	SignerDeviceID       string            `json:"signerDeviceID"`
	Transition           transitionV2Wire  `json:"transition"`
}

type checkpointV2Wire struct {
	AccountID    string       `json:"accountID"`
	CommitDigest string       `json:"commitDigest"`
	Epoch        string       `json:"epoch"`
	Kind         string       `json:"kind"`
	Policy       policyV2Wire `json:"policy"`
	Revision     string       `json:"revision"`
}

// EncodeTrustStateV2 writes the canonical wire of state.
func EncodeTrustStateV2(state account.TrustStateV2) ([]byte, error) {
	wire := stateV2Wire{
		AccountID: state.AccountID.String(), Epoch: formatUInt64(state.Epoch.Uint64()), Kind: TrustStateV2Kind,
		Revision: formatUInt64(state.Revision), Signature: b64(state.Signature), SignerDeviceID: state.SignerDeviceID.String(),
		Members: make([]json.RawMessage, 0, len(state.Members)), Policy: policyV2Wire{Audience: state.Policy.Audience, NoOperatorAdmission: state.Policy.NoOperatorAdmission},
		Transition: transitionV2Wire{Kind: state.Transition.Kind, TargetDeviceIDs: make([]string, 0, len(state.Transition.TargetDeviceIDs)),
			PriorRecordDigests: make([]priorV2Wire, 0, len(state.Transition.PriorRecordDigests))},
	}
	if state.PreviousCommitDigest != nil {
		value := b64(state.PreviousCommitDigest[:])
		wire.PreviousCommitDigest = &value
	}
	if state.Transition.EvidenceDigest != nil {
		value := b64(state.Transition.EvidenceDigest[:])
		wire.Transition.EvidenceDigest = &value
	}
	for _, target := range state.Transition.TargetDeviceIDs {
		wire.Transition.TargetDeviceIDs = append(wire.Transition.TargetDeviceIDs, target.String())
	}
	for _, prior := range state.Transition.PriorRecordDigests {
		wire.Transition.PriorRecordDigests = append(wire.Transition.PriorRecordDigests, priorV2Wire{DeviceID: prior.DeviceID.String(), RecordDigest: b64(prior.RecordDigest[:])})
	}
	for _, member := range state.Members {
		encoded, err := json.Marshal(encodeRecordV2(member))
		if err != nil {
			return nil, err
		}
		wire.Members = append(wire.Members, encoded)
	}
	return json.Marshal(wire)
}

func encodeRecordV2(record account.DeviceTrustRecordV2) recordV2Wire {
	return recordV2Wire{
		AccountID: record.AccountID.String(), AgreementKey: b64(record.PublicBundle.AgreementKey), DeviceID: record.DeviceID.String(),
		Epoch: formatUInt64(record.Epoch.Uint64()), Kind: record.Kind, PersonID: identity.DeviceID(record.PersonID).String(),
		Platform: record.Platform, Revision: formatUInt64(record.Revision), Role: record.Role, Signature: b64(record.Signature),
		SignerDeviceID: record.SignerDeviceID.String(), SigningKey: b64(record.PublicBundle.SigningKey), Suite: record.Suite,
	}
}

// DecodeTrustStateV2 reads one canonical v2 state. A refusal is a
// *RejectionV2, in the spec's order: cap for more bytes than a state may
// have; malformed for a document that is not one strict JSON object; version
// for a v1 kind; malformed for any other kind; cap for more than 512 members;
// malformed for anything else.
func DecodeTrustStateV2(document []byte) (account.TrustStateV2, error) {
	if len(document) > account.MaxTrustStateV2WireBytes {
		return account.TrustStateV2{}, reject(ReasonCap, "state document is too long")
	}
	// kind and members are read by a strict scan (exact-case keys, no
	// duplicate key at any depth) before the full decode, which matches keys
	// case-insensitively and keeps the last of a duplicate.
	root, ok := scanObjectV2(document)
	if !ok {
		return account.TrustStateV2{}, reject(ReasonMalformed, "state document is not one JSON object")
	}
	var kind string
	if raw, found := root["kind"]; !found || json.Unmarshal(raw, &kind) != nil {
		kind = ""
	}
	if v1TrustKinds[kind] {
		return account.TrustStateV2{}, reject(ReasonVersion, "a v1 trust document")
	}
	if kind != TrustStateV2Kind {
		return account.TrustStateV2{}, reject(ReasonMalformed, "state kind")
	}
	// Counted before any member is read.
	count, ok := countArrayV2(root["members"])
	if !ok {
		return account.TrustStateV2{}, reject(ReasonMalformed, "members")
	}
	if count > account.MaxTrustMembersV2 {
		return account.TrustStateV2{}, reject(ReasonCap, "more than 512 members")
	}
	var wire stateV2Wire
	if err := json.Unmarshal(document, &wire); err != nil {
		return account.TrustStateV2{}, reject(ReasonMalformed, "state document is not a v2 state")
	}
	state, ok := wire.state()
	if !ok {
		return account.TrustStateV2{}, reject(ReasonMalformed, "state is invalid")
	}
	canonical, err := EncodeTrustStateV2(state)
	if err != nil || !bytes.Equal(canonical, document) {
		return account.TrustStateV2{}, reject(ReasonMalformed, "state is not canonical")
	}
	return state, nil
}

func (wire stateV2Wire) state() (account.TrustStateV2, bool) {
	var state account.TrustStateV2
	var ok bool
	if state.AccountID, ok = parseNonZeroAccount(wire.AccountID); !ok {
		return state, false
	}
	if state.Epoch, ok = parseEpoch(wire.Epoch); !ok {
		return state, false
	}
	if state.Revision, ok = parseRevision(wire.Revision); !ok {
		return state, false
	}
	if wire.PreviousCommitDigest != nil {
		digest, ok := parseDigest(*wire.PreviousCommitDigest)
		if !ok {
			return state, false
		}
		state.PreviousCommitDigest = &digest
	}
	if wire.Policy.Audience != account.AudiencePersonal && wire.Policy.Audience != account.AudienceTeam {
		return state, false
	}
	state.Policy = account.TrustPolicyV2{Audience: wire.Policy.Audience, NoOperatorAdmission: wire.Policy.NoOperatorAdmission}
	if state.Transition, ok = wire.Transition.transition(); !ok {
		return state, false
	}
	genesis := state.Transition.Kind == account.TransitionV2Genesis
	if genesis != (state.PreviousCommitDigest == nil) {
		return state, false
	}
	if len(wire.Members) == 0 {
		return state, false
	}
	for index, raw := range wire.Members {
		var recordWire recordV2Wire
		if json.Unmarshal(raw, &recordWire) != nil {
			return state, false
		}
		record, ok := recordWire.record()
		if !ok || record.AccountID != state.AccountID || record.Epoch != state.Epoch || record.Revision > state.Revision {
			return state, false
		}
		if index > 0 && bytes.Compare(state.Members[index-1].DeviceID[:], record.DeviceID[:]) >= 0 {
			return state, false
		}
		state.Members = append(state.Members, record)
	}
	if state.SignerDeviceID, ok = parseNonZeroDevice(wire.SignerDeviceID); !ok {
		return state, false
	}
	if state.Signature, ok = parseBytes(wire.Signature, 64); !ok {
		return state, false
	}
	return state, true
}

func (wire transitionV2Wire) transition() (account.TrustTransitionV2, bool) {
	transition := account.TrustTransitionV2{Kind: wire.Kind}
	if !validTransitionKindV2(wire.Kind) || len(wire.TargetDeviceIDs) == 0 || len(wire.TargetDeviceIDs) > account.MaxTrustMembersV2 || len(wire.PriorRecordDigests) > account.MaxTrustMembersV2 {
		return transition, false
	}
	for index, text := range wire.TargetDeviceIDs {
		target, ok := parseNonZeroDevice(text)
		if !ok || (index > 0 && bytes.Compare(transition.TargetDeviceIDs[index-1][:], target[:]) >= 0) {
			return transition, false
		}
		transition.TargetDeviceIDs = append(transition.TargetDeviceIDs, target)
	}
	for index, prior := range wire.PriorRecordDigests {
		deviceID, ok := parseNonZeroDevice(prior.DeviceID)
		if !ok || (index > 0 && bytes.Compare(transition.PriorRecordDigests[index-1].DeviceID[:], deviceID[:]) >= 0) {
			return transition, false
		}
		digest, ok := parseDigest(prior.RecordDigest)
		if !ok {
			return transition, false
		}
		transition.PriorRecordDigests = append(transition.PriorRecordDigests, account.PriorRecordDigest{DeviceID: deviceID, RecordDigest: digest})
	}
	if wire.EvidenceDigest != nil {
		digest, ok := parseDigest(*wire.EvidenceDigest)
		if !ok {
			return transition, false
		}
		transition.EvidenceDigest = &digest
	}
	return transition, true
}

func (wire recordV2Wire) record() (account.DeviceTrustRecordV2, bool) {
	var record account.DeviceTrustRecordV2
	var ok bool
	if record.AccountID, ok = parseNonZeroAccount(wire.AccountID); !ok {
		return record, false
	}
	if record.Epoch, ok = parseEpoch(wire.Epoch); !ok {
		return record, false
	}
	if record.Revision, ok = parseRevision(wire.Revision); !ok {
		return record, false
	}
	if record.DeviceID, ok = parseNonZeroDevice(wire.DeviceID); !ok {
		return record, false
	}
	person, err := identity.ParseDeviceID(wire.PersonID)
	if err != nil {
		return record, false
	}
	record.PersonID = account.PersonID(person)
	if !validNameV2(wire.Kind) || (wire.Platform != "" && !validNameV2(wire.Platform)) || (wire.Role != "" && !validNameV2(wire.Role)) || !validSuiteV2(wire.Suite) {
		return record, false
	}
	record.Kind, record.Platform, record.Role, record.Suite = wire.Kind, wire.Platform, wire.Role, wire.Suite
	switch record.Kind {
	case account.RecordKindDevice:
		ok = record.Platform != "" && record.Role != "" && !record.PersonID.IsZero()
	case account.RecordKindNode:
		ok = record.Platform == "" && record.Role == "" && record.PersonID.IsZero()
	case account.RecordKindRecovery:
		ok = record.Platform == "" && record.Role != "" && !record.PersonID.IsZero()
	default:
		// Only the Node record carries the zero person.
		ok = !record.PersonID.IsZero()
	}
	if !ok {
		return record, false
	}
	if record.Suite == account.SuiteP256V1 {
		if record.PublicBundle.SigningKey, ok = parseBytes(wire.SigningKey, 65); !ok || !validP256PointV2(record.PublicBundle.SigningKey) {
			return record, false
		}
		if record.PublicBundle.AgreementKey, ok = parseBytes(wire.AgreementKey, 65); !ok || !validP256PointV2(record.PublicBundle.AgreementKey) || bytes.Equal(record.PublicBundle.SigningKey, record.PublicBundle.AgreementKey) {
			return record, false
		}
	} else {
		// A suite this verifier does not know: its keys are opaque bytes,
		// never parsed; the record has no authority here.
		if record.PublicBundle.SigningKey, ok = parseOpaqueKeyV2(wire.SigningKey); !ok {
			return record, false
		}
		if record.PublicBundle.AgreementKey, ok = parseOpaqueKeyV2(wire.AgreementKey); !ok {
			return record, false
		}
	}
	if record.SignerDeviceID, ok = parseNonZeroDevice(wire.SignerDeviceID); !ok {
		return record, false
	}
	if record.Signature, ok = parseBytes(wire.Signature, 64); !ok {
		return record, false
	}
	return record, true
}

// EncodeTrustCheckpointV2 writes the canonical checkpoint wire.
func EncodeTrustCheckpointV2(checkpoint TrustCheckpointV2) ([]byte, error) {
	return json.Marshal(checkpointV2Wire{
		AccountID: checkpoint.AccountID.String(), CommitDigest: b64(checkpoint.CommitDigest[:]), Epoch: formatUInt64(checkpoint.Epoch.Uint64()),
		Kind: TrustCheckpointV2Kind, Policy: policyV2Wire{Audience: checkpoint.Policy.Audience, NoOperatorAdmission: checkpoint.Policy.NoOperatorAdmission},
		Revision: formatUInt64(checkpoint.Revision),
	})
}

// DecodeTrustCheckpointV2 reads one canonical checkpoint.
func DecodeTrustCheckpointV2(document []byte) (TrustCheckpointV2, error) {
	var wire checkpointV2Wire
	if json.Unmarshal(document, &wire) != nil || wire.Kind != TrustCheckpointV2Kind {
		return TrustCheckpointV2{}, reject(ReasonMalformed, "checkpoint is not a v2 checkpoint")
	}
	var checkpoint TrustCheckpointV2
	var ok bool
	if checkpoint.AccountID, ok = parseNonZeroAccount(wire.AccountID); !ok {
		return TrustCheckpointV2{}, reject(ReasonMalformed, "checkpoint account")
	}
	if checkpoint.Epoch, ok = parseEpoch(wire.Epoch); !ok {
		return TrustCheckpointV2{}, reject(ReasonMalformed, "checkpoint epoch")
	}
	if checkpoint.Revision, ok = parseRevision(wire.Revision); !ok {
		return TrustCheckpointV2{}, reject(ReasonMalformed, "checkpoint revision")
	}
	if checkpoint.CommitDigest, ok = parseDigest(wire.CommitDigest); !ok {
		return TrustCheckpointV2{}, reject(ReasonMalformed, "checkpoint digest")
	}
	if wire.Policy.Audience != account.AudiencePersonal && wire.Policy.Audience != account.AudienceTeam {
		return TrustCheckpointV2{}, reject(ReasonMalformed, "checkpoint audience")
	}
	checkpoint.Policy = account.TrustPolicyV2{Audience: wire.Policy.Audience, NoOperatorAdmission: wire.Policy.NoOperatorAdmission}
	canonical, err := EncodeTrustCheckpointV2(checkpoint)
	if err != nil || !bytes.Equal(canonical, document) {
		return TrustCheckpointV2{}, reject(ReasonMalformed, "checkpoint is not canonical")
	}
	return checkpoint, nil
}

// validNameV2 is ^[a-z][a-z0-9_]{0,15}$: a record kind, platform or role.
func validNameV2(value string) bool {
	if len(value) == 0 || len(value) > 16 || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for index := 1; index < len(value); index++ {
		character := value[index]
		if !(character >= 'a' && character <= 'z') && !(character >= '0' && character <= '9') && character != '_' {
			return false
		}
	}
	return true
}

// validSuiteV2 is ^[a-z][a-z0-9-]{0,15}$: a record's key suite.
func validSuiteV2(value string) bool { return validHyphenNameV2(value, 16) }

// validTransitionKindV2 is ^[a-z][a-z0-9-]{0,31}$.
func validTransitionKindV2(value string) bool { return validHyphenNameV2(value, 32) }

// validHyphenNameV2 is ^[a-z][a-z0-9-]{0,maximum-1}$.
func validHyphenNameV2(value string, maximum int) bool {
	if len(value) == 0 || len(value) > maximum || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for index := 1; index < len(value); index++ {
		character := value[index]
		if !(character >= 'a' && character <= 'z') && !(character >= '0' && character <= '9') && character != '-' {
			return false
		}
	}
	return true
}

func validP256PointV2(value []byte) bool {
	if len(value) != 65 || value[0] != 4 {
		return false
	}
	_, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), value)
	return err == nil
}

func parseNonZeroAccount(value string) (account.ID, bool) {
	parsed, err := identity.ParseAccountID(value)
	return parsed, err == nil && !parsed.IsZero()
}

func parseNonZeroDevice(value string) (identity.DeviceID, bool) {
	parsed, err := identity.ParseDeviceID(value)
	return parsed, err == nil && !parsed.IsZero()
}

func parseEpoch(value string) (identity.TrustEpoch, bool) {
	parsed, ok := parseRevision(value)
	return identity.TrustEpoch(parsed), ok
}

// parseRevision reads a canonical positive decimal UInt64.
func parseRevision(value string) (uint64, bool) {
	if value == "" || len(value) > 20 || value[0] == '0' {
		return 0, false
	}
	for index := 0; index < len(value); index++ {
		if value[index] < '0' || value[index] > '9' {
			return 0, false
		}
	}
	parsed, err := strconv.ParseUint(value, 10, 64)
	return parsed, err == nil && parsed > 0
}

func parseDigest(value string) ([32]byte, bool) {
	var digest [32]byte
	decoded, ok := parseBytes(value, 32)
	copy(digest[:], decoded)
	return digest, ok
}

// parseOpaqueKeyV2 reads a key of a suite the verifier does not know: 1 to
// MaxSuiteKeyBytesV2 bytes of canonical base64url.
func parseOpaqueKeyV2(value string) ([]byte, bool) {
	if len(value) > base64.RawURLEncoding.EncodedLen(account.MaxSuiteKeyBytesV2) {
		return nil, false
	}
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return decoded, err == nil && len(decoded) > 0 && base64.RawURLEncoding.EncodeToString(decoded) == value
}

func parseBytes(value string, length int) ([]byte, bool) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return decoded, err == nil && len(decoded) == length && base64.RawURLEncoding.EncodeToString(decoded) == value
}

// scanObjectV2 reads document as one JSON object with the Swift twin's
// grammar (NodeAccountRawJSON.members): UTF-8, strict RFC 8259 values, nesting
// below 64, no duplicate key in any object (two keys are one key when their
// unescaped Unicode scalars are equal; canonical equivalence is not equality),
// no unpaired surrogate escape. It returns the top-level members, each as its
// exact bytes, keyed by their unescaped scalars.
func scanObjectV2(document []byte) (map[string][]byte, bool) {
	if len(document) == 0 || !utf8.Valid(document) {
		return nil, false
	}
	scanner := jsonScannerV2{bytes: document}
	scanner.space()
	if !scanner.consume('{') {
		return nil, false
	}
	result := map[string][]byte{}
	scanner.space()
	if !scanner.consume('}') {
		for {
			scanner.space()
			key, ok := scanner.stringValue()
			if !ok {
				return nil, false
			}
			scanner.space()
			if !scanner.consume(':') {
				return nil, false
			}
			scanner.space()
			start := scanner.position
			if !scanner.value(1) {
				return nil, false
			}
			if _, duplicate := result[key]; duplicate {
				return nil, false
			}
			result[key] = document[start:scanner.position]
			scanner.space()
			if scanner.consume('}') {
				break
			}
			if !scanner.consume(',') {
				return nil, false
			}
		}
	}
	scanner.space()
	return result, scanner.position == len(document)
}

// countArrayV2 counts the elements of a JSON array scanObjectV2 accepted.
func countArrayV2(raw []byte) (int, bool) {
	scanner := jsonScannerV2{bytes: raw}
	if !scanner.consume('[') {
		return 0, false
	}
	scanner.space()
	if scanner.consume(']') {
		return 0, true
	}
	count := 0
	for {
		scanner.space()
		if !scanner.value(1) {
			return 0, false
		}
		count++
		scanner.space()
		if scanner.consume(']') {
			return count, true
		}
		if !scanner.consume(',') {
			return 0, false
		}
	}
}

type jsonScannerV2 struct {
	bytes    []byte
	position int
}

func (s *jsonScannerV2) space() {
	for s.position < len(s.bytes) {
		switch s.bytes[s.position] {
		case ' ', '\t', '\n', '\r':
			s.position++
		default:
			return
		}
	}
}

func (s *jsonScannerV2) consume(character byte) bool {
	if s.position < len(s.bytes) && s.bytes[s.position] == character {
		s.position++
		return true
	}
	return false
}

func (s *jsonScannerV2) value(depth int) bool {
	if depth >= 64 || s.position >= len(s.bytes) {
		return false
	}
	switch character := s.bytes[s.position]; {
	case character == '{':
		s.position++
		keys := map[string]bool{}
		s.space()
		if s.consume('}') {
			return true
		}
		for {
			s.space()
			key, ok := s.stringValue()
			if !ok || keys[key] {
				return false
			}
			keys[key] = true
			s.space()
			if !s.consume(':') {
				return false
			}
			s.space()
			if !s.value(depth + 1) {
				return false
			}
			s.space()
			if s.consume('}') {
				return true
			}
			if !s.consume(',') {
				return false
			}
		}
	case character == '[':
		s.position++
		s.space()
		if s.consume(']') {
			return true
		}
		for {
			s.space()
			if !s.value(depth + 1) {
				return false
			}
			s.space()
			if s.consume(']') {
				return true
			}
			if !s.consume(',') {
				return false
			}
		}
	case character == '"':
		_, ok := s.stringValue()
		return ok
	case character == 't':
		return s.literal("true")
	case character == 'f':
		return s.literal("false")
	case character == 'n':
		return s.literal("null")
	case character == '-' || (character >= '0' && character <= '9'):
		return s.number()
	default:
		return false
	}
}

// stringValue reads one string and returns it unescaped, by the scanner's own
// rules (not encoding/json's, which would turn half a surrogate pair into
// U+FFFD): no raw control character, only RFC 8259's escapes, and a \u escape
// of a surrogate only as a high half followed by a low half. Keys compare as
// the returned bytes, so two spellings of one Unicode scalar sequence are one
// key and canonically equivalent sequences are two.
func (s *jsonScannerV2) stringValue() (string, bool) {
	if !s.consume('"') {
		return "", false
	}
	var value []byte
	for s.position < len(s.bytes) {
		character := s.bytes[s.position]
		s.position++
		switch {
		case character == '"':
			return string(value), true
		case character < 0x20:
			return "", false
		case character == '\\':
			if s.position >= len(s.bytes) {
				return "", false
			}
			escape := s.bytes[s.position]
			s.position++
			switch escape {
			case '"', '\\', '/':
				value = append(value, escape)
			case 'b':
				value = append(value, '\b')
			case 'f':
				value = append(value, '\f')
			case 'n':
				value = append(value, '\n')
			case 'r':
				value = append(value, '\r')
			case 't':
				value = append(value, '\t')
			case 'u':
				unit, ok := s.hex4()
				if !ok {
					return "", false
				}
				scalar := rune(unit)
				// A surrogate escape is one half of a pair, high then low.
				if unit >= 0xdc00 && unit <= 0xdfff {
					return "", false
				}
				if unit >= 0xd800 && unit <= 0xdbff {
					if !s.consume('\\') || !s.consume('u') {
						return "", false
					}
					low, ok := s.hex4()
					if !ok || low < 0xdc00 || low > 0xdfff {
						return "", false
					}
					scalar = utf16.DecodeRune(rune(unit), rune(low))
				}
				value = utf8.AppendRune(value, scalar)
			default:
				return "", false
			}
		default:
			value = append(value, character)
		}
	}
	return "", false
}

func (s *jsonScannerV2) hex4() (uint16, bool) {
	if s.position+4 > len(s.bytes) {
		return 0, false
	}
	parsed, err := strconv.ParseUint(string(s.bytes[s.position:s.position+4]), 16, 16)
	if err != nil {
		return 0, false
	}
	s.position += 4
	return uint16(parsed), true
}

func (s *jsonScannerV2) literal(text string) bool {
	if !bytes.HasPrefix(s.bytes[s.position:], []byte(text)) {
		return false
	}
	s.position += len(text)
	return true
}

func (s *jsonScannerV2) digits() bool {
	start := s.position
	for s.position < len(s.bytes) && s.bytes[s.position] >= '0' && s.bytes[s.position] <= '9' {
		s.position++
	}
	return s.position > start
}

func (s *jsonScannerV2) number() bool {
	s.consume('-')
	if s.position >= len(s.bytes) {
		return false
	}
	if !s.consume('0') {
		if s.bytes[s.position] < '1' || s.bytes[s.position] > '9' {
			return false
		}
		s.digits()
	}
	if s.consume('.') && !s.digits() {
		return false
	}
	if s.consume('e') || s.consume('E') {
		if !s.consume('+') {
			s.consume('-')
		}
		if !s.digits() {
			return false
		}
	}
	return true
}
