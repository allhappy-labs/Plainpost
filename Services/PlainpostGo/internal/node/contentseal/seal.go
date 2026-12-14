// Package contentseal seals content columns under the tenant's data key.
//
// A sealed value is
//
//	0x02 ‖ u64be(key version) ‖ u8(scope kind) ‖ lp(scope ID) ‖ nonce[24] ‖ ciphertext ‖ tag[16]
//
// produced by XChaCha20-Poly1305 under the content key
// HKDF-SHA256(ikm = data key, salt = nil, info = lp("Plainpost.Content.Key.v1") ‖ u64be(version)).
// The key scope names whose key seals the value. Only the tenant scope
// (kind 0x00, empty ID: the tenant's data key) exists; kinds 0x01 (logical
// mailbox, 32-byte ID) and 0x02 (principal) are reserved for keys that can be
// erased apart from the tenant, and a reader refuses them until those keys
// exist (crypto-ops hygiene design §2.2, O1 A). The key version comes before
// the scope so it sits at bytes 1–8 whatever the scope ID's length; the SQL
// backfill and the node_operations reseal trigger read it there.
//
// The additional data binds the tenant, table, column, row key and envelope
// header, scope included, so a value copied to another tenant, scope, column
// or row does not open:
//
//	lp("Plainpost.Content.v1") ‖ lp(tenant UUID, 16 raw bytes) ‖ lp(table) ‖ lp(column)
//	‖ u32be(number of row-key parts) ‖ lp(part 1) ‖ … ‖ lp(part n)
//	‖ 0x02 ‖ u64be(key version) ‖ u8(scope kind) ‖ lp(scope ID)
//
// with lp(x) = u32be(len(x)) ‖ x. There is no other format: the 0x01 envelope
// (no scope) was dropped at the cutover, which erased every value sealed in it. A segmented value (node_drafts.rfc5322)
// is the concatenation of one envelope per SegmentBytes of plaintext; segment
// i of n binds the row key extended by the parts u32be(i) and u32be(n).
//
// The derived content key lives beside the data key in the tenantkeys arena
// and is wiped with it. Each Seal or Open builds a short-lived AEAD whose own
// copy of the content key lives on the Go heap and cannot be wiped; see
// tenantkeys.
package contentseal

import (
	"context"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/crypto/hkdf"

	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

// Field names one sealed content column.
type Field struct{ table, column string }

// Table is the plaintext column's table.
func (f Field) Table() string { return f.table }

// Column is the plaintext column's name.
func (f Field) Column() string { return f.column }

var (
	BodyText = Field{"node_message_bodies", "body"}
	BodyHTML = Field{"node_message_bodies", "html_body"}
	// ListUnsubscribe and ListUnsubscribePost are a message's List-Unsubscribe
	// headers (0082).
	ListUnsubscribe     = Field{"node_message_bodies", "list_unsubscribe"}
	ListUnsubscribePost = Field{"node_message_bodies", "list_unsubscribe_post"}

	DraftBody     = Field{"node_drafts", "body"}
	DraftMarkdown = Field{"node_drafts", "markdown_body"}
	// DraftRFC5322 is sealed in segments (SealSegmented, OpenSegments).
	DraftRFC5322 = Field{"node_drafts", "rfc5322"}

	OperationCanonical  = Field{"node_operations", "canonical_bytes"}
	UserRecordPayload   = Field{"node_user_records", "payload"}
	TenantRecordPayload = Field{"node_tenant_records", "payload"}
	// ConversationObjectPayload is a conversation object's payload (0123).
	ConversationObjectPayload = Field{"node_conversation_objects", "payload"}
	NotificationPreview       = Field{"node_notification_events", "preview"}
	DraftUploadChunk          = Field{"node_draft_upload_chunks", "content"}
)

// RowKey is the row's primary-key columns after tenant_id, in order.
type RowKey [][]byte

// Row builds a RowKey from the text the repository binds for each column.
func Row(parts ...string) RowKey {
	row := make(RowKey, len(parts))
	for i, p := range parts {
		row[i] = []byte(p)
	}
	return row
}

// ScopeKind names the key scope of a sealed value.
type ScopeKind uint8

const (
	// ScopeTenant is the tenant's data key; its scope ID is empty.
	ScopeTenant ScopeKind = 0x00
	// ScopeLogicalMailbox and ScopePrincipal are reserved: no key of theirs
	// exists yet, and a reader refuses a value that names one.
	ScopeLogicalMailbox ScopeKind = 0x01
	ScopePrincipal      ScopeKind = 0x02
)

const (
	format     = 0x02
	nonceSize  = chacha20poly1305.NonceSizeX // 24
	scopeStart = 1 + 8                       // after format and key version
	// prefixSize is the tenant-scope header before the nonce: format, key
	// version, scope kind and lp(empty scope ID).
	prefixSize = scopeStart + 1 + 4
	headerSize = prefixSize + nonceSize
	tagSize    = chacha20poly1305.Overhead // 16

	// Overhead is the sealed length minus the plaintext length of a
	// tenant-scope value, the only scope written. The Node's CHECK
	// constraints restate it (migration 0121).
	Overhead = headerSize + tagSize // 54

	// SegmentBytes is the plaintext size of every segment but the last. It
	// equals postgres.DraftUploadChunkBytes.
	SegmentBytes = 512 << 10

	contentKeyLabel = "Plainpost.Content.Key.v1"
	aadLabel        = "Plainpost.Content.v1"
)

// ErrCorrupt reports a sealed value that is malformed, under an unknown key
// version or key scope, or bound to another tenant, scope, column or row.
var ErrCorrupt = errors.New("contentseal: sealed value does not open")

// errReservedScope is ErrCorrupt for a value under a reserved scope kind.
var errReservedScope = fmt.Errorf("%w: reserved key scope", ErrCorrupt)

var (
	errNoSealer     = fmt.Errorf("contentseal: no sealer: %w", tenantkeys.ErrUnavailable)
	errNoTenant     = errors.New("contentseal: no tenant")
	errNoField      = errors.New("contentseal: unknown field")
	errSegmented    = errors.New("contentseal: field is sealed in segments")
	errNotSegmented = errors.New("contentseal: field is not sealed in segments")
)

// Sealer seals and opens content under the data key of the tenant that
// tenantOf finds in the context.
type Sealer struct {
	keys     tenantkeys.Provider
	tenantOf func(context.Context) (tenant.ID, error)
	entropy  io.Reader // nonce source; nil means crypto/rand (tests only set it)
}

// New returns a Sealer. Provider errors pass through wrapped.
func New(keys tenantkeys.Provider, tenantOf func(context.Context) (tenant.ID, error)) *Sealer {
	return &Sealer{keys: keys, tenantOf: tenantOf}
}

// Seal seals plaintext for (f, row). Empty plaintext is never sealed: it
// returns nil, nil. DraftRFC5322 is refused; it uses SealSegmented.
func (s *Sealer) Seal(ctx context.Context, f Field, row RowKey, plaintext []byte) ([]byte, error) {
	if f.table == "" {
		return nil, errNoField
	}
	if segmented(f) {
		return nil, errSegmented
	}
	if len(plaintext) == 0 {
		return nil, nil
	}
	id, key, err := s.dataKey(ctx)
	if err != nil {
		return nil, err
	}
	version := key.Version()
	aead, err := contentAEAD(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(plaintext)+Overhead)
	return s.sealInto(out, aead, additionalData(id, f, row, version), version, plaintext)
}

// Open opens a value sealed for (f, row) with the key whose version the
// envelope records: the current key, else the previous one, else ErrCorrupt.
// An envelope with no ciphertext (Overhead bytes or fewer) is ErrCorrupt.
func (s *Sealer) Open(ctx context.Context, f Field, row RowKey, sealed []byte) ([]byte, error) {
	if f.table == "" {
		return nil, errNoField
	}
	if segmented(f) {
		return nil, errSegmented
	}
	version, err := Version(sealed)
	if err != nil {
		return nil, err
	}
	id, key, err := s.dataKey(ctx)
	if err != nil {
		return nil, err
	}
	aead, err := versionAEAD(key, version)
	if err != nil {
		return nil, err
	}
	return openInto(nil, aead, additionalData(id, f, row, version), sealed)
}

// CurrentVersion is the version new seals use for the context's tenant.
func (s *Sealer) CurrentVersion(ctx context.Context) (uint64, error) {
	_, key, err := s.dataKey(ctx)
	if err != nil {
		return 0, err
	}
	return key.Version(), nil
}

// Version reads the key version from a sealed value's header. For a
// segmented value it reads segment 0's header. A value under a reserved
// scope kind is ErrCorrupt.
func Version(sealed []byte) (uint64, error) {
	if len(sealed) < Overhead || sealed[0] != format {
		return 0, ErrCorrupt
	}
	if err := tenantScope(sealed); err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint64(sealed[1:scopeStart]), nil
}

// tenantScope checks that sealed's header names the tenant scope with an
// empty ID. sealed holds at least prefixSize bytes.
func tenantScope(sealed []byte) error {
	switch ScopeKind(sealed[scopeStart]) {
	case ScopeTenant:
	case ScopeLogicalMailbox, ScopePrincipal:
		return errReservedScope
	default:
		return ErrCorrupt
	}
	if binary.BigEndian.Uint32(sealed[scopeStart+1:prefixSize]) != 0 {
		return ErrCorrupt
	}
	return nil
}

// SegmentCount is the number of segments of a plaintext of plaintextLen
// bytes: ceil(plaintextLen / SegmentBytes), and 0 for 0.
func SegmentCount(plaintextLen int64) int {
	if plaintextLen <= 0 {
		return 0
	}
	return int((plaintextLen + SegmentBytes - 1) / SegmentBytes)
}

// SegmentOffset is the byte offset of segment i in a segmented value.
func SegmentOffset(i int) int64 { return int64(i) * (SegmentBytes + Overhead) }

// SealSegmented seals plaintext as SegmentCount(len) envelopes, segment 0
// first, under one key version. Empty plaintext returns nil, nil. Only
// DraftRFC5322 is accepted.
func (s *Sealer) SealSegmented(ctx context.Context, f Field, row RowKey, plaintext []byte) ([]byte, error) {
	if !segmented(f) {
		return nil, errNotSegmented
	}
	if len(plaintext) == 0 {
		return nil, nil
	}
	id, key, err := s.dataKey(ctx)
	if err != nil {
		return nil, err
	}
	version := key.Version()
	aead, err := contentAEAD(key)
	if err != nil {
		return nil, err
	}
	total := SegmentCount(int64(len(plaintext)))
	out := make([]byte, 0, len(plaintext)+Overhead*total)
	for i := range total {
		end := min((i+1)*SegmentBytes, len(plaintext))
		aad := additionalData(id, f, segmentRow(row, i, total), version)
		if out, err = s.sealInto(out, aead, aad, version, plaintext[i*SegmentBytes:end]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// OpenSegments opens sealed, which must hold exactly count segments
// first, first+1, …, first+count-1 of a value with total segments (a whole
// value: first 0, count total), and returns their plaintext concatenated.
// Every segment but the value's last must be whole, and all of them must
// carry one key version.
func (s *Sealer) OpenSegments(ctx context.Context, f Field, row RowKey, sealed []byte, first, count, total int) ([]byte, error) {
	if !segmented(f) {
		return nil, errNotSegmented
	}
	if first < 0 || count <= 0 || total <= 0 || first > total-count {
		return nil, ErrCorrupt
	}
	// Every segment holds at least Overhead+1 bytes, so a count the value
	// cannot hold (a tampered stored length) is refused before allocating.
	if count > len(sealed)/(Overhead+1) {
		return nil, ErrCorrupt
	}
	// Split before any key work, so a malformed value is ErrCorrupt.
	const whole = SegmentBytes + Overhead
	segments := make([][]byte, 0, count)
	rest := sealed
	for i := first; i < first+count; i++ {
		n := len(rest)
		if i < total-1 {
			if n < whole {
				return nil, ErrCorrupt
			}
			n = whole
		} else if n <= Overhead || n > whole {
			return nil, ErrCorrupt
		}
		segments = append(segments, rest[:n])
		rest = rest[n:]
	}
	if len(rest) != 0 {
		return nil, ErrCorrupt
	}
	version, err := Version(segments[0])
	if err != nil {
		return nil, err
	}
	for _, segment := range segments[1:] {
		if v, err := Version(segment); err != nil || v != version {
			return nil, ErrCorrupt
		}
	}
	id, key, err := s.dataKey(ctx)
	if err != nil {
		return nil, err
	}
	aead, err := versionAEAD(key, version)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(sealed)-Overhead*count)
	for j, segment := range segments {
		aad := additionalData(id, f, segmentRow(row, first+j, total), version)
		if out, err = openInto(out, aead, aad, segment); err != nil {
			clear(out[:cap(out)])
			return nil, err
		}
	}
	return out, nil
}

// segmented reports whether f is sealed in segments. Each field has one mode,
// so a single envelope's additional data never aliases a segment's.
func segmented(f Field) bool { return f == DraftRFC5322 }

func (s *Sealer) dataKey(ctx context.Context) (tenant.ID, tenantkeys.DataKey, error) {
	if s == nil || s.keys == nil || s.tenantOf == nil {
		return tenant.ID{}, tenantkeys.DataKey{}, errNoSealer
	}
	id, err := s.tenantOf(ctx)
	if err != nil {
		return tenant.ID{}, tenantkeys.DataKey{}, fmt.Errorf("contentseal: tenant: %w", err)
	}
	if id.IsZero() {
		return tenant.ID{}, tenantkeys.DataKey{}, errNoTenant
	}
	key, err := s.keys.DataKey(ctx, id)
	if err != nil {
		return tenant.ID{}, tenantkeys.DataKey{}, fmt.Errorf("contentseal: data key: %w", err)
	}
	return id, key, nil
}

func (s *Sealer) sealInto(out []byte, aead cipher.AEAD, aad []byte, version uint64, plaintext []byte) ([]byte, error) {
	entropy := s.entropy
	if entropy == nil {
		entropy = rand.Reader
	}
	start := len(out)
	out = appendPrefix(out, version)
	out = append(out, make([]byte, nonceSize)...)
	nonce := out[start+prefixSize : start+headerSize]
	if _, err := io.ReadFull(entropy, nonce); err != nil {
		return nil, fmt.Errorf("contentseal: nonce: %w", tenantkeys.ErrUnavailable)
	}
	return aead.Seal(out, nonce, plaintext, aad), nil
}

// openInto appends the plaintext of one envelope to out.
// An envelope with no ciphertext is refused: Seal never makes one.
func openInto(out []byte, aead cipher.AEAD, aad, sealed []byte) ([]byte, error) {
	if len(sealed) <= Overhead || sealed[0] != format {
		return out, ErrCorrupt
	}
	if err := tenantScope(sealed); err != nil {
		return out, err
	}
	opened, err := aead.Open(out, sealed[prefixSize:headerSize], sealed[headerSize:], aad)
	if err != nil {
		return out, ErrCorrupt
	}
	return opened, nil
}

// versionAEAD returns the content AEAD of the key with the given version: the
// current key, else the previous one, else ErrCorrupt.
func versionAEAD(key tenantkeys.DataKey, version uint64) (cipher.AEAD, error) {
	if key.Version() == version {
		return contentAEAD(key)
	}
	if previous, ok := key.Previous(); ok && previous.Version() == version {
		return contentAEAD(previous)
	}
	return nil, ErrCorrupt
}

// contentAEAD returns the AEAD of key's content key. The content key is
// derived once per cached data key and kept beside it in the key arena
// (tenantkeys.DataKey.WithDerived), so it is wiped when the data key is
// evicted.
func contentAEAD(key tenantkeys.DataKey) (cipher.AEAD, error) {
	var aead cipher.AEAD
	err := key.WithDerived(contentKeyLabel, deriveContentKey, func(contentKey *[32]byte) error {
		var err error
		aead, err = chacha20poly1305.NewX(contentKey[:])
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("contentseal: content key: %w", tenantkeys.ErrUnavailable)
	}
	return aead, nil
}

// deriveContentKey writes HKDF-SHA256(dataKey, info = lp(contentKeyLabel) ‖
// u64be(version)) to out.
func deriveContentKey(dataKey *[32]byte, version uint64, out *[32]byte) error {
	var info [4 + len(contentKeyLabel) + 8]byte
	binary.BigEndian.PutUint32(info[:4], uint32(len(contentKeyLabel)))
	copy(info[4:], contentKeyLabel)
	binary.BigEndian.PutUint64(info[4+len(contentKeyLabel):], version)
	if _, err := io.ReadFull(hkdf.New(sha256.New, dataKey[:], nil, info[:]), out[:]); err != nil {
		return tenantkeys.ErrUnavailable
	}
	return nil
}

func additionalData(id tenant.ID, f Field, row RowKey, version uint64) []byte {
	size := 4 + len(aadLabel) + 4 + 16 + 4 + len(f.table) + 4 + len(f.column) + 4 + prefixSize
	for _, part := range row {
		size += 4 + len(part)
	}
	b := make([]byte, 0, size)
	b = lp(b, []byte(aadLabel))
	b = lp(b, id[:])
	b = lp(b, []byte(f.table))
	b = lp(b, []byte(f.column))
	b = binary.BigEndian.AppendUint32(b, uint32(len(row)))
	for _, part := range row {
		b = lp(b, part)
	}
	return appendPrefix(b, version)
}

// appendPrefix appends the tenant-scope header before the nonce: format,
// u64be(version), the scope kind and lp(empty scope ID).
func appendPrefix(b []byte, version uint64) []byte {
	b = append(b, format)
	b = binary.BigEndian.AppendUint64(b, version)
	b = append(b, byte(ScopeTenant))
	return lp(b, nil)
}

// segmentRow is row extended by u32be(i) and u32be(total).
func segmentRow(row RowKey, i, total int) RowKey {
	out := make(RowKey, len(row), len(row)+2)
	copy(out, row)
	return append(out, binary.BigEndian.AppendUint32(nil, uint32(i)), binary.BigEndian.AppendUint32(nil, uint32(total)))
}

// lp appends u32be(len(value)) ‖ value, the framing of secrets/cryptor.go.
func lp(dst, value []byte) []byte {
	dst = binary.BigEndian.AppendUint32(dst, uint32(len(value)))
	return append(dst, value...)
}
