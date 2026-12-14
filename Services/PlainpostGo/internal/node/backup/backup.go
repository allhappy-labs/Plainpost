package backup

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Quiescer establishes the exclusive maintenance interval around one backup.
// Its release function must make new provider work admissible again.
type Quiescer interface {
	Quiesce(context.Context) (release func(), err error)
}

// DumpRunner writes exactly one custom-format PostgreSQL dump to writer.
type DumpRunner interface {
	Dump(context.Context, io.Writer) error
}

// AttachmentSnapshot writes attachment payloads after the database stream and
// returns their immutable manifest entries. Implementations never return paths.
type AttachmentSnapshot interface {
	WriteTo(context.Context, io.Writer) ([]Entry, error)
}

// KeyCustody returns the mounted 32-byte backup key without persisting it.
type KeyCustody interface {
	Key(context.Context) ([32]byte, error)
}

// ExternalCopyReservationStore is the pre-capture invalidation boundary. It
// is optional for reusable low-level fixtures; production operation assembly
// supplies the same boundary through CoordinatorOperations.
type ExternalCopyReservationStore interface {
	ReserveBackup(context.Context, identity.AccountID) (ExternalCopyReservation, error)
	CompleteBackup(context.Context, identity.AccountID, ExternalCopyReservation, Receipt) error
}

// ActivationIdentity is the immutable node authority captured by a backup.
type ActivationIdentity struct {
	AccountID         identity.AccountID
	NodeID            identity.DeviceID
	TrustEpoch        identity.TrustEpoch
	TrustCommitDigest [32]byte
	NodeSchemaVersion uint32
}

// Destination names the final, non-existing container path. NewWriter owns all
// exclusive staging and publication below that directory.
type Destination interface{ Path() string }

// PathDestination is the concrete local backup destination.
type PathDestination string

func (path PathDestination) Path() string { return string(path) }

// Receipt binds the published container and its canonical immutable manifest.
// It never contains a key, plaintext, or destination capability.
type Receipt struct {
	ContainerDigest [32]byte
	ManifestDigest  [32]byte
}

// CoordinatorDependencies are the deliberately small ownership seams used by
// the capture core. Production wiring remains outside this package.
type CoordinatorDependencies struct {
	Quiescer       Quiescer
	Dump           DumpRunner
	Attachments    AttachmentSnapshot
	Activation     ActivationIdentity
	Key            KeyCustody
	ExternalCopies ExternalCopyReservationStore
	Clock          func() time.Time
	// Limits are the restore caps a capture must stay within
	// (LimitsForQuota of the Node's attachment quota). Zero means the limits
	// of the smallest quota the configuration accepts, so a coordinator built
	// without them refuses large backups instead of publishing unrestorable ones.
	Limits           Limits
	containerFactory containerWriterFactory
}

// minimumAttachmentQuota is the smallest PLAINPOST_NODE_ATTACHMENT_QUOTA_BYTES
// the configuration accepts (100 MiB).
const minimumAttachmentQuota = 100 << 20

type containerWriter interface {
	io.Writer
	Finalize([]Entry) error
	Close() error
	Abort()
	Digest() [32]byte
}

type containerWriterFactory func(string, [32]byte, Manifest) (containerWriter, error)

// Coordinator captures a single quiesced database-and-attachment state.
type Coordinator struct{ dependencies CoordinatorDependencies }

func NewCoordinator(dependencies CoordinatorDependencies) (*Coordinator, error) {
	if dependencies.Quiescer == nil || dependencies.Dump == nil || dependencies.Attachments == nil || dependencies.Key == nil {
		return nil, errors.New("backup coordinator dependency is unavailable")
	}
	if dependencies.Activation.AccountID.IsZero() || dependencies.Activation.NodeID.IsZero() || dependencies.Activation.TrustEpoch == 0 || dependencies.Activation.NodeSchemaVersion == 0 || dependencies.Activation.TrustCommitDigest == ([32]byte{}) {
		return nil, errors.New("backup activation identity is invalid")
	}
	if dependencies.Clock == nil {
		dependencies.Clock = time.Now
	}
	if dependencies.Limits == (Limits{}) {
		limits, err := LimitsForQuota(minimumAttachmentQuota)
		if err != nil {
			return nil, err
		}
		dependencies.Limits = limits
	}
	if dependencies.containerFactory == nil {
		dependencies.containerFactory = func(path string, key [32]byte, manifest Manifest) (containerWriter, error) {
			return NewWriter(path, key, manifest)
		}
	}
	return &Coordinator{dependencies: dependencies}, nil
}

// Backup writes payloads in restore order: postgres.dump, then opaque
// attachment entries. The final encrypted canonical manifest is sorted by name
// as required by the v1 container, independently of that payload order.
func (coordinator *Coordinator) Backup(ctx context.Context, destination Destination) (Receipt, error) {
	if coordinator == nil || ctx == nil || destination == nil {
		return Receipt{}, errors.New("backup destination is unavailable")
	}
	path := destination.Path()
	if path == "" || !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return Receipt{}, errors.New("backup destination must be an absolute clean path")
	}
	if err := ctx.Err(); err != nil {
		return Receipt{}, err
	}
	var reservation ExternalCopyReservation
	if coordinator.dependencies.ExternalCopies != nil {
		var reserveErr error
		reservation, reserveErr = coordinator.dependencies.ExternalCopies.ReserveBackup(ctx, coordinator.dependencies.Activation.AccountID)
		if reserveErr != nil {
			return Receipt{}, wrapBackupFailure(FailureStageObligationReserve, fmt.Errorf("reserve external backup obligation: %w", reserveErr))
		}
	}
	release, err := coordinator.dependencies.Quiescer.Quiesce(ctx)
	if err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageQuiesce, fmt.Errorf("quiesce backup writers: %w", err))
	}
	if release == nil {
		return Receipt{}, wrapBackupFailure(FailureStageQuiesce, errors.New("backup quiesce lease is invalid"))
	}
	defer release()
	key, err := coordinator.dependencies.Key.Key(ctx)
	if err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageKey, fmt.Errorf("load mounted backup key: %w", err))
	}
	defer wipeBytes(key[:])
	if key == ([32]byte{}) {
		return Receipt{}, wrapBackupFailure(FailureStageKey, errors.New("mounted backup key is invalid"))
	}
	created := coordinator.dependencies.Clock().UTC().Truncate(time.Second)
	manifest := Manifest{AccountID: coordinator.dependencies.Activation.AccountID, NodeID: coordinator.dependencies.Activation.NodeID, TrustEpoch: coordinator.dependencies.Activation.TrustEpoch, TrustCommitDigest: coordinator.dependencies.Activation.TrustCommitDigest, NodeSchemaVersion: coordinator.dependencies.Activation.NodeSchemaVersion, PostgreSQLMajor: SupportedPostgreSQLMajor, CreatedAt: created}
	if err := cleanupAbandonedStaging(ctx, path); err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageStagingCleanupContainerCreate, err)
	}
	writer, err := coordinator.dependencies.containerFactory(path, key, manifest)
	if err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageStagingCleanupContainerCreate, fmt.Errorf("create encrypted backup container: %w", err))
	}
	success := false
	defer func() {
		if !success {
			writer.Abort()
		}
	}()
	database := newEntryWriter(writer)
	if err := coordinator.dependencies.Dump.Dump(ctx, database); err != nil {
		return Receipt{}, wrapBackupFailure(FailureStagePostgresDump, fmt.Errorf("capture PostgreSQL dump: %w", err))
	}
	if err := database.close("postgres.dump"); err != nil {
		return Receipt{}, wrapBackupFailure(FailureStagePostgresDump, err)
	}
	entries, err := coordinator.dependencies.Attachments.WriteTo(ctx, writer)
	if err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageAttachments, fmt.Errorf("capture attachments: %w", err))
	}
	entries = append(entries, database.entry)
	if err := validateCaptureEntries(entries); err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageManifestFinalize, err)
	}
	canonical := append([]Entry(nil), entries...)
	sort.Slice(canonical, func(left, right int) bool { return canonical[left].Name < canonical[right].Name })
	// Only a backup this Node's restore accepts is published (SEC-1): one the
	// restore would refuse is aborted here, not reported verified.
	if err := CheckRestorable(canonical, coordinator.dependencies.Limits); err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageManifestFinalize, err)
	}
	if err := writer.Finalize(canonical); err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageManifestFinalize, fmt.Errorf("finalize backup manifest: %w", err))
	}
	manifest.Entries = canonical
	manifestDigest, err := CanonicalManifestDigest(manifest)
	if err != nil {
		return Receipt{}, wrapBackupFailure(FailureStageManifestFinalize, fmt.Errorf("digest backup manifest: %w", err))
	}
	if err := writer.Close(); err != nil {
		if errors.Is(err, ErrPublicationUncertain) {
			return Receipt{ContainerDigest: writer.Digest(), ManifestDigest: manifestDigest}, wrapBackupFailure(FailureStagePublication, fmt.Errorf("publish encrypted backup: %w", err))
		}
		return Receipt{}, wrapBackupFailure(FailureStagePublication, fmt.Errorf("publish encrypted backup: %w", err))
	}
	success = true
	receipt := Receipt{ContainerDigest: writer.Digest(), ManifestDigest: manifestDigest}
	if coordinator.dependencies.ExternalCopies != nil {
		if err := coordinator.dependencies.ExternalCopies.CompleteBackup(ctx, coordinator.dependencies.Activation.AccountID, reservation, receipt); err != nil {
			if uncertain, ok := coordinator.dependencies.ExternalCopies.(interface {
				RecordUncertainBackup(context.Context, identity.AccountID, ExternalCopyReservation, Receipt) error
			}); ok {
				_ = uncertain.RecordUncertainBackup(ctx, coordinator.dependencies.Activation.AccountID, reservation, receipt)
			}
			return receipt, wrapBackupFailure(FailureStageObligationComplete, fmt.Errorf("complete external backup obligation: %w", err))
		}
	}
	return receipt, nil
}

// RecoverPublication re-establishes durability for a previously uncertain
// publication and then completes its exact reservation. The receipt and
// reservation are caller-supplied only because they are persisted before this
// recovery operation; no new capture is permitted on this path.
func (coordinator *Coordinator) RecoverPublication(ctx context.Context, destination Destination, reservation ExternalCopyReservation, receipt Receipt) error {
	if coordinator == nil || coordinator.dependencies.ExternalCopies == nil {
		return ErrPublicationUncertain
	}
	key, err := coordinator.dependencies.Key.Key(ctx)
	if err != nil {
		return ErrPublicationUncertain
	}
	defer wipeBytes(key[:])
	if err := RecoverPublishedBackup(ctx, destination, key, receipt); err != nil {
		return err
	}
	if err := coordinator.dependencies.ExternalCopies.CompleteBackup(ctx, coordinator.dependencies.Activation.AccountID, reservation, receipt); err != nil {
		return fmt.Errorf("complete recovered backup obligation: %w", err)
	}
	return nil
}

// cleanupAbandonedStaging is intentionally narrower than a directory cleanup:
// it touches only the exact private Task 1 random staging name for this final
// destination while this coordinator owns the quiesce lease.
func cleanupAbandonedStaging(ctx context.Context, destination string) (result error) {
	directory, base := filepath.Dir(destination), filepath.Base(destination)
	if ctx == nil {
		return errors.New("backup cleanup context is unavailable")
	}
	directoryFile, err := os.Open(directory)
	if err != nil {
		return fmt.Errorf("open backup destination directory: %w", err)
	}
	defer directoryFile.Close()
	prefix := "." + base + ".plainpost-backup-"
	candidates := make([]string, 0, 8)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, readErr := directoryFile.ReadDir(128)
		for _, candidate := range entries {
			name := candidate.Name()
			if strings.HasPrefix(name, prefix) && validStagingSuffix(strings.TrimPrefix(name, prefix)) {
				if len(candidates) >= maxManifestEntries {
					return errors.New("too many abandoned backup staging files")
				}
				candidates = append(candidates, name)
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return fmt.Errorf("list backup destination directory: %w", readErr)
		}
		if len(entries) == 0 {
			return io.ErrNoProgress
		}
	}
	// Validate every candidate before the first unlink, so a later invalid name
	// cannot leave a partially cleaned directory.
	for _, name := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(directory, name)
		info, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect abandoned backup staging: %w", err)
		}
		status, validStatus := info.Sys().(*syscall.Stat_t)
		if !validStatus || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || status.Nlink != 1 {
			return errors.New("abandoned backup staging identity is invalid")
		}
	}
	removed := false
	defer func() {
		if removed {
			if err := directoryFile.Sync(); err != nil && result == nil {
				result = fmt.Errorf("sync abandoned backup cleanup: %w", err)
			}
		}
	}()
	for _, name := range candidates {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(directory, name)
		if err := os.Remove(path); err != nil {
			return fmt.Errorf("remove abandoned backup staging: %w", err)
		}
		removed = true
	}
	return nil
}

func validStagingSuffix(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, character := range value {
		if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f')) {
			return false
		}
	}
	return true
}

type entryWriter struct {
	writer io.Writer
	hash   hashWriter
	size   uint64
	entry  Entry
}
type hashWriter interface {
	Write([]byte) (int, error)
	Sum([]byte) []byte
}

func newEntryWriter(writer io.Writer) *entryWriter {
	return &entryWriter{writer: writer, hash: sha256.New()}
}
func (entry *entryWriter) Write(value []byte) (int, error) {
	if len(value) == 0 {
		return 0, nil
	}
	if ^uint64(0)-entry.size < uint64(len(value)) {
		return 0, errors.New("backup entry is too large")
	}
	n, err := entry.writer.Write(value)
	if n > 0 {
		_, _ = entry.hash.Write(value[:n])
		entry.size += uint64(n)
	}
	if err == nil && n != len(value) {
		err = io.ErrShortWrite
	}
	return n, err
}
func (entry *entryWriter) close(name string) error {
	return entry.finish(name, false)
}

func (entry *entryWriter) finish(name string, allowEmpty bool) error {
	if name == "" {
		return errors.New("backup entry name is empty")
	}
	entry.entry = Entry{Name: name, Size: entry.size, Mode: 0o600}
	copy(entry.entry.SHA256[:], entry.hash.Sum(nil))
	if (!allowEmpty && entry.entry.Size == 0) || entry.entry.SHA256 == ([32]byte{}) {
		return errors.New("backup entry is empty")
	}
	return nil
}

func validateCaptureEntries(entries []Entry) error {
	if len(entries) == 0 {
		return errors.New("backup has no entries")
	}
	seen := make(map[string]struct{}, len(entries))
	database := false
	for _, entry := range entries {
		if entry.Mode != 0o600 || entry.SHA256 == ([32]byte{}) {
			return errors.New("backup capture entry is invalid")
		}
		if entry.Name == "postgres.dump" {
			if entry.Size == 0 {
				return errors.New("backup PostgreSQL dump entry is empty")
			}
			database = true
		}
		if _, exists := seen[entry.Name]; exists {
			return errors.New("backup capture entry is duplicated")
		}
		seen[entry.Name] = struct{}{}
	}
	if !database {
		return errors.New("backup PostgreSQL dump entry is missing")
	}
	return nil
}
