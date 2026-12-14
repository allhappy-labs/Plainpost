package wire

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/calendar"
)

// calendarSchemaJSON is an exact copy of
// Protocol/node-calendar-v1/node-calendar.schema.json (a test and
// Scripts/test-calendar-contract.sh enforce it). The Node and the device core
// validate every calendar family they decode or emit against it.
//
//go:embed calendar_schema.json
var calendarSchemaJSON []byte

var errCalendarContract = errors.New("node-calendar-v1 wire violates the closed schema")

const calendarMaxDepth = 64

// JSONNumber keeps the exact number lexeme; the schema admits only
// canonical non-negative integers.
type JSONNumber string

// MarshalJSON re-emits the exact validated lexeme.
func (n JSONNumber) MarshalJSON() ([]byte, error) { return []byte(n), nil }

type calendarSchema struct {
	defs     map[string]map[string]any
	families map[string]string
}

var loadedCalendarSchema = func() *calendarSchema {
	var root map[string]any
	if err := json.Unmarshal(calendarSchemaJSON, &root); err != nil {
		panic("node-calendar-v1 schema is not JSON: " + err.Error())
	}
	rawDefs, _ := root["$defs"].(map[string]any)
	schema := &calendarSchema{defs: map[string]map[string]any{}, families: map[string]string{}}
	for name, value := range rawDefs {
		def, ok := value.(map[string]any)
		if !ok {
			panic("node-calendar-v1 schema definition is not an object: " + name)
		}
		schema.defs[name] = def
		if properties, ok := def["properties"].(map[string]any); ok {
			if kind, ok := properties["kind"].(map[string]any); ok {
				if constant, ok := kind["const"].(string); ok && strings.HasPrefix(constant, "node-calendar.") && strings.HasSuffix(constant, ".v1") {
					schema.families[strings.TrimSuffix(strings.TrimPrefix(constant, "node-calendar."), ".v1")] = name
				}
			}
		}
	}
	return schema
}()

// DecodeFamily validates one kind-tagged family against the closed
// schema, then decodes the typed value and requires an exact round trip.
func DecodeFamily(raw []byte, kind string, value any) error {
	def, ok := loadedCalendarSchema.families[kind]
	if !ok {
		return ErrInvalidWire
	}
	return DecodeDefinition(raw, def, value)
}

// EncodeFamily emits canonical bytes only for a schema-valid family.
func EncodeFamily(kind string, value any) ([]byte, error) {
	def, ok := loadedCalendarSchema.families[kind]
	if !ok {
		return nil, ErrInvalidWire
	}
	raw, err := EncodeCalendarJSON(value)
	if err != nil {
		return nil, err
	}
	var object map[string]json.RawMessage
	if err = json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	object["kind"], _ = json.Marshal("node-calendar." + kind + ".v1")
	if raw, err = EncodeCalendarJSON(object); err != nil {
		return nil, err
	}
	if err = validateCalendarDefinition(raw, def); err != nil {
		return nil, err
	}
	return raw, nil
}

// DecodeDefinition applies the closed schema definition, then a
// strict typed decode whose canonical re-encoding must match the input tree.
func DecodeDefinition(raw []byte, def string, value any) error {
	tree, err := ParseWire(raw)
	if err != nil {
		return ErrInvalidWire
	}
	node, ok := loadedCalendarSchema.defs[def]
	if !ok || !loadedCalendarSchema.valid(tree, node, def) {
		return ErrInvalidWire
	}
	object, ok := tree.(map[string]any)
	if !ok {
		return ErrInvalidWire
	}
	delete(object, "kind")
	body, err := EncodeCalendarJSON(object)
	if err != nil {
		return ErrInvalidWire
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return ErrInvalidWire
	}
	encoded, err := EncodeCalendarJSON(value)
	if err != nil || !bytes.Equal(encoded, body) {
		return ErrInvalidWire
	}
	return nil
}

// EncodeDefinition emits canonical bytes for a schema-valid definition (one
// without a kind tag, such as receipt).
func EncodeDefinition(def string, value any) ([]byte, error) {
	raw, err := EncodeCalendarJSON(value)
	if err != nil {
		return nil, err
	}
	if err = validateCalendarDefinition(raw, def); err != nil {
		return nil, err
	}
	return raw, nil
}

func validateCalendarDefinition(raw []byte, def string) error {
	tree, err := ParseWire(raw)
	if err != nil {
		return errCalendarContract
	}
	node, ok := loadedCalendarSchema.defs[def]
	if !ok || !loadedCalendarSchema.valid(tree, node, def) {
		return errCalendarContract
	}
	return nil
}

// ParseWire is a strict RFC 8259 parser: UTF-8 without BOM, no
// duplicate keys after unescaping, paired surrogate escapes, no NUL in any
// string, bounded depth and size, and exact number lexemes.
func ParseWire(raw []byte) (any, error) {
	if len(raw) == 0 || len(raw) > CalendarWindowBytes || !utf8.Valid(raw) {
		return nil, ErrInvalidWire
	}
	p := calendarWireParser{raw: raw}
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

type calendarWireParser struct {
	raw []byte
	at  int
}

func (p *calendarWireParser) space() {
	for p.at < len(p.raw) {
		switch p.raw[p.at] {
		case ' ', '\t', '\n', '\r':
			p.at++
		default:
			return
		}
	}
}

func (p *calendarWireParser) literal(text string) bool {
	if bytes.HasPrefix(p.raw[p.at:], []byte(text)) {
		p.at += len(text)
		return true
	}
	return false
}

func (p *calendarWireParser) value(depth int) (any, error) {
	p.space()
	if depth > calendarMaxDepth || p.at >= len(p.raw) {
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

func (p *calendarWireParser) number() (any, error) {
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
	return JSONNumber(p.raw[start:p.at]), nil
}

func (p *calendarWireParser) string() (string, error) {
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

func (p *calendarWireParser) hex4() (rune, bool) {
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

// valid implements the JSON Schema 2020-12 subset used by node-calendar-v1.
// Lengths count Unicode scalar values; integers must be canonical lexemes;
// format date-time is the strict profile documented in the protocol README.
func (s *calendarSchema) valid(value any, node map[string]any, def string) bool {
	for {
		ref, ok := node["$ref"].(string)
		if !ok {
			break
		}
		def = strings.TrimPrefix(ref, "#/$defs/")
		next, ok := s.defs[def]
		if !ok {
			return false
		}
		if def == "calendarTime" && !validCalendarTimeZone(value) {
			return false
		}
		if def == "floatingTime" && !validCalendarFloatingTime(value) {
			return false
		}
		node = next
	}
	if types, ok := node["type"]; ok && !SchemaType(value, types) {
		return false
	}
	if constant, ok := node["const"]; ok && !SchemaEqual(value, constant) {
		return false
	}
	if enum, ok := node["enum"].([]any); ok {
		matched := false
		for _, option := range enum {
			matched = matched || SchemaEqual(value, option)
		}
		if !matched {
			return false
		}
	}
	switch typed := value.(type) {
	case string:
		length := utf8.RuneCountInString(typed)
		if limit, ok := SchemaInt(node["minLength"]); ok && length < limit {
			return false
		}
		if limit, ok := SchemaInt(node["maxLength"]); ok && length > limit {
			return false
		}
		if pattern, ok := node["pattern"].(string); ok && !calendarSchemaPattern(pattern, typed) {
			return false
		}
		if format, ok := node["format"].(string); ok && format == "date-time" && !validCalendarDateTime(typed) {
			return false
		}
	case JSONNumber:
		number, ok := CanonicalInteger(typed)
		if !ok {
			return false
		}
		if minimum, ok := SchemaInt(node["minimum"]); ok && number < uint64(minimum) {
			return false
		}
		if maximum, ok := SchemaInt(node["maximum"]); ok && number > uint64(maximum) {
			return false
		}
	case []any:
		if limit, ok := SchemaInt(node["maxItems"]); ok && len(typed) > limit {
			return false
		}
		if unique, _ := node["uniqueItems"].(bool); unique {
			seen := map[string]bool{}
			for _, item := range typed {
				key := fmt.Sprintf("%T:%v", item, item)
				if seen[key] {
					return false
				}
				seen[key] = true
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			for _, item := range typed {
				if !s.valid(item, items, def) {
					return false
				}
			}
		}
	case map[string]any:
		if required, ok := node["required"].([]any); ok {
			for _, name := range required {
				if _, present := typed[name.(string)]; !present {
					return false
				}
			}
		}
		properties, _ := node["properties"].(map[string]any)
		for key, child := range typed {
			if names, ok := node["propertyNames"].(map[string]any); ok && !s.valid(key, names, def) {
				return false
			}
			if property, ok := properties[key].(map[string]any); ok {
				if !s.valid(child, property, def) {
					return false
				}
				continue
			}
			switch additional := node["additionalProperties"].(type) {
			case bool:
				if !additional {
					return false
				}
			case map[string]any:
				if !s.valid(child, additional, def) {
					return false
				}
			}
		}
	}
	if variants, ok := node["oneOf"].([]any); ok {
		matches := 0
		for _, variant := range variants {
			if s.valid(value, variant.(map[string]any), def) {
				matches++
			}
		}
		if matches != 1 {
			return false
		}
	}
	if variants, ok := node["anyOf"].([]any); ok {
		matched := false
		for _, variant := range variants {
			if !matched && s.valid(value, variant.(map[string]any), def) {
				matched = true
			}
		}
		if !matched {
			return false
		}
	}
	if negated, ok := node["not"].(map[string]any); ok && s.valid(value, negated, def) {
		return false
	}
	return true
}

// SchemaType reports whether a parsed wire value has one of the schema's
// declared JSON types.
func SchemaType(value any, declared any) bool {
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
			if _, ok := value.(JSONNumber); ok {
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

// SchemaEqual compares a wire value with a schema string or boolean
// constant.
func SchemaEqual(value any, constant any) bool {
	if expected, isBool := constant.(bool); isBool {
		actual, ok := value.(bool)
		return ok && actual == expected
	}
	text, ok := value.(string)
	expected, isString := constant.(string)
	return ok && isString && text == expected
}

// SchemaInt reads a schema keyword's integer bound.
func SchemaInt(value any) (int, bool) {
	number, ok := value.(float64)
	return int(number), ok
}

// CanonicalInteger parses a canonical non-negative integer lexeme of at most 16
// digits.
func CanonicalInteger(lexeme JSONNumber) (uint64, bool) {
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

func calendarSchemaPattern(pattern, value string) bool {
	switch pattern {
	case `^[^\u0000]*$`:
		return !strings.ContainsRune(value, 0)
	case `^[A-Za-z0-9_+/-]+$`:
		if value == "" {
			return false
		}
		for _, r := range value {
			if !(r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '+' || r == '/' || r == '-') {
				return false
			}
		}
		return true
	}
	// An unsupported schema pattern fails closed.
	return false
}

// validCalendarDateTime is the protocol's strict RFC 3339 profile:
// YYYY-MM-DDTHH:MM:SS followed by Z or a nonzero +/-HH:MM offset.
func validCalendarDateTime(value string) bool {
	if len(value) != 20 && len(value) != 25 {
		return false
	}
	digits := func(from, to int) (int, bool) {
		n := 0
		for i := from; i < to; i++ {
			if value[i] < '0' || value[i] > '9' {
				return 0, false
			}
			n = n*10 + int(value[i]-'0')
		}
		return n, true
	}
	year, ok1 := digits(0, 4)
	month, ok2 := digits(5, 7)
	day, ok3 := digits(8, 10)
	hour, ok4 := digits(11, 13)
	minute, ok5 := digits(14, 16)
	second, ok6 := digits(17, 19)
	if !(ok1 && ok2 && ok3 && ok4 && ok5 && ok6) || value[4] != '-' || value[7] != '-' || value[10] != 'T' || value[13] != ':' || value[16] != ':' {
		return false
	}
	if month < 1 || month > 12 || hour > 23 || minute > 59 || second > 59 {
		return false
	}
	leap := year%4 == 0 && (year%100 != 0 || year%400 == 0)
	days := []int{31, 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31}[month-1]
	if month == 2 && leap {
		days = 29
	}
	if day < 1 || day > days {
		return false
	}
	if len(value) == 20 {
		return value[19] == 'Z'
	}
	offsetHour, ok7 := digits(20, 22)
	offsetMinute, ok8 := digits(23, 25)
	return ok7 && ok8 && (value[19] == '+' || value[19] == '-') && value[22] == ':' && offsetHour <= 23 && offsetMinute <= 59 && offsetHour+offsetMinute > 0
}

// validCalendarFloatingTime requires a floating time's value to be a strict
// offset-free YYYY-MM-DDTHH:MM:SS wall time.
func validCalendarFloatingTime(value any) bool {
	object, ok := value.(map[string]any)
	if !ok {
		return true // type validation reports the mismatch.
	}
	text, ok := object["value"].(string)
	if !ok {
		return true
	}
	return len(text) == 19 && validCalendarDateTime(text+"Z")
}

// validCalendarTimeZone requires calendar times to name a zone both codecs
// resolve: an IANA identifier, never Local or a GMT/UTC offset alias.
func validCalendarTimeZone(value any) bool {
	object, ok := value.(map[string]any)
	if !ok {
		return true // type validation reports the mismatch.
	}
	zone, ok := object["timezone"].(string)
	if !ok {
		return true
	}
	if zone == "" || zone == "Local" || strings.HasPrefix(zone, "GMT+") || strings.HasPrefix(zone, "GMT-") || strings.HasPrefix(zone, "UTC+") || strings.HasPrefix(zone, "UTC-") {
		return false
	}
	return calendar.CanonicalTimeZone(zone)
}
