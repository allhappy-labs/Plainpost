//go:build darwin || linux

package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"golang.org/x/sys/unix"
)

const maxSnapshotDepth = 64
const filesystemBackendTransientDirectory = ".staging"

// FilesystemSnapshot captures a bounded attachment tree. MaxBytes is required
// so an oversized tree fails before any payload bytes are emitted.
type FilesystemSnapshot struct {
	Root                   string
	MaxBytes               uint64
	transientRootDirectory string
}

// NewFilesystemBackendSnapshot captures the filesystem attachment backend's
// committed tree. Its transient staging directory is validated and excluded
// because restore manifests accept only opaque path components.
func NewFilesystemBackendSnapshot(root string, maxBytes uint64) FilesystemSnapshot {
	return FilesystemSnapshot{Root: root, MaxBytes: maxBytes, transientRootDirectory: filesystemBackendTransientDirectory}
}

type snapshotPlan struct {
	root       snapshotIdentity
	dirs       []snapshotDirectory
	files      []snapshotFile
	transients []snapshotTransient
	bytes      uint64
	nodes      int
}
type snapshotDirectory struct {
	path, children []string
	identity       snapshotIdentity
}
type snapshotFile struct {
	parent          []string
	name, entryName string
	identity        snapshotIdentity
}
type snapshotTransient struct {
	parent   []string
	name     string
	identity snapshotIdentity
}

func (snapshot FilesystemSnapshot) WriteTo(ctx context.Context, writer io.Writer) ([]Entry, error) {
	if ctx == nil || writer == nil || snapshot.Root == "" || !strings.HasPrefix(snapshot.Root, "/") || snapshot.MaxBytes == 0 {
		return nil, errors.New("attachment snapshot root or maximum size is unavailable")
	}
	root, identity, err := openSnapshotRoot(snapshot.Root)
	if err != nil {
		return nil, err
	}
	defer unix.Close(root)
	uid, gid := uint64(unix.Geteuid()), uint64(unix.Getegid())
	if err := validateSnapshotDirectory(identity, identity.dev, uid, gid); err != nil {
		return nil, errors.New("attachment snapshot root is invalid")
	}
	plan := snapshotPlan{root: identity, nodes: 1}
	if err := snapshot.preflight(ctx, root, nil, identity.dev, uid, gid, &plan); err != nil {
		return nil, err
	}
	sort.Slice(plan.files, func(i, j int) bool { return plan.files[i].entryName < plan.files[j].entryName })
	buffer := make([]byte, 32*1024)
	defer wipeBytes(buffer)
	entries := make([]Entry, 0, len(plan.files))
	for _, file := range plan.files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		entry, err := snapshot.copyPlannedFile(ctx, root, file, buffer, writer)
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	if err := snapshot.verifyPlan(ctx, root, plan, uid, gid); err != nil {
		return nil, err
	}
	return entries, nil
}

// preflight records every directory identity and exact sorted child set before
// streaming. The final verification detects add/remove/rename/replacement.
func (snapshot FilesystemSnapshot) preflight(ctx context.Context, directory int, path []string, device, uid, gid uint64, plan *snapshotPlan) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(path) > maxSnapshotDepth {
		return errors.New("attachment snapshot depth exceeds limit")
	}
	remainingNodes := maxManifestEntries - plan.nodes
	names, err := snapshotDirectoryNames(ctx, directory, remainingNodes)
	if err != nil {
		return fmt.Errorf("list attachment snapshot directory: %w", err)
	}
	if len(path) == 0 && snapshot.transientRootDirectory != "" {
		found := false
		for _, name := range names {
			if name == snapshot.transientRootDirectory {
				found = true
				break
			}
		}
		if !found {
			return errors.New("attachment snapshot transient directory is missing")
		}
	}
	identity, err := snapshotFstat(directory)
	if err != nil || validateSnapshotDirectory(identity, device, uid, gid) != nil {
		return errors.New("attachment snapshot directory is invalid")
	}
	// Reserve this directory's complete child-name allocation before descending.
	// Ancestor name slices stay live during recursion, so charging children one at
	// a time would undercount a nested fanout tree.
	plan.nodes += len(names)
	plan.dirs = append(plan.dirs, snapshotDirectory{path: append([]string(nil), path...), children: append([]string(nil), names...), identity: identity})
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		before, err := snapshotFstatat(directory, name)
		if err != nil {
			return fmt.Errorf("stat attachment snapshot entry: %w", err)
		}
		nextPath := append(append([]string(nil), path...), name)
		switch before.mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if !snapshot.backendDirectoryNameAllowed(path, name) {
				return errors.New("attachment snapshot directory name is invalid")
			}
			if err := validateSnapshotDirectory(before, device, uid, gid); err != nil {
				return errors.New("attachment snapshot directory is invalid")
			}
			child, err := unix.Openat(directory, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return fmt.Errorf("open attachment snapshot directory: %w", err)
			}
			opened, statErr := snapshotFstat(child)
			if statErr != nil || !before.same(opened) {
				_ = unix.Close(child)
				return errors.New("attachment snapshot directory changed")
			}
			if len(path) == 0 && name == snapshot.transientRootDirectory {
				if _, err := snapshotDirectoryNames(ctx, child, 0); err != nil {
					_ = unix.Close(child)
					return errors.New("attachment snapshot transient directory is not empty")
				}
				plan.transients = append(plan.transients, snapshotTransient{parent: append([]string(nil), path...), name: name, identity: before})
				if err := unix.Close(child); err != nil {
					return err
				}
				continue
			}
			err = snapshot.preflight(ctx, child, nextPath, device, uid, gid, plan)
			closeErr := unix.Close(child)
			if err != nil {
				return err
			}
			if closeErr != nil {
				return closeErr
			}
		case unix.S_IFREG:
			if !snapshot.backendFileNameAllowed(path, name) {
				return errors.New("attachment snapshot file name is invalid")
			}
			if err := validateSnapshotFile(before, device, uid, gid); err != nil {
				return errors.New("attachment snapshot file is invalid")
			}
			if len(plan.files) >= maxManifestEntries-1 {
				return errors.New("attachment snapshot file count exceeds manifest limit")
			}
			entryName := "attachments/" + strings.Join(nextPath, "/")
			if len(entryName) > maxEntryNameBytes {
				return errors.New("attachment snapshot payload name exceeds manifest limit")
			}
			if uint64(before.size) > snapshot.MaxBytes-plan.bytes {
				return errors.New("attachment snapshot size exceeds limit")
			}
			plan.bytes += uint64(before.size)
			plan.files = append(plan.files, snapshotFile{parent: append([]string(nil), path...), name: name, entryName: entryName, identity: before})
		default:
			return errors.New("attachment snapshot rejects non-regular entry")
		}
	}
	return nil
}

func (snapshot FilesystemSnapshot) copyPlannedFile(ctx context.Context, root int, planned snapshotFile, buffer []byte, writer io.Writer) (Entry, error) {
	parent, err := openPlanDirectory(root, planned.parent)
	if err != nil {
		return Entry{}, err
	}
	defer unix.Close(parent)
	before, err := snapshotFstatat(parent, planned.name)
	if err != nil || !planned.identity.stable(before) {
		return Entry{}, errors.New("attachment snapshot file changed before read")
	}
	fd, err := unix.Openat(parent, planned.name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return Entry{}, fmt.Errorf("open attachment snapshot file: %w", err)
	}
	file := os.NewFile(uintptr(fd), "plainpost-backup-snapshot-file")
	if file == nil {
		_ = unix.Close(fd)
		return Entry{}, errors.New("open attachment snapshot file")
	}
	opened, err := snapshotFstat(fd)
	if err != nil || !planned.identity.stable(opened) {
		_ = file.Close()
		return Entry{}, errors.New("attachment snapshot file changed before read")
	}
	capture := newEntryWriter(writer)
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return Entry{}, err
		}
		n, readErr := file.Read(buffer)
		if n > 0 {
			if _, err := capture.Write(buffer[:n]); err != nil {
				_ = file.Close()
				return Entry{}, err
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			_ = file.Close()
			return Entry{}, readErr
		}
	}
	after, statErr := snapshotFstat(fd)
	pathAfter, pathErr := snapshotFstatat(parent, planned.name)
	closeErr := file.Close()
	if statErr != nil || pathErr != nil || !planned.identity.stable(after) || !planned.identity.stable(pathAfter) || uint64(capture.size) != uint64(planned.identity.size) {
		return Entry{}, errors.New("attachment snapshot file changed during read")
	}
	if closeErr != nil {
		return Entry{}, closeErr
	}
	if err := capture.finish(planned.entryName, true); err != nil {
		return Entry{}, err
	}
	return capture.entry, nil
}

func (snapshot FilesystemSnapshot) verifyPlan(ctx context.Context, root int, plan snapshotPlan, uid, gid uint64) error {
	for _, recorded := range plan.dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		directory, err := openPlanDirectory(root, recorded.path)
		if err != nil {
			return errors.New("attachment snapshot directory changed")
		}
		identity, statErr := snapshotFstat(directory)
		names, namesErr := snapshotDirectoryNames(ctx, directory, len(recorded.children))
		_ = unix.Close(directory)
		if statErr != nil || namesErr != nil || !recorded.identity.stable(identity) || validateSnapshotDirectory(identity, plan.root.dev, uid, gid) != nil || !sameNames(recorded.children, names) {
			return errors.New("attachment snapshot directory changed")
		}
	}
	for _, transient := range plan.transients {
		if err := ctx.Err(); err != nil {
			return err
		}
		parent, err := openPlanDirectory(root, transient.parent)
		if err != nil {
			return errors.New("attachment snapshot transient directory changed")
		}
		current, statErr := snapshotFstatat(parent, transient.name)
		child, openErr := unix.Openat(parent, transient.name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		var names []string
		if openErr == nil {
			names, openErr = snapshotDirectoryNames(ctx, child, 0)
			if closeErr := unix.Close(child); openErr == nil {
				openErr = closeErr
			}
		}
		closeErr := unix.Close(parent)
		if statErr != nil || openErr != nil || closeErr != nil || !transient.identity.stable(current) || validateSnapshotDirectory(current, plan.root.dev, uid, gid) != nil || len(names) != 0 {
			return errors.New("attachment snapshot transient directory changed")
		}
	}
	return nil
}

func (snapshot FilesystemSnapshot) backendDirectoryNameAllowed(path []string, name string) bool {
	if snapshot.transientRootDirectory == "" {
		return opaqueName(name)
	}
	if len(path) == 0 {
		return name == snapshot.transientRootDirectory || name == "plainpost"
	}
	switch len(path) {
	case 1:
		return path[0] == "plainpost" && name == "attachments"
	case 2:
		return path[0] == "plainpost" && path[1] == "attachments" && name == "v1"
	case 3:
		return path[0] == "plainpost" && path[1] == "attachments" && path[2] == "v1" && filesystemObjectShardName(name)
	default:
		return false
	}
}

func (snapshot FilesystemSnapshot) backendFileNameAllowed(path []string, name string) bool {
	if snapshot.transientRootDirectory == "" {
		return opaqueName(name)
	}
	return len(path) == 4 && path[0] == "plainpost" && path[1] == "attachments" && path[2] == "v1" && filesystemObjectNameForShard(path[3], name)
}

func openPlanDirectory(root int, path []string) (int, error) {
	current, err := unix.Dup(root)
	if err != nil {
		return -1, err
	}
	for _, name := range path {
		next, err := unix.Openat(current, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		_ = unix.Close(current)
		if err != nil {
			return -1, err
		}
		current = next
	}
	return current, nil
}
func snapshotDirectoryNames(ctx context.Context, directory, limit int) ([]string, error) {
	if ctx == nil || limit < 0 {
		return nil, errors.New("attachment snapshot directory limit is invalid")
	}
	fd, err := unix.Openat(directory, ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "plainpost-backup-snapshot-directory")
	if file == nil {
		_ = unix.Close(fd)
		return nil, errors.New("open attachment snapshot directory")
	}
	names := make([]string, 0, min(limit, 128))
	var readErr error
	for {
		if err := ctx.Err(); err != nil {
			_ = file.Close()
			return nil, err
		}
		remaining := limit - len(names)
		count := min(remaining+1, 128)
		page, err := file.Readdirnames(count)
		if len(page) > remaining {
			_ = file.Close()
			return nil, errors.New("attachment snapshot directory exceeds node limit")
		}
		names = append(names, page...)
		if err == io.EOF {
			readErr = nil
			break
		}
		if err != nil {
			readErr = err
			break
		}
		if len(page) == 0 {
			readErr = io.ErrNoProgress
			break
		}
	}
	closeErr := file.Close()
	if readErr != nil {
		return nil, readErr
	}
	if closeErr != nil {
		return nil, closeErr
	}
	sort.Strings(names)
	return names, nil
}
func sameNames(left, right []string) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		if left[i] != right[i] {
			return false
		}
	}
	return true
}

type snapshotIdentity struct {
	dev, ino, mode, nlink, uid, gid uint64
	size                            int64
	modified                        unix.Timespec
}

func (x snapshotIdentity) same(y snapshotIdentity) bool {
	return x.dev == y.dev && x.ino == y.ino && x.ino != 0
}
func (x snapshotIdentity) stable(y snapshotIdentity) bool {
	return x.same(y) && x.mode == y.mode && x.nlink == y.nlink && x.uid == y.uid && x.gid == y.gid && x.size == y.size && x.modified == y.modified
}
func snapshotFstat(fd int) (snapshotIdentity, error) {
	var s unix.Stat_t
	if err := unix.Fstat(fd, &s); err != nil {
		return snapshotIdentity{}, err
	}
	return snapshotIdentity{uint64(s.Dev), uint64(s.Ino), uint64(s.Mode), uint64(s.Nlink), uint64(s.Uid), uint64(s.Gid), s.Size, s.Mtim}, nil
}
func snapshotFstatat(parent int, name string) (snapshotIdentity, error) {
	var s unix.Stat_t
	if err := unix.Fstatat(parent, name, &s, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return snapshotIdentity{}, err
	}
	return snapshotIdentity{uint64(s.Dev), uint64(s.Ino), uint64(s.Mode), uint64(s.Nlink), uint64(s.Uid), uint64(s.Gid), s.Size, s.Mtim}, nil
}
func validateSnapshotDirectory(x snapshotIdentity, device, uid, gid uint64) error {
	if x.dev != device || x.mode&unix.S_IFMT != unix.S_IFDIR || x.mode&0o777 != 0o700 || x.uid != uid || x.gid != gid {
		return errors.New("invalid directory")
	}
	return nil
}
func validateSnapshotFile(x snapshotIdentity, device, uid, gid uint64) error {
	if x.dev != device || x.mode&unix.S_IFMT != unix.S_IFREG || x.mode&0o777 != 0o600 || x.nlink != 1 || x.uid != uid || x.gid != gid || x.size < 0 {
		return errors.New("invalid regular file")
	}
	return nil
}
func opaqueName(name string) bool {
	if name == "" || name == "." || name == ".." || len(name) > 240 {
		return false
	}
	for _, c := range name {
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}
func openSnapshotRoot(path string) (int, snapshotIdentity, error) {
	current, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return -1, snapshotIdentity{}, err
	}
	root, err := snapshotFstat(current)
	if err != nil {
		_ = unix.Close(current)
		return -1, snapshotIdentity{}, err
	}
	for _, name := range strings.Split(strings.TrimPrefix(path, "/"), "/") {
		if !opaqueName(name) && name != "tmp" && name != "var" && name != "private" {
			_ = unix.Close(current)
			return -1, snapshotIdentity{}, errors.New("attachment root component is invalid")
		}
		before, err := snapshotFstatat(current, name)
		if err != nil {
			_ = unix.Close(current)
			return -1, snapshotIdentity{}, fmt.Errorf("stat attachment root component %q: %w", name, err)
		}
		next, err := unix.Openat(current, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			_ = unix.Close(current)
			return -1, snapshotIdentity{}, fmt.Errorf("open attachment root component %q: %w", name, err)
		}
		opened, err := snapshotFstat(next)
		_ = unix.Close(current)
		if err != nil || !before.same(opened) {
			_ = unix.Close(next)
			return -1, snapshotIdentity{}, errors.New("attachment root changed")
		}
		current = next
		root = opened
	}
	return current, root, nil
}
