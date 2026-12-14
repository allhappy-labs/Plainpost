package provider

import (
	"bytes"
	"io"
	"mime"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message/charset"
	"golang.org/x/text/encoding/charmap"
)

// parseMIMEStructuredHeader reads a Content-Type or Content-Disposition value
// the way the apps' decoder (MIMEStructuredHeader in MIMEMessageDecoder.swift)
// does, so a leaf's media type, filename and charset agree on both sides
// (Protocol/provider-fixtures, the MIME corpus). It never fails: comments are
// dropped, a value that isn't a token (an unquoted filename with spaces) is
// kept, RFC 2231 continuations are joined and their charset decoded whatever it
// is, where mime.ParseMediaType refuses the whole header or drops a non-UTF-8
// parameter.
func parseMIMEStructuredHeader(raw string) (string, map[string]string) {
	value, rawParameters := parseMIMEStructuredHeaderRaw(raw)
	return value, decodeMIMEParameters(rawParameters)
}

// parseMIMEStructuredHeaderRaw is parseMIMEStructuredHeader before RFC 2231:
// the parameters as the header wrote them, unquoted.
func parseMIMEStructuredHeaderRaw(raw string) (string, map[string]string) {
	input := removingMIMEComments(raw)
	var segments []string
	var current strings.Builder
	quoted, escaped := false, false
	for _, character := range input {
		switch {
		case escaped:
			current.WriteRune(character)
			escaped = false
		case character == '\\':
			escaped = true
		case character == '"':
			quoted = !quoted
		case character == ';' && !quoted:
			segments = append(segments, current.String())
			current.Reset()
		default:
			current.WriteRune(character)
		}
	}
	segments = append(segments, current.String())
	value := strings.ToLower(strings.TrimSpace(segments[0]))
	rawParameters := make(map[string]string, len(segments)-1)
	for _, segment := range segments[1:] {
		key, parameterValue, _ := strings.Cut(segment, "=")
		key = strings.ToLower(strings.TrimSpace(key))
		if key == "" {
			continue
		}
		rawParameters[key] = strings.TrimSpace(parameterValue)
	}
	return value, rawParameters
}

func removingMIMEComments(value string) string {
	var result strings.Builder
	depth := 0
	quoted, escaped := false, false
	for _, character := range value {
		switch {
		case escaped:
			if depth == 0 {
				result.WriteRune(character)
			}
			escaped = false
		case character == '\\':
			escaped = true
			if depth == 0 {
				result.WriteRune(character)
			}
		case character == '"' && depth == 0:
			quoted = !quoted
			result.WriteRune(character)
		case !quoted && character == '(':
			depth++
		case !quoted && character == ')' && depth > 0:
			depth--
		case depth == 0:
			result.WriteRune(character)
		}
	}
	return result.String()
}

var mimeContinuationKey = regexp.MustCompile(`^(.+)\*(\d+)(\*)?$`)

type mimeParameterPiece struct {
	index   int
	encoded bool
	value   string
}

// decodeMIMEParameters applies RFC 2231: `name*` is charset'language'%XX,
// `name*0`, `name*1*`, … are joined in order (and decoded when any piece is).
func decodeMIMEParameters(raw map[string]string) map[string]string {
	result := make(map[string]string, len(raw))
	continuations := make(map[string][]mimeParameterPiece)
	keys := make([]string, 0, len(raw))
	for key := range raw {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		value := raw[key]
		if match := mimeContinuationKey.FindStringSubmatch(key); match != nil {
			index, err := strconv.Atoi(match[2])
			if err == nil {
				continuations[match[1]] = append(continuations[match[1]], mimeParameterPiece{index: index, encoded: match[3] != "", value: value})
				continue
			}
		}
		if strings.HasSuffix(key, "*") {
			result[strings.TrimSuffix(key, "*")] = decodeExtendedMIMEParameter(value)
			continue
		}
		result[key] = value
	}
	for name, pieces := range continuations {
		sort.SliceStable(pieces, func(i, j int) bool { return pieces[i].index < pieces[j].index })
		if pieces[0].index != 0 {
			continue
		}
		var joined strings.Builder
		encoded := false
		for _, piece := range pieces {
			joined.WriteString(piece.value)
			encoded = encoded || piece.encoded
		}
		if encoded {
			result[name] = decodeExtendedMIMEParameter(joined.String())
		} else {
			result[name] = joined.String()
		}
	}
	return result
}

func decodeExtendedMIMEParameter(value string) string {
	label, payload := "utf-8", value
	if components := strings.SplitN(value, "'", 3); len(components) == 3 {
		label, payload = components[0], components[2]
	}
	var decoded []byte
	for index := 0; index < len(payload); index++ {
		if payload[index] == '%' && index+2 < len(payload) {
			if high, ok := mimeHexValue(payload[index+1]); ok {
				if low, ok := mimeHexValue(payload[index+2]); ok {
					decoded = append(decoded, high<<4|low)
					index += 2
					continue
				}
			}
		}
		decoded = append(decoded, payload[index])
	}
	return decodeMIMECharset(decoded, label)
}

func mimeHexValue(value byte) (byte, bool) {
	switch {
	case value >= '0' && value <= '9':
		return value - '0', true
	case value >= 'A' && value <= 'F':
		return value - 'A' + 10, true
	case value >= 'a' && value <= 'f':
		return value - 'a' + 10, true
	}
	return 0, false
}

// decodeMIMECharset turns bytes in a declared charset into UTF-8. A charset
// that can't be read, or bytes that aren't the charset they claim (Latin-1
// labelled UTF-8, 8-bit text with no charset), fall back as the apps' decoder
// does: undeclared or US-ASCII text is read as ISO-8859-1, anything else as
// Windows-1252. Neither fallback can fail, so text is never lost to its label.
func decodeMIMECharset(value []byte, label string) string {
	label = strings.ToLower(strings.Trim(label, "\"' "))
	if label != "" && label != "utf-8" && label != "us-ascii" && label != "ascii" {
		if reader, err := charset.Reader(label, bytes.NewReader(value)); err == nil {
			if converted, err := io.ReadAll(reader); err == nil && utf8.Valid(converted) {
				return string(converted)
			}
		}
	}
	return fallbackMIMEText(value, label)
}

// fallbackMIMEText is decodeMIMECharset's fallback for bytes already run
// through their charset (or none): valid UTF-8 stays as it is.
func fallbackMIMEText(value []byte, label string) string {
	if utf8.Valid(value) {
		return string(value)
	}
	decoder := charmap.Windows1252.NewDecoder()
	switch strings.ToLower(strings.Trim(label, "\"' ")) {
	case "", "us-ascii", "ascii":
		decoder = charmap.ISO8859_1.NewDecoder()
	}
	converted, err := decoder.Bytes(value)
	if err != nil {
		return strings.ToValidUTF8(string(value), "�")
	}
	return string(converted)
}

var mimeFilenameWordDecoder = &mime.WordDecoder{CharsetReader: charset.Reader}

// decodeMIMEFilename decodes RFC 2047 encoded words in a filename parameter,
// which Gmail and Outlook send for a non-ASCII name instead of RFC 2231.
func decodeMIMEFilename(value string) string {
	if !strings.Contains(value, "=?") {
		return value
	}
	decoded, err := mimeFilenameWordDecoder.DecodeHeader(value)
	if err != nil {
		return value
	}
	return decoded
}

// mimeContentID is a part's Content-ID as the header gives it, trimmed. It is
// not held to Message-ID syntax: senders write `<logo>`, `<image001.png>` or a
// bare `logo`, and the HTML's `cid:` names whatever they wrote.
func mimeContentID(value string) string {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return ""
	}
	return value
}
