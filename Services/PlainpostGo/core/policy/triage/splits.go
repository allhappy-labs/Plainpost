// Package triage is the deterministic part of Smart Inbox triage as pure policy, ported from Swift
// (Sources/PlainpostCore/{InboxSplits,MuteRules,BlockRules,NotificationMailFilterRecord+Splits}.swift):
//   - Inbox splits: validation as a split is saved (ValidateSplit), and the plan that puts an Inbox message in one tab
//     (Plan: a returned reminder, sender overrides, "written in", then the splits in order);
//   - Mute and Block: the rule factories, which rules are mutes or blocks, and the indexes that find the rule muting
//     or blocking a conversation or sender;
//   - the notification extension's record from the splits (NotificationRecord).
//
// Everything here is stateless: the store passes the definitions in, the host's inline ones or, since phase 6
// (P6-u2), the core's stored ones, whose user-record forms userrecords.go reads and writes.
// Protocol/smart-inbox-rules-v1 pins it against Swift (split-validation, split-assignment, mute, block,
// notification-record).
package triage

import (
	"errors"
	"slices"
	"strings"
)

// ImportantID is the fixed first tab's ID. It has no stored split.
const ImportantID = "important"

// AllID is the whole Inbox's tab (InboxSplitID.all): every Inbox conversation, whatever split it sorts into. It has
// no stored split and is never a plan tab; SplitCounts reports its count after the tabs'.
const AllID = "all"

// Split limits, InboxSplit.maximumTitleLength and maximumCriteria.
const (
	MaximumTitleLength = 32
	MaximumCriteria    = 8
)

// Source kinds.
const (
	SourceCategory = "category"
	SourceLabel    = "label"
	SourceFilter   = "filter"
)

// FilterField is InboxSplitFilterField.
type FilterField string

const (
	FieldSender          FilterField = "sender"
	FieldDomain          FilterField = "domain"
	FieldRecipient       FilterField = "recipient"
	FieldSubjectContains FilterField = "subjectContains"
	FieldLabel           FilterField = "label"
	FieldQuery           FilterField = "query"
)

// Criterion is one filter criterion.
type Criterion struct {
	Field FilterField `json:"field"`
	Value string      `json:"value"`
}

// Source is what a split claims: a category set (Kind category, Categories), a Smart Inbox label (Kind label,
// LabelID), or a filter whose criteria must all match (Kind filter, Criteria). Categories are a set: duplicates are
// one, and a validated split lists them sorted.
type Source struct {
	Kind       string      `json:"kind"`
	Categories []string    `json:"categories,omitempty"`
	LabelID    string      `json:"labelID,omitempty"`
	Criteria   []Criterion `json:"criteria,omitempty"`
}

func (source Source) isCategory() bool { return source.Kind == SourceCategory }

func (source Source) hasCategory(category string) bool {
	return slices.Contains(source.Categories, category)
}

// Split is an Inbox split. Position orders the tabs (then ID); AlsoShowInImportant keeps its mail in Important too.
type Split struct {
	ID                  string  `json:"id"`
	Title               string  `json:"title"`
	Source              Source  `json:"source"`
	Position            float64 `json:"position"`
	AlsoShowInImportant bool    `json:"alsoShowInImportant"`
}

// Readable reports whether this build can read the split in full: a source kind it knows, and every category and
// filter field one it knows. A split it can't read is absent everywhere (P5-T2a), as the host leaves out a stored
// split whose payload doesn't decode: no tab, none of its mail, and a sender pinned to it isn't pinned, as with a
// deleted split. smart-inbox-rules-v1's split-assignment and notification-record cases pin it on both sides.
func Readable(split Split) bool {
	switch split.Source.Kind {
	case SourceCategory:
		for _, category := range split.Source.Categories {
			if !slices.Contains(Categories, category) {
				return false
			}
		}
		return true
	case SourceLabel:
		return true
	case SourceFilter:
		for _, criterion := range split.Source.Criteria {
			switch criterion.Field {
			case FieldSender, FieldDomain, FieldRecipient, FieldSubjectContains, FieldLabel, FieldQuery:
			default:
				return false
			}
		}
		return true
	}
	return false
}

// ValidationError is InboxSplitValidationError: Code, and Field for invalidCriterion.
type ValidationError struct {
	Code  string
	Field FilterField
}

func (e *ValidationError) Error() string {
	if e.Field != "" {
		return "triage: split is invalid: " + e.Code + " (" + string(e.Field) + ")"
	}
	return "triage: split is invalid: " + e.Code
}

// Validation codes.
const (
	CodeMissingTitle     = "missingTitle"
	CodeTitleTooLong     = "titleTooLong"
	CodeReservedID       = "reservedID"
	CodeEmptyCategories  = "emptyCategories"
	CodeNoCriteria       = "noCriteria"
	CodeTooManyCriteria  = "tooManyCriteria"
	CodeInvalidCriterion = "invalidCriterion"
	codeUnknownSource    = "unknownSource"
	codeUnknownField     = "unknownField"
)

// QueryCheck reports whether a `query:` criterion's text parses as a search query. Search's grammar lives in its own
// package (core/policy/searchquery); the caller passes its check, so triage doesn't depend on search.
type QueryCheck func(query string) bool

// ValidateSplit is InboxSplit.validated: the split as it's saved, with a trimmed title, its categories sorted and
// deduplicated, and normalised filter values (ValidateCriterion), or why it's refused. The ID is checked first, then
// the title, then the source. A nil parsesQuery refuses every query criterion.
func ValidateSplit(split Split, parsesQuery QueryCheck) (Split, error) {
	if split.ID == ImportantID {
		return Split{}, &ValidationError{Code: CodeReservedID}
	}
	title := trim(split.Title)
	if title == "" {
		return Split{}, &ValidationError{Code: CodeMissingTitle}
	}
	if characterCount(title) > MaximumTitleLength {
		return Split{}, &ValidationError{Code: CodeTitleTooLong}
	}
	source, err := validateSource(split.Source, parsesQuery)
	if err != nil {
		return Split{}, err
	}
	split.Title = title
	split.Source = source
	return split, nil
}

func validateSource(source Source, parsesQuery QueryCheck) (Source, error) {
	switch source.Kind {
	case SourceCategory:
		if len(source.Categories) == 0 {
			return Source{}, &ValidationError{Code: CodeEmptyCategories}
		}
		categories := slices.Clone(source.Categories)
		slices.Sort(categories)
		return Source{Kind: SourceCategory, Categories: slices.Compact(categories)}, nil
	case SourceLabel:
		return Source{Kind: SourceLabel, LabelID: source.LabelID}, nil
	case SourceFilter:
		if len(source.Criteria) == 0 {
			return Source{}, &ValidationError{Code: CodeNoCriteria}
		}
		if len(source.Criteria) > MaximumCriteria {
			return Source{}, &ValidationError{Code: CodeTooManyCriteria}
		}
		criteria := make([]Criterion, 0, len(source.Criteria))
		for _, criterion := range source.Criteria {
			validated, err := ValidateCriterion(criterion, parsesQuery)
			if err != nil {
				return Source{}, err
			}
			criteria = append(criteria, validated)
		}
		return Source{Kind: SourceFilter, Criteria: criteria}, nil
	}
	return Source{}, &ValidationError{Code: codeUnknownSource}
}

// ValidateCriterion is InboxSplit.validatedCriterion: a sender or recipient is NormalizedAddress and must be
// IsPlausibleAddress; a domain is trimmed and lowercased, without "@", and plausible; subject text, a label and a query
// are trimmed and not empty, and a query must parse.
func ValidateCriterion(criterion Criterion, parsesQuery QueryCheck) (Criterion, error) {
	trimmed := trim(criterion.Value)
	invalid := &ValidationError{Code: CodeInvalidCriterion, Field: criterion.Field}
	var value string
	switch criterion.Field {
	case FieldSender, FieldRecipient:
		value = NormalizedAddress(trimmed)
		if !IsPlausibleAddress(value) {
			return Criterion{}, invalid
		}
	case FieldDomain:
		value = lowercased(trimmed)
		if containsCharacter(value, "@") || !isPlausibleDomain(value) {
			return Criterion{}, invalid
		}
	case FieldSubjectContains, FieldLabel:
		value = trimmed
		if value == "" {
			return Criterion{}, invalid
		}
	case FieldQuery:
		value = trimmed
		if value == "" || parsesQuery == nil || !parsesQuery(value) {
			return Criterion{}, invalid
		}
	default:
		return Criterion{}, &ValidationError{Code: codeUnknownField, Field: criterion.Field}
	}
	return Criterion{Field: criterion.Field, Value: value}, nil
}

// IsPlausibleAddress is the sender criterion's rule, which sender overrides share: one "@", a local part without
// whitespace, and a dotted domain. value is NormalizedAddress.
func IsPlausibleAddress(value string) bool {
	clusters := characters(value)
	at := firstCharacter(clusters, 0, "@")
	if at < 0 || firstCharacter(clusters, at+1, "@") >= 0 {
		return false
	}
	local := strings.Join(clusters[:at], "")
	return local != "" && !containsWhitespace(local) && isPlausibleDomain(strings.Join(clusters[at+1:], ""))
}

func isPlausibleDomain(value string) bool {
	return value != "" && containsCharacter(value, ".") && !hasPrefix(value, ".") && !hasSuffix(value, ".") &&
		!containsWhitespace(value)
}

// IsValidationError reports whether err is a split refusal (as opposed to a malformed request).
func IsValidationError(err error) bool {
	var validation *ValidationError
	return errors.As(err, &validation)
}
