package notification

import (
	"html"
	"regexp"
	"strings"
	"unicode"
)

var plainTextRemoteBlock = regexp.MustCompile(`(?is)<script[^>]*>.*?</script\s*>|<style[^>]*>.*?</style\s*>`)

// PlainText reduces mail-derived or feature-supplied text to a one-line plain
// preview: remote blocks, markup and quoted history are removed.
func PlainText(value string) string {
	value = plainTextRemoteBlock.ReplaceAllString(value, " ")
	// Quoted history is removed only for common, unambiguous markers. A plain
	// sentence beginning with "On" is retained unless it has the mail-client
	// attribution suffix.
	lines := strings.Split(strings.ReplaceAll(value, "\r\n", "\n"), "\n")
	kept := lines[:0]
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(trimmed, ">") || strings.HasPrefix(lower, "-----original message-----") || (strings.HasPrefix(lower, "on ") && strings.Contains(lower, " wrote:")) {
			break
		}
		kept = append(kept, line)
	}
	value = strings.Join(kept, "\n")
	var builder strings.Builder
	inTag := false
	for _, character := range value {
		switch character {
		case '<':
			inTag = true
		case '>':
			// A tag boundary separates words, as a line break does.
			inTag = false
			builder.WriteRune(' ')
		default:
			if inTag {
				continue
			}
			if unicode.IsSpace(character) {
				builder.WriteRune(' ')
			} else if !unicode.IsControl(character) && (!unicode.Is(unicode.Cf, character) || character == '\u200c' || character == '\u200d') && character != '\u200b' && character != '\ufeff' {
				builder.WriteRune(character)
			}
		}
	}
	return strings.Join(strings.Fields(html.UnescapeString(builder.String())), " ")
}
