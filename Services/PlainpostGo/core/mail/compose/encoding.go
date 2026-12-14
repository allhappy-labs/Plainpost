package compose

import (
	"encoding/base64"
	"strconv"
	"strings"
	"unicode/utf8"
)

// How Render writes a part's content and an attachment's name (Swift OutgoingMIMEEncoding), so every line of the
// message is CRLF-terminated, at most 998 characters and 7-bit: it goes out the same over SMTP without SMTPUTF8 or
// 8BITMIME (Purelymail), into IMAP APPEND and to Graph.
//
//   - Text (text/plain, text/html): CRLF, CR or LF line endings become CRLF. Pure ASCII with every line at most 998
//     bytes and no NUL is 7bit, as written; anything else quoted-printable (RFC 2045 6.7), lines at most 76.
//   - Attachments: base64 in lines of 76 characters (RFC 2045 6.8).
//   - Attachment names: printable ASCII stays a quoted name= / filename=. Any other name goes as Thunderbird and
//     Apple Mail send it: filename*=UTF-8''… (RFC 2231, filename*0*= continuations past 78 characters) on
//     Content-Disposition, and RFC 2047 encoded words in the Content-Type name= for clients without RFC 2231.

const maxLineBytes = 998

const upperHex = "0123456789ABCDEF"

// textPart is the Content-Transfer-Encoding value and the encoded body of a UTF-8 text part.
func textPart(text string) (transferEncoding, body string) {
	lines := normalizedLines(text)
	sevenBit := true
	for _, line := range lines {
		if len(line) > maxLineBytes {
			sevenBit = false
			break
		}
		for i := 0; i < len(line); i++ {
			if line[i] == 0 || line[i] > 127 {
				sevenBit = false
				break
			}
		}
	}
	if sevenBit {
		return "7bit", strings.Join(lines, "\r\n")
	}
	encoded := make([]string, len(lines))
	for i, line := range lines {
		encoded[i] = quotedPrintableLine(line)
	}
	return "quoted-printable", strings.Join(encoded, "\r\n")
}

// normalizedLines is text split at each CRLF, CR or LF.
func normalizedLines(text string) []string {
	var lines []string
	start := 0
	for i := 0; i < len(text); i++ {
		if text[i] != '\r' && text[i] != '\n' {
			continue
		}
		lines = append(lines, text[start:i])
		if text[i] == '\r' && i+1 < len(text) && text[i+1] == '\n' {
			i++
		}
		start = i + 1
	}
	return append(lines, text[start:])
}

// quotedPrintableLine is one line as quoted-printable: = and bytes outside printable ASCII as =XX, a space or tab
// ending the line too, and soft breaks (= CRLF) so no encoded line passes 76 characters. An =XX never splits.
func quotedPrintableLine(line string) string {
	var out strings.Builder
	length := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		var token string
		switch {
		case (c == ' ' || c == '\t') && i < len(line)-1:
			token = string(c)
		case c >= 33 && c <= 126 && c != '=':
			token = string(c)
		default:
			token = string([]byte{'=', upperHex[c>>4], upperHex[c&0x0F]})
		}
		if length+len(token) > 75 {
			out.WriteString("=\r\n")
			length = 0
		}
		out.WriteString(token)
		length += len(token)
	}
	return out.String()
}

// base64Lines is data as base64 in CRLF-separated lines of 76 characters.
func base64Lines(data []byte) string {
	encoded := base64.StdEncoding.EncodeToString(data)
	var lines []string
	for start := 0; start < len(encoded); start += 76 {
		end := start + 76
		if end > len(encoded) {
			end = len(encoded)
		}
		lines = append(lines, encoded[start:end])
	}
	return strings.Join(lines, "\r\n")
}

// attachmentHeaders is an attachment part's Content-Type and Content-Disposition lines.
func attachmentHeaders(mimeType, filename string) (contentType, disposition []string) {
	printable := true
	for i := 0; i < len(filename); i++ {
		if filename[i] < 32 || filename[i] > 126 {
			printable = false
			break
		}
	}
	if printable {
		quoted := strings.ReplaceAll(strings.ReplaceAll(filename, `\`, `\\`), `"`, `\"`)
		return []string{"Content-Type: " + mimeType + `; name="` + quoted + `"`},
			[]string{`Content-Disposition: attachment; filename="` + quoted + `"`}
	}
	// ` name="` is 7 characters: a first word of 42 bytes (68 characters) and the closing quote keep the line within
	// 78; later lines are a space, a 72-character word and the quote.
	words := encodeWords(filename, 42, 45)
	contentType = []string{"Content-Type: " + mimeType + ";"}
	for i, word := range words {
		prefix, suffix := " ", ""
		if i == 0 {
			prefix = ` name="`
		}
		if i == len(words)-1 {
			suffix = `"`
		}
		contentType = append(contentType, prefix+word+suffix)
	}
	return contentType, append([]string{"Content-Disposition: attachment;"}, extendedParameterLines("filename", filename)...)
}

// extendedParameterLines is the RFC 2231 extended parameter name* (UTF-8, no language), percent-encoded, or
// name*0*=, name*1*=, … continuations when one line would pass 78 characters. A character's %XX bytes never split
// across lines, so each segment is whole UTF-8 for decoders that read them one by one.
func extendedParameterLines(name, value string) []string {
	var tokens []string
	for i := 0; i < len(value); {
		_, size := utf8.DecodeRuneInString(value[i:])
		var token strings.Builder
		for _, c := range []byte(value[i : i+size]) {
			if c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0 {
				token.WriteByte(c)
			} else {
				token.Write([]byte{'%', upperHex[c>>4], upperHex[c&0x0F]})
			}
		}
		tokens = append(tokens, token.String())
		i += size
	}
	const charset = "UTF-8''"
	single := " " + name + "*=" + charset + strings.Join(tokens, "")
	if len(single) <= 78 {
		return []string{single}
	}
	prefix := func(index int) string {
		p := " " + name + "*" + strconv.Itoa(index) + "*="
		if index == 0 {
			p += charset
		}
		return p
	}
	var lines []string
	current := ""
	for _, token := range tokens {
		// The line also takes the ; that separates it from the next.
		if current != "" && len(prefix(len(lines)))+len(current)+len(token)+1 > 78 {
			lines = append(lines, prefix(len(lines))+current)
			current = ""
		}
		current += token
	}
	lines = append(lines, prefix(len(lines))+current)
	for i := 0; i < len(lines)-1; i++ {
		lines[i] += ";"
	}
	return lines
}
