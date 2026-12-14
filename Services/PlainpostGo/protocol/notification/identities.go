package notification

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// IdentityTokens are stable, independently scoped opaque coordinates for one
// notification. They are derived only from Node-local durable identifiers;
// provider names, provider epochs, and trust revisions are intentionally not
// inputs so a provider reconnect cannot move an existing message.
type IdentityTokens struct {
	Mailbox string
	Thread  string
	Message string
}

func DeriveIdentityTokens(logical identity.LogicalMailboxID, messageID, threadID string) IdentityTokens {
	return IdentityTokens{
		Mailbox: opaqueIdentity("mailbox", logical.Bytes()),
		Thread:  opaqueIdentity("thread", []byte(threadID)),
		Message: opaqueIdentity("message", []byte(messageID)),
	}
}

func OpaqueMessageToken(messageID string) string {
	return opaqueIdentity("message", []byte(messageID))
}

func opaqueIdentity(kind string, parts ...[]byte) string {
	hash := sha256.New()
	hash.Write([]byte("plainpost.notification.identity.v1\x00"))
	writePart := func(part []byte) {
		var length [4]byte
		binary.BigEndian.PutUint32(length[:], uint32(len(part)))
		hash.Write(length[:])
		hash.Write(part)
	}
	writePart([]byte(kind))
	for _, part := range parts {
		writePart(part)
	}
	return base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
}
