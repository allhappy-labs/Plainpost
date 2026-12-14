package attachment

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const clientAttachmentCapabilityBytes = 32

// CapabilityRecord is Node-internal durable capability material. It never
// crosses the client API boundary: its tuple is needed only to construct the
// private AttachmentRef after account-bound handle resolution.
type CapabilityRecord struct {
	AccountID        identity.AccountID
	LogicalMailboxID identity.LogicalMailboxID
	MessageID        mail.MessageID
	PartID           string
	Handle           string
	Attachment       mail.Attachment
}

// NewCapabilityRecord validates one exact projection descriptor and binds it
// to a canonical opaque handle. PostgreSQL uses the same constructor when it
// loads a durable row, preventing a damaged row from becoming an attachment
// reference.
func NewCapabilityRecord(account identity.AccountID, logical identity.LogicalMailboxID, messageID mail.MessageID, descriptor mail.Attachment, handle string) (CapabilityRecord, error) {
	record := CapabilityRecord{AccountID: account, LogicalMailboxID: logical, MessageID: messageID, PartID: descriptor.PartID, Handle: handle, Attachment: copyCapabilityAttachment(descriptor)}
	if err := record.Validate(); err != nil {
		return CapabilityRecord{}, err
	}
	return record, nil
}

func (record CapabilityRecord) Validate() error {
	if record.AccountID.IsZero() || record.LogicalMailboxID == (identity.LogicalMailboxID{}) || record.MessageID.Validate() != nil || !ValidClientAttachmentCapability(record.Handle) || record.Attachment.Validate() != nil || record.PartID != record.Attachment.PartID || record.Attachment.Size > maxAttachmentBytes {
		return ErrInvalid
	}
	if _, err := NewAttachmentRef(record.AccountID, record.LogicalMailboxID, record.MessageID, record.PartID); err != nil {
		return ErrInvalid
	}
	return nil
}

func (record CapabilityRecord) declaredDigest() ([sha256.Size]byte, bool) {
	var result [sha256.Size]byte
	if len(record.Attachment.ContentDigest) != sha256.Size {
		return result, false
	}
	copy(result[:], record.Attachment.ContentDigest)
	return result, true
}

// DeclaredDigest returns the optional projection digest frozen with this
// capability. It is Node-internal persistence material, never client output.
func (record CapabilityRecord) DeclaredDigest() ([sha256.Size]byte, bool) {
	return record.declaredDigest()
}

func (record CapabilityRecord) metadataDigest() [sha256.Size]byte {
	digest := sha256.New()
	_, _ = digest.Write([]byte("Plainpost.ClientAttachmentCapability.Metadata.v1\x00"))
	writeCapabilityMetadataField(digest, []byte(record.Attachment.PartID))
	writeCapabilityMetadataField(digest, []byte(record.Attachment.Filename))
	writeCapabilityMetadataField(digest, []byte(record.Attachment.MIME))
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], record.Attachment.Size)
	writeCapabilityMetadataField(digest, size[:])
	writeCapabilityMetadataField(digest, []byte(record.Attachment.Disposition))
	writeCapabilityMetadataField(digest, []byte(record.Attachment.ContentID))
	var result [sha256.Size]byte
	copy(result[:], digest.Sum(nil))
	return result
}

// MetadataDigest binds immutable safe attachment fields returned by Open.
// Hydration and content digest evolve together and are tracked separately by
// declared_digest, so a normal repository hydration does not invalidate its
// opaque capability before a later issuance can upgrade that optional digest.
func (record CapabilityRecord) MetadataDigest() [sha256.Size]byte { return record.metadataDigest() }

func writeCapabilityMetadataField(dst hash.Hash, value []byte) {
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], uint32(len(value)))
	_, _ = dst.Write(length[:])
	_, _ = dst.Write(value)
}

func copyCapabilityAttachment(value mail.Attachment) mail.Attachment {
	value.ContentDigest = append([]byte(nil), value.ContentDigest...)
	return value
}

// SameDescriptor reports whether two records bind the exact same private
// tuple and attachment descriptor. The opaque durable handle is deliberately
// excluded so reissue can preserve it while refreshing a current descriptor.
func (record CapabilityRecord) SameDescriptor(other CapabilityRecord) bool {
	if record.AccountID != other.AccountID || record.LogicalMailboxID != other.LogicalMailboxID || record.MessageID != other.MessageID || record.PartID != other.PartID || record.Attachment.PartID != other.Attachment.PartID || record.Attachment.Filename != other.Attachment.Filename || record.Attachment.MIME != other.Attachment.MIME || record.Attachment.Size != other.Attachment.Size || record.Attachment.Hydrated != other.Attachment.Hydrated || record.Attachment.Disposition != other.Attachment.Disposition || record.Attachment.ContentID != other.Attachment.ContentID {
		return false
	}
	return bytes.Equal(record.Attachment.ContentDigest, other.Attachment.ContentDigest)
}

func ValidClientAttachmentCapability(value string) bool {
	if len(value) != base64.RawURLEncoding.EncodedLen(clientAttachmentCapabilityBytes) || strings.ContainsAny(value, "=+/\r\n\t ") {
		return false
	}
	decoded, err := base64.RawURLEncoding.DecodeString(value)
	return err == nil && len(decoded) == clientAttachmentCapabilityBytes && base64.RawURLEncoding.EncodeToString(decoded) == value
}

// CapabilityStore is the small durable port. Its PostgreSQL implementation
// serializes exact tuple issuance and resolves by account plus opaque handle.
type CapabilityStore interface {
	IssueCapability(context.Context, CapabilityRecord) (CapabilityRecord, error)
	ResolveCapability(context.Context, identity.AccountID, string) (CapabilityRecord, error)
}

// OpenedCapability has only frozen attachment metadata and a bounded stream.
// It intentionally carries no tuple, provider reference, path, object key, or
// seek/range capability.
type OpenedCapability struct {
	Attachment mail.Attachment
	Reader     io.ReadCloser
}

// CapabilityService is the one issue-and-resolve instance shared by projection
// mapping and client attachment opening.
type CapabilityService struct {
	store      CapabilityStore
	repository AttachmentRepository
	entropy    io.Reader
}

func NewCapabilityService(store CapabilityStore, repository AttachmentRepository) (*CapabilityService, error) {
	return newCapabilityService(store, repository, rand.Reader)
}

func newCapabilityService(store CapabilityStore, repository AttachmentRepository, entropy io.Reader) (*CapabilityService, error) {
	if store == nil || repository == nil || entropy == nil {
		return nil, ErrInvalid
	}
	return &CapabilityService{store: store, repository: repository, entropy: entropy}, nil
}

func (service *CapabilityService) Issue(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, messageID mail.MessageID, descriptor mail.Attachment) (string, error) {
	if service == nil || service.store == nil || ctx == nil {
		return "", ErrUnavailable
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	handleRaw := make([]byte, clientAttachmentCapabilityBytes)
	if _, err := io.ReadFull(service.entropy, handleRaw); err != nil {
		return "", ErrUnavailable
	}
	candidate, err := NewCapabilityRecord(account, logical, messageID, descriptor, base64.RawURLEncoding.EncodeToString(handleRaw))
	for index := range handleRaw {
		handleRaw[index] = 0
	}
	if err != nil {
		return "", err
	}
	stored, err := service.store.IssueCapability(ctx, candidate)
	if err != nil {
		return "", err
	}
	if err := stored.Validate(); err != nil || !stored.SameDescriptor(candidate) {
		return "", ErrConflict
	}
	return stored.Handle, nil
}

func (service *CapabilityService) Open(ctx context.Context, account identity.AccountID, handle string) (OpenedCapability, error) {
	return service.open(ctx, account, nil, handle)
}

// OpenScoped opens a capability only when it was issued for the given logical
// mailbox. A capability of another logical mailbox of the same account is not
// found, exactly like an unknown handle, and is refused before any hydrate or
// blob open.
func (service *CapabilityService) OpenScoped(ctx context.Context, account identity.AccountID, logical identity.LogicalMailboxID, handle string) (OpenedCapability, error) {
	return service.open(ctx, account, &logical, handle)
}

func (service *CapabilityService) open(ctx context.Context, account identity.AccountID, scope *identity.LogicalMailboxID, handle string) (opened OpenedCapability, resultErr error) {
	diagnosticStage := "capability-resolve"
	defer func() {
		if resultErr != nil {
			attachmentDiagnosticFailure("open", diagnosticStage, resultErr)
		}
	}()
	if service == nil || service.store == nil || service.repository == nil || ctx == nil || account.IsZero() {
		return OpenedCapability{}, ErrUnavailable
	}
	if !ValidClientAttachmentCapability(handle) {
		return OpenedCapability{}, ErrNotFound
	}
	if err := ctx.Err(); err != nil {
		return OpenedCapability{}, err
	}
	record, err := service.store.ResolveCapability(ctx, account, handle)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return OpenedCapability{}, ErrNotFound
		}
		return OpenedCapability{}, err
	}
	diagnosticStage = "capability-validate"
	if err := record.Validate(); err != nil || record.AccountID != account || record.Handle != handle {
		return OpenedCapability{}, ErrNotFound
	}
	if scope != nil && record.LogicalMailboxID != *scope {
		return OpenedCapability{}, ErrNotFound
	}
	diagnosticStage = "capability-ref"
	ref, err := NewAttachmentRef(record.AccountID, record.LogicalMailboxID, record.MessageID, record.PartID)
	if err != nil {
		return OpenedCapability{}, ErrConflict
	}
	diagnosticStage = "capability-hydrate-handoff"
	info, err := service.repository.Hydrate(ctx, ref)
	if err != nil {
		return OpenedCapability{}, err
	}
	diagnosticStage = "capability-hydrate-result"
	// The listed size is what the provider declared, a part's encoded size; the
	// hydrated size and digest are what this open serves and verifies.
	if info.State() != AttachmentAvailable || !info.HasVerifiedDigest() {
		return OpenedCapability{}, ErrConflict
	}
	// Hydrate may replace a remote projection descriptor in the durable store.
	// Re-resolve before opening so the returned metadata and digest are the
	// owner-validated current values, rather than the stale pre-hydration copy.
	diagnosticStage = "capability-refresh"
	refreshed, err := service.store.ResolveCapability(ctx, account, handle)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return OpenedCapability{}, ErrNotFound
		}
		return OpenedCapability{}, err
	}
	_, hasRefreshedDigest := refreshed.declaredDigest()
	if err := refreshed.Validate(); err != nil ||
		refreshed.AccountID != record.AccountID ||
		refreshed.LogicalMailboxID != record.LogicalMailboxID ||
		refreshed.MessageID != record.MessageID ||
		refreshed.PartID != record.PartID ||
		refreshed.Attachment.PartID != record.Attachment.PartID ||
		refreshed.Handle != handle ||
		refreshed.MetadataDigest() != record.MetadataDigest() ||
		!refreshed.Attachment.Hydrated ||
		!hasRefreshedDigest ||
		!info.HasVerifiedDigest() {
		return OpenedCapability{}, ErrConflict
	}
	record = refreshed
	diagnosticStage = "capability-open-handoff"
	reader, err := service.repository.Open(ctx, ref)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return OpenedCapability{}, ErrNotFound
		}
		return OpenedCapability{}, err
	}
	diagnosticStage = "capability-reader-size"
	if reader.Size() != info.Size() {
		_ = reader.Close()
		return OpenedCapability{}, ErrConflict
	}
	digest, hasDigest := record.declaredDigest()
	served := copyCapabilityAttachment(record.Attachment)
	served.Size = info.Size()
	return OpenedCapability{Attachment: served, Reader: &boundedCapabilityReader{ctx: ctx, source: reader, expectedSize: info.Size(), expectedDigest: digest, hasDigest: hasDigest, hash: sha256.New()}}, nil
}

type boundedCapabilityReader struct {
	ctx            context.Context
	source         AttachmentReader
	expectedSize   uint64
	expectedDigest [sha256.Size]byte
	hasDigest      bool
	hash           hash.Hash
	read           uint64
	closed         bool
	once           sync.Once
}

func (reader *boundedCapabilityReader) Read(destination []byte) (int, error) {
	if reader == nil || reader.source == nil || reader.closed {
		return 0, ErrClosed
	}
	if err := reader.ctx.Err(); err != nil {
		reader.fail()
		return 0, err
	}
	if len(destination) == 0 {
		return 0, nil
	}
	if reader.read == reader.expectedSize {
		return reader.finish()
	}
	remaining := reader.expectedSize - reader.read
	if uint64(len(destination)) > remaining {
		destination = destination[:remaining]
	}
	count, err := reader.source.Read(destination)
	if count < 0 || count > len(destination) {
		reader.fail()
		return 0, ErrCorrupt
	}
	if count > 0 {
		reader.read += uint64(count)
		_, _ = reader.hash.Write(destination[:count])
	}
	if err == io.EOF {
		if reader.read != reader.expectedSize {
			reader.fail()
			return count, ErrCorrupt
		}
		if finalErr := reader.verify(); finalErr != nil {
			reader.fail()
			return count, finalErr
		}
		if closeErr := reader.Close(); closeErr != nil {
			return count, ErrUnavailable
		}
		return count, io.EOF
	}
	if err != nil {
		reader.fail()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return count, err
		}
		return count, ErrUnavailable
	}
	if count == 0 {
		reader.fail()
		return 0, ErrUnavailable
	}
	return count, nil
}

func (reader *boundedCapabilityReader) finish() (int, error) {
	var probe [1]byte
	count, err := reader.source.Read(probe[:])
	if count != 0 {
		reader.fail()
		return 0, ErrCorrupt
	}
	if err != io.EOF {
		reader.fail()
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return 0, err
		}
		return 0, ErrUnavailable
	}
	if err := reader.verify(); err != nil {
		reader.fail()
		return 0, err
	}
	if err := reader.Close(); err != nil {
		return 0, ErrUnavailable
	}
	return 0, io.EOF
}

func (reader *boundedCapabilityReader) verify() error {
	if reader.read != reader.expectedSize {
		return ErrCorrupt
	}
	if reader.hasDigest {
		actual := reader.hash.Sum(nil)
		if len(actual) != sha256.Size || string(actual) != string(reader.expectedDigest[:]) {
			return ErrCorrupt
		}
	}
	if actual, complete := reader.source.SHA256(); !complete || reader.hasDigest && string(actual[:]) != string(reader.expectedDigest[:]) {
		return ErrCorrupt
	}
	return nil
}

func (reader *boundedCapabilityReader) Close() error {
	if reader == nil {
		return nil
	}
	var result error
	reader.once.Do(func() {
		reader.closed = true
		if reader.source != nil {
			result = reader.source.Close()
		}
	})
	return result
}

func (reader *boundedCapabilityReader) fail() { _ = reader.Close() }

var _ io.ReadCloser = (*boundedCapabilityReader)(nil)
