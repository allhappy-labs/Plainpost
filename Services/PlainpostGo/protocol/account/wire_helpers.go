package account

// JSON and base64 helpers the account wire documents share.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
)

func bytesExact(value string, size int) ([]byte, error) {
	decoded, err := decodeCanonicalBase64(value, size)
	if err != nil || len(decoded) != size {
		return nil, errors.New("canonical binary value")
	}
	return decoded, nil
}

func canonicalTimestamp(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil || string(canonicalTime(parsed)) != value {
		return time.Time{}, fmt.Errorf("timestamp is not canonical")
	}
	return parsed.UTC(), nil
}

func rejectDuplicateJSON(body []byte) error {
	decoder := json.NewDecoder(bytes.NewReader(body))
	first, err := decoder.Token()
	if err != nil {
		return err
	}
	if err := consumeJSONValue(decoder, first); err != nil {
		return err
	}
	if _, err := decoder.Token(); err != io.EOF {
		return errors.New("trailing JSON")
	}
	return nil
}

func consumeJSONValue(decoder *json.Decoder, first json.Token) error {
	delimiter, isDelimiter := first.(json.Delim)
	if !isDelimiter {
		return nil
	}
	switch delimiter {
	case '{':
		seen := make(map[string]struct{})
		for decoder.More() {
			key, err := decoder.Token()
			if err != nil {
				return err
			}
			name, ok := key.(string)
			if !ok {
				return errors.New("object key")
			}
			if _, duplicate := seen[name]; duplicate {
				return errors.New("duplicate JSON key")
			}
			seen[name] = struct{}{}
			value, err := decoder.Token()
			if err != nil {
				return err
			}
			if err := consumeJSONValue(decoder, value); err != nil {
				return err
			}
		}
		ending, err := decoder.Token()
		if err != nil || ending != json.Delim('}') {
			return errors.New("object end")
		}
	case '[':
		for decoder.More() {
			value, err := decoder.Token()
			if err != nil {
				return err
			}
			if err := consumeJSONValue(decoder, value); err != nil {
				return err
			}
		}
		ending, err := decoder.Token()
		if err != nil || ending != json.Delim(']') {
			return errors.New("array end")
		}
	default:
		return errors.New("invalid delimiter")
	}
	return nil
}

func decodeCanonicalBase64(value string, maximum int) ([]byte, error) {
	if value == "" || len(value) > maximum*2 || strings.Contains(value, "=") {
		return nil, errors.New("base64")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	if err != nil || len(decoded) == 0 || len(decoded) > maximum || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, errors.New("base64")
	}
	return decoded, nil
}
