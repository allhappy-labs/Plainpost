// Package notifyfilter is the mail core's copy of the iPhone's new-mail alert filter
// (Sources/PlainpostAccountProtocol/NotificationMailFilter.swift and
// Sources/PlainpostMailClassifier/SmartCategory.swift). A recipient iPhone
// uploads its filter as a notification_filter.v1 user record; the producer
// asks ShouldAlert before it seals a new-mail push for that device, so mail the
// phone would not alert on is never pushed at all.
//
// The two copies must decide alike: Protocol/node-notification-v1/fixtures/
// mail-filter-v1.json holds the vectors both test suites read. Anything the
// filter can't decide alerts: no record, an account the record doesn't name, a
// reply or forward, mail the rules call unknown.
package notifyfilter

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// RecordKind is the user record kind an iPhone uploads its filter as, one
// record per device: the record ID is the device's ID, the one the Node pushes
// to.
const RecordKind = "notification_filter.v1"

// Policy is one account's alert choice on a device.
type Policy string

const (
	PolicyImportant Policy = "important"
	PolicyAll       Policy = "all"
	PolicyNone      Policy = "none"
)

// Account is one account's filter: its policy and what takes mail out of its
// Important (the splits' categories and sender pins).
type Account struct {
	Policy Policy
	// ClaimingCategories are category raw values a split takes out of Important.
	ClaimingCategories map[string]struct{}
	// PinnedImportant are canonical senders pinned to Important.
	PinnedImportant map[string]struct{}
	// PinnedElsewhere are canonical senders pinned to a split Important doesn't show.
	PinnedElsewhere map[string]struct{}
}

// Record is a device's filter: each account's, by canonical address.
type Record struct {
	Accounts map[string]Account
}

// ErrInvalidRecord is a payload the phone's decoder would refuse too.
var ErrInvalidRecord = errors.New("mailfilter: notification filter record is invalid")

type wireAccount struct {
	Policy             *string   `json:"policy"`
	ClaimingCategories *[]string `json:"claimingCategories"`
	PinnedImportant    *[]string `json:"pinnedImportant"`
	PinnedElsewhere    *[]string `json:"pinnedElsewhere"`
}

type wireRecord struct {
	Accounts *map[string]wireAccount `json:"accounts"`
}

// Decode reads a payload as the phone's JSONDecoder reads a
// NotificationMailFilterRecord: every field present and non-null, a known
// policy, string arrays; unknown fields are ignored.
func Decode(payload []byte) (Record, error) {
	if !json.Valid(payload) {
		return Record{}, ErrInvalidRecord
	}
	var wire wireRecord
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if err := decoder.Decode(&wire); err != nil || wire.Accounts == nil {
		return Record{}, ErrInvalidRecord
	}
	record := Record{Accounts: make(map[string]Account, len(*wire.Accounts))}
	for address, account := range *wire.Accounts {
		if account.Policy == nil || account.ClaimingCategories == nil || account.PinnedImportant == nil || account.PinnedElsewhere == nil {
			return Record{}, ErrInvalidRecord
		}
		policy := Policy(*account.Policy)
		switch policy {
		case PolicyImportant, PolicyAll, PolicyNone:
		default:
			return Record{}, ErrInvalidRecord
		}
		record.Accounts[address] = Account{
			Policy:             policy,
			ClaimingCategories: set(*account.ClaimingCategories),
			PinnedImportant:    set(*account.PinnedImportant),
			PinnedElsewhere:    set(*account.PinnedElsewhere),
		}
	}
	return record, nil
}

func set(values []string) map[string]struct{} {
	result := make(map[string]struct{}, len(values))
	for _, value := range values {
		result[value] = struct{}{}
	}
	return result
}

// Facts are what a new-mail push carries that the filter reads.
type Facts struct {
	AccountAddress  string
	FromAddress     string
	Subject         string
	Preview         string
	ListUnsubscribe bool
	// PrecedenceBulk and AutoSubmitted are always false for a Node push: the
	// Node keeps neither header, as on the phone.
	PrecedenceBulk bool
	AutoSubmitted  bool
}

// ShouldAlert is NotificationMailFilter.shouldAlert. A nil record alerts.
func ShouldAlert(facts Facts, record *Record) bool {
	if record == nil {
		return true
	}
	account, ok := record.Accounts[Canonical(facts.AccountAddress)]
	if !ok {
		return true
	}
	switch account.Policy {
	case PolicyNone:
		return false
	case PolicyAll:
		return true
	}
	sender := Canonical(facts.FromAddress)
	if _, ok := account.PinnedImportant[sender]; ok {
		return true
	}
	if _, ok := account.PinnedElsewhere[sender]; ok {
		return false
	}
	if IsReplyOrForward(facts.Subject) {
		return true
	}
	headers := map[string]string{}
	if facts.ListUnsubscribe {
		headers["List-Unsubscribe"] = "yes"
	}
	if facts.PrecedenceBulk {
		headers["Precedence"] = "bulk"
	}
	if facts.AutoSubmitted {
		headers["Auto-Submitted"] = "auto-generated"
	}
	category := Classify(facts.FromAddress, facts.Subject, headers, facts.Preview)
	if category == CategoryUnknown {
		return true
	}
	_, claimed := account.ClaimingCategories[string(category)]
	return !claimed
}

var replyPrefixes = []string{"re:", "fwd:", "fw:", "aw:", "wg:", "sv:", "vs:"}

// IsReplyOrForward is "Re:", "Fwd:" and their German, Swedish and Finnish
// forms, in any case.
func IsReplyOrForward(subject string) bool {
	trimmed := lowercased(strings.TrimFunc(subject, isWhitespaceOrNewline))
	for _, prefix := range replyPrefixes {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// Canonical is NotificationMailFilter.canonical: the address inside any
// "Name <…>", lowercased, and a Gmail address without its dots and +tag, at
// gmail.com.
func Canonical(value string) string {
	address := strings.TrimFunc(value, isWhitespaceOrNewline)
	if start := strings.LastIndex(address, "<"); start >= 0 {
		if end := strings.Index(address[start+1:], ">"); end >= 0 {
			address = strings.TrimFunc(address[start+1:start+1+end], isWhitespaceOrNewline)
		}
	}
	address = lowercased(address)
	at := strings.LastIndex(address, "@")
	if at < 0 {
		return address
	}
	domain := address[at+1:]
	if domain != "gmail.com" && domain != "googlemail.com" {
		return address
	}
	local := address[:at]
	if plus := strings.Index(local, "+"); plus >= 0 {
		local = local[:plus]
	}
	return strings.ReplaceAll(local, ".", "") + "@gmail.com"
}

// isWhitespaceOrNewline is Apple Foundation's CharacterSet.whitespacesAndNewlines:
// isWhitespace, U+000A–U+000D, U+0085, U+2028 and U+2029.
func isWhitespaceOrNewline(r rune) bool {
	return isWhitespace(r) || (r >= 0x0A && r <= 0x0D) || r == 0x85 || r == 0x2028 || r == 0x2029
}

// isWhitespace is Apple Foundation's CharacterSet.whitespaces: Zs, tab and
// U+200B ZERO WIDTH SPACE. U+200B is Cf, not Zs, but CoreFoundation's set
// still holds it (checked on macOS 27 by enumerating the set), so the iPhone
// trims it and the core must too.
func isWhitespace(r rune) bool {
	return r == '\t' || r == 0x200B || unicode.Is(unicode.Zs, r)
}

// lowercased is Swift's String.lowercased(): each scalar's full lowercase
// mapping, without context. The one unconditional full mapping simple case
// mapping lacks is U+0130 (İ), which lowercases to "i̇".
func lowercased(value string) string {
	if !strings.ContainsRune(value, 'İ') {
		return strings.ToLower(value)
	}
	var builder strings.Builder
	builder.Grow(len(value) + 2)
	for _, r := range value {
		if r == 'İ' {
			builder.WriteString("i̇")
			continue
		}
		builder.WriteRune(unicode.ToLower(r))
	}
	return builder.String()
}

// localPart is Swift's `value.split(separator: "@", maxSplits: 1).first ??
// value`: the first non-empty run before an "@" (empty runs are left out),
// else the whole value.
func localPart(value string) string {
	for _, part := range strings.Split(value, "@") {
		if part != "" {
			return part
		}
	}
	return value
}

// isAlphabeticCharacter is Swift's Character.isLetter: the Alphabetic property
// of the character's first scalar.
func isAlphabeticCharacter(cluster string) bool {
	r, _ := utf8.DecodeRuneInString(cluster)
	return unicode.IsLetter(r) || unicode.Is(unicode.Nl, r) || unicode.Is(unicode.Other_Alphabetic, r)
}

// characterCount counts characters (extended grapheme clusters), as Swift's
// String.count does.
func characterCount(value string) int {
	return uniseg.GraphemeClusterCount(value)
}
