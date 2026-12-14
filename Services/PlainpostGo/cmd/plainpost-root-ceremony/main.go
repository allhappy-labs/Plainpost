// Command plainpost-root-ceremony runs the offline-root side of a Central key
// manifest without holding any root private key: it drafts a manifest and its
// online leaf rings, writes the exact transcript bytes a root signs, attaches
// an external ECDSA P-256/SHA-256 signature (DER or raw, from a Secure
// Enclave, a PIV token, an HSM or OpenSSL on an air-gapped machine), assembles
// the response Central and the Node mount, and verifies a response against a
// pinned root set with the production parsers.
// docs/plans/2026-11-22-backup-root-design.md; docs/security/offline-root-rotation.md.
package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/asn1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/account"
)

const usage = `usage: plainpost-root-ceremony <command> [flags]

  public-key  --in FILE                      print a P-256 public key (PEM or base64url raw-65) as base64url raw-65
  root-set    --root ID=FILE [--root ID=FILE] print a plainpost.offline-root-set.v1 descriptor
  draft       --root-key-id ID --version N --not-before T --expires-at T --leaf-suffix S --out-dir DIR
              write manifest-draft.json, manifest-transcript.bin and the three private leaf rings (0600)
  attach      --draft FILE --signature FILE --root-set FILE [--allow-pending-backup]
              print the signed manifest; the signature is DER, raw 64 bytes or base64url raw-64
  response    --current FILE [--overlap FILE]...
              print the central.bootstrap-key-manifest-response.v1 document
  verify      --root-set FILE --response FILE [--allow-pending-backup] [--now T] [--pagination-ring FILE]
              check a response the way Central and the Node do; prints PASS or FAIL
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(arguments []string, stdout, stderr io.Writer) int {
	if len(arguments) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	commands := map[string]func([]string, io.Writer) error{
		"public-key": publicKeyCommand,
		"root-set":   rootSetCommand,
		"draft":      draftCommand,
		"attach":     attachCommand,
		"response":   responseCommand,
		"verify":     verifyCommand,
	}
	command, found := commands[arguments[0]]
	if !found {
		fmt.Fprint(stderr, usage)
		return 2
	}
	if err := command(arguments[1:], stdout); err != nil {
		var usageErr usageError
		if errors.As(err, &usageErr) {
			fmt.Fprintf(stderr, "%s: %v\n%s", arguments[0], err, usage)
			return 2
		}
		fmt.Fprintf(stderr, "FAIL %s: %v\n", arguments[0], err)
		return 1
	}
	return 0
}

type usageError struct{ message string }

func (err usageError) Error() string { return err.message }

type repeated []string

func (values *repeated) String() string     { return strings.Join(*values, ",") }
func (values *repeated) Set(v string) error { *values = append(*values, v); return nil }

func parseFlags(name string, arguments []string, define func(*flag.FlagSet)) error {
	set := flag.NewFlagSet(name, flag.ContinueOnError)
	set.SetOutput(io.Discard)
	define(set)
	if err := set.Parse(arguments); err != nil || set.NArg() != 0 {
		return usageError{"invalid arguments"}
	}
	return nil
}

// readPublicKey reads a P-256 public key as PEM (SubjectPublicKeyInfo, what
// most hardware exports) or as the base64url raw-65 text Central mounts.
func readPublicKey(path string) ([]byte, error) {
	document, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if block, _ := pem.Decode(document); block != nil {
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("%s: not a public key", path)
		}
		key, ok := parsed.(*ecdsa.PublicKey)
		if !ok || key.Curve != elliptic.P256() {
			return nil, fmt.Errorf("%s: not a P-256 key", path)
		}
		return elliptic.Marshal(elliptic.P256(), key.X, key.Y), nil
	}
	key, err := account.ParseOfflineRootPublicKey(document)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return key, nil
}

func publicKeyCommand(arguments []string, stdout io.Writer) error {
	var in string
	if err := parseFlags("public-key", arguments, func(set *flag.FlagSet) { set.StringVar(&in, "in", "", "") }); err != nil || in == "" {
		return usageError{"--in is required"}
	}
	key, err := readPublicKey(in)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(key)
	fmt.Fprintln(stdout, base64.RawURLEncoding.EncodeToString(key))
	fmt.Fprintf(stdout, "SHA256 %s\n", hex.EncodeToString(digest[:]))
	return nil
}

func rootSetCommand(arguments []string, stdout io.Writer) error {
	var roots repeated
	if err := parseFlags("root-set", arguments, func(set *flag.FlagSet) { set.Var(&roots, "root", "") }); err != nil || len(roots) == 0 {
		return usageError{"--root ID=FILE is required"}
	}
	pinned := make([]account.PinnedRoot, 0, len(roots))
	for _, value := range roots {
		id, path, found := strings.Cut(value, "=")
		if !found {
			return usageError{"--root takes ID=FILE"}
		}
		key, err := readPublicKey(path)
		if err != nil {
			return err
		}
		pinned = append(pinned, account.PinnedRoot{KeyID: id, Suite: account.SuiteP256V1, PublicKey: key})
	}
	set, err := account.NewRootSet(pinned...)
	if err != nil {
		return err
	}
	document, err := account.EncodeRootSetDescriptor(set)
	if err != nil {
		return err
	}
	_, err = stdout.Write(document)
	return err
}

var leafPurposes = []struct {
	purpose account.KeyPurpose
	prefix  string
	ring    string
}{
	{account.PurposeBootstrapChallenge, "plainpost-bootstrap-challenge-", "account-bootstrap-keys.json"},
	{account.PurposeRecoveryAuth, "plainpost-recovery-authorization-", "account-recovery-keys.json"},
	{account.PurposeTrustPagination, "plainpost-trust-pagination-", "account-pagination-keys.json"},
}

func draftCommand(arguments []string, stdout io.Writer) error {
	var rootID, version, notBeforeText, expiresAtText, suffix, outDir string
	if err := parseFlags("draft", arguments, func(set *flag.FlagSet) {
		set.StringVar(&rootID, "root-key-id", "", "")
		set.StringVar(&version, "version", "", "")
		set.StringVar(&notBeforeText, "not-before", "", "")
		set.StringVar(&expiresAtText, "expires-at", "", "")
		set.StringVar(&suffix, "leaf-suffix", "", "")
		set.StringVar(&outDir, "out-dir", "", "")
	}); err != nil || rootID == "" || suffix == "" || outDir == "" {
		return usageError{"--root-key-id, --version, --not-before, --expires-at, --leaf-suffix and --out-dir are required"}
	}
	number, err := strconv.ParseUint(version, 10, 64)
	if err != nil || number == 0 {
		return usageError{"--version must be a positive integer"}
	}
	notBefore, err1 := time.Parse(time.RFC3339, notBeforeText)
	expiresAt, err2 := time.Parse(time.RFC3339, expiresAtText)
	if err1 != nil || err2 != nil || !notBefore.Before(expiresAt) {
		return usageError{"--not-before and --expires-at are RFC 3339 UTC, not-before first"}
	}
	notBefore, expiresAt = notBefore.UTC().Truncate(time.Second), expiresAt.UTC().Truncate(time.Second)
	outputs := []string{"manifest-draft.json", "manifest-transcript.bin"}
	for _, leaf := range leafPurposes {
		outputs = append(outputs, leaf.ring)
	}
	for _, name := range outputs {
		if _, err := os.Lstat(filepath.Join(outDir, name)); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s already exists: a draft never overwrites", name)
		}
	}
	manifest := account.SignedManifest{RootKeyID: rootID, Version: number, NotBefore: notBefore, ExpiresAt: expiresAt}
	rings := map[string][]byte{}
	for _, leaf := range leafPurposes {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return err
		}
		id := leaf.prefix + suffix
		manifest.Keys = append(manifest.Keys, account.ManifestKey{ID: id, Purpose: leaf.purpose, PublicKey: elliptic.Marshal(elliptic.P256(), key.X, key.Y), NotBefore: notBefore, ExpiresAt: expiresAt, Status: account.KeyActive})
		scalar := key.D.FillBytes(make([]byte, 32))
		rings[leaf.ring], err = json.Marshal(map[string]string{id: base64.RawURLEncoding.EncodeToString(scalar)})
		if err != nil {
			return err
		}
	}
	sort.Slice(manifest.Keys, func(left, right int) bool { return manifest.Keys[left].ID < manifest.Keys[right].ID })
	draft, err := account.EncodeManifestDocument(manifest)
	if err != nil {
		return err
	}
	if _, err := account.ParseManifestDocument(draft, true); err != nil {
		return err
	}
	transcript := account.ManifestTranscript(manifest)
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return err
	}
	for name, contents := range rings {
		if err := writeExclusive(filepath.Join(outDir, name), contents, 0o600); err != nil {
			return err
		}
	}
	if err := writeExclusive(filepath.Join(outDir, "manifest-draft.json"), append(draft, '\n'), 0o644); err != nil {
		return err
	}
	if err := writeExclusive(filepath.Join(outDir, "manifest-transcript.bin"), transcript, 0o644); err != nil {
		return err
	}
	digest := sha256.Sum256(transcript)
	fmt.Fprintf(stdout, "DRAFT %s version %d root %s\n", filepath.Join(outDir, "manifest-draft.json"), number, rootID)
	fmt.Fprintf(stdout, "TRANSCRIPT_SHA256 %s\n", hex.EncodeToString(digest[:]))
	return nil
}

func writeExclusive(path string, contents []byte, mode os.FileMode) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := file.Write(contents); err != nil {
		file.Close()
		return err
	}
	if err := file.Sync(); err != nil {
		file.Close()
		return err
	}
	return file.Close()
}

func readRootSet(path string, allowPending bool) (account.RootSet, error) {
	document, err := os.ReadFile(path)
	if err != nil {
		return account.RootSet{}, err
	}
	descriptor, err := account.ParseRootSetDescriptor(document, allowPending)
	if err != nil {
		return account.RootSet{}, err
	}
	return descriptor.Set, nil
}

var (
	p256Order     = elliptic.P256().Params().N
	p256HalfOrder = new(big.Int).Rsh(elliptic.P256().Params().N, 1)
)

// normalizeSignature turns an external signature into the protocol's raw
// low-S r || s: ASN.1 DER (what hardware and OpenSSL emit), 64 raw bytes, or
// base64url text of the raw form.
func normalizeSignature(document []byte) ([]byte, error) {
	var r, s *big.Int
	var parsed struct{ R, S *big.Int }
	if rest, err := asn1.Unmarshal(document, &parsed); err == nil && len(rest) == 0 {
		r, s = parsed.R, parsed.S
	} else {
		raw := document
		if len(raw) != 64 {
			decoded, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(string(document)))
			if err != nil || len(decoded) != 64 {
				return nil, errors.New("signature is neither DER, raw 64 bytes nor base64url")
			}
			raw = decoded
		}
		r, s = new(big.Int).SetBytes(raw[:32]), new(big.Int).SetBytes(raw[32:])
	}
	if r.Sign() <= 0 || s.Sign() <= 0 || r.Cmp(p256Order) >= 0 || s.Cmp(p256Order) >= 0 {
		return nil, errors.New("signature is out of range")
	}
	if s.Cmp(p256HalfOrder) > 0 {
		s = new(big.Int).Sub(p256Order, s)
	}
	result := make([]byte, 64)
	r.FillBytes(result[:32])
	s.FillBytes(result[32:])
	return result, nil
}

func attachCommand(arguments []string, stdout io.Writer) error {
	var draftPath, signaturePath, rootSetPath string
	var allowPending bool
	if err := parseFlags("attach", arguments, func(set *flag.FlagSet) {
		set.StringVar(&draftPath, "draft", "", "")
		set.StringVar(&signaturePath, "signature", "", "")
		set.StringVar(&rootSetPath, "root-set", "", "")
		set.BoolVar(&allowPending, "allow-pending-backup", false, "")
	}); err != nil || draftPath == "" || signaturePath == "" || rootSetPath == "" {
		return usageError{"--draft, --signature and --root-set are required"}
	}
	roots, err := readRootSet(rootSetPath, allowPending)
	if err != nil {
		return err
	}
	draftDocument, err := os.ReadFile(draftPath)
	if err != nil {
		return err
	}
	manifest, err := account.ParseManifestDocument(bytes.TrimSpace(draftDocument), true)
	if err != nil {
		return err
	}
	signatureDocument, err := os.ReadFile(signaturePath)
	if err != nil {
		return err
	}
	signature, err := normalizeSignature(signatureDocument)
	if err != nil {
		return err
	}
	manifest.RootSignature = signature
	root, pinned := roots.Root(manifest.RootKeyID)
	if !pinned {
		return fmt.Errorf("the draft names %s, which the root set doesn't pin", manifest.RootKeyID)
	}
	if !account.VerifyP256Signature(root.PublicKey, account.ManifestTranscript(manifest), signature) {
		return fmt.Errorf("the signature doesn't verify under %s", manifest.RootKeyID)
	}
	if _, err := account.NewManifestService(account.ManifestConfig{Roots: roots, Manifests: []account.SignedManifest{manifest}}); err != nil {
		return err
	}
	signed, err := account.EncodeManifestDocument(manifest)
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(signed, '\n'))
	return err
}

func readSignedManifest(path string) (account.SignedManifest, error) {
	document, err := os.ReadFile(path)
	if err != nil {
		return account.SignedManifest{}, err
	}
	return account.ParseManifestDocument(bytes.TrimSpace(document), false)
}

func responseCommand(arguments []string, stdout io.Writer) error {
	var currentPath string
	var overlapPaths repeated
	if err := parseFlags("response", arguments, func(set *flag.FlagSet) {
		set.StringVar(&currentPath, "current", "", "")
		set.Var(&overlapPaths, "overlap", "")
	}); err != nil || currentPath == "" {
		return usageError{"--current is required"}
	}
	current, err := readSignedManifest(currentPath)
	if err != nil {
		return err
	}
	overlap := make([]account.SignedManifest, len(overlapPaths))
	for index, path := range overlapPaths {
		if overlap[index], err = readSignedManifest(path); err != nil {
			return err
		}
	}
	document, err := account.EncodeManifestResponse(current, overlap)
	if err != nil {
		return err
	}
	_, err = stdout.Write(append(document, '\n'))
	return err
}

func verifyCommand(arguments []string, stdout io.Writer) error {
	var rootSetPath, responsePath, nowText, ringPath string
	var allowPending bool
	if err := parseFlags("verify", arguments, func(set *flag.FlagSet) {
		set.StringVar(&rootSetPath, "root-set", "", "")
		set.StringVar(&responsePath, "response", "", "")
		set.StringVar(&nowText, "now", "", "")
		set.StringVar(&ringPath, "pagination-ring", "", "")
		set.BoolVar(&allowPending, "allow-pending-backup", false, "")
	}); err != nil || rootSetPath == "" || responsePath == "" {
		return usageError{"--root-set and --response are required"}
	}
	now := time.Now().UTC()
	if nowText != "" {
		parsed, err := time.Parse(time.RFC3339, nowText)
		if err != nil {
			return usageError{"--now is RFC 3339"}
		}
		now = parsed.UTC()
	}
	roots, err := readRootSet(rootSetPath, allowPending)
	if err != nil {
		return err
	}
	document, err := os.ReadFile(responsePath)
	if err != nil {
		return err
	}
	manifests, err := account.ParseManifestResponse(bytes.TrimSpace(document))
	if err != nil {
		return err
	}
	clock := func() time.Time { return now }
	service, err := account.NewManifestService(account.ManifestConfig{Roots: roots, Manifests: manifests, Clock: clock})
	if err != nil {
		return err
	}
	current, overlap, err := service.Distribution(now)
	if err != nil {
		return err
	}
	if ringPath != "" {
		ring, err := os.ReadFile(ringPath)
		if err != nil {
			return err
		}
		keys, err := account.ParseOnlinePrivateKeys(ring, roots)
		if err != nil {
			return err
		}
		bound, err := account.BindPurposePrivateKeys(manifests, keys, account.PurposeTrustPagination)
		if err != nil {
			return err
		}
		signer, err := account.NewManifestService(account.ManifestConfig{Roots: roots, Manifests: bound, Clock: clock})
		if err != nil {
			return err
		}
		key, err := signer.PaginationSigner(now)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "PAGINATION_SIGNER %s\n", key.ID)
	}
	fmt.Fprintf(stdout, "PASS current version %d signed by %s, %d overlap\n", current.Version, current.RootKeyID, len(overlap))
	return nil
}
