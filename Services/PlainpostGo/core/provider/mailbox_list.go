package provider

import (
	"encoding/base64"
	"github.com/allhappy-labs/plainpost/services/core/policy/folders"
	"log/slog"
	"sort"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// mailboxCatalogFromList builds the catalog from LIST responses. One line the
// parser cannot read, a repeated name or a name over the identifier limit is
// skipped and logged on its own, never failing discovery; past maxCatalogRows
// the rest are skipped. Of two selectable mailboxes flagged with the same
// special use, the first keeps it. Logs carry reasons and roles, never names.
func mailboxCatalogFromList(lines []string) MailboxCatalog {
	result := MailboxCatalog{}
	ids := make(map[string]struct{})
	roles := make(map[SpecialUse]struct{})
	skipped := make(map[string]int)
	var repeatedRoles []string
	for _, line := range lines {
		if !strings.HasPrefix(line, "* LIST ") {
			continue
		}
		row, reason := parseListLine(line)
		if reason == "" {
			if _, duplicate := ids[row.ID]; duplicate {
				reason = "duplicate_name"
			} else if len(result.Mailboxes) >= maxCatalogRows {
				reason = "over_mailbox_limit"
			}
		}
		if reason != "" {
			skipped[reason]++
			continue
		}
		if row.Selectable && row.SpecialUse != SpecialUseNone {
			if _, taken := roles[row.SpecialUse]; taken {
				repeatedRoles = append(repeatedRoles, string(row.SpecialUse))
				row.SpecialUse = SpecialUseNone
			} else {
				roles[row.SpecialUse] = struct{}{}
			}
		}
		ids[row.ID] = struct{}{}
		result.Mailboxes = append(result.Mailboxes, row)
	}
	reasons := make([]string, 0, len(skipped))
	for reason := range skipped {
		reasons = append(reasons, reason)
	}
	sort.Strings(reasons)
	for _, reason := range reasons {
		slog.Warn("sync node provider mailbox list line skipped", "reason", reason, "count", skipped[reason])
	}
	for _, role := range repeatedRoles {
		slog.Warn("sync node provider mailbox special use repeated; the first mailbox keeps it", "role", role)
	}
	return result
}

// applyGenericImportedRoles makes a generic account's imported Sent and Trash
// paths authoritative over the server's flags, and reads INBOX as the inbox when
// no mailbox is flagged \Inbox (folders.ApplyImportedRoles, in place).
func applyGenericImportedRoles(catalog MailboxCatalog, profile *GenericProfile) MailboxCatalog {
	var sentID, trashID string
	if profile != nil {
		sentID, trashID = profile.Overrides.SentID, profile.Overrides.TrashID
	}
	folders.ApplyImportedRoles(catalog.Mailboxes, sentID, trashID)
	return catalog
}

// parseList parses one LIST response line; see parseListLine.
func parseList(line string) (ProviderMailboxDescriptor, bool) {
	row, reason := parseListLine(line)
	return row, reason == ""
}

// parseListLine parses one LIST response: a parenthesized flag list, a quoted
// or NIL hierarchy delimiter (kept as Delimiter), then the mailbox name as a quoted string (only \"
// and \\ escapes) or an atom, optionally followed by parenthesized extended
// data (RFC 5258), which is ignored. Discovery reads LIST with every literal
// re-quoted by the wire client. Other callers read it with literals spliced in
// raw, so an unquoted name that is not an atom followed by extended data is
// taken whole, as that literal's content. The ID stays the raw name every
// command needs; the display name is its modified UTF-7 decoding (RFC 3501
// 5.1.3). A non-empty reason says why the line was refused.
func parseListLine(line string) (ProviderMailboxDescriptor, string) {
	const malformed = "malformed"
	rest, ok := strings.CutPrefix(line, "* LIST (")
	if !ok {
		return ProviderMailboxDescriptor{}, malformed
	}
	end := strings.IndexByte(rest, ')')
	if end < 0 {
		return ProviderMailboxDescriptor{}, malformed
	}
	flags := strings.Fields(rest[:end])
	if rest, ok = strings.CutPrefix(rest[end+1:], " "); !ok {
		return ProviderMailboxDescriptor{}, malformed
	}
	var delimiter string
	if len(rest) >= 3 && strings.EqualFold(rest[:3], "NIL") {
		rest = rest[3:]
	} else if delimiter, rest, ok = parseIMAPQuoted(rest); !ok {
		return ProviderMailboxDescriptor{}, malformed
	}
	if rest, ok = strings.CutPrefix(rest, " "); !ok {
		return ProviderMailboxDescriptor{}, malformed
	}
	var id string
	if strings.HasPrefix(rest, `"`) {
		if id, rest, ok = parseIMAPQuoted(rest); !ok || !listExtendedData(rest) {
			return ProviderMailboxDescriptor{}, malformed
		}
	} else if strings.HasPrefix(rest, "{") && strings.HasSuffix(rest, "}") {
		return ProviderMailboxDescriptor{}, "unreadable_literal"
	} else if atom, extended, found := strings.Cut(rest, " "); found && !strings.ContainsAny(atom, `(){"\`) && listExtendedData(" "+extended) {
		id = atom
	} else {
		id = rest
	}
	if id == "" || strings.ContainsAny(id, "\r\n\x00") || !utf8.ValidString(id) {
		return ProviderMailboxDescriptor{}, malformed
	}
	if len(id) > maxIdentifierBytes {
		return ProviderMailboxDescriptor{}, "name_too_long"
	}
	flag := func(name string) bool {
		for _, value := range flags {
			if strings.EqualFold(value, name) {
				return true
			}
		}
		return false
	}
	role := SpecialUseNone
	switch {
	case flag(`\Inbox`):
		role = SpecialUseInbox
	case flag(`\Sent`):
		role = SpecialUseSent
	case flag(`\Trash`):
		role = SpecialUseTrash
	case flag(`\Drafts`):
		role = SpecialUseDrafts
	case flag(`\Junk`):
		role = SpecialUseJunk
	case flag(`\Archive`):
		role = SpecialUseArchive
	case flag(`\All`):
		role = SpecialUseAll
	}
	display := id
	if decoded, ok := decodeModifiedUTF7(id); ok && len(decoded) <= maxIdentifierBytes {
		display = decoded
	}
	return ProviderMailboxDescriptor{ID: id, DisplayName: display, Selectable: !flag(`\Noselect`) && !flag(`\NonExistent`), SpecialUse: role, Delimiter: delimiter}, ""
}

// listExtendedData accepts what may follow a LIST mailbox name: nothing, or a
// space and one balanced parenthesized list (RFC 5258 mbox-list-extended).
func listExtendedData(rest string) bool {
	if rest == "" {
		return true
	}
	rest, ok := strings.CutPrefix(rest, " (")
	if !ok || !strings.HasSuffix(rest, ")") {
		return false
	}
	depth, quoted := 1, false
	for index := 0; index < len(rest); index++ {
		switch character := rest[index]; {
		case quoted && character == '\\':
			index++
		case character == '"':
			quoted = !quoted
		case quoted:
		case character == '(':
			depth++
		case character == ')':
			depth--
			if depth == 0 && index != len(rest)-1 {
				return false
			}
		}
	}
	return depth == 0 && !quoted
}

// decodeModifiedUTF7 decodes an IMAP mailbox name (RFC 3501 5.1.3): printable
// ASCII stands for itself, "&-" is "&", and "&...-" is modified base64 (","
// for "/") of UTF-16BE. ok is false for anything else, such as raw 8-bit
// names, so the caller shows the name as the server sent it.
func decodeModifiedUTF7(value string) (string, bool) {
	if !strings.Contains(value, "&") {
		for index := 0; index < len(value); index++ {
			if value[index] < 0x20 || value[index] > 0x7e {
				return "", false
			}
		}
		return value, true
	}
	var decoded strings.Builder
	for index := 0; index < len(value); {
		character := value[index]
		if character < 0x20 || character > 0x7e {
			return "", false
		}
		if character != '&' {
			decoded.WriteByte(character)
			index++
			continue
		}
		end := strings.IndexByte(value[index+1:], '-')
		if end < 0 {
			return "", false
		}
		encoded := value[index+1 : index+1+end]
		index += end + 2
		if encoded == "" {
			decoded.WriteByte('&')
			continue
		}
		raw, err := base64.RawStdEncoding.DecodeString(strings.ReplaceAll(encoded, ",", "/"))
		if err != nil || len(raw) == 0 || len(raw)%2 != 0 {
			return "", false
		}
		units := make([]uint16, len(raw)/2)
		for unit := range units {
			units[unit] = uint16(raw[2*unit])<<8 | uint16(raw[2*unit+1])
		}
		for unit := 0; unit < len(units); unit++ {
			switch {
			case utf16.IsSurrogate(rune(units[unit])) && units[unit] < 0xdc00 && unit+1 < len(units) && units[unit+1] >= 0xdc00 && units[unit+1] <= 0xdfff:
				unit++
			case utf16.IsSurrogate(rune(units[unit])):
				return "", false
			}
		}
		decoded.WriteString(string(utf16.Decode(units)))
	}
	return decoded.String(), true
}
