package convobjects

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
)

// Object ID prefixes: a single-valued kind's ID is derived (one live record per scope, kind, owner and conversation);
// an append kind's is a fresh UUIDv4.
const (
	SinglePrefix = "s."
	AppendPrefix = "a."

	singleDomain = "plainpost.conversation-object.v1"
)

// SingleObjectID is a single-valued object's ID: "s." + hex(SHA-256("plainpost.conversation-object.v1" 0x00 scope
// 0x00 objectKind 0x00 owner 0x00 conversationKey))[:40], scope in its wire form (unpadded base64url) and
// conversationKey the anchor the object was created with. The store recomputes and checks it.
func SingleObjectID(scope, objectKind, owner, conversationKey string) string {
	hash := sha256.New()
	hash.Write([]byte(singleDomain))
	for _, field := range []string{scope, objectKind, owner, conversationKey} {
		hash.Write([]byte{0})
		hash.Write([]byte(field))
	}
	return SinglePrefix + hex.EncodeToString(hash.Sum(nil))[:40]
}

// NewAppendObjectID is a fresh append object's ID, "a." and a lowercase UUIDv4 from 16 bytes of random.
func NewAppendObjectID(random io.Reader) (string, error) {
	var b [16]byte
	if _, err := io.ReadFull(random, b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	text := hex.EncodeToString(b[:])
	return AppendPrefix + text[0:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:], nil
}

// ValidAppendObjectID says whether id is "a." and a lowercase UUID of version 4 and the RFC 9562 variant.
func ValidAppendObjectID(id string) bool {
	if len(id) != len(AppendPrefix)+36 || id[:len(AppendPrefix)] != AppendPrefix {
		return false
	}
	uuid := id[len(AppendPrefix):]
	for i := 0; i < 36; i++ {
		c := uuid[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		case 14:
			if c != '4' {
				return false
			}
		case 19:
			if c != '8' && c != '9' && c != 'a' && c != 'b' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return true
}
