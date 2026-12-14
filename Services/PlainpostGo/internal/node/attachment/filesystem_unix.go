//go:build darwin || linux

package attachment

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	filesystemStagingDirectory = ".staging"
	filesystemWritingPrefix    = "writing-"
	filesystemSealedPrefix     = "sealed-"
)

var filesystemObjectRootComponents = [...]string{"plainpost", "attachments", "v1"}

// filesystemRootComponents are the directories from the configured root to
// the namespace's own root, below which it keeps its staging directory and
// its object components. The installation namespace owns the configured root.
func (ns Namespace) filesystemRootComponents() []string {
	if !ns.valid || ns.installation() {
		return nil
	}
	return []string{"plainpost", "tenants", ns.tenant.String()}
}

// filesystemObjectComponents are the object directories below the
// namespace's own root. Joined with the root components they spell prefix.
func (ns Namespace) filesystemObjectComponents() []string {
	if ns.installation() {
		return filesystemObjectRootComponents[:]
	}
	return []string{"attachments", "v1"}
}

// These package-private calls isolate the exact durability boundary for the
// real-filesystem failpoint test. Production always uses the platform syscall
// implementations; neither hook is reachable through BlobStore.
var (
	filesystemFsyncCall           = unix.Fsync
	filesystemRenameNoReplaceCall = filesystemRenameNoReplace
)

// filesystemBlobStore owns pinned descriptors below a single trusted root. It
// intentionally never exposes or accepts an object path: the only strings it
// supplies to *at syscalls are fixed names or encodings of opaque IDs.
type filesystemBlobStore struct {
	mu sync.Mutex

	rootFD    int
	root      filesystemIdentity
	stagingFD int
	staging   filesystemIdentity
	objectsFD int
	objects   filesystemIdentity
	device    uint64
	uid, gid  uint32
	// namespace is the only part of the configured root this store owns:
	// rootFD is the namespace's own root, and listing, parsing and discard
	// never leave it.
	namespace Namespace
	// parentFD pins a tenant namespace root's parent directory
	// (plainpost/tenants) for DeleteNamespace, which removes the root
	// through it: Linux's openat2 RESOLVE_BENEATH refuses ".." from the
	// root. hasParent is false for the installation namespace.
	parentFD  int
	hasParent bool
	now       func() time.Time
	closed    bool
	stages    map[StageID]*filesystemStage
	receipts  map[[16]byte]filesystemReceipt
	// objectIdentities remembers inode identities observed in this process. A persisted
	// StoredObject intentionally carries no filesystem inode, so a fresh node
	// still relies on PPABLOB1 authentication; within one process this closes a
	// rename/swap race before bytes reach the repository reader.
	objectIdentities map[BlobKey]filesystemIdentity
}

type filesystemStage struct {
	store      *filesystemBlobStore
	id         StageID
	writing    string
	sealedName string
	identity   filesystemIdentity
	limit      StageLimit
	info       StageInfo
	sealed     bool
	committed  *StoredObject
	aborted    bool
}

type filesystemReceipt struct {
	entry    ManagedEntry
	filename string
	identity filesystemIdentity
}

// filesystemManagedCandidate carries only one bounded page candidate. The
// filename and descriptor identity stay inside the filesystem adapter until a
// selected stage receives its opaque Discard receipt.
type filesystemManagedCandidate struct {
	entry    ManagedEntry
	cursor   []byte
	filename string
	identity filesystemIdentity
}

// NewFilesystemBlobStore opens a descriptor-pinned ciphertext backend at the
// runtime-selected root. The returned concrete type remains unexported, so
// callers can use only its BlobStore methods and Close; object paths and stage
// descriptors never leave this package.
func NewFilesystemBlobStore(root string, ns Namespace) (BlobStore, error) {
	store, err := newFilesystemBlobStoreInNamespace(root, ns)
	if err != nil {
		return nil, err
	}
	return store, nil
}

// NewFilesystemBlobStoreRelative opens a restored attachment root below a
// trusted mounted data root. The root mount is admitted once as the final
// configured component; relative is then resolved descriptor-relatively with
// no symlinks or device transitions. This is required because restore stages
// are dynamic children of the mounted data directory.
func NewFilesystemBlobStoreRelative(root, relative string, ns Namespace) (BlobStore, error) {
	store, err := newFilesystemBlobStoreRelativeInNamespace(root, relative, ns)
	if err != nil {
		return nil, err
	}
	return store, nil
}

// NewFilesystemBlobStoreBeneathDataRoot opens the configured attachment root
// below the mounted Node data root. Deployments mount the data root and may
// mount the attachment root separately inside it, so an absolute open would
// cross the data mount in an intermediate component. Here the data root is
// admitted as the final configured component, relative is resolved
// descriptor-relatively with no symlinks, and only its final component may
// be a separate mount, which is then pinned as the store's device.
func NewFilesystemBlobStoreBeneathDataRoot(dataRoot, relative string, ns Namespace) (BlobStore, error) {
	store, err := newFilesystemBlobStoreBeneathDataRootInNamespace(dataRoot, relative, ns)
	if err != nil {
		return nil, err
	}
	return store, nil
}

// newFilesystemBlobStore validates and pins the configured root exactly once.
// The configured absolute path is resolved from the trusted slash descriptor,
// one no-follow component at a time; it is never a path capability handed to a
// later operation. Existing managed directories must already meet the strict
// ownership and mode policy; missing child directories are created only below
// the pinned, pre-created root.
func newFilesystemBlobStore(root string) (*filesystemBlobStore, error) {
	return newFilesystemBlobStoreInNamespace(root, InstallationNamespace)
}

func newFilesystemBlobStoreInNamespace(root string, ns Namespace) (*filesystemBlobStore, error) {
	if !ns.valid {
		return nil, filesystemFailure("root-policy", ErrInvalid)
	}
	if !filesystemAbsoluteRoot(root) {
		return nil, filesystemFailure("root-policy", ErrInvalid)
	}
	rootFD, err := filesystemOpenRoot(root)
	if err != nil {
		return nil, filesystemFailure("root-open", err)
	}
	return newFilesystemBlobStoreFromRootFD(rootFD, ns)
}

func newFilesystemBlobStoreRelative(root, relative string) (*filesystemBlobStore, error) {
	return newFilesystemBlobStoreRelativeInNamespace(root, relative, InstallationNamespace)
}

func newFilesystemBlobStoreRelativeInNamespace(root, relative string, ns Namespace) (*filesystemBlobStore, error) {
	if !ns.valid || !filesystemAbsoluteRoot(root) || !filesystemRelativeRoot(relative) {
		return nil, filesystemFailure("root-policy", ErrInvalid)
	}
	rootFD, err := filesystemOpenRoot(root)
	if err != nil {
		return nil, filesystemFailure("root-open", err)
	}
	childFD, err := filesystemOpenRelativeRoot(rootFD, relative, false)
	if err != nil {
		return nil, filesystemFailure("root-open", err)
	}
	return newFilesystemBlobStoreFromRootFD(childFD, ns)
}

func newFilesystemBlobStoreBeneathDataRoot(dataRoot, relative string) (*filesystemBlobStore, error) {
	return newFilesystemBlobStoreBeneathDataRootInNamespace(dataRoot, relative, InstallationNamespace)
}

func newFilesystemBlobStoreBeneathDataRootInNamespace(dataRoot, relative string, ns Namespace) (*filesystemBlobStore, error) {
	if !ns.valid || !filesystemAbsoluteRoot(dataRoot) || !filesystemRelativeRoot(relative) {
		return nil, filesystemFailure("root-policy", ErrInvalid)
	}
	rootFD, err := filesystemOpenRoot(dataRoot)
	if err != nil {
		return nil, filesystemFailure("root-open", err)
	}
	childFD, err := filesystemOpenRelativeRoot(rootFD, relative, true)
	if err != nil {
		return nil, filesystemFailure("root-open", err)
	}
	return newFilesystemBlobStoreFromRootFD(childFD, ns)
}

func newFilesystemBlobStoreFromRootFD(rootFD int, ns Namespace) (*filesystemBlobStore, error) {
	closeRoot := true
	defer func() {
		if closeRoot {
			_ = unix.Close(rootFD)
		}
	}()
	rootIdentity, err := filesystemFstat(rootFD)
	if err != nil {
		return nil, filesystemFailure("root-identity", err)
	}
	uid, gid := uint32(unix.Geteuid()), uint32(unix.Getegid())
	if err := validateFilesystemDirectory(rootIdentity, rootIdentity.dev, uid, gid); err != nil {
		return nil, filesystemFailure("root-policy", err)
	}
	store := &filesystemBlobStore{
		rootFD: rootFD, root: rootIdentity, device: rootIdentity.dev, uid: uid, gid: gid,
		now: func() time.Time { return time.Now().UTC() }, stages: make(map[StageID]*filesystemStage), receipts: make(map[[16]byte]filesystemReceipt), objectIdentities: make(map[BlobKey]filesystemIdentity),
		namespace: ns,
	}
	// A tenant namespace owns a directory below the configured root. Each
	// component is created or validated exactly like a managed directory,
	// and the store then pins that directory as its root: staging, objects
	// and every later validation stay below it.
	// The last component's parent stays pinned (parentFD).
	closeParent := func() {
		if store.hasParent {
			_ = unix.Close(store.parentFD)
			store.hasParent = false
		}
	}
	components := ns.filesystemRootComponents()
	for index, component := range components {
		childFD, childIdentity, err := store.openOrCreateDirectoryLocked(store.rootFD, component, true)
		if err != nil {
			closeParent()
			// The namespace directories are part of the object tree.
			return nil, filesystemFailure(filesystemFailureStageObjects, err)
		}
		closeParent()
		if index == len(components)-1 {
			store.parentFD, store.hasParent = store.rootFD, true
		} else {
			_ = unix.Close(store.rootFD)
		}
		rootFD, store.rootFD, store.root = childFD, childFD, childIdentity
	}
	stagingFD, stagingIdentity, err := store.openOrCreateDirectoryLocked(rootFD, filesystemStagingDirectory, true)
	if err != nil {
		closeParent()
		return nil, filesystemFailure("staging-open/create", err)
	}
	store.stagingFD, store.staging = stagingFD, stagingIdentity
	objectsFD, objectsIdentity, err := store.openObjectRootLocked(true)
	if err != nil {
		_ = unix.Close(stagingFD)
		closeParent()
		return nil, filesystemFailure("objects-open/create", err)
	}
	store.objectsFD, store.objects = objectsFD, objectsIdentity
	closeRoot = false
	return store, nil
}

func filesystemRelativeRoot(relative string) bool {
	if relative == "" || strings.HasPrefix(relative, "/") {
		return false
	}
	for _, component := range strings.Split(relative, "/") {
		if !filesystemRootComponent(component) {
			return false
		}
	}
	return true
}

// filesystemOpenRelativeRoot resolves relative below rootFD one no-follow
// component at a time on the root's device. finalMount admits a device
// transition on the final component only, as filesystemOpenRoot does for a
// configured absolute root.
func filesystemOpenRelativeRoot(rootFD int, relative string, finalMount bool) (int, error) {
	trusted, err := filesystemFstat(rootFD)
	if err != nil {
		_ = unix.Close(rootFD)
		return -1, err
	}
	current := rootFD
	closeCurrent := true
	defer func() {
		if closeCurrent {
			_ = unix.Close(current)
		}
	}()
	components := strings.Split(relative, "/")
	for index, component := range components {
		mountAllowed := finalMount && index == len(components)-1
		pathIdentity, statErr := filesystemFstatat(current, component)
		if statErr != nil {
			return -1, statErr
		}
		if pathIdentity.mode&unix.S_IFMT != unix.S_IFDIR {
			return -1, unix.ENOTDIR
		}
		open := filesystemOpenAt
		if mountAllowed {
			open = filesystemOpenConfiguredRootAt
		}
		next, openErr := open(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			return -1, openErr
		}
		nextIdentity, statErr := filesystemFstat(next)
		if statErr != nil {
			_ = unix.Close(next)
			return -1, statErr
		}
		if !pathIdentity.sameFile(nextIdentity) {
			_ = unix.Close(next)
			return -1, unix.EAGAIN
		}
		if nextIdentity.mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(next)
			return -1, unix.ENOTDIR
		}
		if !mountAllowed && nextIdentity.dev != trusted.dev {
			_ = unix.Close(next)
			return -1, unix.EXDEV
		}
		closeCurrent = false
		if closeErr := unix.Close(current); closeErr != nil {
			_ = unix.Close(next)
			return -1, closeErr
		}
		current = next
		closeCurrent = true
	}
	closeCurrent = false
	return current, nil
}

// filesystemOpenRoot walks an operator-configured absolute root from the
// pinned slash directory. Opening the full path with O_NOFOLLOW protects only
// its final component; this walk also rejects every symlinked parent and a
// mount/device boundary before the configured root becomes trusted. A single
// device transition is permitted only on the final configured component: that
// component is then pinned as the root's identity and device. This is the
// narrow case required for an operator-provided private mount; no parent
// mount or descendant device transition can become a capability.
func filesystemOpenRoot(root string) (int, error) {
	if !filesystemAbsoluteRoot(root) {
		return -1, unix.EINVAL
	}
	current, err := filesystemOpenSlashRoot()
	if err != nil {
		return -1, err
	}
	closeCurrent := true
	defer func() {
		if closeCurrent {
			_ = unix.Close(current)
		}
	}()
	trusted, err := filesystemFstat(current)
	if err != nil {
		return -1, err
	}
	if trusted.mode&unix.S_IFMT != unix.S_IFDIR {
		return -1, unix.ENOTDIR
	}
	components := strings.Split(strings.TrimPrefix(root, "/"), "/")
	for index, component := range components {
		finalComponent := index == len(components)-1
		if !filesystemRootComponent(component) {
			return -1, unix.EINVAL
		}
		pathIdentity, statErr := filesystemFstatat(current, component)
		if statErr != nil {
			return -1, statErr
		}
		if pathIdentity.mode&unix.S_IFMT != unix.S_IFDIR {
			return -1, unix.ENOTDIR
		}
		if !finalComponent && pathIdentity.dev != trusted.dev {
			return -1, unix.EXDEV
		}
		open := filesystemOpenAt
		if finalComponent {
			open = filesystemOpenConfiguredRootAt
		}
		next, openErr := open(current, component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			return -1, openErr
		}
		nextIdentity, nextStatErr := filesystemFstat(next)
		if nextStatErr != nil {
			_ = unix.Close(next)
			return -1, nextStatErr
		}
		// A rename/swap between fstatat and open cannot redirect this constructor
		// into another inode. Treat it as an unavailable construction attempt;
		// the caller can retry only after the deployment is stable.
		if !pathIdentity.sameFile(nextIdentity) {
			_ = unix.Close(next)
			return -1, unix.EAGAIN
		}
		if nextIdentity.mode&unix.S_IFMT != unix.S_IFDIR {
			_ = unix.Close(next)
			return -1, unix.ENOTDIR
		}
		if !finalComponent && nextIdentity.dev != trusted.dev {
			_ = unix.Close(next)
			return -1, unix.EXDEV
		}
		if closeErr := unix.Close(current); closeErr != nil {
			_ = unix.Close(next)
			return -1, closeErr
		}
		current = next
	}
	closeCurrent = false
	return current, nil
}

func filesystemAbsoluteRoot(root string) bool {
	if root == "" || !strings.HasPrefix(root, "/") || strings.IndexByte(root, 0) >= 0 || root == "/" {
		return false
	}
	for _, component := range strings.Split(strings.TrimPrefix(root, "/"), "/") {
		if !filesystemRootComponent(component) {
			return false
		}
	}
	return true
}

func filesystemRootComponent(component string) bool {
	return component != "" && component != "." && component != ".." && filesystemAtom(component)
}

func (s *filesystemBlobStore) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	var result error
	for _, stage := range s.stages {
		if stage != nil && !stage.sealed && !stage.aborted {
			if err := stage.abortLocked(context.Background()); err != nil && result == nil {
				result = err
			}
		}
	}
	s.closed = true
	if err := unix.Close(s.stagingFD); err != nil && result == nil {
		result = filesystemStoreError(err)
	}
	if err := unix.Close(s.objectsFD); err != nil && result == nil {
		result = filesystemStoreError(err)
	}
	if err := unix.Close(s.rootFD); err != nil && result == nil {
		result = filesystemStoreError(err)
	}
	if s.hasParent {
		if err := unix.Close(s.parentFD); err != nil && result == nil {
			result = filesystemStoreError(err)
		}
		s.hasParent = false
	}
	return result
}

func (s *filesystemBlobStore) Begin(ctx context.Context, limit StageLimit) (BlobStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || limit.bytes == 0 || limit.bytes > maxCiphertextBytes {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateStagingLocked(); err != nil {
		return nil, err
	}
	id, err := newStageID()
	if err != nil {
		return nil, err
	}
	name := filesystemWritingName(id)
	fd, err := filesystemOpenAt(s.stagingFD, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_APPEND, 0o600)
	if err != nil {
		return nil, filesystemStoreError(err)
	}
	identity, err := filesystemFstat(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, filesystemStoreError(err)
	}
	if err := unix.Fchmod(fd, 0o600); err != nil {
		_ = unix.Close(fd)
		return nil, filesystemStoreError(err)
	}
	identity, err = filesystemFstat(fd)
	if err != nil {
		_ = unix.Close(fd)
		return nil, filesystemStoreError(err)
	}
	if err := validateFilesystemFile(identity, s.device, s.uid, s.gid, -1); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	stage := &filesystemStage{store: s, id: id, writing: name, limit: limit, identity: identity}
	s.stages[id] = stage
	return stage, nil
}

func (s *filesystemBlobStore) Resume(ctx context.Context, id StageID) (BlobStage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || id == (StageID{}) {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateStagingLocked(); err != nil {
		return nil, err
	}
	if stage, found := s.stages[id]; found {
		if stage.aborted {
			return nil, ErrNotFound
		}
		if !stage.sealed {
			return nil, ErrConflict
		}
		return stage, nil
	}
	name := filesystemSealedName(id)
	fd, identity, err := s.openFileLocked(s.stagingFD, name, filesystemIdentity{}, -1)
	if err != nil {
		return nil, err
	}
	info, digestErr := filesystemStageInfo(ctx, fd, identity.size)
	closeErr := unix.Close(fd)
	if digestErr != nil {
		return nil, digestErr
	}
	if closeErr != nil {
		return nil, filesystemStoreError(closeErr)
	}
	limit, _ := NewStageLimit(maxCiphertextBytes)
	stage := &filesystemStage{store: s, id: id, sealedName: name, identity: identity, limit: limit, info: info, sealed: true}
	s.stages[id] = stage
	return stage, nil
}

func (s *filesystemBlobStore) Open(ctx context.Context, object StoredObject) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || !validFilesystemObject(object) {
		return nil, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	parentFD, name, closeParent, err := s.objectLocationLocked(object.key, false)
	if err != nil {
		return nil, err
	}
	defer closeParent()
	expected := s.objectIdentities[object.key]
	fd, identity, err := s.openFileLocked(parentFD, name, expected, int64(object.ciphertextSize))
	if err != nil {
		return nil, err
	}
	if expected.zero() {
		s.objectIdentities[object.key] = identity
	}
	file := os.NewFile(uintptr(fd), "plainpost-attachment-ciphertext")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	return &filesystemReadCloser{ctx: ctx, file: file}, nil
}

func (s *filesystemBlobStore) Check(ctx context.Context, object StoredObject) (ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return ObjectInfo{}, err
	}
	if s == nil || !validFilesystemObject(object) {
		return ObjectInfo{}, ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	parentFD, name, closeParent, err := s.objectLocationLocked(object.key, false)
	if err != nil {
		return ObjectInfo{}, err
	}
	defer closeParent()
	expected := s.objectIdentities[object.key]
	fd, identity, err := s.openFileLocked(parentFD, name, expected, int64(object.ciphertextSize))
	if err != nil {
		return ObjectInfo{}, err
	}
	if expected.zero() {
		s.objectIdentities[object.key] = identity
	}
	if closeErr := unix.Close(fd); closeErr != nil {
		return ObjectInfo{}, filesystemStoreError(closeErr)
	}
	return ObjectInfo{object: object, createdAt: identity.modified}, nil
}

func (s *filesystemBlobStore) Delete(ctx context.Context, object StoredObject) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || !validFilesystemObject(object) {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	parentFD, name, closeParent, err := s.objectLocationLocked(object.key, false)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer closeParent()
	expected := s.objectIdentities[object.key]
	fd, identity, err := s.openFileLocked(parentFD, name, expected, int64(object.ciphertextSize))
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	pathIdentity, statErr := filesystemFstatat(parentFD, name)
	if statErr != nil {
		return filesystemStoreError(statErr)
	}
	if !identity.sameFile(pathIdentity) {
		return ErrConflict
	}
	if err := unix.Unlinkat(parentFD, name, 0); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return filesystemStoreError(err)
	}
	if err := filesystemFsyncCall(parentFD); err != nil {
		return filesystemStoreError(err)
	}
	delete(s.objectIdentities, object.key)
	return nil
}

// DeleteNamespace deletes the store's own tenant namespace whole: every
// object and stage through the managed listing, then its object shards, its
// staging and object directories, and its namespace root below the shared
// root. Every name it removes is a fixed name, a validated shard, or the
// namespace's own tenant ID, and the namespace root is removed only when
// the parent's entry is still the store's pinned root. Missing directories
// count as removed, so a resumed erase finishes. The store is closed
// afterwards.
func (s *filesystemBlobStore) DeleteNamespace(ctx context.Context, ns Namespace) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || !ns.valid || ns.installation() || ns != s.namespace {
		return ErrInvalid
	}
	if err := deleteManagedEntries(ctx, s); err != nil {
		return err
	}
	s.mu.Lock()
	err := s.removeNamespaceDirectoriesLocked()
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Close()
}

// removeNamespaceDirectoriesLocked removes the emptied namespace tree.
func (s *filesystemBlobStore) removeNamespaceDirectoriesLocked() error {
	if err := s.validateObjectsLocked(); err != nil {
		return err
	}
	shards, err := filesystemDirectoryNames(s.objectsFD, "plainpost-attachment-objects")
	if err != nil {
		return err
	}
	for _, shard := range shards {
		if !filesystemObjectDirectoryName(shard) {
			return ErrCorrupt
		}
		if err := filesystemRemoveDirectory(s.objectsFD, shard); err != nil {
			return err
		}
	}
	if err := s.validateStagingLocked(); err != nil {
		return err
	}
	if err := filesystemRemoveDirectory(s.rootFD, filesystemStagingDirectory); err != nil {
		return err
	}
	// The object directories below the namespace root, deepest first.
	components := s.namespace.filesystemObjectComponents()
	parents := []int{s.rootFD}
	defer func() {
		for _, fd := range parents[1:] {
			_ = unix.Close(fd)
		}
	}()
	for _, component := range components[:len(components)-1] {
		fd, err := filesystemOpenAt(parents[len(parents)-1], component, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return filesystemStoreError(err)
		}
		parents = append(parents, fd)
	}
	for index := len(components) - 1; index >= 0; index-- {
		if err := filesystemRemoveDirectory(parents[index], components[index]); err != nil {
			return err
		}
	}
	// The namespace root itself, through its pinned parent (never "..",
	// which openat2 RESOLVE_BENEATH refuses on Linux). The pinned parent is
	// the directory the store opened, wherever it is linked now; what is
	// checked here is that its entry for the tenant is still the pinned root,
	// so a replaced entry is never removed.
	if !s.hasParent {
		return ErrInvalid
	}
	parentFD := s.parentFD
	name := s.namespace.tenant.String()
	entry, err := filesystemFstatat(parentFD, name)
	if err != nil {
		return filesystemStoreError(err)
	}
	if !entry.sameFile(s.root) {
		return ErrConflict
	}
	if err := filesystemRemoveDirectory(parentFD, name); err != nil {
		return err
	}
	if err := unix.Fsync(parentFD); err != nil {
		return filesystemStoreError(err)
	}
	return nil
}

// filesystemRemoveDirectory removes the empty directory name below
// parentFD; a missing one is already removed.
func filesystemRemoveDirectory(parentFD int, name string) error {
	if err := unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR); err != nil && !errors.Is(err, unix.ENOENT) {
		return filesystemStoreError(err)
	}
	return nil
}

func (s *filesystemBlobStore) VisitManaged(ctx context.Context, visit func(ManagedEntry) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || visit == nil {
		return ErrInvalid
	}
	stagingFD, err := s.openStagingScanDirectory()
	if err != nil {
		return err
	}
	directory := os.NewFile(uintptr(stagingFD), "plainpost-attachment-staging")
	if directory == nil {
		_ = unix.Close(stagingFD)
		return ErrUnavailable
	}
	names, readErr := directory.Readdirnames(-1)
	closeErr := directory.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return filesystemStoreError(readErr)
	}
	if closeErr != nil {
		return filesystemStoreError(closeErr)
	}
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, found := filesystemManagedStageID(name)
		if !found {
			return ErrCorrupt
		}
		s.mu.Lock()
		if err := s.validateStagingLocked(); err != nil {
			s.mu.Unlock()
			return err
		}
		fd, identity, openErr := s.openFileLocked(s.stagingFD, name, filesystemIdentity{}, -1)
		if openErr == nil {
			_ = unix.Close(fd)
		}
		if openErr != nil {
			s.mu.Unlock()
			return openErr
		}
		receipt, receiptErr := newManagedReceipt()
		if receiptErr != nil {
			s.mu.Unlock()
			return receiptErr
		}
		entry := ManagedEntry{kind: managedStage, id: id, createdAt: identity.modified, receipt: receipt}
		s.receipts[receipt] = filesystemReceipt{entry: entry, filename: name, identity: identity}
		s.mu.Unlock()
		if err := visit(entry); err != nil {
			return err
		}
	}
	return s.visitManagedObjects(ctx, visit)
}

func (s *filesystemBlobStore) managedScanScope() [32]byte {
	if s == nil {
		return [32]byte{}
	}
	var identity [16]byte
	binary.BigEndian.PutUint64(identity[:8], s.root.dev)
	binary.BigEndian.PutUint64(identity[8:], s.root.ino)
	return managedScannerScope("filesystem", identity[:])
}

// visitManagedPage is the reconciler-only bounded filesystem traversal. It
// holds at most limit+1 candidates, never an unbounded directory listing, and
// treats its cursor as an opaque stable entry ordering token. Scanning can
// revisit earlier directory entries after restart, but it never materializes
// them and selects only entries strictly beyond the durable token.
func (s *filesystemBlobStore) visitManagedPage(ctx context.Context, after []byte, limit uint64, visit func(ManagedEntry) error) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || visit == nil || limit == 0 || limit > attachmentReconcileBatch || !validManagedEntryCursorOrEmpty(after) {
		return nil, ErrInvalid
	}
	candidates := make([]filesystemManagedCandidate, 0, limit+1)
	consider := func(candidate filesystemManagedCandidate) error {
		if bytes.Compare(candidate.cursor, after) <= 0 && len(after) != 0 {
			return nil
		}
		index := sort.Search(len(candidates), func(index int) bool {
			return bytes.Compare(candidates[index].cursor, candidate.cursor) >= 0
		})
		if index < len(candidates) && bytes.Equal(candidates[index].cursor, candidate.cursor) {
			return ErrCorrupt
		}
		candidates = append(candidates, filesystemManagedCandidate{})
		copy(candidates[index+1:], candidates[index:])
		candidates[index] = candidate
		if uint64(len(candidates)) > limit+1 {
			candidates = candidates[:len(candidates)-1]
		}
		return nil
	}
	if err := s.collectManagedStagesPage(ctx, consider); err != nil {
		return nil, err
	}
	if err := s.collectManagedObjectsPage(ctx, consider); err != nil {
		return nil, err
	}
	more := uint64(len(candidates)) > limit
	if more {
		candidates = candidates[:limit]
	}
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry := candidate.entry
		if entry.kind == managedStage {
			issued, found, issueErr := s.issueManagedStagePageEntry(candidate)
			if issueErr != nil {
				return nil, issueErr
			}
			if !found {
				continue
			}
			entry = issued
		}
		if err := visit(entry); err != nil {
			return nil, err
		}
	}
	if !more || len(candidates) == 0 {
		return nil, nil
	}
	return append([]byte(nil), candidates[len(candidates)-1].cursor...), nil
}

func (s *filesystemBlobStore) collectManagedStagesPage(ctx context.Context, consider func(filesystemManagedCandidate) error) error {
	stagingFD, err := s.openStagingScanDirectory()
	if err != nil {
		return err
	}
	return filesystemVisitDirectoryNames(stagingFD, "plainpost-attachment-staging-page", func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		id, found := filesystemManagedStageID(name)
		if !found {
			return ErrCorrupt
		}
		s.mu.Lock()
		if err := s.validateStagingLocked(); err != nil {
			s.mu.Unlock()
			return err
		}
		fd, identity, openErr := s.openFileLocked(s.stagingFD, name, filesystemIdentity{}, -1)
		if openErr == nil {
			openErr = unix.Close(fd)
			if openErr != nil {
				openErr = filesystemStoreError(openErr)
			}
		}
		s.mu.Unlock()
		if errors.Is(openErr, ErrNotFound) {
			return nil
		}
		if openErr != nil {
			return openErr
		}
		entry := ManagedEntry{kind: managedStage, id: id, createdAt: identity.modified}
		cursor, cursorErr := managedEntryCursor(entry)
		if cursorErr != nil {
			return cursorErr
		}
		return consider(filesystemManagedCandidate{entry: entry, cursor: cursor, filename: name, identity: identity})
	})
}

func (s *filesystemBlobStore) collectManagedObjectsPage(ctx context.Context, consider func(filesystemManagedCandidate) error) error {
	rootFD, err := s.duplicateManagedObjectsRoot()
	if err != nil {
		return err
	}
	defer unix.Close(rootFD)
	return filesystemVisitDirectoryNames(rootFD, "plainpost-attachment-objects-page", func(shard string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !filesystemObjectDirectoryName(shard) {
			return ErrCorrupt
		}
		shardFD, openErr := s.openManagedObjectsDirectory(rootFD, shard)
		if errors.Is(openErr, ErrNotFound) {
			return nil
		}
		if openErr != nil {
			return openErr
		}
		visitErr := filesystemVisitDirectoryNames(shardFD, "plainpost-attachment-object-leaf-page", func(name string) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			blob, valid := s.managedObjectKey(shard, name)
			if !valid {
				return ErrCorrupt
			}
			identity, identityErr := s.managedObjectIdentity(shardFD, name)
			if errors.Is(identityErr, ErrNotFound) {
				return nil
			}
			if identityErr != nil {
				return identityErr
			}
			object, objectErr := newStoredObject(blob, "", uint64(identity.size))
			if objectErr != nil {
				return ErrCorrupt
			}
			entry := ManagedEntry{kind: managedObject, obj: object, createdAt: identity.modified}
			cursor, cursorErr := managedEntryCursor(entry)
			if cursorErr != nil {
				return cursorErr
			}
			return consider(filesystemManagedCandidate{entry: entry, cursor: cursor})
		})
		closeErr := unix.Close(shardFD)
		if visitErr != nil {
			return visitErr
		}
		if closeErr != nil {
			return filesystemStoreError(closeErr)
		}
		return nil
	})
}

func (s *filesystemBlobStore) issueManagedStagePageEntry(candidate filesystemManagedCandidate) (ManagedEntry, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateStagingLocked(); err != nil {
		return ManagedEntry{}, false, err
	}
	fd, identity, err := s.openFileLocked(s.stagingFD, candidate.filename, candidate.identity, -1)
	if errors.Is(err, ErrNotFound) {
		return ManagedEntry{}, false, nil
	}
	if err == nil {
		err = unix.Close(fd)
		if err != nil {
			err = filesystemStoreError(err)
		}
	}
	if err != nil {
		return ManagedEntry{}, false, err
	}
	if !identity.sameFile(candidate.identity) || !identity.modified.Equal(candidate.entry.createdAt) {
		return ManagedEntry{}, false, ErrConflict
	}
	receipt, err := newManagedReceipt()
	if err != nil {
		return ManagedEntry{}, false, err
	}
	entry := candidate.entry
	entry.receipt = receipt
	s.receipts[receipt] = filesystemReceipt{entry: entry, filename: candidate.filename, identity: identity}
	return entry, true, nil
}

// visitManagedObjects enumerates only the fixed opaque BlobKey shard
// layout below the pinned objects descriptor. It never accepts a caller path,
// follows a symlink, or creates a directory while scanning. A vanishing entry
// is a normal concurrent commit/delete race and is retried next maintenance
// pass; a malformed entry is corruption rather than something to delete.
func (s *filesystemBlobStore) visitManagedObjects(ctx context.Context, visit func(ManagedEntry) error) error {
	if s == nil || visit == nil {
		return ErrInvalid
	}
	rootFD, err := s.duplicateManagedObjectsRoot()
	if err != nil {
		return err
	}
	defer unix.Close(rootFD)
	shards, err := filesystemDirectoryNames(rootFD, "plainpost-attachment-objects")
	if err != nil {
		return err
	}
	for _, shard := range shards {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !filesystemObjectDirectoryName(shard) {
			return ErrCorrupt
		}
		shardFD, openErr := s.openManagedObjectsDirectory(rootFD, shard)
		if errors.Is(openErr, ErrNotFound) {
			continue
		}
		if openErr != nil {
			return openErr
		}
		objectNames, listErr := filesystemDirectoryNames(shardFD, "plainpost-attachment-object-leaf")
		if listErr != nil {
			_ = unix.Close(shardFD)
			return listErr
		}
		for _, name := range objectNames {
			if err := ctx.Err(); err != nil {
				_ = unix.Close(shardFD)
				return err
			}
			blob, valid := s.managedObjectKey(shard, name)
			if !valid {
				_ = unix.Close(shardFD)
				return ErrCorrupt
			}
			identity, identityErr := s.managedObjectIdentity(shardFD, name)
			if errors.Is(identityErr, ErrNotFound) {
				continue
			}
			if identityErr != nil {
				_ = unix.Close(shardFD)
				return identityErr
			}
			object, objectErr := newStoredObject(blob, "", uint64(identity.size))
			if objectErr != nil {
				_ = unix.Close(shardFD)
				return ErrCorrupt
			}
			if err := visit(ManagedEntry{kind: managedObject, obj: object, createdAt: identity.modified}); err != nil {
				_ = unix.Close(shardFD)
				return err
			}
		}
		if err := unix.Close(shardFD); err != nil {
			return filesystemStoreError(err)
		}
	}
	return nil
}

func (s *filesystemBlobStore) duplicateManagedObjectsRoot() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateObjectsLocked(); err != nil {
		return -1, err
	}
	fd, identity, err := s.openObjectRootLocked(false)
	if err != nil {
		return -1, err
	}
	if !identity.sameFile(s.objects) {
		_ = unix.Close(fd)
		return -1, ErrConflict
	}
	return fd, nil
}

// openStagingScanDirectory opens a fresh descriptor rather than duping the
// pinned directory FD. dup shares a directory stream offset, which would make
// a later bounded page start at EOF after an earlier scan.
func (s *filesystemBlobStore) openStagingScanDirectory() (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateStagingLocked(); err != nil {
		return -1, err
	}
	fd, identity, err := s.openOrCreateDirectoryLocked(s.rootFD, filesystemStagingDirectory, false)
	if err != nil {
		return -1, err
	}
	if !identity.sameFile(s.staging) {
		_ = unix.Close(fd)
		return -1, ErrConflict
	}
	return fd, nil
}

func (s *filesystemBlobStore) openManagedObjectsDirectory(parentFD int, name string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateObjectsLocked(); err != nil {
		return -1, err
	}
	fd, _, err := s.openOrCreateDirectoryLocked(parentFD, name, false)
	return fd, err
}

func (s *filesystemBlobStore) managedObjectIdentity(parentFD int, name string) (filesystemIdentity, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateObjectsLocked(); err != nil {
		return filesystemIdentity{}, err
	}
	fd, identity, err := s.openFileLocked(parentFD, name, filesystemIdentity{}, -1)
	if err != nil {
		return filesystemIdentity{}, err
	}
	if closeErr := unix.Close(fd); closeErr != nil {
		return filesystemIdentity{}, filesystemStoreError(closeErr)
	}
	return identity, nil
}

// filesystemOpenListing opens fd's directory again for one listing. A
// dup would share fd's directory offset, so on Linux a second listing of
// the same pinned directory would start at the first one's end and see no
// names; "." is a new open file description with its own offset. A removed
// directory has no names: removed is true.
func filesystemOpenListing(fd int, label string) (file *os.File, removed bool, err error) {
	listing, err := unix.Openat(fd, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, filesystemStoreError(err)
	}
	file = os.NewFile(uintptr(listing), label)
	if file == nil {
		_ = unix.Close(listing)
		return nil, false, ErrUnavailable
	}
	return file, false, nil
}

func filesystemDirectoryNames(fd int, label string) ([]string, error) {
	file, removed, err := filesystemOpenListing(fd, label)
	if err != nil || removed {
		return nil, err
	}
	names, readErr := file.Readdirnames(-1)
	closeErr := file.Close()
	if readErr != nil && !errors.Is(readErr, io.EOF) {
		return nil, filesystemStoreError(readErr)
	}
	if closeErr != nil {
		return nil, filesystemStoreError(closeErr)
	}
	return names, nil
}

// filesystemVisitDirectoryNames streams fixed-size directory batches. It is
// used by reconciler pagination so a hostile or unexpectedly large managed
// namespace cannot force an eager names slice into process memory.
func filesystemVisitDirectoryNames(fd int, label string, visit func(string) error) error {
	if visit == nil {
		return ErrInvalid
	}
	directory, removed, err := filesystemOpenListing(fd, label)
	if err != nil || removed {
		return err
	}
	defer directory.Close()
	for {
		names, readErr := directory.Readdirnames(int(attachmentReconcileBatch))
		for _, name := range names {
			if err := visit(name); err != nil {
				return err
			}
		}
		if errors.Is(readErr, io.EOF) {
			return nil
		}
		if readErr != nil {
			return filesystemStoreError(readErr)
		}
		if len(names) == 0 {
			return ErrUnavailable
		}
	}
}

func (s *filesystemBlobStore) Discard(ctx context.Context, entry ManagedEntry) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || entry.kind != managedStage || entry.receipt == ([16]byte{}) {
		return ErrInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.validateStagingLocked(); err != nil {
		return err
	}
	receipt, found := s.receipts[entry.receipt]
	if !found || !sameManagedEntry(receipt.entry, entry) {
		return ErrInvalid
	}
	fd, identity, err := s.openFileLocked(s.stagingFD, receipt.filename, receipt.identity, -1)
	if err != nil {
		return err
	}
	_ = unix.Close(fd)
	if !identity.sameFile(receipt.identity) {
		return ErrConflict
	}
	if err := unix.Unlinkat(s.stagingFD, receipt.filename, 0); err != nil {
		return filesystemStoreError(err)
	}
	if err := unix.Fsync(s.stagingFD); err != nil {
		return filesystemStoreError(err)
	}
	delete(s.receipts, entry.receipt)
	if stage, exists := s.stages[entry.id]; exists {
		stage.aborted = true
		delete(s.stages, entry.id)
	}
	return nil
}

func (s *filesystemStage) ID() StageID { return s.id }

func (s *filesystemStage) Write(value []byte) (int, error) {
	if s == nil || s.store == nil {
		return 0, ErrInvalid
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if err := s.store.validateStagingLocked(); err != nil {
		return 0, err
	}
	if s.aborted || s.committed != nil || s.sealed {
		return 0, ErrConflict
	}
	if uint64(len(value)) > s.limit.bytes-uint64(s.identity.size) {
		return 0, ErrInvalid
	}
	fd, identity, err := s.store.openWritableFileLocked(s.store.stagingFD, s.writing, s.identity)
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	for written := 0; written < len(value); {
		count, writeErr := unix.Write(fd, value[written:])
		if count < 0 || count > len(value)-written {
			return written, ErrUnavailable
		}
		written += count
		if writeErr != nil {
			return written, filesystemStoreError(writeErr)
		}
		if count == 0 {
			return written, ErrUnavailable
		}
	}
	identity, err = filesystemFstat(fd)
	if err != nil {
		return 0, filesystemStoreError(err)
	}
	if err := validateFilesystemFile(identity, s.store.device, s.store.uid, s.store.gid, -1); err != nil {
		return 0, err
	}
	s.identity = identity
	return len(value), nil
}

func (s *filesystemStage) Seal(ctx context.Context) (StageInfo, error) {
	if err := ctx.Err(); err != nil {
		return StageInfo{}, err
	}
	if s == nil || s.store == nil {
		return StageInfo{}, ErrInvalid
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if err := s.store.validateStagingLocked(); err != nil {
		return StageInfo{}, err
	}
	if s.aborted {
		return StageInfo{}, ErrNotFound
	}
	if s.sealed {
		return s.info, nil
	}
	fd, identity, err := s.store.openFileLocked(s.store.stagingFD, s.writing, s.identity, -1)
	if err != nil {
		return StageInfo{}, err
	}
	if err := filesystemFsyncCall(fd); err != nil {
		_ = unix.Close(fd)
		return StageInfo{}, filesystemStoreError(err)
	}
	info, infoErr := filesystemStageInfo(ctx, fd, identity.size)
	closeErr := unix.Close(fd)
	if infoErr != nil {
		return StageInfo{}, infoErr
	}
	if closeErr != nil {
		return StageInfo{}, filesystemStoreError(closeErr)
	}
	sealedName := filesystemSealedName(s.id)
	if err := filesystemRenameNoReplaceCall(s.store.stagingFD, s.writing, s.store.stagingFD, sealedName); err != nil {
		return StageInfo{}, filesystemStoreError(err)
	}
	if err := filesystemFsyncCall(s.store.stagingFD); err != nil {
		return StageInfo{}, filesystemStoreError(err)
	}
	sealedIdentity, statErr := filesystemFstatat(s.store.stagingFD, sealedName)
	if statErr != nil {
		return StageInfo{}, filesystemStoreError(statErr)
	}
	if !identity.sameFile(sealedIdentity) {
		return StageInfo{}, ErrConflict
	}
	s.identity, s.info, s.sealedName, s.sealed = sealedIdentity, info, sealedName, true
	return s.info, nil
}

func (s *filesystemStage) Commit(ctx context.Context, key BlobKey) (StoredObject, error) {
	if err := ctx.Err(); err != nil {
		return StoredObject{}, err
	}
	if s == nil || s.store == nil {
		return StoredObject{}, ErrInvalid
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if err := s.store.validateStagingLocked(); err != nil {
		return StoredObject{}, err
	}
	if s.aborted {
		return StoredObject{}, ErrNotFound
	}
	if !s.sealed {
		return StoredObject{}, ErrConflict
	}
	if s.committed != nil {
		if s.committed.key == key {
			return *s.committed, nil
		}
		return StoredObject{}, ErrConflict
	}
	fd, identity, err := s.store.openFileLocked(s.store.stagingFD, s.sealedName, s.identity, int64(s.info.ciphertextSize))
	if err != nil {
		return StoredObject{}, err
	}
	if closeErr := unix.Close(fd); closeErr != nil {
		return StoredObject{}, filesystemStoreError(closeErr)
	}
	parentFD, name, closeParent, err := s.store.objectLocationLocked(key, true)
	if err != nil {
		return StoredObject{}, err
	}
	defer closeParent()
	if err := filesystemRenameNoReplaceCall(s.store.stagingFD, s.sealedName, parentFD, name); err != nil {
		if filesystemAlreadyExists(err) {
			return StoredObject{}, ErrConflict
		}
		return StoredObject{}, filesystemStoreError(err)
	}
	if err := filesystemFsyncCall(parentFD); err != nil {
		return StoredObject{}, filesystemStoreError(err)
	}
	if err := filesystemFsyncCall(s.store.stagingFD); err != nil {
		return StoredObject{}, filesystemStoreError(err)
	}
	finalIdentity, statErr := filesystemFstatat(parentFD, name)
	if statErr != nil {
		return StoredObject{}, filesystemStoreError(statErr)
	}
	if !identity.sameFile(finalIdentity) || validateFilesystemFile(finalIdentity, s.store.device, s.store.uid, s.store.gid, int64(s.info.ciphertextSize)) != nil {
		return StoredObject{}, ErrCorrupt
	}
	object, err := newStoredObject(key, "", s.info.ciphertextSize)
	if err != nil {
		return StoredObject{}, err
	}
	s.committed = &object
	s.store.objectIdentities[key] = finalIdentity
	return object, nil
}

// openSealed is a private bridge for the S3 adapter's ciphertext-only local
// stage.  It deliberately returns a descriptor-backed reader rather than a
// path or an os.File, so the S3 adapter inherits the same pinned-directory,
// no-follow, identity, mode, and size checks as the filesystem backend.
func (s *filesystemStage) openSealed(ctx context.Context) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s == nil || s.store == nil {
		return nil, ErrInvalid
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	if err := s.store.validateStagingLocked(); err != nil {
		return nil, err
	}
	if s.aborted {
		return nil, ErrNotFound
	}
	if !s.sealed || s.sealedName == "" {
		return nil, ErrConflict
	}
	fd, _, err := s.store.openFileLocked(s.store.stagingFD, s.sealedName, s.identity, int64(s.info.ciphertextSize))
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "plainpost-attachment-s3-stage")
	if file == nil {
		_ = unix.Close(fd)
		return nil, ErrUnavailable
	}
	return &filesystemReadCloser{ctx: ctx, file: file}, nil
}

func (s *filesystemStage) Abort(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s == nil || s.store == nil {
		return ErrInvalid
	}
	s.store.mu.Lock()
	defer s.store.mu.Unlock()
	return s.abortLocked(ctx)
}

func (s *filesystemStage) abortLocked(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.store.validateStagingLocked(); err != nil {
		return err
	}
	if s.committed != nil {
		return ErrConflict
	}
	if s.aborted {
		return nil
	}
	name := s.writing
	if s.sealed {
		name = s.sealedName
	}
	fd, _, err := s.store.openFileLocked(s.store.stagingFD, name, s.identity, -1)
	if errors.Is(err, ErrNotFound) {
		s.aborted = true
		delete(s.store.stages, s.id)
		return nil
	}
	if err != nil {
		return err
	}
	_ = unix.Close(fd)
	if err := unix.Unlinkat(s.store.stagingFD, name, 0); err != nil {
		return filesystemStoreError(err)
	}
	if err := unix.Fsync(s.store.stagingFD); err != nil {
		return filesystemStoreError(err)
	}
	s.aborted = true
	delete(s.store.stages, s.id)
	return nil
}

func (s *filesystemBlobStore) objectLocationLocked(key BlobKey, create bool) (int, string, func(), error) {
	if err := s.validateObjectsLocked(); err != nil {
		return -1, "", nil, err
	}
	shard, name, valid := attachmentObjectStorageComponents(key)
	if !valid {
		return -1, "", nil, ErrCorrupt
	}
	shardFD, _, err := s.openOrCreateDirectoryLocked(s.objectsFD, shard, create)
	if err != nil {
		if !create && errors.Is(err, ErrNotFound) {
			return -1, "", nil, ErrNotFound
		}
		return -1, "", nil, err
	}
	return shardFD, name, func() { _ = unix.Close(shardFD) }, nil
}

func (s *filesystemBlobStore) openOrCreateDirectoryLocked(parentFD int, name string, create bool) (int, filesystemIdentity, error) {
	if !filesystemAtom(name) {
		return -1, filesystemIdentity{}, ErrInvalid
	}
	fd, err := filesystemOpenAt(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) && create {
		if err := unix.Mkdirat(parentFD, name, 0o700); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, filesystemIdentity{}, filesystemStoreError(err)
		}
		if err := unix.Fsync(parentFD); err != nil {
			return -1, filesystemIdentity{}, filesystemStoreError(err)
		}
		fd, err = filesystemOpenAt(parentFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	}
	if err != nil {
		return -1, filesystemIdentity{}, filesystemStoreError(err)
	}
	identity, statErr := filesystemFstat(fd)
	if statErr != nil {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, filesystemStoreError(statErr)
	}
	if err := validateFilesystemDirectory(identity, s.device, s.uid, s.gid); err != nil {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, err
	}
	pathIdentity, statErr := filesystemFstatat(parentFD, name)
	if statErr != nil || !identity.sameFile(pathIdentity) {
		_ = unix.Close(fd)
		if statErr != nil {
			return -1, filesystemIdentity{}, filesystemStoreError(statErr)
		}
		return -1, filesystemIdentity{}, ErrConflict
	}
	return fd, identity, nil
}

func (s *filesystemBlobStore) openFileLocked(parentFD int, name string, expected filesystemIdentity, size int64) (int, filesystemIdentity, error) {
	if !filesystemAtom(name) {
		return -1, filesystemIdentity{}, ErrInvalid
	}
	pathIdentity, err := filesystemFstatat(parentFD, name)
	if err != nil {
		return -1, filesystemIdentity{}, filesystemStoreError(err)
	}
	if err := validateFilesystemFile(pathIdentity, s.device, s.uid, s.gid, size); err != nil {
		return -1, filesystemIdentity{}, err
	}
	fd, err := filesystemOpenAt(parentFD, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, filesystemIdentity{}, filesystemStoreError(err)
	}
	identity, err := filesystemFstat(fd)
	if err != nil {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, filesystemStoreError(err)
	}
	if err := validateFilesystemFile(identity, s.device, s.uid, s.gid, size); err != nil {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, err
	}
	if !identity.sameFile(pathIdentity) || (!expected.zero() && !identity.sameFile(expected)) {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, ErrConflict
	}
	return fd, identity, nil
}

func (s *filesystemBlobStore) openWritableFileLocked(parentFD int, name string, expected filesystemIdentity) (int, filesystemIdentity, error) {
	if !filesystemAtom(name) {
		return -1, filesystemIdentity{}, ErrInvalid
	}
	pathIdentity, err := filesystemFstatat(parentFD, name)
	if err != nil {
		return -1, filesystemIdentity{}, filesystemStoreError(err)
	}
	if err := validateFilesystemFile(pathIdentity, s.device, s.uid, s.gid, -1); err != nil {
		return -1, filesystemIdentity{}, err
	}
	fd, err := filesystemOpenAt(parentFD, name, unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_APPEND, 0)
	if err != nil {
		return -1, filesystemIdentity{}, filesystemStoreError(err)
	}
	identity, err := filesystemFstat(fd)
	if err != nil {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, filesystemStoreError(err)
	}
	if err := validateFilesystemFile(identity, s.device, s.uid, s.gid, -1); err != nil {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, err
	}
	if !identity.sameFile(pathIdentity) || !identity.sameFile(expected) {
		_ = unix.Close(fd)
		return -1, filesystemIdentity{}, ErrConflict
	}
	return fd, identity, nil
}

func (s *filesystemBlobStore) validateStagingLocked() error {
	if s.closed {
		return ErrClosed
	}
	if err := s.validateRootLocked(); err != nil {
		return err
	}
	return s.validatePinnedChildLocked(s.rootFD, filesystemStagingDirectory, s.stagingFD, s.staging)
}

func (s *filesystemBlobStore) validateObjectsLocked() error {
	if s.closed {
		return ErrClosed
	}
	if err := s.validateRootLocked(); err != nil {
		return err
	}
	pinned, err := filesystemFstat(s.objectsFD)
	if err != nil {
		return filesystemStoreError(err)
	}
	if !pinned.sameFile(s.objects) {
		return ErrConflict
	}
	if err := validateFilesystemDirectory(pinned, s.device, s.uid, s.gid); err != nil {
		return err
	}
	fresh, identity, err := s.openObjectRootLocked(false)
	if errors.Is(err, ErrNotFound) {
		// The pinned logical prefix existed at construction. Its later absence is
		// a component replacement/unlink race, never an ordinary missing object.
		return ErrConflict
	}
	if err != nil {
		return err
	}
	defer unix.Close(fresh)
	if !identity.sameFile(s.objects) {
		return ErrConflict
	}
	return nil
}

// openObjectRootLocked walks the fixed logical storage key prefix one
// descriptor-relative component at a time. Unlike a path join, every existing
// component receives the same no-follow/device/ownership validation as a blob
// shard and can therefore never redirect object operations outside the pinned
// root.
func (s *filesystemBlobStore) openObjectRootLocked(create bool) (int, filesystemIdentity, error) {
	parentFD := s.rootFD
	closeParent := false
	components := s.namespace.filesystemObjectComponents()
	for index, component := range components {
		fd, identity, err := s.openOrCreateDirectoryLocked(parentFD, component, create)
		if err != nil {
			if closeParent {
				_ = unix.Close(parentFD)
			}
			return -1, filesystemIdentity{}, err
		}
		if closeParent {
			_ = unix.Close(parentFD)
		}
		parentFD, closeParent = fd, true
		if index == len(components)-1 {
			return parentFD, identity, nil
		}
	}
	return -1, filesystemIdentity{}, ErrCorrupt
}

func (s *filesystemBlobStore) validateRootLocked() error {
	identity, err := filesystemFstat(s.rootFD)
	if err != nil {
		return filesystemStoreError(err)
	}
	if !identity.sameFile(s.root) {
		return ErrConflict
	}
	return validateFilesystemDirectory(identity, s.device, s.uid, s.gid)
}

func (s *filesystemBlobStore) validatePinnedChildLocked(parentFD int, name string, childFD int, expected filesystemIdentity) error {
	pathIdentity, err := filesystemFstatat(parentFD, name)
	if err != nil {
		return filesystemStoreError(err)
	}
	identity, err := filesystemFstat(childFD)
	if err != nil {
		return filesystemStoreError(err)
	}
	if err := validateFilesystemDirectory(pathIdentity, s.device, s.uid, s.gid); err != nil {
		return err
	}
	if !identity.sameFile(pathIdentity) || !identity.sameFile(expected) {
		return ErrConflict
	}
	return validateFilesystemDirectory(identity, s.device, s.uid, s.gid)
}

func validFilesystemObject(object StoredObject) bool {
	return object.version == "" && object.ciphertextSize <= maxCiphertextBytes
}

func filesystemWritingName(id StageID) string {
	return filesystemWritingPrefix + hex.EncodeToString(id.bytes[:])
}
func filesystemSealedName(id StageID) string {
	return filesystemSealedPrefix + hex.EncodeToString(id.bytes[:])
}

func filesystemManagedStageID(name string) (StageID, bool) {
	prefix := ""
	switch {
	case strings.HasPrefix(name, filesystemWritingPrefix):
		prefix = filesystemWritingPrefix
	case strings.HasPrefix(name, filesystemSealedPrefix):
		prefix = filesystemSealedPrefix
	default:
		return StageID{}, false
	}
	encoded := strings.TrimPrefix(name, prefix)
	if len(encoded) != 32 {
		return StageID{}, false
	}
	var result StageID
	decoded, err := hex.DecodeString(encoded)
	if err != nil || len(decoded) != len(result.bytes) {
		return StageID{}, false
	}
	copy(result.bytes[:], decoded)
	return result, true
}

func filesystemObjectDirectoryName(name string) bool {
	if len(name) != 2 {
		return false
	}
	decoded, err := hex.DecodeString(name)
	return err == nil && len(decoded) == 1
}

// managedObjectKey parses an object entry of this store's namespace. The
// store's object directory is already the namespace's, so this checks the
// shard and leaf syntax through the namespace's own parser.
func (s *filesystemBlobStore) managedObjectKey(shard, name string) (BlobKey, bool) {
	if !filesystemObjectDirectoryName(shard) {
		return BlobKey{}, false
	}
	return s.namespace.parseObjectStorageKey(s.namespace.prefix() + shard + "/" + name)
}

func filesystemAtom(value string) bool {
	return value != "" && value != "." && value != ".." && !strings.ContainsAny(value, "/\\\x00")
}

func filesystemStageInfo(ctx context.Context, fd int, size int64) (StageInfo, error) {
	if size < 0 || uint64(size) > maxCiphertextBytes {
		return StageInfo{}, ErrCorrupt
	}
	if _, err := unix.Seek(fd, 0, io.SeekStart); err != nil {
		return StageInfo{}, filesystemStoreError(err)
	}
	digest := sha256.New()
	buffer := make([]byte, 64<<10)
	defer wipeBytes(buffer)
	var total uint64
	for total < uint64(size) {
		if err := ctx.Err(); err != nil {
			return StageInfo{}, err
		}
		count, err := unix.Read(fd, buffer)
		if count > 0 {
			total += uint64(count)
			if total > maxCiphertextBytes {
				return StageInfo{}, ErrCorrupt
			}
			_, _ = digest.Write(buffer[:count])
		}
		if err == nil {
			if count == 0 {
				return StageInfo{}, ErrCorrupt
			}
			continue
		}
		if errors.Is(err, unix.EINTR) {
			continue
		}
		return StageInfo{}, filesystemStoreError(err)
	}
	if total != uint64(size) {
		return StageInfo{}, ErrCorrupt
	}
	var trailing [1]byte
	for {
		count, err := unix.Read(fd, trailing[:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if count != 0 || err != nil {
			return StageInfo{}, ErrCorrupt
		}
		break
	}
	current, err := filesystemFstat(fd)
	if err != nil {
		return StageInfo{}, filesystemStoreError(err)
	}
	if current.size != size {
		return StageInfo{}, ErrConflict
	}
	var result StageInfo
	result.ciphertextSize = total
	copy(result.ciphertextDigest[:], digest.Sum(nil))
	return result, nil
}

type filesystemReadCloser struct {
	mu     sync.Mutex
	ctx    context.Context
	file   *os.File
	closed bool
}

func (r *filesystemReadCloser) Read(value []byte) (int, error) {
	if r == nil {
		return 0, ErrClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil || r.closed {
		return 0, ErrClosed
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Read(value)
}

// Seek forwards only through the already-open descriptor. It never resolves a
// path, so SDK request signing can rewind a sealed ciphertext stage without
// weakening the pinned-directory/no-follow identity boundary. The shared lock
// serializes Read, Seek, and Close on that descriptor.
func (r *filesystemReadCloser) Seek(offset int64, whence int) (int64, error) {
	if r == nil {
		return 0, ErrClosed
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.file == nil || r.closed {
		return 0, ErrClosed
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.file.Seek(offset, whence)
}

func (r *filesystemReadCloser) Close() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if err := r.file.Close(); err != nil {
		return filesystemStoreError(err)
	}
	return nil
}

var _ BlobStore = (*filesystemBlobStore)(nil)
var _ BlobStage = (*filesystemStage)(nil)
