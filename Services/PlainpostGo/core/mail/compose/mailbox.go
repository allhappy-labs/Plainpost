package compose

import (
	"encoding/base64"
	"strings"
	"unicode"
)

// Mailbox is an address and the display name written beside it (empty Name: none).
type Mailbox struct {
	Address string
	Name    *string
}

// atomCharacters is RFC 5322 atext plus the space between words (MailboxHeaderFormat.atomCharacters).
const atomCharacters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!#$%&'*+-/=?^_`{|}~ "

// specials are the characters that make the composer's form quote a name.
const specials = "()<>[]:;@\\,.\""

// CleanedName is MailboxHeaderFormat.cleanedName: control and format characters and line breaks become spaces,
// whitespace runs collapse to one space, and the ends are trimmed.
func CleanedName(name string) string {
	spaced := strings.Map(func(r rune) rune {
		if isControlCharacters(r) || isNewlines(r) {
			return ' '
		}
		return r
	}, name)
	// split(whereSeparator: \.isWhitespace): a Character is whitespace when its first scalar is White_Space.
	var words []string
	var current strings.Builder
	for _, cluster := range graphemes(spaced) {
		first := []rune(cluster)[0]
		if unicode.Is(unicode.White_Space, first) {
			if current.Len() > 0 {
				words = append(words, current.String())
				current.Reset()
			}
			continue
		}
		current.WriteString(cluster)
	}
	if current.Len() > 0 {
		words = append(words, current.String())
	}
	return strings.Join(words, " ")
}

// QuotedIfNeeded is MailboxHeaderFormat.quotedIfNeeded: atoms as they are, else a quoted string.
func QuotedIfNeeded(name string) string {
	if name != "" && !strings.ContainsFunc(name, func(r rune) bool { return !strings.ContainsRune(atomCharacters, r) }) {
		return name
	}
	return quoted(name)
}

func quoted(name string) string {
	escaped := strings.ReplaceAll(strings.ReplaceAll(name, "\\", "\\\\"), "\"", "\\\"")
	return "\"" + escaped + "\""
}

func needsQuoting(name string) bool {
	for _, cluster := range graphemes(name) {
		if len(cluster) == 1 && strings.Contains(specials, cluster) {
			return true
		}
	}
	return false
}

// usableName is the cleaned name, or false when there is none: empty, or the address again (any case).
func usableName(address string, name *string) (string, bool) {
	if name == nil {
		return "", false
	}
	cleaned := CleanedName(*name)
	if cleaned == "" || swiftEqual(lowercased(cleaned), lowercased(address)) {
		return "", false
	}
	return cleaned, true
}

// DisplayForm is MailboxHeaderFormat.displayForm, the composer's text: `Jane Doe <j@x>`, `"Doe, Jane" <j@x>`, or
// the bare address.
func DisplayForm(address string, name *string) string {
	cleaned, ok := usableName(address, name)
	if !ok {
		return address
	}
	if needsQuoting(cleaned) {
		cleaned = quoted(cleaned)
	}
	return cleaned + " <" + address + ">"
}

// HeaderMailbox is MailboxHeaderFormat.headerMailbox: the bare address, or the name (quoted when it holds specials,
// RFC 2047 words when it isn't ASCII) and `<address>`.
func HeaderMailbox(address string, name *string) string {
	cleaned, ok := usableName(address, name)
	if !ok {
		return address
	}
	if isASCII(cleaned) {
		return QuotedIfNeeded(cleaned) + " <" + address + ">"
	}
	return strings.Join(EncodedWords(cleaned), " ") + " <" + address + ">"
}

// AddressListLines is MailboxHeaderFormat.addressListLines: a To or Cc header, one line unless it has names and
// passes 78 bytes, then folded between words.
func AddressListLines(header string, mailboxes []Mailbox) []string {
	entries := make([]string, len(mailboxes))
	unnamed := true
	for i, mailbox := range mailboxes {
		entries[i] = HeaderMailbox(mailbox.Address, mailbox.Name)
		if entries[i] != mailbox.Address {
			unnamed = false
		}
	}
	single := header + ": " + strings.Join(entries, ", ")
	if unnamed || len(single) <= 78 {
		return []string{single}
	}
	var lines []string
	start := header + ":"
	current := start
	for index, entry := range entries {
		piece := entry
		if index < len(entries)-1 {
			piece += ","
		}
		for _, word := range strings.Split(piece, " ") {
			if current != start && len(current)+1+len(word) > 78 {
				lines = append(lines, current)
				current = " " + word
			} else {
				current += " " + word
			}
		}
	}
	return append(lines, current)
}

// Parts is MailboxHeaderFormat.parts(of:): `Name <address>` (the name unquoted) or a bare address.
func Parts(value string) Mailbox {
	trimmed := trimSwift(value, isWhitespacesAndNewlines)
	chars := graphemes(trimmed)
	if len(chars) == 0 || chars[len(chars)-1] != ">" {
		return Mailbox{Address: trimmed}
	}
	open := -1
	for i := len(chars) - 1; i >= 0; i-- {
		if chars[i] == "<" {
			open = i
			break
		}
	}
	if open < 0 {
		return Mailbox{Address: trimmed}
	}
	address := trimSwift(strings.Join(chars[open+1:len(chars)-1], ""), isWhitespaces)
	name := trimSwift(strings.Join(chars[:open], ""), isWhitespaces)
	nameChars := graphemes(name)
	if len(nameChars) >= 2 && nameChars[0] == "\"" && nameChars[len(nameChars)-1] == "\"" {
		var unquoted strings.Builder
		escaped := false
		for _, c := range nameChars[1 : len(nameChars)-1] {
			if escaped || c != "\\" {
				unquoted.WriteString(c)
				escaped = false
			} else {
				escaped = true
			}
		}
		name = unquoted.String()
	}
	if address == "" {
		return Mailbox{Address: trimmed}
	}
	if name == "" {
		return Mailbox{Address: address}
	}
	return Mailbox{Address: address, Name: &name}
}

// EncodedWords is MailboxHeaderFormat.encodedWords: RFC 2047 B-encoded UTF-8 words of at most 45 bytes of text
// (75 characters), a Character never split across two words.
func EncodedWords(value string) []string {
	return encodeWords(value, 45, 45)
}

// encodeWords splits value's Characters into chunks of at most firstLimit bytes for the first word and limit after
// (a Character longer than the limit gets a word of its own).
func encodeWords(value string, firstLimit, limit int) []string {
	var words []string
	var chunk []byte
	for _, cluster := range graphemes(value) {
		max := limit
		if len(words) == 0 {
			max = firstLimit
		}
		if len(chunk) > 0 && len(chunk)+len(cluster) > max {
			words = append(words, "=?UTF-8?B?"+base64.StdEncoding.EncodeToString(chunk)+"?=")
			chunk = nil
		}
		chunk = append(chunk, cluster...)
	}
	if len(chunk) > 0 {
		words = append(words, "=?UTF-8?B?"+base64.StdEncoding.EncodeToString(chunk)+"?=")
	}
	return words
}
