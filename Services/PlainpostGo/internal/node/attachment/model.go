package attachment

import (
	"crypto/rand"
	"encoding/json"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	maxAttachmentBytes        uint64 = 50 << 20
	maxMessageAttachmentBytes uint64 = 100 << 20
	maxCiphertextBytes        uint64 = maxAttachmentBytes + 8<<10
	attachmentChunkSize              = 1 << 20
	attachmentFormat          uint32 = 1
	attachmentAlgorithm       byte   = 1
	attachmentHeaderSize             = 64
)

// AttachmentRef is an immutable projection identity. Its fields remain
// private: callers cannot turn a provider UID, filesystem path, filename, or
// digest into a storage authorization reference.
type AttachmentRef struct {
	account        identity.AccountID
	logicalMailbox identity.LogicalMailboxID
	messageID      mail.MessageID
	partPath       string
}

func NewAttachmentRef(account identity.AccountID, mailbox identity.LogicalMailboxID, messageID mail.MessageID, partPath string) (AttachmentRef, error) {
	ref := AttachmentRef{account: account, logicalMailbox: mailbox, messageID: messageID, partPath: partPath}
	if err := ref.validate(); err != nil {
		return AttachmentRef{}, err
	}
	return ref, nil
}

func (r AttachmentRef) validate() error {
	if r.account.IsZero() || r.logicalMailbox == (identity.LogicalMailboxID{}) || r.messageID.Validate() != nil || !canonicalPartPath(r.partPath) {
		return ErrInvalid
	}
	return nil
}

func (AttachmentRef) String() string   { return "attachment ref" }
func (AttachmentRef) GoString() string { return "attachment.AttachmentRef{}" }

// MarshalJSON deliberately makes AttachmentRef unsuitable as a wire or log
// payload. Task 8 obtains display metadata from the accepted projection seam.
func (AttachmentRef) MarshalJSON() ([]byte, error) { return json.Marshal(struct{}{}) }

func canonicalPartPath(value string) bool {
	if value == "" || len(value) > 512 || !utf8.ValidString(value) || strings.HasPrefix(value, "legacy:") {
		return false
	}
	componentStart := 0
	for index := 0; index <= len(value); index++ {
		if index != len(value) && value[index] != '.' {
			if value[index] < '0' || value[index] > '9' {
				return false
			}
			continue
		}
		if index == componentStart || value[componentStart] == '0' {
			return false
		}
		componentStart = index + 1
	}
	return true
}

type AttachmentState string

const (
	AttachmentRemote    AttachmentState = "remote"
	AttachmentHydrating AttachmentState = "hydrating"
	AttachmentAvailable AttachmentState = "available"
	AttachmentCorrupt   AttachmentState = "corrupt"
)

// AttachmentInfo contains only safe availability facts; it intentionally
// omits filenames, digests, wrappers, object versions, paths, and claims.
type AttachmentInfo struct {
	state          AttachmentState
	verifiedSize   uint64
	verifiedDigest bool
}

func newAttachmentInfo(state AttachmentState, size uint64, verifiedDigest bool) AttachmentInfo {
	return AttachmentInfo{state: state, verifiedSize: size, verifiedDigest: verifiedDigest}
}

func (i AttachmentInfo) State() AttachmentState  { return i.state }
func (i AttachmentInfo) Size() uint64            { return i.verifiedSize }
func (i AttachmentInfo) HasVerifiedDigest() bool { return i.verifiedDigest }

func (AttachmentInfo) String() string   { return "attachment info" }
func (AttachmentInfo) GoString() string { return "attachment.AttachmentInfo{}" }

// BlobKey is the account-keyed content address. It never formats as its bytes.
type BlobKey struct{ bytes [32]byte }

func (BlobKey) String() string   { return "attachment blob" }
func (BlobKey) GoString() string { return "attachment.BlobKey{}" }

// StageID names one ciphertext-only backend stage. It is never a filesystem
// name or S3 multipart identifier.
type StageID struct{ bytes [16]byte }

func (StageID) String() string   { return "attachment stage" }
func (StageID) GoString() string { return "attachment.StageID{}" }

type StageLimit struct{ bytes uint64 }

func NewStageLimit(limit uint64) (StageLimit, error) {
	if limit == 0 || limit > maxCiphertextBytes {
		return StageLimit{}, ErrInvalid
	}
	return StageLimit{bytes: limit}, nil
}

func (l StageLimit) Bytes() uint64 { return l.bytes }

type StageInfo struct {
	ciphertextSize   uint64
	ciphertextDigest [32]byte
}

func (i StageInfo) CiphertextSize() uint64 { return i.ciphertextSize }
func (StageInfo) String() string           { return "attachment stage info" }
func (StageInfo) GoString() string         { return "attachment.StageInfo{}" }

type StoredObject struct {
	key            BlobKey
	version        string
	ciphertextSize uint64
}

func newStoredObject(key BlobKey, version string, ciphertextSize uint64) (StoredObject, error) {
	if ciphertextSize > maxCiphertextBytes || !validBackendVersion(version) {
		return StoredObject{}, ErrInvalid
	}
	return StoredObject{key: key, version: version, ciphertextSize: ciphertextSize}, nil
}

func (StoredObject) String() string   { return "attachment object" }
func (StoredObject) GoString() string { return "attachment.StoredObject{}" }

type ObjectInfo struct {
	object    StoredObject
	createdAt time.Time
}

func (i ObjectInfo) CiphertextSize() uint64 { return i.object.ciphertextSize }
func (ObjectInfo) String() string           { return "attachment object info" }
func (ObjectInfo) GoString() string         { return "attachment.ObjectInfo{}" }

type managedKind uint8

const (
	managedStage managedKind = iota + 1
	managedObject
	managedMultipart
)

// ManagedEntry is accepted only if returned by VisitManaged; callers cannot
// synthesize a backend path/token for Discard.
type ManagedEntry struct {
	kind      managedKind
	id        StageID
	blob      BlobKey
	obj       StoredObject
	createdAt time.Time
	receipt   [16]byte
}

func (ManagedEntry) String() string   { return "managed attachment entry" }
func (ManagedEntry) GoString() string { return "attachment.ManagedEntry{}" }

func validBackendVersion(value string) bool {
	if len(value) > 1024 || !utf8.ValidString(value) {
		return false
	}
	for _, character := range value {
		if character == 0 || character < 0x20 || character == 0x7f {
			return false
		}
	}
	return true
}

func newStageID() (StageID, error) {
	var result StageID
	if _, err := rand.Read(result.bytes[:]); err != nil {
		return StageID{}, ErrUnavailable
	}
	return result, nil
}

func newManagedReceipt() ([16]byte, error) {
	var result [16]byte
	if _, err := rand.Read(result[:]); err != nil {
		return [16]byte{}, ErrUnavailable
	}
	return result, nil
}
