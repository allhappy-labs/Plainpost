//go:build darwin || linux

// Package erasefs provides the concrete local filesystem owners used by the
// erase saga. Its constructors retain filesystem locations, so lifecycle sees
// only its account-bound purge and receipt-writing interfaces.
package erasefs

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path"
	"sort"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/allhappy-labs/plainpost/services/internal/node/lifecycle"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	defaultMaxNodes = 4096
	defaultMaxBytes = uint64(1 << 34)
	maxDepth        = 32
	receiptSize     = 74
)

// BackupConfig describes one exact, private root containing only account
// backup trees. ExternalCopies reports copies that this local owner must never
// erase (for example an immutable destination); it receives no filesystem
// path and its true result is carried only as an operator obligation.
type BackupConfig struct {
	Root                string
	UID, GID            uint32
	MaxNodes            int
	MaxBytes            uint64
	RequirePrivateMount bool
	PrivateMountRoot    string
	ExternalCopies      func(context.Context, identity.AccountID) (bool, error)
	// ManagedResources retires non-backup resources owned by the same Node,
	// such as historical restore stages. It runs before the erase result is
	// returned, while its registry authority remains durable for recovery.
	ManagedResources func(context.Context, identity.AccountID) error
	// FinalizeManagedResources retires the managed-resource registry and purge
	// journal only after the outer erase checkpoint and Central acknowledgement.
	FinalizeManagedResources func(context.Context, identity.AccountID) error
}

// ManagedBackups satisfies lifecycle's Backups seam.
type ManagedBackups struct {
	config      BackupConfig
	afterPlan   func() error // deterministic test failpoint; never set by callers.
	afterVerify func() error
	afterUnlink func()
	fsync       func(int) error
}

func NewManagedBackups(config BackupConfig) (*ManagedBackups, error) {
	if !validAbsolutePath(config.Root) || config.Root == "/" {
		return nil, errors.New("managed backup root is invalid")
	}
	if config.RequirePrivateMount && (config.PrivateMountRoot != config.Root || !validAbsolutePath(config.PrivateMountRoot)) {
		return nil, errors.New("managed backup private mount is required")
	}
	if config.RequirePrivateMount && !privateMountRoot(config.Root) {
		return nil, errors.New("managed backup root is not a private mount")
	}
	if config.MaxNodes == 0 {
		config.MaxNodes = defaultMaxNodes
	}
	if config.MaxBytes == 0 {
		config.MaxBytes = defaultMaxBytes
	}
	if config.MaxNodes < 1 || config.MaxNodes > defaultMaxNodes || config.MaxBytes > defaultMaxBytes {
		return nil, errors.New("managed backup limits are invalid")
	}
	return &ManagedBackups{config: config, fsync: unix.Fsync}, nil
}

func (owner *ManagedBackups) PurgeManaged(ctx context.Context, account identity.AccountID) (bool, error) {
	if owner == nil || ctx == nil || ctx.Err() != nil || account.IsZero() {
		return false, errors.New("managed backup purge is unavailable")
	}
	root, rootID, err := openExactDirectory(owner.config.Root)
	if err != nil {
		return false, errors.New("managed backup root is unavailable")
	}
	defer unix.Close(root)
	if !privateDirectory(rootID, owner.config.UID, owner.config.GID, rootID.dev) {
		return false, errors.New("managed backup root is unsafe")
	}
	name := accountDirectory(account)
	before, err := fstatat(root, name)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			if !configuredDirectoryStill(owner.config.Root, rootID) || owner.fsync(root) != nil || !configuredDirectoryStill(owner.config.Root, rootID) {
				return false, errors.New("sync managed backup root")
			}
			if owner.config.ManagedResources != nil {
				if err := owner.config.ManagedResources(ctx, account); err != nil {
					return false, errors.New("purge managed restore resources")
				}
			}
			return owner.external(ctx, account)
		}
		return false, errors.New("managed backup account root is unavailable")
	}
	if !privateDirectory(before, owner.config.UID, owner.config.GID, rootID.dev) {
		return false, errors.New("managed backup account root is unsafe")
	}
	accountFD, err := unix.Openat(root, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return false, errors.New("managed backup account root is unsafe")
	}
	defer unix.Close(accountFD)
	opened, err := fstat(accountFD)
	if err != nil || !before.sameObject(opened) {
		return false, errors.New("managed backup account root changed")
	}
	plan := deletionPlan{nodes: 1, maxNodes: owner.config.MaxNodes, maxBytes: owner.config.MaxBytes, device: rootID.dev, uid: owner.config.UID, gid: owner.config.GID, fsync: owner.fsync, afterUnlink: owner.afterUnlink}
	entries, err := plan.scan(ctx, accountFD, 0, true)
	if err != nil {
		return false, err
	}
	if owner.afterPlan != nil {
		if err := owner.afterPlan(); err != nil {
			return false, err
		}
	}
	if !configuredDirectoryStill(owner.config.Root, rootID) {
		return false, errors.New("managed backup root changed")
	}
	if err := plan.verify(ctx, accountFD, entries, true); err != nil {
		return false, err
	}
	if owner.afterVerify != nil {
		if err := owner.afterVerify(); err != nil {
			return false, err
		}
	}
	if err := plan.verify(ctx, accountFD, entries, true); err != nil {
		return false, err
	}
	if err := plan.remove(ctx, accountFD, entries); err != nil {
		return false, err
	}
	if current, err := fstatat(root, name); err != nil || !before.sameObject(current) {
		return false, errors.New("managed backup account root changed")
	}
	if err := unix.Unlinkat(root, name, unix.AT_REMOVEDIR); err != nil {
		return false, errors.New("remove managed backup account root")
	}
	if err := owner.fsync(root); err != nil {
		return false, errors.New("sync managed backup root")
	}
	if !configuredDirectoryStill(owner.config.Root, rootID) {
		return false, errors.New("managed backup root changed")
	}
	if owner.config.ManagedResources != nil {
		if err := owner.config.ManagedResources(ctx, account); err != nil {
			return false, errors.New("purge managed restore resources")
		}
	}
	return owner.external(ctx, account)
}

func (owner *ManagedBackups) FinalizeManaged(ctx context.Context, account identity.AccountID) error {
	if owner == nil || ctx == nil || ctx.Err() != nil || account.IsZero() || owner.config.FinalizeManagedResources == nil {
		return errors.New("managed resource finalization is unavailable")
	}
	return owner.config.FinalizeManagedResources(ctx, account)
}

func (owner *ManagedBackups) ExternalCopiesCleared(ctx context.Context, account identity.AccountID) (bool, error) {
	operator, err := owner.external(ctx, account)
	return !operator, err
}

func (owner *ManagedBackups) external(ctx context.Context, account identity.AccountID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if owner.config.ExternalCopies == nil {
		return false, nil
	}
	operator, err := owner.config.ExternalCopies(ctx, account)
	if err != nil {
		return false, errors.New("discover external backup copies")
	}
	return operator, nil
}

// ReceiptConfig identifies an existing, private receipt parent and its single
// stable filename. The writer never creates parent directories.
type ReceiptConfig struct {
	Parent   string
	Name     string
	UID, GID uint32
}

// FileReceiptWriter satisfies lifecycle.ReceiptWriter.
type FileReceiptWriter struct{ config ReceiptConfig }

func NewReceiptWriter(config ReceiptConfig) (*FileReceiptWriter, error) {
	if !validAbsolutePath(config.Parent) || config.Parent == "/" || !validReceiptName(config.Name) {
		return nil, errors.New("erase receipt configuration is invalid")
	}
	return &FileReceiptWriter{config: config}, nil
}

func (writer *FileReceiptWriter) Write(ctx context.Context, receipt lifecycle.EraseReceipt) error {
	if writer == nil || ctx == nil || ctx.Err() != nil {
		return errors.New("erase receipt writer is unavailable")
	}
	bytes, err := encodeReceipt(receipt)
	if err != nil {
		return err
	}
	parent, parentID, err := openExactDirectory(writer.config.Parent)
	if err != nil {
		return errors.New("erase receipt parent is unavailable")
	}
	defer unix.Close(parent)
	if !privateDirectory(parentID, writer.config.UID, writer.config.GID, parentID.dev) {
		return errors.New("erase receipt parent is unsafe")
	}
	digest := sha256.Sum256(bytes)
	temporary := "." + writer.config.Name + "." + hex.EncodeToString(digest[:]) + ".tmp"
	if existing, err := readReceiptExact(parent, writer.config.Name, writer.config.UID, writer.config.GID, parentID.dev, false); err == nil {
		if string(existing) == string(bytes) {
			return cleanupTemporary(parent, temporary, bytes, writer.config.UID, writer.config.GID, parentID.dev)
		}
		old, oldErr := decodeReceipt(existing)
		newReceipt, newErr := decodeReceipt(bytes)
		if oldErr != nil || newErr != nil || old.TargetHandle != newReceipt.TargetHandle || old.Generation != newReceipt.Generation || !old.OperatorActionRequired || newReceipt.OperatorActionRequired {
			return errors.New("erase receipt already differs")
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return errors.New("read erase receipt")
	}

	if err := writeTemporary(parent, temporary, bytes, writer.config.UID, writer.config.GID, parentID.dev); err != nil {
		return err
	}
	if !configuredDirectoryStill(writer.config.Parent, parentID) {
		return errors.New("erase receipt parent changed")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := unix.Linkat(parent, temporary, parent, writer.config.Name, 0); err != nil {
		if errors.Is(err, unix.EEXIST) {
			existing, readErr := readReceiptExact(parent, writer.config.Name, writer.config.UID, writer.config.GID, parentID.dev, false)
			if readErr == nil && string(existing) == string(bytes) {
				return cleanupTemporary(parent, temporary, bytes, writer.config.UID, writer.config.GID, parentID.dev)
			}
			if readErr == nil {
				old, oldErr := decodeReceipt(existing)
				newReceipt, newErr := decodeReceipt(bytes)
				if oldErr == nil && newErr == nil && old.TargetHandle == newReceipt.TargetHandle && old.Generation == newReceipt.Generation && old.OperatorActionRequired && !newReceipt.OperatorActionRequired {
					if renameErr := unix.Renameat(parent, temporary, parent, writer.config.Name); renameErr == nil {
						if syncErr := unix.Fsync(parent); syncErr == nil {
							return nil
						}
					}
				}
			}
		}
		return errors.New("publish erase receipt")
	}
	if err := unix.Fsync(parent); err != nil {
		return errors.New("sync published erase receipt")
	}
	return cleanupTemporary(parent, temporary, bytes, writer.config.UID, writer.config.GID, parentID.dev)
}

func cleanupTemporary(parent int, name string, value []byte, uid, gid uint32, device uint64) error {
	existing, err := readReceiptExact(parent, name, uid, gid, device, true)
	if errors.Is(err, unix.ENOENT) {
		if err := unix.Fsync(parent); err != nil {
			return errors.New("sync erase receipt replay")
		}
		return nil
	}
	if err != nil || string(existing) != string(value) {
		return errors.New("erase receipt temporary is unsafe")
	}
	if err := unix.Unlinkat(parent, name, 0); err != nil {
		return errors.New("remove erase receipt temporary")
	}
	if err := unix.Fsync(parent); err != nil {
		return errors.New("sync erase receipt cleanup")
	}
	return nil
}

func writeTemporary(parent int, name string, value []byte, uid, gid uint32, device uint64) error {
	fd, err := unix.Openat(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0o600)
	if errors.Is(err, unix.EEXIST) {
		existing, readErr := readReceiptExact(parent, name, uid, gid, device, true)
		if readErr == nil && string(existing) == string(value) {
			return nil
		}
		return errors.New("erase receipt temporary is unsafe")
	}
	if err != nil {
		return errors.New("create erase receipt temporary")
	}
	file := os.NewFile(uintptr(fd), "plainpost-erase-receipt")
	if file == nil {
		_ = unix.Close(fd)
		return errors.New("open erase receipt temporary")
	}
	defer file.Close()
	info, statErr := fstat(fd)
	if statErr != nil || !privateFile(info, uid, gid, device) {
		return errors.New("erase receipt temporary is unsafe")
	}
	if _, err := file.Write(value); err != nil {
		return errors.New("write erase receipt")
	}
	if err := file.Sync(); err != nil {
		return errors.New("sync erase receipt")
	}
	return nil
}

func readReceiptExact(parent int, name string, uid, gid uint32, device uint64, allowLinked bool) ([]byte, error) {
	fd, err := unix.Openat(parent, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "plainpost-erase-receipt-read")
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("open receipt")
	}
	defer file.Close()
	stat, err := fstat(fd)
	if err != nil {
		return nil, err
	}
	if stat.mode&unix.S_IFMT != unix.S_IFREG || stat.mode&0o777 != 0o600 || stat.uid != uid || stat.gid != gid || stat.dev != device || stat.size != receiptSize || (!allowLinked && stat.nlink != 1) || (allowLinked && (stat.nlink < 1 || stat.nlink > 2)) {
		return nil, errors.New("receipt is unsafe")
	}
	value, err := io.ReadAll(io.LimitReader(file, receiptSize+1))
	if err != nil || len(value) != receiptSize {
		return nil, errors.New("receipt is invalid")
	}
	after, afterErr := fstat(fd)
	if afterErr != nil || !stat.same(after) {
		return nil, errors.New("receipt changed during read")
	}
	if _, err := decodeReceipt(value); err != nil {
		return nil, err
	}
	return value, nil
}

func encodeReceipt(receipt lifecycle.EraseReceipt) ([]byte, error) {
	if receipt.Version != 1 || receipt.TargetHandle == [32]byte{} || receipt.Generation == 0 || receipt.ResultDigest == [32]byte{} {
		return nil, errors.New("erase receipt is invalid")
	}
	value := make([]byte, receiptSize)
	value[0] = 1
	copy(value[1:33], receipt.TargetHandle[:])
	binary.BigEndian.PutUint64(value[33:41], receipt.Generation)
	copy(value[41:73], receipt.ResultDigest[:])
	if receipt.OperatorActionRequired {
		value[73] = 1
	}
	return value, nil
}

func decodeReceipt(value []byte) (lifecycle.EraseReceipt, error) {
	if len(value) != receiptSize || value[0] != 1 || value[73] > 1 {
		return lifecycle.EraseReceipt{}, errors.New("erase receipt is invalid")
	}
	var receipt lifecycle.EraseReceipt
	receipt.Version = value[0]
	copy(receipt.TargetHandle[:], value[1:33])
	receipt.Generation = binary.BigEndian.Uint64(value[33:41])
	copy(receipt.ResultDigest[:], value[41:73])
	receipt.OperatorActionRequired = value[73] == 1
	if receipt.TargetHandle == [32]byte{} || receipt.Generation == 0 || receipt.ResultDigest == [32]byte{} {
		return lifecycle.EraseReceipt{}, errors.New("erase receipt is invalid")
	}
	return receipt, nil
}

type deletionPlan struct {
	nodes, maxNodes         int
	bytes, maxBytes, device uint64
	uid, gid                uint32
	fsync                   func(int) error
	afterUnlink             func()
}
type plannedEntry struct {
	name     string
	identity fileIdentity
	children []plannedEntry
}

func (plan *deletionPlan) scan(ctx context.Context, directory int, depth int, top bool) ([]plannedEntry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if depth > maxDepth {
		return nil, errors.New("managed backup depth exceeds limit")
	}
	names, err := directoryNames(directory, plan.maxNodes-plan.nodes)
	if err != nil {
		return nil, errors.New("list managed backups")
	}
	entries := make([]plannedEntry, 0, len(names))
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if (top && !managedContainerName(name)) || (!top && !safeChildName(name)) {
			return nil, errors.New("managed backup entry is not owned")
		}
		identity, err := fstatat(directory, name)
		if err != nil {
			return nil, errors.New("stat managed backup entry")
		}
		plan.nodes++
		if plan.nodes > plan.maxNodes {
			return nil, errors.New("managed backup node limit exceeded")
		}
		entry := plannedEntry{name: name, identity: identity}
		switch identity.mode & unix.S_IFMT {
		case unix.S_IFREG:
			if !privateFile(identity, plan.uid, plan.gid, plan.device) {
				return nil, errors.New("managed backup file is unsafe")
			}
			if uint64(identity.size) > plan.maxBytes-plan.bytes {
				return nil, errors.New("managed backup byte limit exceeded")
			}
			plan.bytes += uint64(identity.size)
		case unix.S_IFDIR:
			if !privateDirectory(identity, plan.uid, plan.gid, plan.device) {
				return nil, errors.New("managed backup directory is unsafe")
			}
			child, openErr := unix.Openat(directory, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if openErr != nil {
				return nil, errors.New("open managed backup directory")
			}
			opened, statErr := fstat(child)
			if statErr != nil || !identity.sameObject(opened) {
				_ = unix.Close(child)
				return nil, errors.New("managed backup directory changed")
			}
			entry.children, err = plan.scan(ctx, child, depth+1, false)
			closeErr := unix.Close(child)
			if err != nil {
				return nil, err
			}
			if closeErr != nil {
				return nil, closeErr
			}
		default:
			return nil, errors.New("managed backup rejects unsafe entry")
		}
		entries = append(entries, entry)
	}
	return entries, nil
}

func (plan *deletionPlan) verify(ctx context.Context, directory int, entries []plannedEntry, top bool) error {
	names, err := directoryNames(directory, len(entries))
	if err != nil || len(names) != len(entries) {
		return errors.New("managed backup tree changed")
	}
	for index, name := range names {
		if name != entries[index].name || (top && !managedContainerName(name)) || (!top && !safeChildName(name)) {
			return errors.New("managed backup tree changed")
		}
		current, statErr := fstatat(directory, name)
		if statErr != nil || !entries[index].identity.same(current) && current.mode&unix.S_IFMT != unix.S_IFDIR || current.mode&unix.S_IFMT == unix.S_IFDIR && !entries[index].identity.sameObject(current) {
			return errors.New("managed backup entry changed")
		}
		if current.mode&unix.S_IFMT == unix.S_IFDIR {
			child, openErr := unix.Openat(directory, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if openErr != nil {
				return errors.New("managed backup entry changed")
			}
			err = plan.verify(ctx, child, entries[index].children, false)
			_ = unix.Close(child)
			if err != nil {
				return err
			}
		}
	}
	return ctx.Err()
}
func (plan *deletionPlan) remove(ctx context.Context, directory int, entries []plannedEntry) error {
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := fstatat(directory, entry.name)
		if err != nil {
			return errors.New("managed backup entry changed")
		}
		switch before.mode & unix.S_IFMT {
		case unix.S_IFREG:
			if !privateFile(before, plan.uid, plan.gid, plan.device) || !entry.identity.same(before) {
				return errors.New("managed backup file changed")
			}
			if err := unix.Unlinkat(directory, entry.name, 0); err != nil {
				return errors.New("remove managed backup file")
			}
			if plan.afterUnlink != nil {
				plan.afterUnlink()
			}
		case unix.S_IFDIR:
			if !privateDirectory(before, plan.uid, plan.gid, plan.device) || !entry.identity.sameObject(before) {
				return errors.New("managed backup directory changed")
			}
			child, openErr := unix.Openat(directory, entry.name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if openErr != nil {
				return errors.New("managed backup directory changed")
			}
			opened, statErr := fstat(child)
			if statErr != nil || !before.sameObject(opened) {
				_ = unix.Close(child)
				return errors.New("managed backup directory changed")
			}
			err = plan.remove(ctx, child, entry.children)
			if syncErr := plan.fsync(child); err == nil {
				err = syncErr
			}
			_ = unix.Close(child)
			if err != nil {
				return err
			}
			current, statErr := fstatat(directory, entry.name)
			if statErr != nil || !before.sameObject(current) {
				return errors.New("managed backup directory changed")
			}
			if err := unix.Unlinkat(directory, entry.name, unix.AT_REMOVEDIR); err != nil {
				return errors.New("remove managed backup directory")
			}
			if plan.afterUnlink != nil {
				plan.afterUnlink()
			}
		default:
			return errors.New("managed backup entry changed")
		}
		if err := plan.fsync(directory); err != nil {
			return errors.New("sync managed backup deletion")
		}
	}
	return nil
}

type fileIdentity struct {
	dev, ino, mode, nlink uint64
	uid, gid              uint32
	size                  int64
}

func (i fileIdentity) same(other fileIdentity) bool {
	return i.dev == other.dev && i.ino == other.ino && i.mode == other.mode && i.nlink == other.nlink && i.uid == other.uid && i.gid == other.gid && i.size == other.size
}
func (i fileIdentity) sameObject(other fileIdentity) bool {
	return i.dev == other.dev && i.ino == other.ino && i.mode == other.mode && i.uid == other.uid && i.gid == other.gid
}
func fstat(fd int) (fileIdentity, error) {
	var s unix.Stat_t
	if err := unix.Fstat(fd, &s); err != nil {
		return fileIdentity{}, err
	}
	return statIdentity(s), nil
}
func fstatat(fd int, name string) (fileIdentity, error) {
	var s unix.Stat_t
	if err := unix.Fstatat(fd, name, &s, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return fileIdentity{}, err
	}
	return statIdentity(s), nil
}
func statIdentity(s unix.Stat_t) fileIdentity {
	return fileIdentity{dev: uint64(s.Dev), ino: s.Ino, mode: uint64(s.Mode), nlink: uint64(s.Nlink), uid: s.Uid, gid: s.Gid, size: s.Size}
}
func privateDirectory(i fileIdentity, uid, gid uint32, device uint64) bool {
	return i.mode&unix.S_IFMT == unix.S_IFDIR && i.mode&0o777 == 0o700 && i.uid == uid && i.gid == gid && i.dev == device
}
func privateFile(i fileIdentity, uid, gid uint32, device uint64) bool {
	return i.mode&unix.S_IFMT == unix.S_IFREG && i.mode&0o777 == 0o600 && i.nlink == 1 && i.uid == uid && i.gid == gid && i.dev == device
}

func openExactDirectory(value string) (int, fileIdentity, error) {
	if !validAbsolutePath(value) {
		return -1, fileIdentity{}, errors.New("invalid directory")
	}
	fd, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, fileIdentity{}, err
	}
	if value == "/" {
		identity, statErr := fstat(fd)
		if statErr != nil {
			_ = unix.Close(fd)
		}
		return fd, identity, statErr
	}
	for _, component := range strings.Split(strings.TrimPrefix(value, "/"), "/") {
		next, openErr := unix.Openat(fd, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(fd)
		if openErr != nil {
			return -1, fileIdentity{}, openErr
		}
		fd = next
	}
	identity, err := fstat(fd)
	if err != nil {
		_ = unix.Close(fd)
		return -1, fileIdentity{}, err
	}
	return fd, identity, nil
}

func configuredDirectoryStill(value string, want fileIdentity) bool {
	fd, got, err := openExactDirectory(value)
	if err == nil {
		err = unix.Close(fd)
	}
	return err == nil && want.sameObject(got)
}
func directoryNames(directory, limit int) ([]string, error) {
	if limit < 0 {
		return nil, errors.New("limit")
	}
	fd, err := unix.Dup(directory)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "plainpost-erase-directory")
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("directory")
	}
	defer file.Close()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	names, err := file.Readdirnames(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > limit {
		return nil, errors.New("node limit")
	}
	sort.Strings(names)
	return names, nil
}
func validAbsolutePath(value string) bool {
	return path.IsAbs(value) && path.Clean(value) == value && value != "."
}
func validReceiptName(value string) bool {
	return safeChildName(value) && !strings.HasPrefix(value, ".") && len(value) <= 80
}
func safeChildName(value string) bool {
	if value == "" || value == "." || value == ".." || len(value) > 120 {
		return false
	}
	for _, c := range value {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	return true
}
func managedContainerName(value string) bool {
	return safeChildName(value) && (strings.HasPrefix(value, "backup-") || strings.HasPrefix(value, ".staging-"))
}
func accountDirectory(account identity.AccountID) string {
	digest := sha256.Sum256([]byte(account.String()))
	return "account-" + hex.EncodeToString(digest[:16])
}

var _ interface {
	PurgeManaged(context.Context, identity.AccountID) (bool, error)
} = (*ManagedBackups)(nil)
var _ interface {
	FinalizeManaged(context.Context, identity.AccountID) error
} = (*ManagedBackups)(nil)
var _ lifecycle.ReceiptWriter = (*FileReceiptWriter)(nil)
