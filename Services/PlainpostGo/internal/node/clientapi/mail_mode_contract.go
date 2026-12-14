package clientapi

import (
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	calendarwire "github.com/allhappy-labs/plainpost/services/core/calendar/wire"
)

// mailModeSchemaJSON is an exact copy of
// Protocol/node-sync-v1/node-sync-mail-mode.schema.json (a test enforces it).
// Every mail-mode family is validated against it when decoded and emitted, in
// addition to the typed codec rules that JSON Schema cannot express.
//
//go:embed mail_mode_schema.json
var mailModeSchemaJSON []byte

var errMailModeContract = errors.New("node-sync-v1 mail-mode wire violates the closed schema")

type mailModeSchema struct {
	defs     map[string]map[string]any
	families map[string]string // kind constant -> definition name
	patterns map[string]*regexp.Regexp
	// external are the sibling schemas a cross-family $ref ("<file>#/$defs/<name>") reaches, by file name.
	external map[string]*mailModeSchema
}

// withExternal lets s's $refs reach the definitions of the sibling schema file ("<file>#/$defs/<name>"), given as
// raw: only the definitions s reaches, and the ones those reach in turn (their own "#/$defs/" refs resolve in that
// schema), are loaded, so a pattern elsewhere in file needs no Go translation. It panics at startup on a $ref into
// file that names no definition there.
func (s *mailModeSchema) withExternal(file string, raw []byte) *mailModeSchema {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		panic("node-sync-v1 " + file + " is not JSON: " + err.Error())
	}
	rawDefs, _ := root["$defs"].(map[string]any)
	other := &mailModeSchema{defs: map[string]map[string]any{}, families: map[string]string{}, patterns: map[string]*regexp.Regexp{}}
	var load func(name, ref string)
	var walk func(node any, local bool)
	load = func(name, ref string) {
		if _, loaded := other.defs[name]; loaded {
			return
		}
		def, ok := rawDefs[name].(map[string]any)
		if !ok {
			panic("node-sync-v1 schema $ref names no definition: " + ref)
		}
		other.defs[name] = def
		other.compilePatterns(def)
		walk(def, true)
	}
	// walk follows the refs into file: from s (local false) only "<file>#/$defs/<name>", inside file (local true)
	// also its own "#/$defs/<name>".
	walk = func(node any, local bool) {
		switch typed := node.(type) {
		case map[string]any:
			if ref, ok := typed["$ref"].(string); ok {
				if target, name, found := strings.Cut(ref, "#/$defs/"); found && (target == file || (local && target == "")) {
					load(name, ref)
				}
			}
			for _, child := range typed {
				walk(child, local)
			}
		case []any:
			for _, child := range typed {
				walk(child, local)
			}
		}
	}
	for _, def := range s.defs {
		walk(def, false)
	}
	if s.external == nil {
		s.external = map[string]*mailModeSchema{}
	}
	s.external[file] = other
	return s
}

var loadedMailModeSchema = newContractSchema(mailModeSchemaJSON, "mail-mode")

// newContractSchema indexes every $def whose properties.kind is a const as a
// wire family. The mail-mode and platform schemas share this loader and the
// valid() subset below; label only names the schema in a startup panic.
func newContractSchema(raw []byte, label string) *mailModeSchema {
	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil {
		panic("node-sync-v1 " + label + " schema is not JSON: " + err.Error())
	}
	rawDefs, _ := root["$defs"].(map[string]any)
	schema := &mailModeSchema{defs: map[string]map[string]any{}, families: map[string]string{}, patterns: map[string]*regexp.Regexp{}}
	for name, value := range rawDefs {
		def, ok := value.(map[string]any)
		if !ok {
			panic("node-sync-v1 " + label + " schema definition is not an object: " + name)
		}
		schema.defs[name] = def
		if properties, ok := def["properties"].(map[string]any); ok {
			if kind, ok := properties["kind"].(map[string]any); ok {
				if constant, ok := kind["const"].(string); ok {
					schema.families[constant] = name
				}
			}
		}
		schema.compilePatterns(def)
	}
	return schema
}

// compilePatterns translates the ECMA-262 \uXXXX escapes used by the schema
// into RE2 syntax. Patterns are anchored with ^...$ and RE2 has no multiline
// default, so $ matches only at the end of the value.
func (s *mailModeSchema) compilePatterns(node map[string]any) {
	if pattern, ok := node["pattern"].(string); ok {
		if _, exists := s.patterns[pattern]; !exists {
			s.patterns[pattern] = regexp.MustCompile(mailModeUnicodeEscape.ReplaceAllString(pattern, `\x{$1}`))
		}
	}
	for _, child := range node {
		switch typed := child.(type) {
		case map[string]any:
			s.compilePatterns(typed)
		case []any:
			for _, item := range typed {
				if object, ok := item.(map[string]any); ok {
					s.compilePatterns(object)
				}
			}
		}
	}
}

var mailModeUnicodeEscape = regexp.MustCompile(`\\u([0-9A-Fa-f]{4})`)

// decodeMailModeFamily validates raw bytes against the closed schema family,
// then strictly decodes the wire struct, which must re-encode to the exact
// input bytes.
func decodeMailModeFamily(raw []byte, kind string, wire any) error {
	if len(raw) == 0 || len(raw) > maxCanonicalFamilyBytes {
		return invalid("mail-mode family size")
	}
	if err := validateMailModeFamily(raw, kind); err != nil {
		return invalid("mail-mode schema")
	}
	return decodeCanonical(raw, wire)
}

// encodeMailModeFamily emits canonical bytes only for a schema-valid family.
func encodeMailModeFamily(kind string, wire any) ([]byte, error) {
	raw, err := canonicalJSON(wire)
	if err != nil {
		return nil, err
	}
	if err := validateMailModeFamily(raw, kind); err != nil {
		return nil, err
	}
	return raw, nil
}

func validateMailModeFamily(raw []byte, kind string) error {
	return loadedMailModeSchema.validateFamily(raw, kind)
}

func (s *mailModeSchema) validateFamily(raw []byte, kind string) error {
	def, ok := s.families[kind]
	if !ok {
		return errMailModeContract
	}
	tree, err := calendarwire.ParseWire(raw)
	if err != nil {
		return errMailModeContract
	}
	if !s.valid(tree, s.defs[def]) {
		return errMailModeContract
	}
	return nil
}

// valid implements the JSON Schema 2020-12 subset used by the mail-mode
// schema. maxLength counts Unicode scalars; x-plainpost-maxUtf8Bytes counts
// bytes; integers must be canonical non-negative lexemes.
func (s *mailModeSchema) valid(value any, node map[string]any) bool {
	for {
		ref, ok := node["$ref"].(string)
		if !ok {
			break
		}
		if file, name, found := strings.Cut(ref, "#/$defs/"); found && file != "" {
			other, ok := s.external[file]
			if !ok {
				return false
			}
			def, ok := other.defs[name]
			if !ok {
				return false
			}
			return other.valid(value, def)
		}
		next, ok := s.defs[strings.TrimPrefix(ref, "#/$defs/")]
		if !ok {
			return false
		}
		node = next
	}
	if types, ok := node["type"]; ok && !calendarwire.SchemaType(value, types) {
		return false
	}
	if constant, ok := node["const"]; ok && !calendarwire.SchemaEqual(value, constant) {
		return false
	}
	if enum, ok := node["enum"].([]any); ok {
		matched := false
		for _, option := range enum {
			matched = matched || calendarwire.SchemaEqual(value, option)
		}
		if !matched {
			return false
		}
	}
	switch typed := value.(type) {
	case string:
		length := utf8.RuneCountInString(typed)
		if limit, ok := calendarwire.SchemaInt(node["minLength"]); ok && length < limit {
			return false
		}
		if limit, ok := calendarwire.SchemaInt(node["maxLength"]); ok && length > limit {
			return false
		}
		if limit, ok := calendarwire.SchemaInt(node["x-plainpost-maxUtf8Bytes"]); ok && len(typed) > limit {
			return false
		}
		if pattern, ok := node["pattern"].(string); ok {
			compiled, known := s.patterns[pattern]
			if !known || !compiled.MatchString(typed) {
				return false
			}
		}
	case calendarwire.JSONNumber:
		number, ok := calendarwire.CanonicalInteger(typed)
		if !ok {
			return false
		}
		if minimum, ok := calendarwire.SchemaInt(node["minimum"]); ok && number < uint64(minimum) {
			return false
		}
		if maximum, ok := calendarwire.SchemaInt(node["maximum"]); ok && number > uint64(maximum) {
			return false
		}
	case []any:
		if limit, ok := calendarwire.SchemaInt(node["minItems"]); ok && len(typed) < limit {
			return false
		}
		if limit, ok := calendarwire.SchemaInt(node["maxItems"]); ok && len(typed) > limit {
			return false
		}
		if unique, _ := node["uniqueItems"].(bool); unique {
			seen := map[string]bool{}
			for _, item := range typed {
				key, err := json.Marshal(item)
				if err != nil || seen[string(key)] {
					return false
				}
				seen[string(key)] = true
			}
		}
		if items, ok := node["items"].(map[string]any); ok {
			for _, item := range typed {
				if !s.valid(item, items) {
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
			if property, ok := properties[key].(map[string]any); ok {
				if !s.valid(child, property) {
					return false
				}
				continue
			}
			if additional, ok := node["additionalProperties"].(bool); ok && !additional {
				return false
			}
		}
	}
	if variants, ok := node["oneOf"].([]any); ok {
		matches := 0
		for _, variant := range variants {
			if s.valid(value, variant.(map[string]any)) {
				matches++
			}
		}
		if matches != 1 {
			return false
		}
	}
	if negated, ok := node["not"].(map[string]any); ok && s.valid(value, negated) {
		return false
	}
	return true
}
