package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// ErrInvalid is any answer this reader refuses (Swift's NodeSyncError.invalidValue).
var ErrInvalid = errors.New("nodeclient/wire: invalid value")

// The node-sync-v1 limits the reader applies (NodeSyncLimits).
const (
	maxCanonicalFamilyBytes = nodesyncv1.SyncMaxCanonicalBytes
	maxIdentifierBytes      = nodesyncv1.SyncIdentifierMaxUTF8Bytes
	maxRequestBodyBytes     = 1 << 20 // NodeSessionLimits.maximumRequestBodyBytes: every string's cap in a relaxed family
	maxPageSize             = nodesyncv1.SyncPageLimitMaximum
)

// validText is NodeSyncValidation.text: at most maximum UTF-8 bytes, no NUL (and valid UTF-8, which a
// Swift String always is).
func validText(value string, maximum int) bool {
	return len(value) <= maximum && utf8.ValidString(value) && !strings.ContainsRune(value, 0)
}

// validIdentifier is NodeSyncValidation.identifier: nonempty text.
func validIdentifier(value string, maximum int) bool { return value != "" && validText(value, maximum) }

// validDecimal is NodeSyncValidation.decimal: a canonical unsigned 64-bit decimal.
func validDecimal(value string, allowZero bool) bool {
	if value == "" || len(value) > 20 || (len(value) > 1 && value[0] == '0') {
		return false
	}
	var number uint64
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
		digit := uint64(r - '0')
		if number > (^uint64(0)-digit)/10 {
			return false
		}
		number = number*10 + digit
	}
	return allowZero || number > 0
}

// canonical is the codecs' encoder (JSONEncoder with sortedKeys and withoutEscapingSlashes, U+2028 and
// U+2029 escaped): v is encoded, then re-encoded as a generic value so object keys are sorted.
func canonical(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var generic any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&generic); err != nil {
		return nil, err
	}
	return encodeGeneric(generic)
}

func encodeGeneric(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// readRelaxed is NodeSyncReaderDecoding.decode: data must be canonical JSON whose strings and keys are
// valid text, it decodes into v (every member v requires present, checked by the caller), and with the
// members whose names aren't in known set aside (at any depth) it must be exactly what v encodes to.
func readRelaxed(data []byte, known map[string]bool, v any) error {
	return readSettingAside(data, v, func(original any) any { return setAside(original, known) })
}

// shape is a family's known members per level: each name maps to the shape of its value (nil: a value with no
// members of its own); an array's items have the array member's shape.
type shape map[string]shape

// readRelaxedShaped is readRelaxed with the known names per level, so a name known at one level (a record's
// payload) is still set aside at another (a future top-level payload).
func readRelaxedShaped(data []byte, known shape, v any) error {
	return readSettingAside(data, v, func(original any) any { return setAsideShaped(original, known) })
}

func readSettingAside(data []byte, v any, settingAside func(any) any) error {
	if len(data) > maxCanonicalFamilyBytes || !utf8.Valid(data) {
		return ErrInvalid
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var original any
	if err := decoder.Decode(&original); err != nil || decoder.More() {
		return ErrInvalid
	}
	if !allText(original) {
		return ErrInvalid
	}
	// Canonical bytes (sorted keys, no whitespace, no duplicate key: a duplicate collapses here).
	if again, err := encodeGeneric(original); err != nil || !bytes.Equal(again, data) {
		return ErrInvalid
	}
	if err := json.Unmarshal(data, v); err != nil {
		return ErrInvalid
	}
	written, err := canonical(v)
	if err != nil {
		return ErrInvalid
	}
	var knownValue any
	decoder = json.NewDecoder(bytes.NewReader(written))
	decoder.UseNumber()
	if err := decoder.Decode(&knownValue); err != nil {
		return ErrInvalid
	}
	if !reflect.DeepEqual(settingAside(original), knownValue) {
		return ErrInvalid
	}
	return nil
}

func allText(value any) bool {
	switch typed := value.(type) {
	case string:
		return validText(typed, maxRequestBodyBytes)
	case []any:
		for _, item := range typed {
			if !allText(item) {
				return false
			}
		}
	case map[string]any:
		for key, item := range typed {
			if !validText(key, maxRequestBodyBytes) || !allText(item) {
				return false
			}
		}
	}
	return true
}

func setAside(value any, known map[string]bool) any {
	switch typed := value.(type) {
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = setAside(item, known)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, item := range typed {
			if known[key] {
				out[key] = setAside(item, known)
			}
		}
		return out
	}
	return value
}

func setAsideShaped(value any, known shape) any {
	switch typed := value.(type) {
	case []any:
		out := make([]any, len(typed))
		for index, item := range typed {
			out[index] = setAsideShaped(item, known)
		}
		return out
	case map[string]any:
		out := map[string]any{}
		for key, item := range typed {
			if child, ok := known[key]; ok {
				out[key] = setAsideShaped(item, child)
			}
		}
		return out
	}
	return value
}

func names(values ...string) map[string]bool {
	out := make(map[string]bool, len(values))
	for _, value := range values {
		out[value] = true
	}
	return out
}

// members is a JSON object's members as raw bytes (NodeAccountRawJSON.members), at most maximum bytes.
func members(data []byte, maximum int) (map[string]json.RawMessage, error) {
	if len(data) > maximum {
		return nil, ErrInvalid
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(data, &out); err != nil || out == nil {
		return nil, ErrInvalid
	}
	return out, nil
}
