package agentgrants

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"sort"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// maxSafeInteger is 2^53 - 1: the largest integer RFC 8785 writes the same in every reader.
const maxSafeInteger = 1<<53 - 1

// Canonical is raw (one JSON value) in RFC 8785's canonical form (JCS): no whitespace, object members sorted by
// their names' UTF-16 code units, strings with only the escapes JSON requires (\" \\ \b \f \n \r \t, and \u00xx in
// lowercase hex for the other control characters; everything else as UTF-8), numbers as integers. The bodies this
// signs carry no fractions: a number that isn't an integer within ±(2^53 - 1) is refused, as are duplicate member
// names and invalid UTF-8.
func Canonical(raw []byte) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	value, err := decodeValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); err == nil {
		return nil, errors.New("canonical JSON: more than one value")
	}
	var out bytes.Buffer
	if err := writeValue(&out, value); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

type member struct {
	name  string
	value any
}

// decodeValue reads one value keeping object members in order (so duplicates are seen).
func decodeValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("canonical JSON: %w", err)
	}
	switch t := token.(type) {
	case json.Delim:
		switch t {
		case '{':
			var members []member
			seen := map[string]bool{}
			for decoder.More() {
				nameToken, err := decoder.Token()
				if err != nil {
					return nil, fmt.Errorf("canonical JSON: %w", err)
				}
				name, ok := nameToken.(string)
				if !ok {
					return nil, errors.New("canonical JSON: a member name is not a string")
				}
				if seen[name] {
					return nil, fmt.Errorf("canonical JSON: member %q twice", name)
				}
				seen[name] = true
				value, err := decodeValue(decoder)
				if err != nil {
					return nil, err
				}
				members = append(members, member{name, value})
			}
			if _, err := decoder.Token(); err != nil {
				return nil, fmt.Errorf("canonical JSON: %w", err)
			}
			return members, nil
		case '[':
			items := []any{}
			for decoder.More() {
				value, err := decodeValue(decoder)
				if err != nil {
					return nil, err
				}
				items = append(items, value)
			}
			if _, err := decoder.Token(); err != nil {
				return nil, fmt.Errorf("canonical JSON: %w", err)
			}
			return items, nil
		}
		return nil, fmt.Errorf("canonical JSON: unexpected %v", t)
	case string:
		return t, nil
	case json.Number:
		n, ok := new(big.Int).SetString(t.String(), 10)
		if !ok || !n.IsInt64() || n.Int64() > maxSafeInteger || n.Int64() < -maxSafeInteger {
			return nil, fmt.Errorf("canonical JSON: %s is not an integer within ±(2^53 - 1)", t)
		}
		return n.Int64(), nil
	case bool, nil:
		return t, nil
	}
	return nil, fmt.Errorf("canonical JSON: unexpected %T", token)
}

func writeValue(out *bytes.Buffer, value any) error {
	switch v := value.(type) {
	case nil:
		out.WriteString("null")
	case bool:
		out.WriteString(strconv.FormatBool(v))
	case int64:
		out.WriteString(strconv.FormatInt(v, 10))
	case string:
		return writeString(out, v)
	case []any:
		out.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeValue(out, item); err != nil {
				return err
			}
		}
		out.WriteByte(']')
	case []member:
		sorted := append([]member(nil), v...)
		sort.Slice(sorted, func(i, j int) bool { return lessUTF16(sorted[i].name, sorted[j].name) })
		out.WriteByte('{')
		for i, m := range sorted {
			if i > 0 {
				out.WriteByte(',')
			}
			if err := writeString(out, m.name); err != nil {
				return err
			}
			out.WriteByte(':')
			if err := writeValue(out, m.value); err != nil {
				return err
			}
		}
		out.WriteByte('}')
	default:
		return fmt.Errorf("canonical JSON: unexpected %T", value)
	}
	return nil
}

// lessUTF16 orders names by their UTF-16 code units (RFC 8785 §3.2.3).
func lessUTF16(a, b string) bool {
	ua, ub := utf16.Encode([]rune(a)), utf16.Encode([]rune(b))
	for i := 0; i < len(ua) && i < len(ub); i++ {
		if ua[i] != ub[i] {
			return ua[i] < ub[i]
		}
	}
	return len(ua) < len(ub)
}

func writeString(out *bytes.Buffer, s string) error {
	if !utf8.ValidString(s) {
		return errors.New("canonical JSON: a string is not UTF-8")
	}
	const hexDigits = "0123456789abcdef"
	out.WriteByte('"')
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch c {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if c < 0x20 {
				out.WriteString(`\u00`)
				out.WriteByte(hexDigits[c>>4])
				out.WriteByte(hexDigits[c&0xf])
			} else {
				out.WriteByte(c)
			}
		}
	}
	out.WriteByte('"')
	return nil
}
