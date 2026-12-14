package convobjects

import (
	"encoding/json"
	"slices"
	"strings"
	"unicode/utf8"

	gen "github.com/allhappy-labs/plainpost/services/protocol/gen/conversationobjectsv1"
)

// kindPolicy is what the envelope checks for a kind of v1: its cardinality, its visibility and its payload schema
// (Protocol/conversation-objects-v1/conversation-object.schema.json, $defs "<kind>Payload"). An unknown kind is
// stored and round-tripped untouched, with the cardinality its ID names and any visibility, and skipped by readers.
type kindPolicy struct {
	append     bool
	visibility Visibility
	check      func(payload []byte) error
}

var kinds = map[string]kindPolicy{
	"read":         {visibility: VisibilityScope, check: checkRead},
	"pin":          {visibility: VisibilityOwner, check: checkPin},
	"snooze":       {visibility: VisibilityOwner, check: checkScheduled("until")},
	"reminder":     {visibility: VisibilityOwner, check: checkScheduled("at")},
	"assignment":   {visibility: VisibilityScope, check: checkAssignment},
	"status":       {visibility: VisibilityScope, check: checkStatus},
	"labels":       {visibility: VisibilityScope, check: checkLabels},
	"comment":      {append: true, visibility: VisibilityScope, check: checkComment},
	"activity":     {append: true, visibility: VisibilityScope, check: checkActivity},
	"shared_draft": {visibility: VisibilityScope, check: checkSharedDraft},
	"replying":     {visibility: VisibilityScope, check: checkReplying},
}

// KnownKind says whether kind is one of v1's, which readers act on.
func KnownKind(kind string) bool {
	_, ok := kinds[kind]
	return ok
}

// validIdentifier: 1 to IdentifierMaxUTF8Bytes bytes of UTF-8 without NUL.
func validIdentifier(value string) bool {
	return value != "" && len(value) <= gen.IdentifierMaxUTF8Bytes && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

func validTimestamp(value string) bool {
	_, err := parseTimestamp(value, "")
	return err == nil
}

// decodeMembers decodes a payload that must be a JSON object with exactly the required members and at most the
// optional ones.
func decodeMembers(payload []byte, required []string) (map[string]json.RawMessage, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(payload, &members); err != nil || members == nil {
		return nil, payloadError("not a JSON object")
	}
	if err := checkDuplicateMembers(payload); err != nil {
		return nil, payloadError("duplicate member")
	}
	if len(members) != len(required) {
		return nil, payloadError("members")
	}
	for _, name := range required {
		if _, ok := members[name]; !ok {
			return nil, payloadError("missing %s", name)
		}
	}
	return members, nil
}

func stringMember(members map[string]json.RawMessage, name string) (string, bool) {
	var value string
	if err := json.Unmarshal(members[name], &value); err != nil || string(members[name]) == "null" {
		return "", false
	}
	return value, true
}

func boolMember(members map[string]json.RawMessage, name string) bool {
	var value bool
	return json.Unmarshal(members[name], &value) == nil && string(members[name]) != "null"
}

func isNull(raw json.RawMessage) bool { return string(raw) == "null" }

func checkRead(payload []byte) error {
	members, err := decodeMembers(payload, []string{"readThrough", "unread"})
	if err != nil {
		return err
	}
	if value, ok := stringMember(members, "readThrough"); !ok || !validTimestamp(value) {
		return payloadError("readThrough")
	}
	if !boolMember(members, "unread") {
		return payloadError("unread")
	}
	return nil
}

func checkPin(payload []byte) error {
	_, err := decodeMembers(payload, nil)
	return err
}

func checkScheduled(timeField string) func([]byte) error {
	return func(payload []byte) error {
		members, err := decodeMembers(payload, []string{timeField, "mode", "jobID"})
		if err != nil {
			return err
		}
		if value, ok := stringMember(members, timeField); !ok || !validTimestamp(value) {
			return payloadError("%s", timeField)
		}
		if value, ok := stringMember(members, "mode"); !ok || !slices.Contains(gen.ScheduledModeValues(), value) {
			return payloadError("mode")
		}
		if value, ok := stringMember(members, "jobID"); !ok || !validIdentifier(value) {
			return payloadError("jobID")
		}
		return nil
	}
}

func checkAssignment(payload []byte) error {
	members, err := decodeMembers(payload, []string{"assignee"})
	if err != nil {
		return err
	}
	if isNull(members["assignee"]) {
		return nil
	}
	if value, ok := stringMember(members, "assignee"); !ok || !validPrincipal(value) {
		return payloadError("assignee")
	}
	return nil
}

func checkStatus(payload []byte) error {
	members, err := decodeMembers(payload, []string{"state", "reopenOnReply"})
	if err != nil {
		return err
	}
	if value, ok := stringMember(members, "state"); !ok || !slices.Contains(gen.StatusPayloadStateValues(), value) {
		return payloadError("state")
	}
	if !boolMember(members, "reopenOnReply") {
		return payloadError("reopenOnReply")
	}
	return nil
}

// uniqueStrings decodes a JSON array of distinct strings, each passing valid, at most maxItems long.
func uniqueStrings(raw json.RawMessage, maxItems int, valid func(string) bool) bool {
	var values []string
	if isNull(raw) || json.Unmarshal(raw, &values) != nil || len(values) > maxItems {
		return false
	}
	for i, value := range values {
		if !valid(value) || slices.Contains(values[:i], value) {
			return false
		}
	}
	return true
}

func checkLabels(payload []byte) error {
	members, err := decodeMembers(payload, []string{"labelIDs"})
	if err != nil {
		return err
	}
	if !uniqueStrings(members["labelIDs"], gen.LabelsPayloadLabelIDsMaxItems, validIdentifier) {
		return payloadError("labelIDs")
	}
	return nil
}

func checkComment(payload []byte) error {
	members, err := decodeMembers(payload, []string{"bodyMarkdown", "mentions"})
	if err != nil {
		return err
	}
	body, ok := stringMember(members, "bodyMarkdown")
	if !ok || body == "" || len(body) > MaxCommentBodyBytes || !utf8.ValidString(body) {
		return payloadError("bodyMarkdown")
	}
	if !uniqueStrings(members["mentions"], gen.CommentPayloadMentionsMaxItems, validPrincipal) {
		return payloadError("mentions")
	}
	return nil
}

func checkActivity(payload []byte) error {
	members, err := decodeMembers(payload, []string{"activityID"})
	if err != nil {
		return err
	}
	if value, ok := stringMember(members, "activityID"); !ok || !validIdentifier(value) {
		return payloadError("activityID")
	}
	return nil
}

func checkSharedDraft(payload []byte) error {
	members, err := decodeMembers(payload, []string{"draftID", "editor"})
	if err != nil {
		return err
	}
	if value, ok := stringMember(members, "draftID"); !ok || !validIdentifier(value) {
		return payloadError("draftID")
	}
	if isNull(members["editor"]) {
		return nil
	}
	editor, err := decodeMembers(members["editor"], []string{"principal", "device"})
	if err != nil {
		return err
	}
	if value, ok := stringMember(editor, "principal"); !ok || !validPrincipal(value) {
		return payloadError("editor.principal")
	}
	if value, ok := stringMember(editor, "device"); !ok || !validIdentifier(value) {
		return payloadError("editor.device")
	}
	return nil
}

func checkReplying(payload []byte) error {
	members, err := decodeMembers(payload, []string{"expiresAt"})
	if err != nil {
		return err
	}
	if value, ok := stringMember(members, "expiresAt"); !ok || !validTimestamp(value) {
		return payloadError("expiresAt")
	}
	return nil
}
