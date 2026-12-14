// Package nodesession owns the versioned, signed Sync Node session envelope.
package nodesession

import (
	"encoding/base64"
	"encoding/binary"
	"errors"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/gen/nodesessionv1"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const MaxRequestBodyBytes = nodesessionv1.RootRequestBodyLimitValue

type SignedRequestV1 struct {
	AccountID        identity.AccountID
	ClientID, NodeID identity.DeviceID
	TrustEpoch       identity.TrustEpoch
	Audience         string
	Sequence         uint64
	Method, Path     string
	BodySHA256       [32]byte
	IssuedAt         time.Time
	Signature        []byte
}

func NewSignedRequestV1(value SignedRequestV1) (SignedRequestV1, error) {
	if !validUUID(value.AccountID[:]) || !validUUID(value.ClientID[:]) || !validUUID(value.NodeID[:]) || value.ClientID == value.NodeID || value.TrustEpoch.Uint64() == 0 || value.Sequence == 0 || !validAudience(value.Audience) || !validMethod(value.Method) || !validPath(value.Path) || !validWholeSecond(value.IssuedAt) || len(value.Signature) != 64 {
		return SignedRequestV1{}, errors.New("signed request is invalid")
	}
	value.IssuedAt = value.IssuedAt.UTC()
	value.Signature = copyBytes(value.Signature)
	return value, nil
}

func RequestTranscript(value SignedRequestV1) []byte {
	return transcript([]byte("Plainpost.NodeRequest.v1"), u16(1), value.AccountID[:], value.ClientID[:], value.NodeID[:], u64(value.TrustEpoch.Uint64()), []byte(value.Audience), u64(value.Sequence), []byte(value.Method), []byte(value.Path), value.BodySHA256[:], []byte(value.IssuedAt.UTC().Format(time.RFC3339)))
}

func copyBytes(value []byte) []byte { return append([]byte(nil), value...) }

func DecodeBase64URLV1(value string) ([]byte, error) {
	decoded, err := base64.RawURLEncoding.Strict().DecodeString(value)
	if err != nil || len(decoded) == 0 || base64.RawURLEncoding.EncodeToString(decoded) != value {
		return nil, errors.New("invalid base64url")
	}
	return decoded, nil
}

func ValidateRequestBodyV1(value []byte) error {
	if len(value) > MaxRequestBodyBytes {
		return errors.New("request body exceeds limit")
	}
	return nil
}

func ParseTimestampV1(value string) (time.Time, error) {
	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil || parsed.Nanosecond() != 0 || parsed.UTC().Format(time.RFC3339) != value {
		return time.Time{}, errors.New("invalid timestamp")
	}
	return parsed, nil
}

func validAudience(value string) bool {
	if len(value) < nodesessionv1.RequestAudienceMinLength || len(value) > nodesessionv1.RequestAudienceMaxLength || strings.Count(value, ":") > 1 {
		return false
	}
	host, port, hasPort := value, "", false
	if index := strings.LastIndexByte(value, ':'); index >= 0 {
		host, port, hasPort = value[:index], value[index+1:], true
	}
	if len(host) == 0 || !asciiAlphaNumeric(host[0]) || !asciiAlphaNumeric(host[len(host)-1]) {
		return false
	}
	for index := range len(host) {
		if !asciiAlphaNumeric(host[index]) && host[index] != '.' && host[index] != '-' {
			return false
		}
	}
	if !hasPort {
		return true
	}
	if len(port) == 0 || len(port) > 5 || port[0] < '1' || port[0] > '9' {
		return false
	}
	for index := range len(port) {
		if port[index] < '0' || port[index] > '9' {
			return false
		}
	}
	return true
}
func validMethod(value string) bool {
	if len(value) < nodesessionv1.RequestMethodMinLength || len(value) > nodesessionv1.RequestMethodMaxLength {
		return false
	}
	for index := range len(value) {
		if value[index] < 'A' || value[index] > 'Z' {
			return false
		}
	}
	return true
}
func validPath(value string) bool {
	if len(value) < nodesessionv1.RequestPathMinLength || len(value) > nodesessionv1.RequestPathMaxLength || value[0] != '/' || strings.Count(value, "?") > 1 {
		return false
	}
	path, query := value, ""
	if index := strings.IndexByte(value, '?'); index >= 0 {
		path, query = value[:index], value[index+1:]
	}
	for index := range len(path) {
		if !pathByte(path[index]) {
			return false
		}
	}
	if query == "" {
		return !strings.Contains(value, "?")
	}
	for _, pair := range strings.Split(query, "&") {
		key, raw, found := strings.Cut(pair, "=")
		if !found || !validQueryKey(key) || !validQueryValue(raw) {
			return false
		}
	}
	return true
}
func validWholeSecond(value time.Time) bool {
	return !value.IsZero() && value.Nanosecond() == 0 && value.UTC().Format(time.RFC3339) == value.Format(time.RFC3339)
}

func validUUID(value []byte) bool {
	if len(value) != 16 || (value[6]>>4) < 1 || (value[6]>>4) > 5 || value[8]&0xc0 != 0x80 {
		return false
	}
	for _, byte := range value {
		if byte != 0 {
			return true
		}
	}
	return false
}
func asciiAlphaNumeric(value byte) bool {
	return value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z' || value >= '0' && value <= '9'
}
func pathByte(value byte) bool {
	return asciiAlphaNumeric(value) || strings.ContainsRune("._~!$&'()*+,;=:@/-", rune(value))
}
func validQueryKey(value string) bool {
	if len(value) == 0 || len(value) > 64 || !((value[0] >= 'A' && value[0] <= 'Z') || (value[0] >= 'a' && value[0] <= 'z')) {
		return false
	}
	for index := range len(value) {
		if !asciiAlphaNumeric(value[index]) && value[index] != '_' && value[index] != '-' {
			return false
		}
	}
	return true
}
func validQueryValue(value string) bool {
	if len(value) == 0 || len(value) > 256 {
		return false
	}
	for index := range len(value) {
		if !asciiAlphaNumeric(value[index]) && value[index] != '_' && value[index] != '-' {
			return false
		}
	}
	return true
}

func transcript(parts ...[]byte) []byte {
	var result []byte
	for _, part := range parts {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(part)))
		result = append(result, length[:]...)
		result = append(result, part...)
	}
	return result
}
func u16(value uint16) []byte {
	var result [2]byte
	binary.BigEndian.PutUint16(result[:], value)
	return result[:]
}
func u64(value uint64) []byte {
	var result [8]byte
	binary.BigEndian.PutUint64(result[:], value)
	return result[:]
}
