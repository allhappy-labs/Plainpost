package triage

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"slices"
	"time"
)

// The user-record forms of the triage definitions (phase 6, P6-u2), ported from Swift's InboxSplitRecordV1,
// SenderSplitRecordV1, ReminderReturnRecordV1 and ReminderSeenRecordV1 (Sources/PlainpostCore/InboxSplitRecords.swift,
// ReminderRecords.swift): the JSON the Sync Node carries and ImportUserRecords copies from the app DB. Encoding is
// canonical as Swift's (sorted keys, unescaped slashes, whole-second UTC RFC 3339 timestamps); decoding is as strict
// as Swift's Codable: members are matched case-sensitively, unknown members are ignored, a missing or mistyped
// required member is invalid.

// Record kinds.
const (
	SplitRecordKind          = "inbox_split.v1"
	OverrideRecordKind       = "sender_split.v1"
	ReminderReturnRecordKind = "reminder_return.v1"
	ReminderSeenRecordKind   = "reminder_seen.v1"
	// AutoDoneRecordKind is Auto Done's shared log for a Node-backed account (Auto Done in the core, decision 6):
	// device → devices, one record per Node message that Auto Done marked Done (done) or the person moved back to the
	// Inbox (kept). Its record ID is AutoDoneRecordID of the Node message ID.
	AutoDoneRecordKind = "auto_done.v1"
	// MaxRecordBytes is UserRecordWire.maximumPayloadBytes, the Sync Node's payload limit.
	MaxRecordBytes = 64 * 1024
)

// ErrInvalidRecord is UserRecordPayloadError.invalid (and .tooLarge).
var ErrInvalidRecord = errors.New("triage: invalid user record")

// Timestamp is UserRecordWire.timestamp: whole-second UTC RFC 3339, the fraction dropped.
func Timestamp(seconds float64) string {
	return time.Unix(int64(math.Floor(seconds)), 0).UTC().Format(time.RFC3339)
}

// ParseTimestamp is UserRecordWire.date: only the canonical form names an instant.
func ParseTimestamp(text string) (float64, bool) {
	parsed, err := time.Parse(time.RFC3339, text)
	if err != nil || parsed.UTC().Format(time.RFC3339) != text {
		return 0, false
	}
	return float64(parsed.Unix()), true
}

// OverrideRecordID is SenderSplitOverride.recordID: record IDs can't hold an address, so "s_" and the SHA-256 of the
// normalized address, in hex.
func OverrideRecordID(address string) string {
	digest := sha256.Sum256([]byte(NormalizedAddress(address)))
	return "s_" + hex.EncodeToString(digest[:])
}

// canonical is JSON as Swift's encoder writes it: sorted keys (Go sorts map keys) and no HTML or slash escaping.
func canonical(value any) ([]byte, error) {
	var out bytes.Buffer
	encoder := json.NewEncoder(&out)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	encoded := bytes.TrimRight(out.Bytes(), "\n")
	if len(encoded) > MaxRecordBytes {
		return nil, ErrInvalidRecord
	}
	return encoded, nil
}

// EncodeSplitRecord is InboxSplitRecordV1.encode: categories sorted, the source's other members absent.
func EncodeSplitRecord(split Split, updatedAt float64) ([]byte, error) {
	source := map[string]any{"type": split.Source.Kind}
	switch split.Source.Kind {
	case SourceCategory:
		categories := slices.Clone(split.Source.Categories)
		slices.Sort(categories)
		source["categories"] = nonNilStrings(categories)
	case SourceLabel:
		source["labelID"] = split.Source.LabelID
	case SourceFilter:
		criteria := make([]map[string]any, len(split.Source.Criteria))
		for i, c := range split.Source.Criteria {
			criteria[i] = map[string]any{"field": string(c.Field), "value": c.Value}
		}
		source["criteria"] = criteria
	}
	return canonical(map[string]any{
		"kind": SplitRecordKind, "id": split.ID, "title": split.Title, "position": split.Position,
		"alsoShowInImportant": split.AlsoShowInImportant, "source": source, "updatedAt": Timestamp(updatedAt),
	})
}

// DecodeSplitRecord is InboxSplitRecordV1.decode: strict about the shape (kind, a known source type, categories and
// fields, the timestamp), lenient about a query this build's parser can't read (kept as sent, trimmed; it matches
// nothing). The split comes back validated (ValidateSplit), with the record's whole-second updatedAt.
func DecodeSplitRecord(raw []byte) (Split, float64, error) {
	top, ok := recordObject(raw)
	var kind, id, title, updated string
	var split Split
	var source map[string]json.RawMessage
	if !ok || !member(top, "kind", &kind) || !member(top, "id", &id) || !member(top, "title", &title) ||
		!member(top, "position", &split.Position) || !member(top, "alsoShowInImportant", &split.AlsoShowInImportant) ||
		!member(top, "updatedAt", &updated) || !member(top, "source", &source) || source == nil {
		return Split{}, 0, ErrInvalidRecord
	}
	if kind != SplitRecordKind || id == "" || id == ImportantID || math.IsInf(split.Position, 0) || math.IsNaN(split.Position) {
		return Split{}, 0, ErrInvalidRecord
	}
	var sourceType string
	if !member(source, "type", &sourceType) {
		return Split{}, 0, ErrInvalidRecord
	}
	var categories, labelID, criteria json.RawMessage
	hasCategories, _ := optionalMember(source, "categories", &categories)
	hasLabel, _ := optionalMember(source, "labelID", &labelID)
	hasCriteria, _ := optionalMember(source, "criteria", &criteria)
	switch {
	case sourceType == SourceCategory && hasCategories && !hasLabel && !hasCriteria:
		var values []string
		if json.Unmarshal(categories, &values) != nil || len(values) == 0 {
			return Split{}, 0, ErrInvalidRecord
		}
		for _, category := range values {
			if !slices.Contains(Categories, category) {
				return Split{}, 0, ErrInvalidRecord
			}
		}
		split.Source = Source{Kind: SourceCategory, Categories: values}
	case sourceType == SourceLabel && !hasCategories && hasLabel && !hasCriteria:
		var value string
		if json.Unmarshal(labelID, &value) != nil || value == "" {
			return Split{}, 0, ErrInvalidRecord
		}
		split.Source = Source{Kind: SourceLabel, LabelID: value}
	case sourceType == SourceFilter && !hasCategories && !hasLabel && hasCriteria:
		var elements []map[string]json.RawMessage
		if json.Unmarshal(criteria, &elements) != nil || len(elements) == 0 || len(elements) > MaximumCriteria {
			return Split{}, 0, ErrInvalidRecord
		}
		for _, element := range elements {
			var c Criterion
			var field string
			if element == nil || !member(element, "field", &field) || !member(element, "value", &c.Value) {
				return Split{}, 0, ErrInvalidRecord
			}
			c.Field = FilterField(field)
			split.Source.Criteria = append(split.Source.Criteria, c)
		}
		split.Source.Kind = SourceFilter
	default:
		return Split{}, 0, ErrInvalidRecord
	}
	split.ID, split.Title = id, title
	// Every query is taken as parsing: one that doesn't is kept, trimmed, as Swift keeps it.
	validated, err := ValidateSplit(split, func(string) bool { return true })
	if err != nil {
		return Split{}, 0, ErrInvalidRecord
	}
	at, ok := ParseTimestamp(updated)
	if !ok {
		return Split{}, 0, ErrInvalidRecord
	}
	return validated, at, nil
}

// EncodeOverrideRecord is SenderSplitRecordV1.encode; address is stored normalized.
func EncodeOverrideRecord(address, target string, updatedAt float64) ([]byte, error) {
	recordTarget := map[string]any{"type": "important"}
	if target != ImportantID {
		recordTarget = map[string]any{"type": "split", "splitID": target}
	}
	return canonical(map[string]any{
		"kind": OverrideRecordKind, "address": NormalizedAddress(address), "target": recordTarget,
		"updatedAt": Timestamp(updatedAt),
	})
}

// DecodeOverrideRecord is SenderSplitRecordV1.decode: the address as stored (normalized, with an "@"), the target
// important or a split's id.
func DecodeOverrideRecord(raw []byte) (Override, float64, error) {
	top, ok := recordObject(raw)
	var kind, address, updated, targetType string
	var target map[string]json.RawMessage
	if !ok || !member(top, "kind", &kind) || !member(top, "address", &address) || !member(top, "updatedAt", &updated) ||
		!member(top, "target", &target) || target == nil || !member(target, "type", &targetType) {
		return Override{}, 0, ErrInvalidRecord
	}
	if kind != OverrideRecordKind || address == "" || !containsCharacter(address, "@") || NormalizedAddress(address) != address {
		return Override{}, 0, ErrInvalidRecord
	}
	var splitID string
	hasSplit, readable := optionalMember(target, "splitID", &splitID)
	if !readable {
		return Override{}, 0, ErrInvalidRecord
	}
	var resolved string
	switch {
	case targetType == "important" && !hasSplit:
		resolved = ImportantID
	case targetType == "split" && hasSplit && splitID != "" && splitID != ImportantID:
		resolved = splitID
	default:
		return Override{}, 0, ErrInvalidRecord
	}
	at, ok := ParseTimestamp(updated)
	if !ok {
		return Override{}, 0, ErrInvalidRecord
	}
	return Override{Address: address, Target: resolved, UpdatedAt: time.Unix(int64(at), 0).UTC()}, at, nil
}

// ReminderReturnRecord is reminder_return.v1 as a device reads it.
type ReminderReturnRecord struct {
	JobID, MailboxID, ThreadID string
	RFCMessageIDs              []string
	Subject, Sender            string
	ReturnedAt                 float64
}

// DecodeReminderReturnRecord is ReminderReturnRecordV1.decode.
func DecodeReminderReturnRecord(raw []byte) (ReminderReturnRecord, error) {
	top, ok := recordObject(raw)
	var r ReminderReturnRecord
	var kind, returned string
	if !ok || !member(top, "kind", &kind) || !member(top, "jobID", &r.JobID) || !member(top, "mailboxID", &r.MailboxID) ||
		!member(top, "threadID", &r.ThreadID) || !member(top, "rfcMessageIDs", &r.RFCMessageIDs) ||
		!member(top, "subject", &r.Subject) || !member(top, "sender", &r.Sender) || !member(top, "returnedAt", &returned) {
		return ReminderReturnRecord{}, ErrInvalidRecord
	}
	if kind != ReminderReturnRecordKind || r.JobID == "" || len(r.RFCMessageIDs) == 0 {
		return ReminderReturnRecord{}, ErrInvalidRecord
	}
	if r.ReturnedAt, ok = ParseTimestamp(returned); !ok {
		return ReminderReturnRecord{}, ErrInvalidRecord
	}
	return r, nil
}

// DecodeReminderSeenRecord is ReminderSeenRecordV1.decode: the job and when it was seen.
func DecodeReminderSeenRecord(raw []byte) (string, float64, error) {
	top, ok := recordObject(raw)
	var kind, job, seen string
	if !ok || !member(top, "kind", &kind) || !member(top, "jobID", &job) || !member(top, "seenAt", &seen) ||
		kind != ReminderSeenRecordKind || job == "" {
		return "", 0, ErrInvalidRecord
	}
	at, ok := ParseTimestamp(seen)
	if !ok {
		return "", 0, ErrInvalidRecord
	}
	return job, at, nil
}

func recordObject(raw []byte) (map[string]json.RawMessage, bool) {
	if len(raw) > MaxRecordBytes {
		return nil, false
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, false
	}
	return fields, true
}

// member reads a required, non-null member into out, matching its name exactly (encoding/json alone would match
// any case).
func member[T any](fields map[string]json.RawMessage, name string, out *T) bool {
	raw, ok := fields[name]
	if !ok || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false
	}
	return json.Unmarshal(raw, out) == nil
}

// optionalMember reads a member that may be absent; null counts as absent, as Swift's decodeIfPresent reads it.
// present says it is there; ok is false when it is there but doesn't read as T (Swift fails the whole decode).
func optionalMember[T any](fields map[string]json.RawMessage, name string, out *T) (present, ok bool) {
	raw, found := fields[name]
	if !found || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return false, true
	}
	return true, json.Unmarshal(raw, out) == nil
}

func nonNilStrings(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}

// EncodeReminderSeenRecord is ReminderSeenRecordV1.encode: a return seen on this device, for every device.
func EncodeReminderSeenRecord(jobID string, seenAt float64) ([]byte, error) {
	return canonical(map[string]any{"kind": ReminderSeenRecordKind, "jobID": jobID, "seenAt": Timestamp(seenAt)})
}

// AutoDoneRecord is an auto_done.v1 record: the Node message (MessageID, the Node's ID, the same on every device), the
// label Auto Done acted for, why the message stays out of Auto Done (done or kept) and when.
type AutoDoneRecord struct {
	MessageID, LabelID, Reason string
	At                         float64
}

// The auto_done.v1 reasons. A device's own leftInbox rows aren't shared: each device sees its own Inbox.
const (
	AutoDoneReasonDone = "done"
	AutoDoneReasonKept = "kept"
)

// AutoDoneRecordID is an auto_done.v1 record's ID: "m_" and the hex SHA-256 of the Node message ID (a Node message
// ID may hold characters, or be longer than, a record ID allows).
func AutoDoneRecordID(nodeMessageID string) string {
	digest := sha256.Sum256([]byte(nodeMessageID))
	return "m_" + hex.EncodeToString(digest[:])
}

// EncodeAutoDoneRecord is the auto_done.v1 payload: {kind, messageID, labelID, reason, at}, canonical.
func EncodeAutoDoneRecord(r AutoDoneRecord) ([]byte, error) {
	if r.MessageID == "" || r.LabelID == "" || (r.Reason != AutoDoneReasonDone && r.Reason != AutoDoneReasonKept) {
		return nil, ErrInvalidRecord
	}
	return canonical(map[string]any{"kind": AutoDoneRecordKind, "messageID": r.MessageID, "labelID": r.LabelID,
		"reason": r.Reason, "at": Timestamp(r.At)})
}

// DecodeAutoDoneRecord reads an auto_done.v1 payload; a reason this build doesn't know is invalid.
func DecodeAutoDoneRecord(raw []byte) (AutoDoneRecord, error) {
	top, ok := recordObject(raw)
	var kind, at string
	var r AutoDoneRecord
	if !ok || !member(top, "kind", &kind) || !member(top, "messageID", &r.MessageID) || !member(top, "labelID", &r.LabelID) ||
		!member(top, "reason", &r.Reason) || !member(top, "at", &at) || kind != AutoDoneRecordKind || r.MessageID == "" ||
		r.LabelID == "" || (r.Reason != AutoDoneReasonDone && r.Reason != AutoDoneReasonKept) {
		return AutoDoneRecord{}, ErrInvalidRecord
	}
	if r.At, ok = ParseTimestamp(at); !ok {
		return AutoDoneRecord{}, ErrInvalidRecord
	}
	return r, nil
}
