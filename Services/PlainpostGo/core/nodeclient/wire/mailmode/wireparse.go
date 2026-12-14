package mailmode

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// maxWireBytes bounds a schema-validated family: the bound the Node's shared
// strict parser (core/calendar/wire.ParseWire) enforces,
// clientapi.CalendarWindowBytes.
const maxWireBytes = 8 << 20

const wireMaxDepth = 64

// wireJSONNumber keeps the exact number lexeme; the schema admits only
// canonical non-negative integers.
type wireJSONNumber string

// MarshalJSON re-emits the exact validated lexeme.
func (n wireJSONNumber) MarshalJSON() ([]byte, error) { return []byte(n), nil }

// parseWire is a strict RFC 8259 parser: UTF-8 without BOM, no
// duplicate keys after unescaping, paired surrogate escapes, no NUL in any
// string, bounded depth and size, and exact number lexemes.
func parseWire(raw []byte) (any, error) {
	if len(raw) == 0 || len(raw) > maxWireBytes || !utf8.Valid(raw) {
		return nil, ErrInvalidWire
	}
	p := wireParser{raw: raw}
	value, err := p.value(0)
	if err != nil {
		return nil, err
	}
	p.space()
	if p.at != len(p.raw) {
		return nil, ErrInvalidWire
	}
	return value, nil
}

type wireParser struct {
	raw []byte
	at  int
}

func (p *wireParser) space() {
	for p.at < len(p.raw) {
		switch p.raw[p.at] {
		case ' ', '\t', '\n', '\r':
			p.at++
		default:
			return
		}
	}
}

func (p *wireParser) literal(text string) bool {
	if bytes.HasPrefix(p.raw[p.at:], []byte(text)) {
		p.at += len(text)
		return true
	}
	return false
}

func (p *wireParser) value(depth int) (any, error) {
	p.space()
	if depth > wireMaxDepth || p.at >= len(p.raw) {
		return nil, ErrInvalidWire
	}
	switch c := p.raw[p.at]; {
	case c == '{':
		p.at++
		object := map[string]any{}
		p.space()
		if p.at < len(p.raw) && p.raw[p.at] == '}' {
			p.at++
			return object, nil
		}
		for {
			p.space()
			if p.at >= len(p.raw) || p.raw[p.at] != '"' {
				return nil, ErrInvalidWire
			}
			key, err := p.string()
			if err != nil {
				return nil, err
			}
			if _, exists := object[key]; exists {
				return nil, ErrInvalidWire
			}
			p.space()
			if p.at >= len(p.raw) || p.raw[p.at] != ':' {
				return nil, ErrInvalidWire
			}
			p.at++
			child, err := p.value(depth + 1)
			if err != nil {
				return nil, err
			}
			object[key] = child
			p.space()
			if p.at >= len(p.raw) {
				return nil, ErrInvalidWire
			}
			if p.raw[p.at] == '}' {
				p.at++
				return object, nil
			}
			if p.raw[p.at] != ',' {
				return nil, ErrInvalidWire
			}
			p.at++
		}
	case c == '[':
		p.at++
		array := []any{}
		p.space()
		if p.at < len(p.raw) && p.raw[p.at] == ']' {
			p.at++
			return array, nil
		}
		for {
			child, err := p.value(depth + 1)
			if err != nil {
				return nil, err
			}
			array = append(array, child)
			p.space()
			if p.at >= len(p.raw) {
				return nil, ErrInvalidWire
			}
			if p.raw[p.at] == ']' {
				p.at++
				return array, nil
			}
			if p.raw[p.at] != ',' {
				return nil, ErrInvalidWire
			}
			p.at++
		}
	case c == '"':
		return p.string()
	case c == 't' && p.literal("true"):
		return true, nil
	case c == 'f' && p.literal("false"):
		return false, nil
	case c == 'n' && p.literal("null"):
		return nil, nil
	case c == '-' || c >= '0' && c <= '9':
		return p.number()
	}
	return nil, ErrInvalidWire
}

func (p *wireParser) number() (any, error) {
	start := p.at
	if p.raw[p.at] == '-' {
		p.at++
	}
	digits := func() int {
		n := 0
		for p.at < len(p.raw) && p.raw[p.at] >= '0' && p.raw[p.at] <= '9' {
			p.at++
			n++
		}
		return n
	}
	if p.at < len(p.raw) && p.raw[p.at] == '0' {
		p.at++
	} else if digits() == 0 {
		return nil, ErrInvalidWire
	}
	if p.at < len(p.raw) && p.raw[p.at] == '.' {
		p.at++
		if digits() == 0 {
			return nil, ErrInvalidWire
		}
	}
	if p.at < len(p.raw) && (p.raw[p.at] == 'e' || p.raw[p.at] == 'E') {
		p.at++
		if p.at < len(p.raw) && (p.raw[p.at] == '+' || p.raw[p.at] == '-') {
			p.at++
		}
		if digits() == 0 {
			return nil, ErrInvalidWire
		}
	}
	return wireJSONNumber(p.raw[start:p.at]), nil
}

func (p *wireParser) string() (string, error) {
	p.at++ // opening quote
	var out strings.Builder
	for p.at < len(p.raw) {
		c := p.raw[p.at]
		switch {
		case c == '"':
			p.at++
			text := out.String()
			if strings.IndexByte(text, 0) >= 0 {
				return "", ErrInvalidWire
			}
			return text, nil
		case c < 0x20:
			return "", ErrInvalidWire
		case c == '\\':
			if p.at+1 >= len(p.raw) {
				return "", ErrInvalidWire
			}
			escape := p.raw[p.at+1]
			p.at += 2
			switch escape {
			case '"', '\\', '/':
				out.WriteByte(escape)
			case 'b':
				out.WriteByte('\b')
			case 'f':
				out.WriteByte('\f')
			case 'n':
				out.WriteByte('\n')
			case 'r':
				out.WriteByte('\r')
			case 't':
				out.WriteByte('\t')
			case 'u':
				r, ok := p.hex4()
				if !ok {
					return "", ErrInvalidWire
				}
				switch {
				case utf16.IsSurrogate(r) && r < 0xdc00:
					if !p.literal("\\u") {
						return "", ErrInvalidWire
					}
					low, ok := p.hex4()
					if !ok || low < 0xdc00 || low > 0xdfff {
						return "", ErrInvalidWire
					}
					out.WriteRune(utf16.DecodeRune(r, low))
				case utf16.IsSurrogate(r):
					return "", ErrInvalidWire
				default:
					out.WriteRune(r)
				}
			default:
				return "", ErrInvalidWire
			}
		default:
			out.WriteByte(c)
			p.at++
		}
	}
	return "", ErrInvalidWire
}

func (p *wireParser) hex4() (rune, bool) {
	if p.at+4 > len(p.raw) {
		return 0, false
	}
	value, err := strconv.ParseUint(string(p.raw[p.at:p.at+4]), 16, 32)
	if err != nil {
		return 0, false
	}
	p.at += 4
	return rune(value), true
}

func wireSchemaType(value any, declared any) bool {
	var names []any
	switch typed := declared.(type) {
	case string:
		names = []any{typed}
	case []any:
		names = typed
	}
	for _, name := range names {
		switch name {
		case "string":
			if _, ok := value.(string); ok {
				return true
			}
		case "integer":
			if _, ok := value.(wireJSONNumber); ok {
				return true
			}
		case "boolean":
			if _, ok := value.(bool); ok {
				return true
			}
		case "null":
			if value == nil {
				return true
			}
		case "object":
			if _, ok := value.(map[string]any); ok {
				return true
			}
		case "array":
			if _, ok := value.([]any); ok {
				return true
			}
		}
	}
	return false
}

// wireSchemaEqual compares a wire value with a schema string or boolean
// constant.
func wireSchemaEqual(value any, constant any) bool {
	if expected, isBool := constant.(bool); isBool {
		actual, ok := value.(bool)
		return ok && actual == expected
	}
	text, ok := value.(string)
	expected, isString := constant.(string)
	return ok && isString && text == expected
}

func wireSchemaInt(value any) (int, bool) {
	number, ok := value.(float64)
	return int(number), ok
}

func wireCanonicalInteger(lexeme wireJSONNumber) (uint64, bool) {
	text := string(lexeme)
	if text == "" || len(text) > 16 || text != "0" && (text[0] < '1' || text[0] > '9') {
		return 0, false
	}
	for _, digit := range text {
		if digit < '0' || digit > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseUint(text, 10, 64)
	return number, err == nil
}
