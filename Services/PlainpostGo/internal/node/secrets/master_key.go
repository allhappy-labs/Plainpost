package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"os"
	"syscall"
)

// KeySet is copied by the store and never retained by Config.
type KeySet struct {
	CurrentVersion  KeyVersion
	Current         [32]byte
	PreviousVersion KeyVersion
	Previous        [32]byte
	HasPrevious     bool
}
type MasterKeySource interface{ LoadMasterKeys() (KeySet, error) }
type FileMasterKeySource struct {
	CurrentPath     string
	CurrentVersion  KeyVersion
	PreviousPath    string
	PreviousVersion KeyVersion
}

func (s FileMasterKeySource) LoadMasterKeys() (KeySet, error) {
	var out KeySet
	if !s.CurrentVersion.valid() {
		return out, ErrKeyUnavailable
	}
	k, dev, ino, err := readMasterKey(s.CurrentPath)
	if err != nil {
		return out, ErrKeyUnavailable
	}
	defer wipe(wipeFileSourceCurrent, k[:])
	copy(out.Current[:], k[:])
	out.CurrentVersion = s.CurrentVersion
	if s.PreviousPath == "" && s.PreviousVersion == 0 {
		return out, nil
	}
	if s.PreviousPath == "" || !s.PreviousVersion.valid() || s.PreviousVersion+1 != s.CurrentVersion {
		wipeFileSourceOutput(&out)
		return KeySet{}, ErrKeyUnavailable
	}
	p, pdev, pino, err := readMasterKey(s.PreviousPath)
	if err != nil {
		wipeFileSourceOutput(&out)
		return KeySet{}, ErrKeyUnavailable
	}
	defer wipe(wipeFileSourcePrevious, p[:])
	if dev == pdev && ino == pino || out.Current == [32]byte{} {
		wipeFileSourceOutput(&out)
		return KeySet{}, ErrKeyUnavailable
	}
	copy(out.Previous[:], p[:])
	if out.Previous == out.Current {
		wipeFileSourceOutput(&out)
		return KeySet{}, ErrKeyUnavailable
	}
	out.PreviousVersion = s.PreviousVersion
	out.HasPrevious = true
	return out, nil
}

func wipeFileSourceOutput(keys *KeySet) {
	wipe(wipeFileSourceOutputCurrent, keys.Current[:])
	wipe(wipeFileSourceOutputPrevious, keys.Previous[:])
}

func readMasterKey(path string) ([32]byte, uint64, uint64, error) {
	var key [32]byte
	defer wipe(wipeFileReadKey, key[:])
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode() != 0o600 {
		return key, 0, 0, ErrKeyUnavailable
	}
	before, ok := info.Sys().(*syscall.Stat_t)
	if !ok || before.Nlink != 1 || before.Uid != uint32(os.Geteuid()) {
		return key, 0, 0, ErrKeyUnavailable
	}
	f, err := os.Open(path)
	if err != nil {
		return key, 0, 0, ErrKeyUnavailable
	}
	defer f.Close()
	after, err := f.Stat()
	if err != nil || !os.SameFile(info, after) || !after.Mode().IsRegular() || after.Mode() != 0o600 || after.Size() != 32 {
		return key, 0, 0, ErrKeyUnavailable
	}
	value := make([]byte, 33)
	defer wipe(wipeFileReadBuffer, value)
	n, err := io.ReadFull(f, value[:32])
	if err != nil || n != 32 {
		return key, 0, 0, ErrKeyUnavailable
	}
	if m, _ := f.Read(value[32:]); m != 0 {
		return key, 0, 0, ErrKeyUnavailable
	}
	all := true
	for _, v := range value[:32] {
		if v != value[0] {
			all = false
		}
	}
	if all {
		return key, 0, 0, ErrKeyUnavailable
	}
	stat, ok := after.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || stat.Nlink != 1 {
		return key, 0, 0, ErrKeyUnavailable
	}
	copy(key[:], value[:32])
	return key, uint64(stat.Dev), uint64(stat.Ino), nil
}
func randomNonce() ([]byte, error) {
	b := make([]byte, 12)
	_, err := io.ReadFull(rand.Reader, b)
	return b, err
}

func sealKeyCheck(key *[32]byte, version KeyVersion) ([]byte, []byte, error) {
	derived, err := derive(key, "Plainpost.NodeSecret.KeyCheckKey.v1", version)
	if err != nil {
		return nil, nil, err
	}
	defer wipe(wipeKeyCheckSealDerived, derived[:])
	nonce, err := randomNonce()
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	block, err := aes.NewCipher(derived[:])
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, nil, ErrUnavailable
	}
	plain := sha256.Sum256([]byte("Plainpost.NodeSecret.KeyCheck.Plaintext.v1"))
	defer wipe(wipeKeyCheckPlaintext, plain[:])
	aad := lp(nil, []byte("Plainpost.NodeSecret.KeyCheck.v1"))
	aad = lp(aad, u16(1))
	aad = lp(aad, u64(uint64(version)))
	aad = lp(aad, []byte(algorithm))
	return nonce, gcm.Seal(nil, nonce, plain[:], aad), nil
}
func validKeyCheck(key *[32]byte, version KeyVersion, nonce, encrypted []byte) bool {
	if len(nonce) != 12 || len(encrypted) != 48 {
		return false
	}
	derived, err := derive(key, "Plainpost.NodeSecret.KeyCheckKey.v1", version)
	if err != nil {
		return false
	}
	defer wipe(wipeKeyCheckOpenDerived, derived[:])
	block, err := aes.NewCipher(derived[:])
	if err != nil {
		return false
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return false
	}
	aad := lp(nil, []byte("Plainpost.NodeSecret.KeyCheck.v1"))
	aad = lp(aad, u16(1))
	aad = lp(aad, u64(uint64(version)))
	aad = lp(aad, []byte(algorithm))
	plain, err := gcm.Open(nil, nonce, encrypted, aad)
	if err != nil {
		return false
	}
	want := sha256.Sum256([]byte("Plainpost.NodeSecret.KeyCheck.Plaintext.v1"))
	good := string(plain) == string(want[:])
	wipe(wipeKeyCheckPlaintext, plain)
	return good
}
