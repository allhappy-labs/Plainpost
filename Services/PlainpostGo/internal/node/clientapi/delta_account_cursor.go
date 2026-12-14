package clientapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"sort"

	"github.com/allhappy-labs/plainpost/services/internal/node/postgres"
	"github.com/allhappy-labs/plainpost/services/protocol/handshake"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// A per-account delta cursor (issue #84, NA-1). The whole-scope cursor (deltaCursor) is bound to one digest over
// every account's provider mailboxes, so an account added, removed or rescoped (a folder the Node created, a
// UIDVALIDITY change) made every device's cursor stale and every device mirrored all its accounts again. This cursor
// keeps one short digest per account instead: an account whose digest is unchanged keeps its place, an account that
// is new to the cursor or whose digest changed is reset (the page leaves out its changes and names it in
// resetAccounts; the device snapshots that account again on its own), and an account the cursor has but the scope
// no longer does is dropped (the catalog lists it as removed). The restore generation stays bound whole: after a
// restore every cursor is stale (NA-3).
//
// Only a client that names handshake.DeltaAccountReset gets one, on POST /v1/mail/deltas. A scope of more accounts
// than maxCursorAccounts falls back to the whole-scope cursor, so the cursor stays within the wire's 4096 bytes.
const (
	projectionCursorDeltaAccounts byte = 3
	// maxCursorAccounts bounds the accounts a per-account cursor binds: 106 bytes of header and tag plus 16 per
	// account, base64url, stays under nodesyncv1.SyncCursorMaxUTF8Bytes (4096) with room to spare.
	maxCursorAccounts = 128
	accountTagBytes   = 8
	accountScopeBytes = 8
)

type accountScopeEntry struct {
	tag, digest [8]byte
}

type accountDeltaCursor struct {
	accountHash       [sha256.Size]byte
	restoreGeneration uint64
	base, target      uint64
	limit             uint16
	afterRevision     uint64
	afterOrdinal      int
	// accounts are sorted by tag and distinct.
	accounts []accountScopeEntry
}

// clientReadsAccountResets is whether the request's client named delta_account_reset.v1.
func clientReadsAccountResets(ctx context.Context) bool {
	admitted, ok := HandshakeFrom(ctx)
	return ok && admitted.Client.Has(handshake.DeltaAccountReset)
}

// accountScopes groups scope (ordered by logical mailbox, then provider mailbox) into one entry per account: a tag
// of its logical mailbox and a digest of its incarnation and active provider mailboxes. logical maps each tag to
// its account. ok is false when two accounts' tags collide (the caller then binds the whole scope).
func accountScopes(key [sha256.Size]byte, scope []projectionScope) (entries []accountScopeEntry, logical map[[8]byte]identity.LogicalMailboxID, ok bool) {
	logical = map[[8]byte]identity.LogicalMailboxID{}
	for start := 0; start < len(scope); {
		end := start
		for end < len(scope) && scope[end].LogicalMailbox == scope[start].LogicalMailbox {
			end++
		}
		account := scope[start].LogicalMailbox
		payload := appendLength(nil, account.Bytes())
		payload = appendInt64(payload, scope[start].LogicalCreatedAt)
		for _, item := range scope[start:end] {
			payload = appendLength(payload, []byte(item.ProviderMailboxID))
			payload = appendUint64(payload, item.ProviderEpoch)
		}
		tag := projectionDigest(key, "account-tag", account.Bytes())
		digest := projectionDigest(key, "account-scope", payload)
		var entry accountScopeEntry
		copy(entry.tag[:], tag[:accountTagBytes])
		copy(entry.digest[:], digest[:accountScopeBytes])
		if _, collides := logical[entry.tag]; collides {
			return nil, nil, false
		}
		logical[entry.tag] = account
		entries = append(entries, entry)
		start = end
	}
	sort.Slice(entries, func(i, j int) bool { return bytes.Compare(entries[i].tag[:], entries[j].tag[:]) < 0 })
	return entries, logical, true
}

// resetAccounts are the accounts of scope whose entry the cursor doesn't hold (new to it, or rescoped), sorted by
// logical mailbox bytes as scope is.
func (cursor *accountDeltaCursor) resetAccounts(key [sha256.Size]byte, scope []projectionScope) ([]identity.LogicalMailboxID, error) {
	entries, logical, ok := accountScopes(key, scope)
	if !ok {
		return nil, postgres.ErrProjectionStale
	}
	held := make(map[accountScopeEntry]bool, len(cursor.accounts))
	for _, entry := range cursor.accounts {
		held[entry] = true
	}
	var reset []identity.LogicalMailboxID
	for _, entry := range entries {
		if !held[entry] {
			reset = append(reset, logical[entry.tag])
		}
	}
	sort.Slice(reset, func(i, j int) bool { return bytes.Compare(reset[i][:], reset[j][:]) < 0 })
	return reset, nil
}

func encodeAccountDeltaCursor(key [sha256.Size]byte, value accountDeltaCursor) (string, error) {
	if !validDeltaCursor(deltaCursor{base: value.base, target: value.target, limit: value.limit, afterRevision: value.afterRevision, afterOrdinal: value.afterOrdinal}) || len(value.accounts) > maxCursorAccounts {
		return "", errors.New("invalid delta cursor")
	}
	payload := []byte{projectionCursorVersion, projectionCursorDeltaAccounts}
	payload = append(payload, value.accountHash[:]...)
	payload = appendUint64(payload, value.restoreGeneration)
	payload = appendUint64(payload, value.base)
	payload = appendUint64(payload, value.target)
	payload = appendUint16(payload, value.limit)
	payload = appendUint64(payload, value.afterRevision)
	payload = appendUint32(payload, uint32(value.afterOrdinal+1))
	payload = appendUint16(payload, uint16(len(value.accounts)))
	for index, entry := range value.accounts {
		if index > 0 && bytes.Compare(value.accounts[index-1].tag[:], entry.tag[:]) >= 0 {
			return "", errors.New("invalid delta cursor")
		}
		payload = append(payload, entry.tag[:]...)
		payload = append(payload, entry.digest[:]...)
	}
	return sealProjectionCursor(key, payload)
}

func decodeAccountDeltaCursor(key [sha256.Size]byte, encoded string) (*accountDeltaCursor, error) {
	payload, err := openProjectionCursor(key, encoded, projectionCursorDeltaAccounts)
	const header = 2 + sha256.Size + 8 + 8 + 8 + 2 + 8 + 4 + 2
	if err != nil || len(payload) < header {
		return nil, errors.New("invalid delta cursor")
	}
	offset := 2
	value := &accountDeltaCursor{}
	copy(value.accountHash[:], payload[offset:offset+sha256.Size])
	offset += sha256.Size
	value.restoreGeneration = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.base = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.target = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.limit = binary.BigEndian.Uint16(payload[offset:])
	offset += 2
	value.afterRevision = binary.BigEndian.Uint64(payload[offset:])
	offset += 8
	value.afterOrdinal = int(binary.BigEndian.Uint32(payload[offset:])) - 1
	offset += 4
	count := int(binary.BigEndian.Uint16(payload[offset:]))
	offset += 2
	if count > maxCursorAccounts || len(payload) != offset+count*(accountTagBytes+accountScopeBytes) {
		return nil, errors.New("invalid delta cursor")
	}
	value.accounts = make([]accountScopeEntry, count)
	for index := range value.accounts {
		copy(value.accounts[index].tag[:], payload[offset:offset+accountTagBytes])
		offset += accountTagBytes
		copy(value.accounts[index].digest[:], payload[offset:offset+accountScopeBytes])
		offset += accountScopeBytes
		if index > 0 && bytes.Compare(value.accounts[index-1].tag[:], value.accounts[index].tag[:]) >= 0 {
			return nil, errors.New("invalid delta cursor")
		}
	}
	if !validDeltaCursor(deltaCursor{base: value.base, target: value.target, limit: value.limit, afterRevision: value.afterRevision, afterOrdinal: value.afterOrdinal}) {
		return nil, errors.New("invalid delta cursor")
	}
	return value, nil
}
