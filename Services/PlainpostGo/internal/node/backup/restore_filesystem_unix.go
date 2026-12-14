//go:build darwin || linux

package backup

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/allhappy-labs/plainpost/services/internal/node/durable"
	"golang.org/x/sys/unix"
)

// These package-private syscall seams make the post-unlink durability path
// deterministic to exercise. Production always uses the Unix syscalls.
var (
	restoreTreeUnlinkat            = unix.Unlinkat
	restoreTreeFsync               = unix.Fsync
	restoreTreeBeforeOpenDirectory = func(int, string) {}
	restoreTreeAfterSyncDirectory  = func(int, string) {}
	restoreTreeAfterTransientRead  = func(int, string) {}
)

// FilesystemRestoreStages allocates attachment candidates below one private
// parent. Every payload path is resolved descriptor-relatively with O_NOFOLLOW;
// plaintext never reaches an active attachment directory.
type FilesystemRestoreStages struct {
	Parent string
	// MaxBytes is the restore attachment plaintext cap. It is deliberately
	// explicit so staging cannot silently diverge from coordinator policy.
	MaxBytes           uint64
	parentFD           int
	parentDevice       uint64
	parentUID          uint64
	parentGID          uint64
	opened             bool
	registryClosed     bool
	lifecycle          *restoreStageLifecycle
	DatabaseFactory    func(context.Context, string) (DatabaseStage, error)
	VerifyDatabase     func(context.Context, string, SchemaAuthority) error
	CleanupDatabase    func(context.Context, string) error
	PurgeFixedDatabase func(context.Context, string) error
	// PurgeAndVerifyFixedDatabase is the atomic fixed-database boundary. A
	// production implementation keeps reset, advisory lock, and every
	// postcondition query on one pinned backend session.
	PurgeAndVerifyFixedDatabase func(context.Context, string) error
	VerifyFixedDatabase         func(context.Context, string) error
	ActivateDatabase            func(context.Context, string) error
	VerifyActiveDatabase        func(context.Context, string, SchemaAuthority) error
	ListDatabaseStages          func(context.Context) ([]string, error)
	Registry                    ManagedResourceRegistry
	// PurgeFixedResources is called after the account/database owners have
	// completed their purge and before the registry is cleared. It must prove
	// the exact original identities, including a configuration-drifted root.
	PurgeFixedResources func(context.Context, []ActiveReferences) error
	// VerifyFixedResources performs the pure fixed-resource preflight. It must
	// not mutate anything; purge is refused unless every registered fixed root
	// has been established before the first delete.
	VerifyFixedResources func(context.Context, []ActiveReferences) error
	// VerifyFixedPurgePostcondition proves that the exact fixed resources are
	// empty after purge. Identity/permissions alone are never sufficient to
	// complete a started fixed-resource action during recovery.
	VerifyFixedPurgePostcondition func(context.Context, []ActiveReferences) error
	// PurgePlanJournal is the durable continuation record for terminal purge.
	// Production supplies a journal in the registry's private parent, never in
	// the deletable mail database.
	PurgePlanJournal purgePlanJournal
	// PurgeActionHook is test-only crash injection. It runs immediately before
	// and after each externally visible purge action.
	PurgeActionHook   func(kind string, before bool) error
	purgePlanFallback purgePlanJournal
}

func (stages *FilesystemRestoreStages) ResourceRegistry() ManagedResourceRegistry {
	if stages == nil {
		return nil
	}
	return stages.Registry
}

func (stages *FilesystemRestoreStages) Activate(ctx context.Context, refs ActiveReferences) error {
	if stages == nil || ctx == nil || ctx.Err() != nil || !validPostgresStageID(refs.Database) || !validStageID(refs.Attachments) {
		return errors.New("restore activation authority is unavailable")
	}
	if stages.ActivateDatabase == nil {
		return nil
	}
	return stages.ActivateDatabase(ctx, refs.Database)
}

func (stages *FilesystemRestoreStages) VerifyActive(ctx context.Context, refs ActiveReferences, authority SchemaAuthority) error {
	if stages == nil || ctx == nil || ctx.Err() != nil || !validPostgresStageID(refs.Database) || !validStageID(refs.Attachments) || stages.VerifyActiveDatabase == nil {
		return errors.New("restore active authority is unavailable")
	}
	return stages.VerifyActiveDatabase(ctx, refs.Database, authority)
}

type restoreStageLifecycle struct {
	mu         sync.RWMutex
	active     int
	operations int
	handles    map[string]*filesystemAttachmentStage
}

// OpenFilesystemRestoreStages pins the trusted private parent once. Callers
// retain this owner for the coordinator lifetime and Close it at shutdown.
func OpenFilesystemRestoreStages(stages FilesystemRestoreStages) (*FilesystemRestoreStages, error) {
	if stages.MaxBytes == 0 || !filepath.IsAbs(stages.Parent) || filepath.Clean(stages.Parent) != stages.Parent {
		return nil, errors.New("restore attachment stage parent is unavailable")
	}
	fd, err := unix.Open(stages.Parent, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0o777 != 0o700 || stat.Uid != uint32(unix.Geteuid()) {
		_ = unix.Close(fd)
		return nil, errors.New("restore attachment stage parent is not private")
	}
	stages.parentFD, stages.parentDevice, stages.parentUID, stages.parentGID, stages.opened, stages.lifecycle = fd, uint64(stat.Dev), uint64(stat.Uid), uint64(stat.Gid), true, &restoreStageLifecycle{handles: make(map[string]*filesystemAttachmentStage)}
	if stages.PurgePlanJournal == nil {
		stages.purgePlanFallback = &memoryPurgePlanJournal{}
	}
	return &stages, nil
}
func (stages *FilesystemRestoreStages) Close() error {
	if stages != nil && stages.lifecycle != nil {
		stages.lifecycle.mu.Lock()
		defer stages.lifecycle.mu.Unlock()
	}
	if stages == nil {
		return nil
	}
	if stages.opened && stages.lifecycle.active != 0 || stages.opened && stages.lifecycle.operations != 0 {
		return errors.New("restore attachment stages are active")
	}
	var closeErr error
	if stages.opened && stages.parentFD >= 0 {
		closeErr = unix.Close(stages.parentFD)
		stages.parentFD = -1
		stages.opened = false
	}
	// The restore stages own the registry supplied by production assembly. It
	// shares the private parent descriptor used by the purge journal, so leave
	// no durable registry descriptor behind after the stage owner closes. Mark
	// it closed even when Close reports an error: retrying would violate the
	// one-close ownership boundary and could race another owner.
	if !stages.registryClosed {
		if registry, ok := stages.Registry.(interface{ Close() error }); ok {
			stages.registryClosed = true
			if err := registry.Close(); closeErr == nil && err != nil {
				closeErr = err
			}
		}
	}
	return closeErr
}

// acquireOperation keeps the pinned parent descriptor live without holding
// lifecycle.mu across stage work. Stage methods take stage.mu then deregister,
// so this lease avoids an inverse lifecycle.mu -> stage.mu lock order.
func (stages *FilesystemRestoreStages) acquireOperation() bool {
	if stages == nil || stages.lifecycle == nil {
		return false
	}
	stages.lifecycle.mu.Lock()
	defer stages.lifecycle.mu.Unlock()
	if !stages.opened || stages.parentFD < 0 {
		return false
	}
	stages.lifecycle.operations++
	return true
}

func (stages *FilesystemRestoreStages) releaseOperation() {
	if stages == nil || stages.lifecycle == nil {
		return
	}
	stages.lifecycle.mu.Lock()
	defer stages.lifecycle.mu.Unlock()
	if stages.lifecycle.operations > 0 {
		stages.lifecycle.operations--
	}
}

func (stages *FilesystemRestoreStages) Plan(ctx context.Context) (StagePlan, error) {
	if !stages.acquireOperation() {
		return StagePlan{}, errors.New("restore stage planner is unavailable")
	}
	defer stages.releaseOperation()
	if ctx == nil || ctx.Err() != nil || stages == nil || !stages.opened || stages.parentFD < 0 {
		return StagePlan{}, errors.New("restore stage planner is unavailable")
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return StagePlan{}, err
	}
	plan := StagePlan{Database: fmt.Sprintf("restore_%x", token[:]), Attachments: fmt.Sprintf("restore-%x", token[:])}
	if stages.Registry != nil {
		if err := stages.Registry.Register(ctx, ActiveReferences{Database: plan.Database, Attachments: plan.Attachments}); err != nil {
			return StagePlan{}, errors.New("register restore resources")
		}
	}
	return plan, nil
}
func (stages *FilesystemRestoreStages) CreateDatabase(ctx context.Context, id string) (DatabaseStage, error) {
	if !stages.acquireOperation() {
		return nil, errors.New("restore database stage factory is unavailable")
	}
	defer stages.releaseOperation()
	if stages == nil || !stages.opened || ctx == nil || ctx.Err() != nil || stages.DatabaseFactory == nil || id == "" {
		return nil, errors.New("restore database stage factory is unavailable")
	}
	return stages.DatabaseFactory(ctx, id)
}
func (stages *FilesystemRestoreStages) CreateAttachments(ctx context.Context, id string) (AttachmentStage, error) {
	if !stages.acquireOperation() {
		return nil, errors.New("restore attachment stage parent is unavailable")
	}
	defer stages.releaseOperation()
	if ctx == nil || ctx.Err() != nil || stages == nil || !stages.opened || stages.parentFD < 0 || !validStageID(id) {
		return nil, errors.New("restore attachment stage parent is unavailable")
	}
	if err := unix.Mkdirat(stages.parentFD, id, 0o700); err != nil {
		return nil, fmt.Errorf("create private restore attachment stage: %w", err)
	}
	fd, err := unix.Openat(stages.parentFD, id, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, errors.Join(err, unix.Unlinkat(stages.parentFD, id, unix.AT_REMOVEDIR))
	}
	stageInfo, statErr := snapshotFstat(fd)
	if statErr != nil || validateSnapshotDirectory(stageInfo, stages.parentDevice, stages.parentUID, stages.parentGID) != nil {
		_ = unix.Close(fd)
		return nil, errors.Join(errors.New("restore attachment stage is not private"), unix.Unlinkat(stages.parentFD, id, unix.AT_REMOVEDIR), unix.Fsync(stages.parentFD))
	}
	if err := unix.Fsync(stages.parentFD); err != nil {
		_ = unix.Close(fd)
		return nil, errors.Join(err, unix.Unlinkat(stages.parentFD, id, unix.AT_REMOVEDIR), unix.Fsync(stages.parentFD))
	}
	stage := &filesystemAttachmentStage{owner: stages, parentFD: stages.parentFD, id: id, fd: fd, identity: stageInfo, device: stages.parentDevice, uid: stages.parentUID, gid: stages.parentGID, expected: []restoreTreeNode{{name: "", directory: true, mode: 0o700}}}
	stages.lifecycle.mu.Lock()
	stages.lifecycle.active++
	stages.lifecycle.handles[id] = stage
	stages.lifecycle.mu.Unlock()
	return stage, nil
}
func (stages *FilesystemRestoreStages) Verify(ctx context.Context, record RestoreRecord, authority SchemaAuthority) error {
	if !stages.acquireOperation() {
		return errors.New("restore stage identity is invalid")
	}
	defer stages.releaseOperation()
	if ctx == nil || ctx.Err() != nil || stages == nil || !stages.opened || stages.parentFD < 0 || !validStageID(record.AttachmentStage) || record.DatabaseStage == "" || stages.VerifyDatabase == nil || record.AttachmentTreeDigest == [32]byte{} || !validAuthority(authority) {
		return errors.New("restore stage identity is invalid")
	}
	if err := stages.VerifyDatabase(ctx, record.DatabaseStage, authority); err != nil {
		return errors.New("restore database stage is missing")
	}
	fd, err := unix.Openat(stages.parentFD, record.AttachmentStage, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return errors.New("restore attachment stage is missing")
	}
	defer unix.Close(fd)
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0o777 != 0o700 || uint64(stat.Dev) != stages.parentDevice || uint64(stat.Uid) != stages.parentUID || uint64(stat.Gid) != stages.parentGID {
		return errors.New("restore attachment stage is invalid")
	}
	nodes, err := scanRestoreTree(ctx, fd, stages.MaxBytes)
	if err != nil || digestRestoreTree(nodes) != record.AttachmentTreeDigest {
		return errors.New("restore attachment tree is invalid")
	}
	return nil
}
func (stages *FilesystemRestoreStages) Cleanup(ctx context.Context, record RestoreRecord) error {
	if !stages.acquireOperation() {
		return errors.New("restore stage cleanup is unavailable")
	}
	defer stages.releaseOperation()
	if ctx == nil || ctx.Err() != nil || stages == nil || stages.lifecycle == nil || !stages.opened || stages.parentFD < 0 || stages.CleanupDatabase == nil || !validStageID(record.AttachmentStage) {
		return errors.New("restore stage cleanup is unavailable")
	}
	stages.lifecycle.mu.RLock()
	handle := stages.lifecycle.handles[record.AttachmentStage]
	stages.lifecycle.mu.RUnlock()
	if handle != nil {
		handle.mu.Lock()
		_ = unix.Close(handle.fd)
		handle.fd = -1
		defer handle.mu.Unlock()
	}
	databaseErr := stages.CleanupDatabase(ctx, record.DatabaseStage)
	var expected *snapshotIdentity
	if handle != nil {
		expected = &handle.identity
	}
	attachmentErr := removeRestoreTree(ctx, stages.parentFD, record.AttachmentStage, expected)
	if attachmentErr == nil && handle != nil {
		handle.release()
	}
	return errors.Join(databaseErr, attachmentErr)
}

// Retire removes only generated resources from the previous active pair.
// Fixed names such as "active" are owned by the live installation and are
// intentionally left untouched. Both removals are independently idempotent so
// a crash after either action is recovered by replaying the same journaled
// retiring_old phase.
func (stages *FilesystemRestoreStages) Retire(ctx context.Context, old ActiveReferences) error {
	if !stages.acquireOperation() {
		return errors.New("restore retirement is unavailable")
	}
	defer stages.releaseOperation()
	if ctx == nil || ctx.Err() != nil || stages == nil || !stages.opened || stages.parentFD < 0 || stages.CleanupDatabase == nil {
		return errors.New("restore retirement is unavailable")
	}
	if old.Fixed {
		if validFixedRegistryReference(old) {
			return nil
		}
		return errors.New("restore retirement fixed reference is invalid")
	}
	var result error
	if strings.HasPrefix(old.Database, "restore_") && validPostgresStageID(old.Database) {
		if err := stages.CleanupDatabase(ctx, old.Database); err != nil {
			result = errors.Join(result, err)
		}
	} else if old.Database != "active" && old.Database != "" {
		result = errors.Join(result, errors.New("restore retirement database identity is invalid"))
	}
	if strings.HasPrefix(old.Attachments, "restore-") && validStageID(old.Attachments) {
		if err := removeRestoreTree(ctx, stages.parentFD, old.Attachments, nil); err != nil {
			result = errors.Join(result, err)
		}
	} else if old.Attachments != "active" && old.Attachments != "" {
		result = errors.Join(result, errors.New("restore retirement attachment identity is invalid"))
	}
	if result == nil {
		result = unix.Fsync(stages.parentFD)
	}
	if result == nil && stages.Registry != nil && !(old.Database == "active" && old.Attachments == "active") {
		result = stages.Registry.Remove(ctx, old)
	}
	return result
}

// PurgeManagedRestoreResources is the final erase owner for every registered
// restore resource, including the fixed installation pair. The preflight is
// pure and establishes exact set equality before any deletion starts.
func (stages *FilesystemRestoreStages) PurgeManagedRestoreResources(ctx context.Context) error {
	if !stages.acquireOperation() {
		return errors.New("managed restore resource purge is unavailable")
	}
	defer stages.releaseOperation()
	if ctx == nil || ctx.Err() != nil || stages == nil || !stages.opened || stages.parentFD < 0 || stages.CleanupDatabase == nil || stages.ListDatabaseStages == nil || stages.Registry == nil {
		return errors.New("managed restore resource purge is unavailable")
	}
	journal := stages.PurgePlanJournal
	if journal == nil {
		journal = stages.purgePlanFallback
	}
	var record managedRestorePurgeJournalRecord
	data, loadErr := journal.Load(ctx)
	if loadErr == nil {
		if err := decodeManagedRestorePurgeJournal(data, &record); err != nil {
			return err
		}
		if err := stages.validatePurgePlanResume(ctx, &record); err != nil {
			return err
		}
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return loadErr
	} else {
		plan, err := stages.preflightManagedRestoreResources(ctx)
		if err != nil {
			return err
		}
		record = newManagedRestorePurgeJournalRecord(plan)
		if err := saveManagedRestorePurgeJournal(ctx, journal, &record); err != nil {
			return err
		}
	}

	for index := range record.Actions {
		action := &record.Actions[index]
		if action.Kind == purgeActionRegistryClear {
			// Registry retirement is deliberately outside this operation. The
			// outer erase journal must durably record backups_purged before the
			// final deletion authority can be discarded.
			if stages.PurgeActionHook != nil {
				if err := stages.PurgeActionHook(action.Kind, false); err != nil {
					return err
				}
			}
			break
		}
		if action.State == purgeActionCompleted {
			continue
		}
		if action.State == purgeActionStarted {
			if err := stages.verifyPurgeActionPostcondition(ctx, action); err == nil {
				action.State = purgeActionCompleted
				if err := saveManagedRestorePurgeJournal(ctx, journal, &record); err != nil {
					return err
				}
				continue
			}
			// A crash can happen after the started checkpoint but before the
			// destructive call. Retry only when the exact target is still
			// present; a missing target without a postcondition is fail-closed.
			if err := stages.requirePurgeActionTarget(ctx, action); err != nil {
				return err
			}
			if stages.PurgeActionHook != nil {
				if err := stages.PurgeActionHook(action.Kind, true); err != nil {
					return err
				}
			}
			if err := stages.executePurgeAction(ctx, action); err != nil {
				return err
			}
			if stages.PurgeActionHook != nil {
				if err := stages.PurgeActionHook(action.Kind, false); err != nil {
					return err
				}
			}
			action.State = purgeActionCompleted
			if err := saveManagedRestorePurgeJournal(ctx, journal, &record); err != nil {
				return err
			}
			continue
		}
		if action.State != purgeActionPending {
			return errors.New("managed restore purge journal action state is invalid")
		}
		if err := stages.requirePurgeActionTarget(ctx, action); err != nil {
			return err
		}
		action.State = purgeActionStarted
		if err := saveManagedRestorePurgeJournal(ctx, journal, &record); err != nil {
			return err
		}
		if stages.PurgeActionHook != nil {
			if err := stages.PurgeActionHook(action.Kind, true); err != nil {
				return err
			}
		}
		if err := stages.executePurgeAction(ctx, action); err != nil {
			return err
		}
		if stages.PurgeActionHook != nil {
			if err := stages.PurgeActionHook(action.Kind, false); err != nil {
				return err
			}
		}
		action.State = purgeActionCompleted
		if err := saveManagedRestorePurgeJournal(ctx, journal, &record); err != nil {
			return err
		}
	}
	return unix.Fsync(stages.parentFD)
}

// FinalizeManagedRestoreResources is the only operation allowed to retire the
// registry and purge-plan journal. Callers invoke it after the outer erase
// checkpoint (and, in production, Central acknowledgement) is durable.
func (stages *FilesystemRestoreStages) FinalizeManagedRestoreResources(ctx context.Context) error {
	if !stages.acquireOperation() {
		return errors.New("managed restore resource finalization is unavailable")
	}
	defer stages.releaseOperation()
	if ctx == nil || ctx.Err() != nil || stages == nil || !stages.opened || stages.parentFD < 0 || stages.Registry == nil {
		return errors.New("managed restore resource finalization is unavailable")
	}
	journal := stages.PurgePlanJournal
	if journal == nil {
		journal = stages.purgePlanFallback
	}
	data, err := journal.Load(ctx)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	var record managedRestorePurgeJournalRecord
	if err := decodeManagedRestorePurgeJournal(data, &record); err != nil {
		return err
	}
	if err := stages.validatePurgePlanResume(ctx, &record); err != nil {
		return err
	}
	for index := range record.Actions {
		action := &record.Actions[index]
		if action.Kind == purgeActionRegistryClear {
			if action.State == purgeActionPending {
				for _, prior := range record.Actions[:index] {
					if prior.State != purgeActionCompleted {
						return errors.New("managed restore resource purge is incomplete")
					}
				}
				action.State = purgeActionStarted
				if err := saveManagedRestorePurgeJournal(ctx, journal, &record); err != nil {
					return err
				}
			}
			if action.State == purgeActionStarted {
				resources, listErr := stages.Registry.List(ctx)
				if listErr != nil {
					return errors.New("managed restore resource registry retirement is incomplete")
				}
				if len(resources) != 0 {
					if err := stages.executePurgeAction(ctx, action); err != nil {
						return err
					}
					resources, listErr = stages.Registry.List(ctx)
					if listErr != nil || len(resources) != 0 {
						return errors.New("managed restore resource registry retirement is incomplete")
					}
				}
				action.State = purgeActionCompleted
				if err := saveManagedRestorePurgeJournal(ctx, journal, &record); err != nil {
					return err
				}
			}
			if action.State != purgeActionCompleted {
				return errors.New("managed restore resource registry retirement is incomplete")
			}
			continue
		}
		if action.State != purgeActionCompleted {
			return errors.New("managed restore resource purge is incomplete")
		}
	}
	terminal, ok := stages.Registry.(interface{ PurgeAll(context.Context) error })
	if !ok {
		return errors.New("fixed restore registry cannot be purged")
	}
	resources, err := stages.Registry.List(ctx)
	if err != nil {
		return err
	}
	if record.Actions[len(record.Actions)-1].State == purgeActionCompleted && len(resources) != 0 {
		return errors.New("managed restore resource registry retirement is incomplete")
	}
	if len(resources) != 0 {
		if err := terminal.PurgeAll(ctx); err != nil {
			return err
		}
	}
	if err := journal.Clear(ctx); err != nil {
		return err
	}
	return unix.Fsync(stages.parentFD)
}

type managedRestorePurgePlan struct {
	fixed     ActiveReferences
	generated []ActiveReferences
}

const (
	purgeActionDatabase       = "database"
	purgeActionAttachments    = "attachments"
	purgeActionFixedResources = "fixed_resources"
	purgeActionFixedDatabase  = "fixed_database"
	purgeActionVerify         = "verify"
	purgeActionRegistryClear  = "registry_clear"
	purgeActionPending        = "pending"
	purgeActionStarted        = "started"
	purgeActionCompleted      = "completed"
)

type purgePlanJournal interface {
	Load(context.Context) ([]byte, error)
	Save(context.Context, []byte) error
	Clear(context.Context) error
}

type managedRestorePurgeAction struct {
	Kind        string `json:"kind"`
	Database    string `json:"database,omitempty"`
	Attachments string `json:"attachments,omitempty"`
	Fixed       bool   `json:"fixed,omitempty"`
	State       string `json:"state"`
}

type managedRestorePurgeJournalRecord struct {
	Version        uint8                       `json:"version"`
	RegistryDigest [32]byte                    `json:"registry_digest"`
	Actions        []managedRestorePurgeAction `json:"actions"`
}

func newManagedRestorePurgeJournalRecord(plan managedRestorePurgePlan) managedRestorePurgeJournalRecord {
	actions := make([]managedRestorePurgeAction, 0, len(plan.generated)*2+4)
	for _, resource := range plan.generated {
		actions = append(actions,
			managedRestorePurgeAction{Kind: purgeActionDatabase, Database: resource.Database, State: purgeActionPending},
			managedRestorePurgeAction{Kind: purgeActionAttachments, Attachments: resource.Attachments, State: purgeActionPending},
		)
	}
	actions = append(actions,
		managedRestorePurgeAction{Kind: purgeActionFixedResources, Database: plan.fixed.Database, Attachments: plan.fixed.Attachments, Fixed: true, State: purgeActionPending},
		managedRestorePurgeAction{Kind: purgeActionFixedDatabase, Database: plan.fixed.Database, Fixed: true, State: purgeActionPending},
		managedRestorePurgeAction{Kind: purgeActionVerify, Database: plan.fixed.Database, Attachments: plan.fixed.Attachments, Fixed: true, State: purgeActionPending},
		managedRestorePurgeAction{Kind: purgeActionRegistryClear, Fixed: true, State: purgeActionPending},
	)
	return managedRestorePurgeJournalRecord{Version: 1, RegistryDigest: managedRestoreRegistryDigest(append(append([]ActiveReferences(nil), plan.generated...), plan.fixed)), Actions: actions}
}

func saveManagedRestorePurgeJournal(ctx context.Context, journal purgePlanJournal, record *managedRestorePurgeJournalRecord) error {
	if journal == nil || record == nil {
		return errors.New("managed restore purge journal is unavailable")
	}
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	return journal.Save(ctx, data)
}

func decodeManagedRestorePurgeJournal(data []byte, record *managedRestorePurgeJournalRecord) error {
	if record == nil || len(data) == 0 || json.Unmarshal(data, record) != nil || record.Version != 1 || len(record.Actions) == 0 {
		return errors.New("managed restore purge journal is corrupt")
	}
	for _, action := range record.Actions {
		if action.Kind != purgeActionDatabase && action.Kind != purgeActionAttachments && action.Kind != purgeActionFixedResources && action.Kind != purgeActionFixedDatabase && action.Kind != purgeActionVerify && action.Kind != purgeActionRegistryClear {
			return errors.New("managed restore purge journal is invalid")
		}
		if !validManagedRestorePurgeActionShape(action) {
			return errors.New("managed restore purge journal identity is invalid")
		}
		if action.State != purgeActionPending && action.State != purgeActionStarted && action.State != purgeActionCompleted {
			return errors.New("managed restore purge journal action state is invalid")
		}
	}
	for index := range record.Actions {
		if record.Actions[index].State == purgeActionCompleted {
			for _, prior := range record.Actions[:index] {
				if prior.State != purgeActionCompleted {
					return errors.New("managed restore purge journal action order is invalid")
				}
			}
			continue
		}
		if record.Actions[index].State == purgeActionStarted {
			for _, prior := range record.Actions[:index] {
				if prior.State != purgeActionCompleted {
					return errors.New("managed restore purge journal action order is invalid")
				}
			}
		}
	}
	return nil
}

func validManagedRestorePurgeActionShape(action managedRestorePurgeAction) bool {
	switch action.Kind {
	case purgeActionDatabase:
		return !action.Fixed && validPostgresStageID(action.Database) && action.Attachments == ""
	case purgeActionAttachments:
		return !action.Fixed && action.Database == "" && validStageID(action.Attachments)
	case purgeActionFixedResources, purgeActionVerify:
		return action.Fixed && validReference(action.Database) && validFixedAttachmentIdentity(action.Attachments)
	case purgeActionFixedDatabase:
		return action.Fixed && validReference(action.Database) && action.Attachments == ""
	case purgeActionRegistryClear:
		return action.Fixed && action.Database == "" && action.Attachments == ""
	default:
		return false
	}
}

func validFixedAttachmentIdentity(value string) bool {
	return filepath.IsAbs(value) && filepath.Clean(value) == value && value != "/"
}

func (stages *FilesystemRestoreStages) validatePurgePlanResume(ctx context.Context, record *managedRestorePurgeJournalRecord) error {
	if record == nil {
		return errors.New("managed restore purge journal is invalid")
	}
	resources, err := stages.Registry.List(ctx)
	if err != nil {
		return err
	}
	if len(resources) == 0 {
		if err := validateManagedRestorePurgeActions(record.Actions, nil); err != nil {
			return err
		}
		for _, action := range record.Actions {
			if action.State != purgeActionCompleted && action.Kind != purgeActionRegistryClear {
				return errors.New("managed restore purge registry changed")
			}
		}
		return nil
	}
	if managedRestoreRegistryDigest(resources) != record.RegistryDigest {
		return errors.New("managed restore purge registry changed")
	}
	if err := validateManagedRestorePurgeActions(record.Actions, resources); err != nil {
		return err
	}
	// Unknown resources remain an immediate failure on restart. Missing
	// resources are intentionally left to their exact idempotent action: this
	// covers a crash after the external action and before its checkpoint.
	databaseNames, err := stages.ListDatabaseStages(ctx)
	if err != nil {
		return err
	}
	allowedDB := make(map[string]bool)
	for _, action := range record.Actions {
		if action.Database != "" {
			allowedDB[action.Database] = true
		}
	}
	seenPurgeNames := make(map[string]struct{}, len(databaseNames))
	for _, name := range databaseNames {
		if _, duplicate := seenPurgeNames[name]; duplicate {
			return errors.New("managed restore purge database is duplicated")
		}
		if !allowedDB[name] {
			return errors.New("managed restore purge database is not owned")
		}
		seenPurgeNames[name] = struct{}{}
	}
	for _, action := range record.Actions {
		if action.State == purgeActionPending && action.Database != "" {
			if _, present := seenPurgeNames[action.Database]; !present {
				return errors.New("managed restore purge pending database is missing")
			}
		}
	}
	names, err := snapshotDirectoryNames(ctx, stages.parentFD, maxManifestEntries)
	if err != nil {
		return err
	}
	allowedAttachments := make(map[string]bool)
	for _, action := range record.Actions {
		if action.Attachments != "" && !action.Fixed {
			allowedAttachments[action.Attachments] = true
		}
	}
	seenPurgeNames = make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, duplicate := seenPurgeNames[name]; duplicate {
			return errors.New("managed restore purge attachment is duplicated")
		}
		if !allowedAttachments[name] {
			return errors.New("managed restore purge attachment is not owned")
		}
		seenPurgeNames[name] = struct{}{}
	}
	for _, action := range record.Actions {
		if action.State == purgeActionPending && action.Attachments != "" && !action.Fixed {
			if _, present := seenPurgeNames[action.Attachments]; !present {
				return errors.New("managed restore purge pending attachment is missing")
			}
		}
	}
	return nil
}

func (stages *FilesystemRestoreStages) requirePurgeActionTarget(ctx context.Context, action *managedRestorePurgeAction) error {
	if action == nil {
		return errors.New("managed restore purge action is invalid")
	}
	switch action.Kind {
	case purgeActionDatabase:
		names, err := stages.ListDatabaseStages(ctx)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == action.Database {
				return nil
			}
		}
		return errors.New("managed restore purge pending database is missing")
	case purgeActionAttachments:
		names, err := snapshotDirectoryNames(ctx, stages.parentFD, maxManifestEntries)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == action.Attachments {
				return nil
			}
		}
		return errors.New("managed restore purge pending attachment is missing")
	case purgeActionFixedResources:
		if stages.VerifyFixedResources == nil {
			return errors.New("fixed restore resources are not verified")
		}
		return stages.VerifyFixedResources(ctx, []ActiveReferences{{Database: action.Database, Attachments: action.Attachments, Fixed: true}})
	case purgeActionFixedDatabase:
		names, err := stages.ListDatabaseStages(ctx)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == action.Database {
				return nil
			}
		}
		return errors.New("managed restore fixed database is missing")
	case purgeActionVerify:
		return nil
	default:
		return errors.New("managed restore purge action is invalid")
	}
}

func (stages *FilesystemRestoreStages) verifyPurgeActionPostcondition(ctx context.Context, action *managedRestorePurgeAction) error {
	if action == nil {
		return errors.New("managed restore purge action is invalid")
	}
	switch action.Kind {
	case purgeActionDatabase:
		names, err := stages.ListDatabaseStages(ctx)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == action.Database {
				return errors.New("managed restore database purge postcondition is incomplete")
			}
		}
		return nil
	case purgeActionAttachments:
		names, err := snapshotDirectoryNames(ctx, stages.parentFD, maxManifestEntries)
		if err != nil {
			return err
		}
		for _, name := range names {
			if name == action.Attachments {
				return errors.New("managed restore attachment purge postcondition is incomplete")
			}
		}
		return nil
	case purgeActionFixedResources:
		if stages.VerifyFixedPurgePostcondition == nil {
			return errors.New("fixed restore resources are not verified")
		}
		return stages.VerifyFixedPurgePostcondition(ctx, []ActiveReferences{{Database: action.Database, Attachments: action.Attachments, Fixed: true}})
	case purgeActionFixedDatabase:
		if stages.VerifyFixedDatabase == nil {
			return errors.New("fixed restore database is not verified")
		}
		return stages.VerifyFixedDatabase(ctx, action.Database)
	case purgeActionVerify:
		return stages.verifyManagedRestorePurgePostconditions(ctx, action.Database, action.Attachments)
	case purgeActionRegistryClear:
		resources, err := stages.Registry.List(ctx)
		if err != nil || len(resources) != 0 {
			return errors.New("managed restore resource registry retirement is incomplete")
		}
		return nil
	default:
		return errors.New("managed restore purge action is invalid")
	}
}

func validateManagedRestorePurgeActions(actions []managedRestorePurgeAction, resources []ActiveReferences) error {
	if len(actions) < 4 {
		return errors.New("managed restore purge journal action set is invalid")
	}
	if resources == nil {
		if actions[len(actions)-1].Kind != purgeActionRegistryClear {
			return errors.New("managed restore purge journal action order is invalid")
		}
		return nil
	}
	generated := make([]ActiveReferences, 0, len(resources))
	var fixed ActiveReferences
	for _, resource := range resources {
		if resource.Fixed {
			fixed = resource
		} else {
			generated = append(generated, resource)
		}
	}
	sort.Slice(generated, func(i, j int) bool { return generated[i].Database < generated[j].Database })
	expected := newManagedRestorePurgeJournalRecord(managedRestorePurgePlan{fixed: fixed, generated: generated}).Actions
	if len(expected) != len(actions) {
		return errors.New("managed restore purge journal action set is invalid")
	}
	for index := range expected {
		if expected[index].Kind != actions[index].Kind || expected[index].Database != actions[index].Database || expected[index].Attachments != actions[index].Attachments || expected[index].Fixed != actions[index].Fixed {
			return errors.New("managed restore purge journal action order is invalid")
		}
	}
	return nil
}

func (stages *FilesystemRestoreStages) executePurgeAction(ctx context.Context, action *managedRestorePurgeAction) error {
	switch action.Kind {
	case purgeActionDatabase:
		return stages.CleanupDatabase(ctx, action.Database)
	case purgeActionAttachments:
		return removeRestoreTree(ctx, stages.parentFD, action.Attachments, nil)
	case purgeActionFixedResources:
		if stages.PurgeFixedResources == nil {
			return errors.New("fixed restore resources are not verified")
		}
		return stages.PurgeFixedResources(ctx, []ActiveReferences{{Database: action.Database, Attachments: action.Attachments, Fixed: true}})
	case purgeActionFixedDatabase:
		if stages.PurgeAndVerifyFixedDatabase != nil {
			return stages.PurgeAndVerifyFixedDatabase(ctx, action.Database)
		}
		if stages.PurgeFixedDatabase == nil {
			return errors.New("fixed restore resources are not verified")
		}
		if err := stages.PurgeFixedDatabase(ctx, action.Database); err != nil {
			return err
		}
		if stages.VerifyFixedDatabase != nil {
			return stages.VerifyFixedDatabase(ctx, action.Database)
		}
		return nil
	case purgeActionVerify:
		return stages.verifyManagedRestorePurgePostconditions(ctx, action.Database, action.Attachments)
	case purgeActionRegistryClear:
		terminal, ok := stages.Registry.(interface{ PurgeAll(context.Context) error })
		if !ok {
			return errors.New("fixed restore registry cannot be purged")
		}
		return terminal.PurgeAll(ctx)
	default:
		return errors.New("managed restore purge action is invalid")
	}
}

func (stages *FilesystemRestoreStages) verifyManagedRestorePurgePostconditions(ctx context.Context, fixedDatabase, fixedRoot string) error {
	remainingDatabases, err := stages.ListDatabaseStages(ctx)
	if err != nil {
		return err
	}
	if len(remainingDatabases) != 1 || remainingDatabases[0] != fixedDatabase {
		return errors.New("managed restore database purge is incomplete")
	}
	remainingNames, err := snapshotDirectoryNames(ctx, stages.parentFD, maxManifestEntries)
	if err != nil {
		return err
	}
	if len(remainingNames) != 0 {
		return errors.New("managed restore attachment purge is incomplete")
	}
	if stages.VerifyFixedPurgePostcondition == nil {
		return errors.New("fixed restore resources are not verified")
	}
	return stages.VerifyFixedPurgePostcondition(ctx, []ActiveReferences{{Database: fixedDatabase, Attachments: fixedRoot, Fixed: true}})
}

func managedRestoreRegistryDigest(resources []ActiveReferences) [32]byte {
	canonical := append([]ActiveReferences(nil), resources...)
	sort.Slice(canonical, func(i, j int) bool {
		if canonical[i].Fixed != canonical[j].Fixed {
			return !canonical[i].Fixed
		}
		if canonical[i].Database != canonical[j].Database {
			return canonical[i].Database < canonical[j].Database
		}
		return canonical[i].Attachments < canonical[j].Attachments
	})
	data, _ := json.Marshal(canonical)
	return sha256.Sum256(data)
}

type memoryPurgePlanJournal struct {
	data []byte
}

func (journal *memoryPurgePlanJournal) Load(context.Context) ([]byte, error) {
	if journal.data == nil {
		return nil, os.ErrNotExist
	}
	return append([]byte(nil), journal.data...), nil
}
func (journal *memoryPurgePlanJournal) Save(_ context.Context, data []byte) error {
	journal.data = append([]byte(nil), data...)
	return nil
}
func (journal *memoryPurgePlanJournal) Clear(context.Context) error { journal.data = nil; return nil }

type filePurgePlanJournal struct {
	store *durable.Store
	name  string
	owner *FileResourceRegistry
}

func (journal *filePurgePlanJournal) Load(ctx context.Context) ([]byte, error) {
	if journal == nil || journal.owner == nil {
		return nil, errors.New("managed restore purge journal is unavailable")
	}
	journal.owner.mu.RLock()
	defer journal.owner.mu.RUnlock()
	data, err := journal.store.Read(ctx, journal.name)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Data []byte `json:"data"`
		Tag  string `json:"tag"`
	}
	if json.Unmarshal(data, &envelope) != nil {
		return nil, errors.New("managed restore purge journal is corrupt")
	}
	expected := purgeJournalTag(journal.owner.purgeKey, envelope.Data)
	actual, err := hex.DecodeString(envelope.Tag)
	if err != nil || !hmac.Equal(actual, expected[:]) {
		return nil, errors.New("managed restore purge journal authentication failed")
	}
	return envelope.Data, nil
}
func (journal *filePurgePlanJournal) Save(ctx context.Context, data []byte) error {
	if journal == nil || journal.owner == nil {
		return errors.New("managed restore purge journal is unavailable")
	}
	journal.owner.mu.RLock()
	defer journal.owner.mu.RUnlock()
	tag := purgeJournalTag(journal.owner.purgeKey, data)
	envelope, err := json.Marshal(struct {
		Data []byte `json:"data"`
		Tag  string `json:"tag"`
	}{Data: data, Tag: hex.EncodeToString(tag[:])})
	if err != nil {
		return err
	}
	return journal.store.Update(ctx, journal.name, func([]byte, bool) ([]byte, error) { return envelope, nil })
}
func (journal *filePurgePlanJournal) Clear(ctx context.Context) error {
	if journal == nil || journal.owner == nil {
		return errors.New("managed restore purge journal is unavailable")
	}
	journal.owner.mu.RLock()
	defer journal.owner.mu.RUnlock()
	return journal.store.Update(ctx, journal.name, func([]byte, bool) ([]byte, error) { return nil, nil })
}
func purgeJournalTag(key [32]byte, data []byte) [32]byte {
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("Plainpost.SyncNodeManagedPurge.v1\x00"))
	_, _ = mac.Write(data)
	var tag [32]byte
	copy(tag[:], mac.Sum(nil))
	return tag
}

// preflightManagedRestoreResources is pure: it may inspect authenticated
// registry state and discover resources, but it must not delete, clear, or
// rewrite anything. Every registered resource must exist exactly once and
// every discovered resource must be registered.
func (stages *FilesystemRestoreStages) preflightManagedRestoreResources(ctx context.Context) (managedRestorePurgePlan, error) {
	resources, err := stages.Registry.List(ctx)
	if err != nil {
		return managedRestorePurgePlan{}, err
	}
	if stages.CleanupDatabase == nil || stages.ListDatabaseStages == nil || stages.PurgeFixedResources == nil || (stages.PurgeFixedDatabase == nil && stages.PurgeAndVerifyFixedDatabase == nil) {
		return managedRestorePurgePlan{}, errors.New("managed restore purge actions are unavailable")
	}
	seen := make(map[ActiveReferences]struct{}, len(resources))
	var fixed ActiveReferences
	generated := make([]ActiveReferences, 0, len(resources))
	for _, resource := range resources {
		if _, ok := seen[resource]; ok {
			return managedRestorePurgePlan{}, errors.New("managed restore resource registry contains duplicate entries")
		}
		seen[resource] = struct{}{}
		if resource.Fixed {
			if !validFixedRegistryReference(resource) || !canonicalFixedRegistryReference(resource) || fixed != (ActiveReferences{}) {
				return managedRestorePurgePlan{}, errors.New("managed restore fixed resource registry is ambiguous")
			}
			fixed = resource
			continue
		}
		if !validGeneratedResource(resource) {
			return managedRestorePurgePlan{}, errors.New("managed restore generated resource pair is invalid")
		}
		generated = append(generated, resource)
	}
	if fixed == (ActiveReferences{}) {
		return managedRestorePurgePlan{}, errors.New("managed restore fixed resource registry is incomplete")
	}
	if stages.VerifyFixedResources == nil || stages.VerifyFixedPurgePostcondition == nil {
		return managedRestorePurgePlan{}, errors.New("fixed restore resources are not verified")
	}
	if err := stages.VerifyFixedResources(ctx, []ActiveReferences{fixed}); err != nil {
		return managedRestorePurgePlan{}, err
	}

	databaseStages, err := stages.ListDatabaseStages(ctx)
	if err != nil {
		return managedRestorePurgePlan{}, err
	}
	expectedDatabases := map[string]struct{}{fixed.Database: {}}
	for _, resource := range generated {
		expectedDatabases[resource.Database] = struct{}{}
	}
	seenDatabases := make(map[string]struct{}, len(databaseStages))
	for _, name := range databaseStages {
		if _, duplicate := seenDatabases[name]; duplicate {
			return managedRestorePurgePlan{}, errors.New("managed restore database resource is duplicated")
		}
		if _, registered := expectedDatabases[name]; !registered {
			return managedRestorePurgePlan{}, errors.New("managed restore database resource is not owned")
		}
		seenDatabases[name] = struct{}{}
	}
	if len(seenDatabases) != len(expectedDatabases) {
		return managedRestorePurgePlan{}, errors.New("managed restore database resource is missing")
	}

	names, err := snapshotDirectoryNames(ctx, stages.parentFD, maxManifestEntries)
	if err != nil {
		return managedRestorePurgePlan{}, err
	}
	expectedAttachments := make(map[string]struct{}, len(generated))
	for _, resource := range generated {
		expectedAttachments[resource.Attachments] = struct{}{}
	}
	seenAttachments := make(map[string]struct{}, len(names))
	for _, name := range names {
		if !validStageID(name) {
			return managedRestorePurgePlan{}, errors.New("managed restore resource is not owned")
		}
		if _, duplicate := seenAttachments[name]; duplicate {
			return managedRestorePurgePlan{}, errors.New("managed restore attachment resource is duplicated")
		}
		if _, registered := expectedAttachments[name]; !registered {
			return managedRestorePurgePlan{}, errors.New("managed restore attachment resource is not owned")
		}
		seenAttachments[name] = struct{}{}
	}
	if len(seenAttachments) != len(expectedAttachments) {
		return managedRestorePurgePlan{}, errors.New("managed restore attachment resource is missing")
	}
	sort.Slice(generated, func(i, j int) bool {
		if generated[i].Database != generated[j].Database {
			return generated[i].Database < generated[j].Database
		}
		return generated[i].Attachments < generated[j].Attachments
	})
	return managedRestorePurgePlan{fixed: fixed, generated: generated}, nil
}

// VerifyExactAttachmentRoot performs the pure existence/identity check for a
// previously registered original attachment root. It never removes entries.
func VerifyExactAttachmentRoot(ctx context.Context, root string) error {
	if ctx == nil || ctx.Err() != nil || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return errors.New("fixed attachment root is invalid")
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("fixed attachment root is invalid")
	}
	// macOS exposes temporary directories through /var -> /private/var. Resolve
	// parent aliases before the descriptor-relative walk, while rejecting a
	// symlink at the registered root itself above.
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(canonicalRoot) || filepath.Clean(canonicalRoot) != canonicalRoot || canonicalRoot == "/" {
		return errors.New("fixed attachment root is invalid")
	}
	fd, identity, err := openSnapshotRoot(canonicalRoot)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	uid, gid := uint64(unix.Geteuid()), uint64(unix.Getegid())
	if err := validateSnapshotDirectory(identity, identity.dev, uid, gid); err != nil {
		return errors.New("fixed attachment root is invalid")
	}
	return nil
}

// VerifyExactAttachmentRootEmpty proves both the registered root identity and
// the terminal purge postcondition. The root itself is retained, but its
// descriptor-relative managed tree must contain no entries.
func VerifyExactAttachmentRootEmpty(ctx context.Context, root string) error {
	if ctx == nil || ctx.Err() != nil || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return errors.New("fixed attachment root is invalid")
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("fixed attachment root is invalid")
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(canonicalRoot) || filepath.Clean(canonicalRoot) != canonicalRoot || canonicalRoot == "/" {
		return errors.New("fixed attachment root is invalid")
	}
	// Open exactly once and retain that descriptor through identity and
	// emptiness verification. A second pathname open would permit a swap after
	// the first check to redirect the postcondition to a different directory.
	fd, identity, err := openSnapshotRoot(canonicalRoot)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	var rootPathStat unix.Stat_t
	if err := unix.Lstat(canonicalRoot, &rootPathStat); err != nil || identity.mode&unix.S_IFMT != unix.S_IFDIR || identity.dev != uint64(rootPathStat.Dev) || identity.ino != uint64(rootPathStat.Ino) || identity.nlink != uint64(rootPathStat.Nlink) {
		return errors.New("fixed attachment root changed")
	}
	names, err := snapshotDirectoryNames(ctx, fd, maxManifestEntries)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		return nil
	}
	if len(names) != 1 || names[0] != filesystemBackendTransientDirectory {
		return errors.New("fixed attachment root purge postcondition is incomplete")
	}
	staging, err := unix.Openat(fd, filesystemBackendTransientDirectory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return errors.New("fixed attachment transient directory is invalid")
	}
	stagingInfo, statErr := snapshotFstat(staging)
	stagingNames, namesErr := snapshotDirectoryNames(ctx, staging, 0)
	closeErr := unix.Close(staging)
	current, currentErr := snapshotFstatat(fd, filesystemBackendTransientDirectory)
	if statErr != nil || namesErr != nil || closeErr != nil || currentErr != nil || !stagingInfo.stable(current) || validateSnapshotDirectory(stagingInfo, identity.dev, uint64(unix.Geteuid()), uint64(unix.Getegid())) != nil || len(stagingNames) != 0 {
		return errors.New("fixed attachment transient directory is invalid")
	}
	return nil
}

// PurgeExactAttachmentRoot removes the contents of one previously registered
// original attachment root while retaining the root itself. It is used only
// after the authenticated resource registry has selected the path; all
// descendants remain descriptor-relative and are checked for ownership,
// regular-file/ directory type, link count, and replacement races.
func PurgeExactAttachmentRoot(ctx context.Context, root string) error {
	if ctx == nil || ctx.Err() != nil || !filepath.IsAbs(root) || filepath.Clean(root) != root || root == "/" {
		return errors.New("fixed attachment root is invalid")
	}
	rootInfo, err := os.Lstat(root)
	if err != nil || rootInfo.Mode()&os.ModeSymlink != 0 {
		return errors.New("fixed attachment root is invalid")
	}
	canonicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(canonicalRoot) || filepath.Clean(canonicalRoot) != canonicalRoot || canonicalRoot == "/" {
		return errors.New("fixed attachment root is invalid")
	}
	fd, identity, err := openSnapshotRoot(canonicalRoot)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	uid, gid := uint64(unix.Geteuid()), uint64(unix.Getegid())
	if err := validateSnapshotDirectory(identity, identity.dev, uid, gid); err != nil {
		return errors.New("fixed attachment root is invalid")
	}
	nodes := 1
	if err := purgeFixedAttachmentDirectory(ctx, fd, identity.dev, uid, gid, 0, &nodes, nil); err != nil {
		return err
	}
	return nil
}

func purgeFixedAttachmentDirectory(ctx context.Context, directory int, device, uid, gid uint64, depth int, nodes *int, prefix []string) error {
	if ctx.Err() != nil || depth > maxRestoreAttachmentDepth || *nodes >= maxManifestEntries {
		return errors.New("fixed attachment purge bounds exceeded")
	}
	names, err := snapshotDirectoryNames(ctx, directory, maxManifestEntries-*nodes)
	if err != nil {
		return err
	}
	*nodes += len(names)
	for _, name := range names {
		before, err := snapshotFstatat(directory, name)
		if err != nil {
			return err
		}
		if before.mode&unix.S_IFMT == unix.S_IFDIR {
			if len(prefix) == 0 && name == filesystemBackendTransientDirectory {
				if err := validateSnapshotDirectory(before, device, uid, gid); err != nil {
					return errors.New("fixed attachment purge transient directory is invalid")
				}
				child, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
				if err != nil {
					return err
				}
				opened, openErr := snapshotFstat(child)
				emptyErr := error(nil)
				if openErr == nil {
					_, emptyErr = snapshotDirectoryNames(ctx, child, 0)
				}
				restoreTreeAfterTransientRead(directory, name)
				closeErr := unix.Close(child)
				current, currentErr := snapshotFstatat(directory, name)
				if openErr != nil || emptyErr != nil || closeErr != nil || currentErr != nil || !before.stable(opened) || !opened.stable(current) {
					return errors.New("fixed attachment purge transient directory changed")
				}
				continue
			}
			if !validAttachmentComponent(name) {
				return errors.New("fixed attachment purge entry is invalid")
			}
			if err := validateSnapshotDirectory(before, device, uid, gid); err != nil {
				return err
			}
			child, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			opened, openErr := snapshotFstat(child)
			if openErr != nil || !before.stable(opened) {
				_ = unix.Close(child)
				return errors.New("fixed attachment purge directory changed")
			}
			nextPrefix := append(append([]string(nil), prefix...), name)
			err = purgeFixedAttachmentDirectory(ctx, child, device, uid, gid, depth+1, nodes, nextPrefix)
			afterOpened, afterErr := snapshotFstat(child)
			closeErr := unix.Close(child)
			if err != nil {
				return err
			}
			if afterErr != nil || closeErr != nil {
				return errors.New("fixed attachment purge directory changed")
			}
			after, afterPathErr := snapshotFstatat(directory, name)
			// Directory contents are intentionally changed by the recursive
			// purge, so size/mtime are expected to differ. Keep the pinned
			// identity and ownership/mode checks, which detect replacement or
			// privilege changes without rejecting our own child removals.
			if afterPathErr != nil || !sameOwnedDirectory(opened, afterOpened) || !sameOwnedDirectory(before, after) {
				return errors.New("fixed attachment purge directory changed")
			}
			if err := restoreTreeUnlinkat(directory, name, unix.AT_REMOVEDIR); err != nil {
				return err
			}
		} else {
			if !validRestoreTreeComponent(prefix, name) {
				return errors.New("fixed attachment purge entry is invalid")
			}
			if err := validateSnapshotFile(before, device, uid, gid); err != nil {
				return errors.New("fixed attachment purge rejects special entry")
			}
			after, afterErr := snapshotFstatat(directory, name)
			if afterErr != nil || !before.stable(after) {
				return errors.New("fixed attachment purge file changed")
			}
			if err := restoreTreeUnlinkat(directory, name, 0); err != nil {
				return err
			}
		}
		if err := unix.Fsync(directory); err != nil {
			return err
		}
	}
	return unix.Fsync(directory)
}

func sameOwnedDirectory(left, right snapshotIdentity) bool {
	// nlink, size, and mtime legitimately change as children are removed;
	// dev/inode plus type and ownership still pin the opened directory.
	return left.same(right) && left.mode == right.mode && left.uid == right.uid && left.gid == right.gid
}

type filesystemAttachmentStage struct {
	owner    *FilesystemRestoreStages
	parentFD int
	id       string
	fd       int
	identity snapshotIdentity
	device   uint64
	uid      uint64
	gid      uint64
	sealed   bool
	mu       sync.Mutex
	expected []restoreTreeNode
}

func (stage *filesystemAttachmentStage) ID() string {
	if stage == nil {
		return ""
	}
	return stage.id
}
func (stage *filesystemAttachmentStage) Write(ctx context.Context, entry Entry, source io.Reader) error {
	if stage != nil {
		stage.mu.Lock()
		defer stage.mu.Unlock()
	}
	if stage == nil || stage.fd < 0 || stage.sealed || ctx == nil || ctx.Err() != nil || !validRestoreEntry(entry) || !strings.HasPrefix(entry.Name, "attachments/") || source == nil {
		return errors.New("restore attachment write is invalid")
	}
	root, err := snapshotFstat(stage.fd)
	if err != nil || validateSnapshotDirectory(root, stage.device, stage.uid, stage.gid) != nil {
		return errors.New("restore attachment stage is invalid")
	}
	components := splitAttachmentName(strings.TrimPrefix(entry.Name, "attachments/"))
	if len(components) > maxSnapshotDepth {
		return errors.New("restore attachment depth exceeds limit")
	}
	parent, err := unix.Dup(stage.fd)
	if err != nil {
		return err
	}
	defer unix.Close(parent)
	for _, component := range components[:len(components)-1] {
		if err := unix.Mkdirat(parent, component, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return err
		}
		next, err := unix.Openat(parent, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return errors.New("restore attachment directory is invalid")
		}
		var stat unix.Stat_t
		if err := unix.Fstat(next, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0o777 != 0o700 || uint64(stat.Dev) != stage.device || uint64(stat.Uid) != stage.uid || uint64(stat.Gid) != stage.gid {
			_ = unix.Close(next)
			return errors.New("restore attachment directory is invalid")
		}
		_ = unix.Close(parent)
		parent = next
	}
	name := components[len(components)-1]
	fd, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if err != nil {
		return fmt.Errorf("create restore attachment: %w", err)
	}
	complete := false
	defer func() {
		if !complete {
			_ = unix.Unlinkat(parent, name, 0)
		}
	}()
	file := os.NewFile(uintptr(fd), "plainpost-restore-attachment")
	buffer := make([]byte, 32*1024)
	defer wipeBytes(buffer)
	hash := sha256.New()
	var written uint64
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return err
		}
		n, readErr := source.Read(buffer)
		if n > 0 {
			if ^uint64(0)-written < uint64(n) {
				_ = file.Close()
				return errors.New("restore attachment is too large")
			}
			count, writeErr := file.Write(buffer[:n])
			if count > 0 {
				_, _ = hash.Write(buffer[:count])
				written += uint64(count)
			}
			if writeErr != nil || count != n {
				_ = file.Close()
				return io.ErrShortWrite
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = file.Close()
			return readErr
		}
	}
	var digest [32]byte
	copy(digest[:], hash.Sum(nil))
	if written != entry.Size || digest != entry.SHA256 {
		_ = file.Close()
		return errors.New("restore attachment digest mismatch")
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	complete = true
	prefix := ""
	for _, component := range components[:len(components)-1] {
		if prefix != "" {
			prefix += "/"
		}
		prefix += component
		if !expectedTreeContains(stage.expected, prefix) {
			stage.expected = append(stage.expected, restoreTreeNode{name: prefix, directory: true, mode: 0o700})
		}
	}
	fileName := strings.Join(components, "/")
	stage.expected = append(stage.expected, restoreTreeNode{name: fileName, mode: 0o600, size: entry.Size, digest: entry.SHA256})
	return nil
}
func expectedTreeContains(nodes []restoreTreeNode, name string) bool {
	for _, node := range nodes {
		if node.name == name {
			return true
		}
	}
	return false
}
func (stage *filesystemAttachmentStage) Seal(ctx context.Context) ([32]byte, error) {
	if stage != nil {
		stage.mu.Lock()
		defer stage.mu.Unlock()
	}
	if stage == nil || stage.fd < 0 || stage.sealed || ctx == nil || ctx.Err() != nil {
		return [32]byte{}, errors.New("restore attachment stage is closed")
	}
	if err := syncRestoreDirectories(ctx, stage.fd); err != nil {
		return [32]byte{}, err
	}
	if err := unix.Fsync(stage.parentFD); err != nil {
		return [32]byte{}, err
	}
	if stage.owner == nil || stage.owner.MaxBytes == 0 {
		return [32]byte{}, errors.New("restore attachment byte cap is unavailable")
	}
	nodes, err := scanRestoreTree(ctx, stage.fd, stage.owner.MaxBytes)
	if err != nil {
		return [32]byte{}, err
	}
	digest := digestRestoreTree(nodes)
	if digest == [32]byte{} || digest != digestRestoreTree(stage.expected) {
		return [32]byte{}, errors.New("restore attachment tree digest is invalid")
	}
	opened, openedErr := snapshotFstat(stage.fd)
	path, pathErr := snapshotFstatat(stage.parentFD, stage.id)
	if openedErr != nil || pathErr != nil || validateSnapshotDirectory(opened, stage.device, stage.uid, stage.gid) != nil || !stage.identity.same(opened) || !opened.stable(path) {
		return [32]byte{}, errors.New("restore attachment stage changed")
	}
	if err := unix.Close(stage.fd); err != nil {
		stage.fd = -1
		return [32]byte{}, err
	}
	stage.fd = -1
	stage.sealed = true
	stage.release()
	return digest, nil
}
func syncRestoreDirectories(ctx context.Context, directory int) error {
	nodes := 1
	var syncTree func(int, int) error
	syncTree = func(current, depth int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > maxRestoreAttachmentDepth || nodes >= maxManifestEntries {
			return errors.New("restore tree bounds exceeded")
		}
		names, err := snapshotDirectoryNames(ctx, current, maxManifestEntries-nodes)
		if err != nil {
			return err
		}
		nodes += len(names)
		for _, name := range names {
			info, err := snapshotFstatat(current, name)
			if err != nil {
				return err
			}
			if info.mode&unix.S_IFMT != unix.S_IFDIR {
				continue
			}
			child, err := unix.Openat(current, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			opened, openErr := snapshotFstat(child)
			if openErr != nil || !info.stable(opened) {
				_ = unix.Close(child)
				return errors.New("restore tree directory changed")
			}
			err = syncTree(child, depth+1)
			restoreTreeAfterSyncDirectory(current, name)
			afterOpened, afterOpenedErr := snapshotFstat(child)
			closeErr := unix.Close(child)
			if err != nil {
				return err
			}
			if afterOpenedErr != nil {
				return afterOpenedErr
			}
			if closeErr != nil {
				return closeErr
			}
			after, afterErr := snapshotFstatat(current, name)
			if afterErr != nil || !opened.stable(afterOpened) || !info.stable(after) || !afterOpened.stable(after) {
				return errors.New("restore tree directory changed")
			}
		}
		return unix.Fsync(current)
	}
	return syncTree(directory, 0)
}
func (stage *filesystemAttachmentStage) Cleanup(ctx context.Context) error {
	if stage != nil {
		stage.mu.Lock()
		defer stage.mu.Unlock()
	}
	if stage == nil {
		return nil
	}
	owner := stage.owner
	if owner == nil || !owner.acquireOperation() {
		return errors.New("restore attachment stage parent is unavailable")
	}
	defer owner.releaseOperation()
	if stage.fd >= 0 {
		_ = unix.Close(stage.fd)
		stage.fd = -1
	}
	if !validStageID(stage.id) {
		return errors.New("restore attachment stage identity is invalid")
	}
	err := removeRestoreTree(ctx, owner.parentFD, stage.id, &stage.identity)
	if err == nil {
		stage.release()
	}
	return err
}
func (stage *filesystemAttachmentStage) release() {
	if stage == nil || stage.owner == nil || stage.owner.lifecycle == nil {
		return
	}
	stage.owner.lifecycle.mu.Lock()
	defer stage.owner.lifecycle.mu.Unlock()
	if stage.owner.lifecycle.handles[stage.id] == stage {
		delete(stage.owner.lifecycle.handles, stage.id)
		stage.owner.lifecycle.active--
	}
}
func validStageID(value string) bool {
	if !strings.HasPrefix(value, "restore-") || len(value) != len("restore-")+32 {
		return false
	}
	for _, c := range value[len("restore-"):] {
		if !((c >= 'a' && c <= 'f') || (c >= '0' && c <= '9')) {
			return false
		}
	}
	return true
}
func removeRestoreTree(ctx context.Context, parent int, name string, expected *snapshotIdentity) error {
	if ctx == nil || ctx.Err() != nil || !validStageID(name) {
		return errors.New("restore cleanup identity is invalid")
	}
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	parentInfo, err := snapshotFstat(parent)
	if err != nil {
		_ = unix.Close(fd)
		return err
	}
	uid, gid := uint64(unix.Geteuid()), uint64(unix.Getegid())
	rootInfo, err := snapshotFstat(fd)
	if err != nil || validateSnapshotDirectory(rootInfo, parentInfo.dev, uid, gid) != nil {
		_ = unix.Close(fd)
		return errors.New("restore cleanup stage is invalid")
	}
	pathInfo, err := snapshotFstatat(parent, name)
	if err != nil || !rootInfo.stable(pathInfo) || (expected != nil && !expected.same(rootInfo)) {
		_ = unix.Close(fd)
		return errors.New("restore cleanup stage changed")
	}
	nodes := 1
	var remove func(int, int, []string) error
	remove = func(directory int, depth int, prefix []string) (result error) {
		mutated := false
		defer func() {
			if mutated {
				result = errors.Join(result, restoreTreeFsync(directory))
			}
		}()
		if err := ctx.Err(); err != nil {
			return err
		}
		if depth > maxRestoreAttachmentDepth {
			return errors.New("restore cleanup bounds exceeded")
		}
		names, err := snapshotDirectoryNames(ctx, directory, maxManifestEntries-nodes)
		if err != nil {
			return err
		}
		nodes += len(names)
		for _, child := range names {
			if err := ctx.Err(); err != nil {
				return err
			}
			info, err := snapshotFstatat(directory, child)
			if err != nil {
				return err
			}
			if info.mode&unix.S_IFMT == unix.S_IFDIR {
				if !validAttachmentComponent(child) {
					return errors.New("restore cleanup bounds exceeded")
				}
				if err := validateSnapshotDirectory(info, parentInfo.dev, uid, gid); err != nil {
					return errors.New("restore cleanup directory is invalid")
				}
				restoreTreeBeforeOpenDirectory(directory, child)
				next, err := unix.Openat(directory, child, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
				if err != nil {
					return err
				}
				opened, openedErr := snapshotFstat(next)
				if openedErr != nil || !info.stable(opened) {
					_ = unix.Close(next)
					return errors.New("restore cleanup directory changed")
				}
				nextPrefix := append(append([]string(nil), prefix...), child)
				err = remove(next, depth+1, nextPrefix)
				afterOpened, afterOpenedErr := snapshotFstat(next)
				closeErr := unix.Close(next)
				if err != nil {
					return err
				}
				if afterOpenedErr != nil {
					return afterOpenedErr
				}
				if closeErr != nil {
					return closeErr
				}
				current, currentErr := snapshotFstatat(directory, child)
				if currentErr != nil || !opened.same(afterOpened) || !info.same(current) || !afterOpened.same(current) {
					return errors.New("restore cleanup directory changed")
				}
				if err := restoreTreeUnlinkat(directory, child, unix.AT_REMOVEDIR); err != nil {
					return err
				}
				mutated = true
			} else {
				if !validRestoreTreeComponent(prefix, child) {
					return errors.New("restore cleanup bounds exceeded")
				}
				if err := validateSnapshotFile(info, parentInfo.dev, uid, gid); err != nil {
					return errors.New("restore cleanup rejects special entry")
				}
				current, currentErr := snapshotFstatat(directory, child)
				if currentErr != nil || !info.stable(current) {
					return errors.New("restore cleanup file changed")
				}
				if err := restoreTreeUnlinkat(directory, child, 0); err != nil {
					return err
				}
				mutated = true
			}
		}
		return restoreTreeFsync(directory)
	}
	err = remove(fd, 0, nil)
	closeErr := unix.Close(fd)
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	pathInfo, pathErr := snapshotFstatat(parent, name)
	if pathErr != nil || !rootInfo.same(pathInfo) {
		return errors.New("restore cleanup stage changed")
	}
	if err := restoreTreeUnlinkat(parent, name, unix.AT_REMOVEDIR); err != nil {
		return err
	}
	return restoreTreeFsync(parent)
}

type restoreTreeNode struct {
	name      string
	directory bool
	mode      uint32
	size      uint64
	digest    [32]byte
}

func digestRestoreTree(entries []restoreTreeNode) [32]byte {
	ordered := append([]restoreTreeNode(nil), entries...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].name < ordered[j].name })
	hash := sha256.New()
	_, _ = hash.Write([]byte("Plainpost.RestoreTree.v1"))
	for _, entry := range ordered {
		_, _ = hash.Write([]byte(entry.name))
		_, _ = hash.Write([]byte{0})
		var value [8]byte
		binary.BigEndian.PutUint64(value[:], entry.size)
		_, _ = hash.Write(value[:])
		var mode [4]byte
		binary.BigEndian.PutUint32(mode[:], entry.mode)
		_, _ = hash.Write(mode[:])
		if entry.directory {
			_, _ = hash.Write([]byte{1})
		} else {
			_, _ = hash.Write([]byte{0})
		}
		_, _ = hash.Write(entry.digest[:])
	}
	var result [32]byte
	copy(result[:], hash.Sum(nil))
	return result
}
func scanRestoreTree(ctx context.Context, root int, maxBytes uint64) ([]restoreTreeNode, error) {
	rootInfo, err := snapshotFstat(root)
	if err != nil {
		return nil, err
	}
	uid, gid := uint64(unix.Geteuid()), uint64(unix.Getegid())
	if err := validateSnapshotDirectory(rootInfo, rootInfo.dev, uid, gid); err != nil {
		return nil, errors.New("restore tree root is invalid")
	}
	nodes := []restoreTreeNode{{name: "", directory: true, mode: 0o700}}
	reserved := len(nodes)
	var bytes uint64
	var visit func(int, string, int) error
	visit = func(directory int, prefix string, depth int) error {
		if ctx == nil || ctx.Err() != nil || depth > maxRestoreAttachmentDepth {
			return errors.New("restore tree bounds exceeded")
		}
		names, err := snapshotDirectoryNames(ctx, directory, maxManifestEntries-reserved)
		if err != nil {
			return err
		}
		// Reserve the complete, bounded directory page before descending. That
		// keeps grandchildren from spending capacity already represented by
		// their ancestor's unvisited siblings.
		reserved += len(names)
		for _, name := range names {
			if len(nodes) >= maxManifestEntries {
				return errors.New("restore tree node is invalid")
			}
			info, err := snapshotFstatat(directory, name)
			if err != nil {
				return err
			}
			full := name
			if prefix != "" {
				full = prefix + "/" + name
			}
			prefixComponents := []string(nil)
			if prefix != "" {
				prefixComponents = splitAttachmentName(prefix)
			}
			switch info.mode & unix.S_IFMT {
			case unix.S_IFDIR:
				if !validAttachmentComponent(name) {
					return errors.New("restore tree node is invalid")
				}
				if err := validateSnapshotDirectory(info, rootInfo.dev, uid, gid); err != nil {
					return errors.New("restore tree directory is invalid")
				}
				nodes = append(nodes, restoreTreeNode{name: full, directory: true, mode: 0o700})
				next, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
				if err != nil {
					return err
				}
				opened, openErr := snapshotFstat(next)
				if openErr != nil || !info.stable(opened) {
					_ = unix.Close(next)
					return errors.New("restore tree directory changed")
				}
				err = visit(next, full, depth+1)
				afterOpened, afterOpenErr := snapshotFstat(next)
				closeErr := unix.Close(next)
				after, afterErr := snapshotFstatat(directory, name)
				if err != nil {
					return err
				}
				if afterOpenErr != nil {
					return afterOpenErr
				}
				if closeErr != nil {
					return closeErr
				}
				if afterErr != nil || !opened.stable(afterOpened) || !info.stable(after) || !afterOpened.stable(after) {
					return errors.New("restore tree directory changed")
				}
			case unix.S_IFREG:
				if !validRestoreTreeComponent(prefixComponents, name) {
					return errors.New("restore tree node is invalid")
				}
				if err := validateSnapshotFile(info, rootInfo.dev, uid, gid); err != nil {
					return errors.New("restore tree file is invalid")
				}
				if uint64(info.size) > maxBytes-bytes {
					return errors.New("restore tree byte limit exceeded")
				}
				bytes += uint64(info.size)
				fd, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
				if err != nil {
					return err
				}
				file := os.NewFile(uintptr(fd), "plainpost-restore-tree")
				opened, openErr := snapshotFstat(fd)
				if openErr != nil || !info.stable(opened) {
					_ = file.Close()
					return errors.New("restore tree file changed")
				}
				hash := sha256.New()
				buffer := make([]byte, 32*1024)
				read, readErr := io.CopyBuffer(hash, io.LimitReader(file, info.size+1), buffer)
				wipeBytes(buffer)
				afterOpened, afterOpenErr := snapshotFstat(fd)
				closeErr := file.Close()
				after, afterErr := snapshotFstatat(directory, name)
				if readErr != nil {
					return readErr
				}
				if read != info.size || afterOpenErr != nil || afterErr != nil || !opened.stable(afterOpened) || !info.stable(after) || !afterOpened.stable(after) {
					return errors.New("restore tree file changed during read")
				}
				if closeErr != nil {
					return closeErr
				}
				var digest [32]byte
				copy(digest[:], hash.Sum(nil))
				nodes = append(nodes, restoreTreeNode{name: full, mode: 0o600, size: uint64(info.size), digest: digest})
			default:
				return errors.New("restore tree rejects special entry")
			}
		}
		return nil
	}
	if err := visit(root, "", 0); err != nil {
		return nil, err
	}
	return nodes, nil
}
