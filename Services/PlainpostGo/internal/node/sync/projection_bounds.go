package sync

import (
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
)

// The projection keeps what fits the stored bounds instead of failing a page
// on one message whose header is longer than the projection keeps. These
// per-item overheads overestimate PostgreSQL's JSONB encoding of one array
// element, so a clamped list always passes its pg_column_size CHECK.
const (
	jsonAddressOverhead = 64
	jsonStringOverhead  = 16
	jsonLabelOverhead   = 64
	jsonArraySlack      = 1024
	jsonListBudget      = mail.MaxJSONColumnBytes - jsonArraySlack
)

// truncateUTF8 makes value valid UTF-8 without NUL (PostgreSQL text refuses
// both; a header in an unknown charset can carry either) and cuts it to at
// most limit bytes on a rune boundary.
func truncateUTF8(value string, limit int) string {
	if !utf8.ValidString(value) {
		value = strings.ToValidUTF8(value, "\uFFFD")
	}
	if strings.IndexByte(value, 0) >= 0 {
		value = strings.ReplaceAll(value, "\x00", "")
	}
	if len(value) <= limit {
		return value
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(value[cut]) {
		cut--
	}
	return value[:cut]
}

// boundedAddress clamps one address to the stored bounds; ok is false when
// its mailbox cannot be stored at all.
func boundedAddress(address provider.Address) (mail.Address, bool) {
	if address.Mailbox == "" || len(address.Mailbox) > mail.MaxAddressPartBytes {
		return mail.Address{}, false
	}
	mailbox := truncateUTF8(address.Mailbox, mail.MaxAddressPartBytes)
	if mailbox != address.Mailbox {
		// A mailbox that is not valid text cannot be stored or replied to.
		return mail.Address{}, false
	}
	return mail.Address{DisplayName: truncateUTF8(address.DisplayName, mail.MaxAddressPartBytes), Mailbox: mailbox}, true
}

// boundedAddresses keeps the leading addresses that fit the list's count and
// JSONB size bounds. It never returns nil.
func boundedAddresses(addresses []provider.Address) []mail.Address {
	result := make([]mail.Address, 0, min(len(addresses), mail.MaxListEntries))
	used := 0
	for _, address := range addresses {
		value, ok := boundedAddress(address)
		if !ok {
			continue
		}
		size := jsonAddressOverhead + len(value.DisplayName) + len(value.Mailbox)
		if len(result) == mail.MaxListEntries || used+size > jsonListBudget {
			break
		}
		used += size
		result = append(result, value)
	}
	return result
}

// boundedMessageIDs keeps the leading identifiers that fit an In-Reply-To or
// References list.
func boundedMessageIDs(values []string) []string {
	result := make([]string, 0, min(len(values), mail.MaxListEntries))
	used := 0
	for _, value := range values {
		if len(value) == 0 || len(value) > mail.MaxRFCMessageIDBytes || truncateUTF8(value, len(value)) != value {
			continue
		}
		size := jsonStringOverhead + len(value)
		if len(result) == mail.MaxListEntries || used+size > jsonListBudget {
			break
		}
		used += size
		result = append(result, value)
	}
	return result
}

// boundedRFCMessageID drops a Message-ID the rfc_message_id CHECK refuses.
func boundedRFCMessageID(value string) string {
	if len(value) < mail.MinRFCMessageIDBytes || len(value) > mail.MaxRFCMessageIDBytes || truncateUTF8(value, len(value)) != value {
		return ""
	}
	return value
}

// boundedLabels keeps, in the canonical ID order a membership requires and
// without repeats, the leading labels that fit the label bounds.
func boundedLabels(labels []provider.ProviderLabel) []mail.ProviderLabel {
	sorted := append([]provider.ProviderLabel(nil), labels...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].ID < sorted[j].ID })
	result := make([]mail.ProviderLabel, 0, min(len(sorted), mail.MaxListEntries))
	used := 0
	for index, label := range sorted {
		if index > 0 && sorted[index-1].ID == label.ID {
			continue
		}
		if len(label.ID) == 0 || len(label.ID) > mail.MaxLabelIDBytes || truncateUTF8(label.ID, len(label.ID)) != label.ID {
			continue
		}
		value := mail.ProviderLabel{ID: label.ID, DisplayName: truncateUTF8(label.DisplayName, mail.MaxLabelNameBytes)}
		size := jsonLabelOverhead + len(value.ID) + len(value.DisplayName)
		if len(result) == mail.MaxListEntries || used+size > jsonListBudget {
			break
		}
		used += size
		result = append(result, value)
	}
	return result
}
