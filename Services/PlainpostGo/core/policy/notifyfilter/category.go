package notifyfilter

import (
	"strings"

	"github.com/rivo/uniseg"
)

// Category is SmartCategory's raw value.
type Category string

const (
	CategoryPersonal           Category = "personal"
	CategoryNotification       Category = "notification"
	CategoryNewsletter         Category = "newsletter"
	CategoryReceipt            Category = "receipt"
	CategorySecurity           Category = "security"
	CategoryFinance            Category = "finance"
	CategoryTravel             Category = "travel"
	CategorySupport            Category = "support"
	CategorySocial             Category = "social"
	CategorySystem             Category = "system"
	CategoryInvitation         Category = "invitation"
	CategoryInvitationResponse Category = "invitation_response"
	CategoryUnknown            Category = "unknown"
)

// Classify is SmartCategoryClassifier.classify: the local rules alone. Header
// names and values compare case-insensitively.
func Classify(from, subject string, headers map[string]string, bodyPreview string) Category {
	lowered := make(map[string]string, len(headers))
	for key, value := range headers {
		lowered[lowercased(key)] = lowercased(value)
	}
	sender := lowercased(from)
	subject = lowercased(subject)
	body := lowercased(bodyPreview)

	// Notifications and receipts first: many carry List-Unsubscribe too, which
	// only makes a newsletter when nothing stronger matched.
	if autoSubmitted, ok := lowered["auto-submitted"]; (ok && isAutoSubmitted(autoSubmitted)) || IsNoReply(sender) {
		return CategoryNotification
	}
	if strings.Contains(subject, "receipt") || strings.Contains(subject, "invoice") || strings.Contains(body, "order confirmation") {
		return CategoryReceipt
	}
	if _, ok := lowered["list-unsubscribe"]; ok {
		return CategoryNewsletter
	}
	if precedence, ok := lowered["precedence"]; ok && strings.Contains(precedence, "bulk") {
		return CategoryNewsletter
	}
	if isHumanLike(sender) {
		return CategoryPersonal
	}
	return CategoryUnknown
}

// IsNoReply is AutomatedAddress.isNoReply: no-reply@…, noreply@… and
// notification senders such as notifications@github.com.
func IsNoReply(address string) bool {
	sender := lowercased(address)
	if strings.Contains(sender, "no-reply") || strings.Contains(sender, "noreply") {
		return true
	}
	switch localPart(sender) {
	case "notification", "notifications", "notify", "alerts", "alert":
		return true
	}
	return false
}

// isAutoSubmitted is RFC 3834: "no" is a person's mail; any other value is
// automated.
func isAutoSubmitted(value string) bool {
	value = strings.TrimFunc(value, isWhitespace)
	return value != "" && value != "no"
}

var automatedWords = []string{"news", "newsletter", "support", "billing", "security", "alerts", "notify", "notification", "system"}

func isHumanLike(sender string) bool {
	local := localPart(sender)
	if strings.ContainsAny(local, "-_.") {
		return true
	}
	for _, word := range automatedWords {
		if strings.Contains(local, word) {
			return false
		}
	}
	count := characterCount(local)
	if count < 3 || count > 32 {
		return false
	}
	graphemes := uniseg.NewGraphemes(local)
	for graphemes.Next() {
		if !isAlphabeticCharacter(graphemes.Str()) {
			return false
		}
	}
	return true
}
