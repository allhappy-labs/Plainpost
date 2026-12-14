package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"golang.org/x/sys/unix"

	"github.com/allhappy-labs/plainpost/services/internal/node/keyderivation"
)

const maxRestoreStateBytes = 64 * 1024

const restoreStateTempPrefix = ".restore-state-"

var ErrRestoreStateUncertain = errors.New("restore state replacement is uncertain")

// restoreStateParentSync is package-private solely for deterministic tests of
// the post-rename durability boundary. A failed parent fsync is deliberately
// reported as uncertain: the new record may already name recoverable stages.
var restoreStateParentSync = unix.Fsync

type privateStateParent struct {
	fd          int
	device, uid uint64
	ready       bool
}

func openPrivateStateParent(paths ...string) (privateStateParent, []string, error) {
	if len(paths) == 0 {
		return privateStateParent{}, nil, errors.New("restore state paths are unavailable")
	}
	directory, names := filepath.Dir(paths[0]), make([]string, len(paths))
	for i, path := range paths {
		if !filepath.IsAbs(path) || filepath.Clean(path) != path || filepath.Dir(path) != directory {
			return privateStateParent{}, nil, errors.New("restore state paths are invalid")
		}
		name := filepath.Base(path)
		if name == "." || name == ".." || strings.ContainsRune(name, '/') {
			return privateStateParent{}, nil, errors.New("restore state basename is invalid")
		}
		names[i] = name
		for j := 0; j < i; j++ {
			if names[j] == name {
				return privateStateParent{}, nil, errors.New("restore state basenames collide")
			}
		}
	}
	fd, err := unix.Open(directory, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return privateStateParent{}, nil, errors.New("restore state parent is unavailable")
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFDIR || stat.Mode&0o777 != 0o700 || stat.Uid != uint32(unix.Geteuid()) {
		_ = unix.Close(fd)
		return privateStateParent{}, nil, errors.New("restore state parent is not private")
	}
	parent := privateStateParent{fd: fd, device: uint64(stat.Dev), uid: uint64(stat.Uid), ready: true}
	if err := cleanupStaleRestoreStateTemps(parent); err != nil {
		_ = unix.Close(fd)
		return privateStateParent{}, nil, err
	}
	for _, name := range names {
		if err := validateStateEntry(parent, name); err != nil && !errors.Is(err, unix.ENOENT) {
			_ = unix.Close(fd)
			return privateStateParent{}, nil, err
		}
	}
	return parent, names, nil
}
func cleanupStaleRestoreStateTemps(parent privateStateParent) error {
	names, err := snapshotDirectoryNames(context.Background(), parent.fd, maxManifestEntries)
	if err != nil {
		return err
	}
	mutated := false
	for _, name := range names {
		owned, malformed := restoreStateTempOwnership(name)
		if malformed {
			return errors.New("restore state temporary is invalid")
		}
		if !owned {
			continue
		}
		if err := validateStateEntry(parent, name); err != nil {
			return errors.New("restore state temporary is invalid")
		}
		if err := unix.Unlinkat(parent.fd, name, 0); err != nil {
			return err
		}
		mutated = true
	}
	if mutated {
		return restoreStateParentSync(parent.fd)
	}
	return nil
}

// restoreStateTempOwnership deliberately keeps this recovery authority
// narrower than a prefix match: only the exact random name emitted by
// writePrivateState is ours to remove. Hex-looking near misses fail closed;
// unrelated prefixed files are preserved for their owner.
func restoreStateTempOwnership(name string) (owned, malformed bool) {
	if !strings.HasPrefix(name, restoreStateTempPrefix) {
		return false, false
	}
	suffix := strings.TrimPrefix(name, restoreStateTempPrefix)
	if len(suffix) == 32 {
		for _, character := range suffix {
			if (character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') {
				continue
			}
			return false, true
		}
		return true, false
	}
	if suffix != "" {
		hexLooking := true
		for _, character := range suffix {
			if !((character >= '0' && character <= '9') || (character >= 'a' && character <= 'f') || (character >= 'A' && character <= 'F')) {
				hexLooking = false
				break
			}
		}
		if hexLooking {
			return false, true
		}
	}
	return false, false
}
func validateStateEntry(parent privateStateParent, name string) error {
	var stat unix.Stat_t
	if err := unix.Fstatat(parent.fd, name, &stat, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0o777 != 0o600 || stat.Uid != uint32(parent.uid) || uint64(stat.Dev) != parent.device || stat.Nlink != 1 {
		return errors.New("restore state entry is invalid")
	}
	return nil
}
func readPrivateState(parent privateStateParent, name string) ([]byte, error) {
	if !parent.ready || parent.fd < 0 {
		return nil, errors.New("restore state parent is unavailable")
	}
	fd, err := unix.Openat(parent.fd, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, unix.ENOENT
	}
	if err != nil {
		return nil, errors.New("open restore state")
	}
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0o777 != 0o600 || stat.Uid != uint32(parent.uid) || uint64(stat.Dev) != parent.device || stat.Nlink != 1 {
		_ = unix.Close(fd)
		return nil, errors.New("restore state entry is invalid")
	}
	file := os.NewFile(uintptr(fd), "plainpost-restore-state")
	data, readErr := io.ReadAll(io.LimitReader(file, maxRestoreStateBytes+1))
	closeErr := file.Close()
	if readErr != nil {
		wipeBytes(data)
		return nil, readErr
	}
	if closeErr != nil {
		wipeBytes(data)
		return nil, closeErr
	}
	if len(data) > maxRestoreStateBytes {
		wipeBytes(data)
		return nil, errors.New("restore state exceeds limit")
	}
	return data, nil
}
func writePrivateState(parent privateStateParent, name string, data []byte) (result error) {
	if !parent.ready || parent.fd < 0 || len(data) == 0 || len(data) > maxRestoreStateBytes {
		return errors.New("restore state size is invalid")
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return err
	}
	temporary := restoreStateTempPrefix + hex.EncodeToString(random[:])
	fd, err := unix.Openat(parent.fd, temporary, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			if err := unix.Unlinkat(parent.fd, temporary, 0); err != nil && !errors.Is(err, unix.ENOENT) {
				result = errors.Join(result, err)
			}
			if err := restoreStateParentSync(parent.fd); err != nil {
				result = errors.Join(result, ErrRestoreStateUncertain)
			}
		}
	}()
	file := os.NewFile(uintptr(fd), "plainpost-restore-state-temp")
	if err := writeAll(file, data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	if err := unix.Renameat(parent.fd, temporary, parent.fd, name); err != nil {
		return err
	}
	cleanup = false
	if err := restoreStateParentSync(parent.fd); err != nil {
		return ErrRestoreStateUncertain
	}
	return nil
}
func clearPrivateState(parent privateStateParent, name string) error {
	if !parent.ready || parent.fd < 0 {
		return errors.New("restore state parent is unavailable")
	}
	if err := unix.Unlinkat(parent.fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return err
	}
	if err := restoreStateParentSync(parent.fd); err != nil {
		return ErrRestoreStateUncertain
	}
	return nil
}

type FileRestoreJournal struct {
	parent privateStateParent
	name   string
	key    [32]byte
	mu     sync.Mutex
}

func NewFileRestoreJournal(path string, key [32]byte) (*FileRestoreJournal, error) {
	defer wipeBytes(key[:])
	if key == [32]byte{} {
		return nil, errors.New("restore journal configuration is invalid")
	}
	parent, names, err := openPrivateStateParent(path)
	if err != nil {
		return nil, err
	}
	journalKey, err := keyderivation.DerivePurposeKey(key, keyderivation.PurposePurgeJournal)
	if err != nil {
		_ = unix.Close(parent.fd)
		return nil, errors.New("restore journal key derivation failed")
	}
	journal := &FileRestoreJournal{parent: parent, name: names[0], key: journalKey}
	return journal, nil
}

func (journal *FileRestoreJournal) Close() error {
	if journal == nil {
		return nil
	}
	journal.mu.Lock()
	defer journal.mu.Unlock()
	wipeBytes(journal.key[:])
	if !journal.parent.ready || journal.parent.fd < 0 {
		return nil
	}
	err := unix.Close(journal.parent.fd)
	journal.parent.fd = -1
	journal.parent.ready = false
	return err
}

type storedRestoreRecord struct {
	Record RestoreRecord `json:"record"`
	Tag    [32]byte      `json:"tag"`
}

func (journal *FileRestoreJournal) Load(ctx context.Context) (*RestoreRecord, error) {
	if journal != nil {
		journal.mu.Lock()
		defer journal.mu.Unlock()
	}
	if journal == nil || ctx == nil || ctx.Err() != nil || !journal.parent.ready || journal.parent.fd < 0 {
		return nil, errors.New("restore journal unavailable")
	}
	data, err := readPrivateState(journal.parent, journal.name)
	if errors.Is(err, unix.ENOENT) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer wipeBytes(data)
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var stored storedRestoreRecord
	if err := decoder.Decode(&stored); err != nil || decoder.Decode(&struct{}{}) != io.EOF || !validRestoreRecord(stored.Record) {
		return nil, errors.New("restore journal integrity failure")
	}
	expected := journal.tag(stored.Record)
	if !hmac.Equal(stored.Tag[:], expected[:]) {
		return nil, errors.New("restore journal integrity failure")
	}
	return &stored.Record, nil
}
func (journal *FileRestoreJournal) Save(ctx context.Context, record RestoreRecord) error {
	if journal != nil {
		journal.mu.Lock()
		defer journal.mu.Unlock()
	}
	if journal == nil || ctx == nil || ctx.Err() != nil || !journal.parent.ready || journal.parent.fd < 0 || !validRestoreRecord(record) {
		return errors.New("restore journal record is invalid")
	}
	data, err := json.Marshal(storedRestoreRecord{Record: record, Tag: journal.tag(record)})
	if err != nil {
		return err
	}
	defer wipeBytes(data)
	return writePrivateState(journal.parent, journal.name, data)
}
func (journal *FileRestoreJournal) Clear(ctx context.Context) error {
	if journal != nil {
		journal.mu.Lock()
		defer journal.mu.Unlock()
	}
	if journal == nil || ctx == nil || ctx.Err() != nil || !journal.parent.ready || journal.parent.fd < 0 {
		return errors.New("restore journal unavailable")
	}
	return clearPrivateState(journal.parent, journal.name)
}
func (journal *FileRestoreJournal) tag(record RestoreRecord) [32]byte {
	return restoreJournalTag(record, journal.key)
}

func restoreJournalTag(record RestoreRecord, key [32]byte) [32]byte {
	payload, _ := json.Marshal(record)
	defer wipeBytes(payload)
	mac := hmac.New(sha256.New, key[:])
	_, _ = mac.Write([]byte("Plainpost.RestoreJournal.v1"))
	_, _ = mac.Write(payload)
	var result [32]byte
	copy(result[:], mac.Sum(nil))
	return result
}

type FileReferenceStore struct {
	parent                       privateStateParent
	databaseName, attachmentName string
	mu                           sync.Mutex
}

func NewFileReferenceStore(databasePath, attachmentPath string) (*FileReferenceStore, error) {
	parent, names, err := openPrivateStateParent(databasePath, attachmentPath)
	if err != nil {
		return nil, err
	}
	return &FileReferenceStore{parent: parent, databaseName: names[0], attachmentName: names[1]}, nil
}
func (store *FileReferenceStore) Close() error {
	if store != nil {
		store.mu.Lock()
		defer store.mu.Unlock()
	}
	if store == nil || !store.parent.ready || store.parent.fd < 0 {
		return nil
	}
	err := unix.Close(store.parent.fd)
	store.parent.fd = -1
	store.parent.ready = false
	return err
}
func (store *FileReferenceStore) Current(ctx context.Context) (ActiveReferences, error) {
	if store != nil {
		store.mu.Lock()
		defer store.mu.Unlock()
	}
	if store == nil || ctx == nil || ctx.Err() != nil || !store.parent.ready || store.parent.fd < 0 {
		return ActiveReferences{}, errors.New("restore references unavailable")
	}
	database, err := readPrivateReference(store.parent, store.databaseName)
	if err != nil {
		return ActiveReferences{}, err
	}
	attachments, err := readPrivateReference(store.parent, store.attachmentName)
	if err != nil {
		return ActiveReferences{}, err
	}
	return ActiveReferences{Database: database, Attachments: attachments}, nil
}
func (store *FileReferenceStore) SwitchDatabase(ctx context.Context, id string) error {
	if store != nil {
		store.mu.Lock()
		defer store.mu.Unlock()
	}
	if store == nil || ctx == nil || ctx.Err() != nil || !store.parent.ready || store.parent.fd < 0 || !validReference(id) {
		return errors.New("restore database reference is invalid")
	}
	return writePrivateState(store.parent, store.databaseName, []byte(id+"\n"))
}
func (store *FileReferenceStore) SwitchAttachments(ctx context.Context, id string) error {
	if store != nil {
		store.mu.Lock()
		defer store.mu.Unlock()
	}
	if store == nil || ctx == nil || ctx.Err() != nil || !store.parent.ready || store.parent.fd < 0 || !validReference(id) {
		return errors.New("restore attachment reference is invalid")
	}
	return writePrivateState(store.parent, store.attachmentName, []byte(id+"\n"))
}
func validReference(value string) bool {
	if value == "" || value == "." || value == ".." || len(value) > 255 {
		return false
	}
	for _, b := range []byte(value) {
		if !(b == '-' || b == '_' || b == '.' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')) {
			return false
		}
	}
	return true
}
func readPrivateReference(parent privateStateParent, name string) (string, error) {
	data, err := readPrivateState(parent, name)
	if err != nil {
		return "", err
	}
	defer wipeBytes(data)
	if len(data) < 2 || data[len(data)-1] != '\n' {
		return "", errors.New("restore reference malformed")
	}
	value := string(data[:len(data)-1])
	if !validReference(value) {
		return "", errors.New("restore reference invalid")
	}
	return value, nil
}
