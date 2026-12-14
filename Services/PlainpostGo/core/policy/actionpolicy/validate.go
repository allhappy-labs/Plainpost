package actionpolicy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/mailactionsv1"
)

// ValidationError is Validate's refusal: a stable reason and, for a bound, the member that broke it (`messageIDs`,
// `messageIDs[2]`, `destination`). The codes are matched by callers and vectors; Error() is for people and models.
type ValidationError struct {
	Reason string
	Field  string
	detail string
}

const (
	// The input isn't a JSON object, has no string kind, or the action's decoder refused it (a missing, unknown or
	// mistyped member, or a kind that isn't its const).
	ValidationMalformed = "malformed"
	// kind names no action of this build.
	ValidationUnknownAction = "unknown_action"
	// An array has fewer items than its minItems, or more than its maxItems.
	ValidationTooFew  = "too_few"
	ValidationTooMany = "too_many"
	// A string is shorter than its minLength or longer than its maxLength, in Unicode code points.
	ValidationTooShort = "too_short"
	ValidationTooLong  = "too_long"
	// An array the schema marks uniqueItems names one value twice.
	ValidationDuplicate = "duplicate"
)

func (e *ValidationError) Error() string {
	message := "mail action: " + e.Reason
	if e.Field != "" {
		message += " (" + e.Field + ")"
	}
	if e.detail != "" {
		message += ": " + e.detail
	}
	return message
}

// Validate decodes one action and checks its arguments against mail-actions.schema.json: the generated decoder
// checks members and kinds, and this checks the bounds it leaves to the generated constants, in schema property
// order. The first problem is returned.
func Validate(raw []byte) (mailactionsv1.Action, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil || members == nil {
		return mailactionsv1.Action{}, &ValidationError{Reason: ValidationMalformed, detail: "want a JSON object"}
	}
	// No member of any action is nullable; the generated decoders would read null as absent or empty.
	for _, name := range slices.Sorted(maps.Keys(members)) {
		if string(bytes.TrimSpace(members[name])) == "null" {
			return mailactionsv1.Action{}, &ValidationError{Reason: ValidationMalformed, Field: name, detail: "null"}
		}
	}
	var kind string
	if rawKind, ok := members["kind"]; !ok || !bytes.HasPrefix(bytes.TrimSpace(rawKind), []byte(`"`)) ||
		json.Unmarshal(rawKind, &kind) != nil {
		return mailactionsv1.Action{}, &ValidationError{Reason: ValidationMalformed, Field: "kind", detail: "want a string kind"}
	}
	if _, ok := Entry(kind); !ok {
		return mailactionsv1.Action{}, &ValidationError{Reason: ValidationUnknownAction, Field: "kind", detail: fmt.Sprintf("%q", kind)}
	}
	var action mailactionsv1.Action
	if err := json.Unmarshal(raw, &action); err != nil {
		return mailactionsv1.Action{}, &ValidationError{Reason: ValidationMalformed, detail: err.Error()}
	}
	if err := checkBounds(action); err != nil {
		return mailactionsv1.Action{}, err
	}
	return action, nil
}

func checkBounds(a mailactionsv1.Action) error {
	switch {
	case a.MarkRead != nil:
		return messageIDs(a.MarkRead.MessageIDs, mailactionsv1.MarkReadMessageIDsMinItems, mailactionsv1.MarkReadMessageIDsMaxItems)
	case a.MarkUnread != nil:
		return messageIDs(a.MarkUnread.MessageIDs, mailactionsv1.MarkUnreadMessageIDsMinItems, mailactionsv1.MarkUnreadMessageIDsMaxItems)
	case a.Flag != nil:
		return messageIDs(a.Flag.MessageIDs, mailactionsv1.FlagMessageIDsMinItems, mailactionsv1.FlagMessageIDsMaxItems)
	case a.Unflag != nil:
		return messageIDs(a.Unflag.MessageIDs, mailactionsv1.UnflagMessageIDsMinItems, mailactionsv1.UnflagMessageIDsMaxItems)
	case a.Archive != nil:
		return first(
			messageIDs(a.Archive.MessageIDs, mailactionsv1.ArchiveMessageIDsMinItems, mailactionsv1.ArchiveMessageIDsMaxItems),
			optionalPath("shownIn", a.Archive.ShownIn))
	case a.Unarchive != nil:
		return first(
			messageIDs(a.Unarchive.MessageIDs, mailactionsv1.UnarchiveMessageIDsMinItems, mailactionsv1.UnarchiveMessageIDsMaxItems),
			optionalPath("shownIn", a.Unarchive.ShownIn))
	case a.Move != nil:
		return first(
			messageIDs(a.Move.MessageIDs, mailactionsv1.MoveMessageIDsMinItems, mailactionsv1.MoveMessageIDsMaxItems),
			path("destination", a.Move.Destination),
			optionalPath("shownIn", a.Move.ShownIn))
	case a.Trash != nil:
		return first(
			messageIDs(a.Trash.MessageIDs, mailactionsv1.TrashMessageIDsMinItems, mailactionsv1.TrashMessageIDsMaxItems),
			optionalPath("shownIn", a.Trash.ShownIn))
	case a.Spam != nil:
		return first(
			messageIDs(a.Spam.MessageIDs, mailactionsv1.SpamMessageIDsMinItems, mailactionsv1.SpamMessageIDsMaxItems),
			optionalPath("shownIn", a.Spam.ShownIn))
	case a.NotSpam != nil:
		return first(
			messageIDs(a.NotSpam.MessageIDs, mailactionsv1.NotSpamMessageIDsMinItems, mailactionsv1.NotSpamMessageIDsMaxItems),
			optionalPath("shownIn", a.NotSpam.ShownIn))
	case a.LabelAdd != nil:
		return first(
			messageIDs(a.LabelAdd.MessageIDs, mailactionsv1.LabelAddMessageIDsMinItems, mailactionsv1.LabelAddMessageIDsMaxItems),
			length("labelID", a.LabelAdd.LabelID, mailactionsv1.LabelIDMinLength, mailactionsv1.LabelIDMaxLength))
	case a.LabelRemove != nil:
		return first(
			messageIDs(a.LabelRemove.MessageIDs, mailactionsv1.LabelRemoveMessageIDsMinItems, mailactionsv1.LabelRemoveMessageIDsMaxItems),
			length("labelID", a.LabelRemove.LabelID, mailactionsv1.LabelIDMinLength, mailactionsv1.LabelIDMaxLength))
	}
	return &ValidationError{Reason: ValidationMalformed, detail: "no action variant set"}
}

// first returns the first non-nil error; the arguments are in schema property order.
func first(errs ...error) error {
	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// messageIDs checks a uniqueItems array of message IDs: its count, then each ID's length, then duplicates.
func messageIDs(ids []mailactionsv1.MessageID, minItems, maxItems int) error {
	switch {
	case len(ids) < minItems:
		return &ValidationError{Reason: ValidationTooFew, Field: "messageIDs", detail: fmt.Sprintf("at least %d", minItems)}
	case len(ids) > maxItems:
		return &ValidationError{Reason: ValidationTooMany, Field: "messageIDs", detail: fmt.Sprintf("at most %d", maxItems)}
	}
	seen := make(map[string]bool, len(ids))
	for i, id := range ids {
		field := fmt.Sprintf("messageIDs[%d]", i)
		if err := length(field, id, mailactionsv1.MessageIDMinLength, mailactionsv1.MessageIDMaxLength); err != nil {
			return err
		}
		if seen[id] {
			return &ValidationError{Reason: ValidationDuplicate, Field: field, detail: fmt.Sprintf("%q appears twice", id)}
		}
		seen[id] = true
	}
	return nil
}

func path(field, value string) error {
	return length(field, value, mailactionsv1.MailboxPathMinLength, mailactionsv1.MailboxPathMaxLength)
}

func optionalPath(field string, value *string) error {
	if value == nil {
		return nil
	}
	return path(field, *value)
}

func length(field, value string, minLength, maxLength int) error {
	switch n := utf8.RuneCountInString(value); {
	case n < minLength:
		return &ValidationError{Reason: ValidationTooShort, Field: field, detail: fmt.Sprintf("at least %d characters", minLength)}
	case n > maxLength:
		return &ValidationError{Reason: ValidationTooLong, Field: field, detail: fmt.Sprintf("at most %d characters", maxLength)}
	}
	return nil
}
