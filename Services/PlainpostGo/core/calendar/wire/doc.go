// Package wire is the node-calendar-v1 codec: the closed schema
// (calendar_schema.json, an exact copy of
// Protocol/node-calendar-v1/node-calendar.schema.json), its strict parser and
// validator, the canonical encoder and the wire DTOs. The Sync Node's HTTP
// routes (internal/node/clientapi, through type aliases) and the device core
// share this one codec, so the README's "Closed codec rules" hold in one place
// (phase 7, decision 3).
package wire

import (
	"encoding/json"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesyncv1"
)

// ErrInvalidWire is every refusal of the codec. The Node's clientapi uses the
// same value for its own node-sync-v1 wire (clientapi.ErrInvalidWire).
var ErrInvalidWire = errors.New("node-sync-v1 wire is invalid")

// ProblemCategory is a calendar problem's category (node-sync-v1's problem
// vocabulary; clientapi.NodeSyncProblem converts to it).
type ProblemCategory string

const (
	ProblemInvalidRequest ProblemCategory = "invalid_request"
	ProblemUnauthorized   ProblemCategory = "unauthorized"
	ProblemConflict       ProblemCategory = "conflict"
	ProblemStaleCursor    ProblemCategory = "stale_cursor"
	ProblemUnavailable    ProblemCategory = "unavailable"
)

// maxTextBytes is node-sync-v1's text bound, which inspectJSON applies to every
// string and key (clientapi's maxTextBytes).
const maxTextBytes = nodesyncv1.SyncTextMaxUTF8Bytes

// inspectJSON walks one JSON value token by token, refusing duplicate keys and
// over-long or NUL-carrying strings. It is clientapi's node-sync inspectJSON,
// copied so the codec has no Node import.
func inspectJSON(decoder *json.Decoder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch value := token.(type) {
	case string:
		if !validOptionalText(value, maxTextBytes) {
			return errors.New("invalid string")
		}
	case json.Delim:
		switch value {
		case '{':
			seen := map[string]struct{}{}
			for decoder.More() {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				name, ok := key.(string)
				if !ok || !validOptionalText(name, maxTextBytes) {
					return errors.New("invalid object key")
				}
				if _, exists := seen[name]; exists {
					return errors.New("duplicate object key")
				}
				seen[name] = struct{}{}
				if err := inspectJSON(decoder); err != nil {
					return err
				}
			}
			end, err := decoder.Token()
			if err != nil || end != json.Delim('}') {
				return errors.New("unterminated object")
			}
		case '[':
			for decoder.More() {
				if err := inspectJSON(decoder); err != nil {
					return err
				}
			}
			end, err := decoder.Token()
			if err != nil || end != json.Delim(']') {
				return errors.New("unterminated array")
			}
		default:
			return errors.New("unexpected delimiter")
		}
	}
	return nil
}

func validOptionalText(value string, maximum int) bool {
	return len(value) <= maximum && utf8.ValidString(value) && !strings.ContainsRune(value, '\x00')
}
