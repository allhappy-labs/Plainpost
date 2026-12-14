package main

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// drill is the rotation drill (docs/security/offline-root-rotation.md,
// "Drill") in process, with throwaway keys that sign DER the way external
// hardware does. Scripts/drill-root-rotation.sh runs the same steps with
// OpenSSL as the signer.
type drill struct {
	t   *testing.T
	dir string
}

func (d drill) path(name string) string { return filepath.Join(d.dir, name) }

func (d drill) run(arguments ...string) (string, int) {
	d.t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(arguments, &stdout, &stderr)
	return stdout.String() + stderr.String(), code
}

func (d drill) mustRun(arguments ...string) string {
	d.t.Helper()
	output, code := d.run(arguments...)
	if code != 0 {
		d.t.Fatalf("%v: exit %d\n%s", arguments, code, output)
	}
	return output
}

func (d drill) mustFail(arguments ...string) string {
	d.t.Helper()
	output, code := d.run(arguments...)
	if code == 0 {
		d.t.Fatalf("%v passed, want a failure\n%s", arguments, output)
	}
	return output
}

func (d drill) write(name string, contents []byte) string {
	d.t.Helper()
	if err := os.WriteFile(d.path(name), contents, 0o600); err != nil {
		d.t.Fatal(err)
	}
	return d.path(name)
}

// key makes a throwaway root and writes its public key as PEM, as hardware
// exports it.
func (d drill) key(name string) *ecdsa.PrivateKey {
	d.t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		d.t.Fatal(err)
	}
	der, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		d.t.Fatal(err)
	}
	d.write(name+".pub.pem", pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}))
	return key
}

// sign signs a draft's transcript with an "external" key, returning DER.
func (d drill) sign(key *ecdsa.PrivateKey, draftDir, name string) string {
	d.t.Helper()
	transcript, err := os.ReadFile(filepath.Join(draftDir, "manifest-transcript.bin"))
	if err != nil {
		d.t.Fatal(err)
	}
	digest := sha256.Sum256(transcript)
	der, err := ecdsa.SignASN1(rand.Reader, key, digest[:])
	if err != nil {
		d.t.Fatal(err)
	}
	return d.write(name, der)
}

func (d drill) draft(name, rootID, version, notBefore, expiresAt string) string {
	d.t.Helper()
	out := d.path(name)
	d.mustRun("draft", "--root-key-id", rootID, "--version", version, "--not-before", notBefore, "--expires-at", expiresAt, "--leaf-suffix", "drill-"+name, "--out-dir", out)
	return out
}

func (d drill) signed(name string, key *ecdsa.PrivateKey, draftDir, rootSet string) string {
	d.t.Helper()
	signature := d.sign(key, draftDir, name+".sig.der")
	return d.write(name+".json", []byte(d.mustRun("attach", "--draft", filepath.Join(draftDir, "manifest-draft.json"), "--signature", signature, "--root-set", rootSet)))
}

func TestRotationDrill(t *testing.T) {
	d := drill{t: t, dir: t.TempDir()}
	const now, later = "2026-12-01T12:00:00Z", "2027-10-01T12:00:00Z"
	primary, backup, successor := d.key("primary"), d.key("backup"), d.key("successor")

	// Step 0: apps, Central and the Node pin {primary, backup}.
	oldSet := d.write("set-old.json", []byte(d.mustRun("root-set", "--root", "drill-root-primary="+d.path("primary.pub.pem"), "--root", "drill-root-backup="+d.path("backup.pub.pem"))))

	// Step 1: the primary signs v1, as today.
	v1Draft := d.draft("v1", "drill-root-primary", "1", "2026-11-01T00:00:00Z", "2027-11-01T00:00:00Z")
	v1 := d.signed("v1", primary, v1Draft, oldSet)
	response1 := d.write("response-1.json", []byte(d.mustRun("response", "--current", v1)))
	output := d.mustRun("verify", "--root-set", oldSet, "--response", response1, "--now", now, "--pagination-ring", filepath.Join(v1Draft, "account-pagination-keys.json"))
	if !strings.Contains(output, "PASS current version 1 signed by drill-root-primary") || !strings.Contains(output, "PAGINATION_SIGNER plainpost-trust-pagination-drill-v1") {
		t.Fatalf("step 1: %s", output)
	}

	// Step 2: promote the backup. It signs v2 for the next window; Central
	// mounts v2 with v1 as overlap; the old pin accepts both roots.
	v2Draft := d.draft("v2", "drill-root-backup", "2", "2027-09-01T00:00:00Z", "2028-09-01T00:00:00Z")
	v2 := d.signed("v2", backup, v2Draft, oldSet)
	response2 := d.write("response-2.json", []byte(d.mustRun("response", "--current", v2, "--overlap", v1)))
	if output := d.mustRun("verify", "--root-set", oldSet, "--response", response2, "--now", later); !strings.Contains(output, "PASS current version 2 signed by drill-root-backup, 1 overlap") {
		t.Fatalf("step 2: %s", output)
	}

	// Step 3: retire the primary. New releases and config pin {backup,
	// successor}; they refuse the primary's overlap until it is unmounted.
	newSet := d.write("set-new.json", []byte(d.mustRun("root-set", "--root", "drill-root-backup="+d.path("backup.pub.pem"), "--root", "drill-root-successor="+d.path("successor.pub.pem"))))
	d.mustFail("verify", "--root-set", newSet, "--response", response2, "--now", later)
	response3 := d.write("response-3.json", []byte(d.mustRun("response", "--current", v2)))
	if output := d.mustRun("verify", "--root-set", newSet, "--response", response3, "--now", later, "--pagination-ring", filepath.Join(v2Draft, "account-pagination-keys.json")); !strings.Contains(output, "PASS current version 2 signed by drill-root-backup") {
		t.Fatalf("step 3: %s", output)
	}
	// The successor can sign under the new set.
	v3Draft := d.draft("v3", "drill-root-successor", "3", "2027-10-01T00:00:00Z", "2028-10-01T00:00:00Z")
	v3 := d.signed("v3", successor, v3Draft, newSet)
	if output := d.mustRun("verify", "--root-set", newSet, "--response", d.write("response-4.json", []byte(d.mustRun("response", "--current", v3, "--overlap", v2))), "--now", later); !strings.Contains(output, "PASS current version 3 signed by drill-root-successor") {
		t.Fatalf("step 3 successor: %s", output)
	}

	// Step 4: a compromised primary signs a rogue v9. The new set refuses it;
	// the old set would accept it, which is why the old pin is withdrawn.
	rogueDraft := d.draft("rogue", "drill-root-primary", "9", "2027-09-01T00:00:00Z", "2028-09-01T00:00:00Z")
	rogue := d.signed("rogue", primary, rogueDraft, oldSet)
	rogueResponse := d.write("response-rogue.json", []byte(d.mustRun("response", "--current", rogue)))
	d.mustFail("verify", "--root-set", newSet, "--response", rogueResponse, "--now", later)
	d.mustRun("verify", "--root-set", oldSet, "--response", rogueResponse, "--now", later)

	// Attach refuses a signature by the wrong root, and a draft naming a
	// root the set doesn't pin.
	d.mustFail("attach", "--draft", filepath.Join(v2Draft, "manifest-draft.json"), "--signature", d.sign(primary, v2Draft, "crossed.der"), "--root-set", oldSet)
	d.mustFail("attach", "--draft", filepath.Join(v3Draft, "manifest-draft.json"), "--signature", d.sign(successor, v3Draft, "unpinned.der"), "--root-set", oldSet)
	// A draft never overwrites.
	d.mustFail("draft", "--root-key-id", "drill-root-primary", "--version", "1", "--not-before", "2026-11-01T00:00:00Z", "--expires-at", "2027-11-01T00:00:00Z", "--leaf-suffix", "again", "--out-dir", v1Draft)
	// Private rings are owner-only.
	if info, err := os.Stat(filepath.Join(v1Draft, "account-pagination-keys.json")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("ring mode = %v, %v", info.Mode(), err)
	}
}

func TestRootSetPlaceholderNeedsTheExplicitFlag(t *testing.T) {
	d := drill{t: t, dir: t.TempDir()}
	primary := d.key("primary")
	key, _ := readPublicKey(d.path("primary.pub.pem"))
	digest := sha256.Sum256(key)
	set := d.write("set.json", []byte(`{"kind":"plainpost.offline-root-set.v1","version":1,"roots":[{"rootKeyID":"drill-root-primary","suite":"p256-v1","publicKey":"`+strings.TrimSpace(strings.SplitN(d.mustRun("public-key", "--in", d.path("primary.pub.pem")), "\n", 2)[0])+`","publicKeySHA256":"`+hex.EncodeToString(digest[:])+`"},{"pending":"backup"}]}`))
	draftDir := d.draft("v1", "drill-root-primary", "1", "2026-11-01T00:00:00Z", "2027-11-01T00:00:00Z")
	signature := d.sign(primary, draftDir, "v1.der")
	d.mustFail("attach", "--draft", filepath.Join(draftDir, "manifest-draft.json"), "--signature", signature, "--root-set", set)
	d.mustRun("attach", "--draft", filepath.Join(draftDir, "manifest-draft.json"), "--signature", signature, "--root-set", set, "--allow-pending-backup")
}

func TestNormalizeSignatureAcceptsDERRawAndText(t *testing.T) {
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	digest := sha256.Sum256([]byte("transcript"))
	der, _ := ecdsa.SignASN1(rand.Reader, key, digest[:])
	raw, err := normalizeSignature(der)
	if err != nil || len(raw) != 64 {
		t.Fatalf("DER: %v", err)
	}
	if again, err := normalizeSignature(raw); err != nil || !bytes.Equal(again, raw) {
		t.Fatalf("raw: %v", err)
	}
	high := append([]byte(nil), raw...)
	s := new(big.Int).SetBytes(high[32:])
	s.Sub(p256Order, s).FillBytes(high[32:])
	if low, err := normalizeSignature(high); err != nil || !bytes.Equal(low, raw) {
		t.Fatalf("high S not normalized: %v", err)
	}
	if _, err := normalizeSignature([]byte("not a signature")); err == nil {
		t.Fatal("garbage accepted")
	}
}
