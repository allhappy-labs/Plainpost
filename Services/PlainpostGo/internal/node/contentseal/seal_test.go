package contentseal

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/allhappy-labs/plainpost/services/internal/node/secrets"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenant"
	"github.com/allhappy-labs/plainpost/services/internal/node/tenantkeys"
)

func writeKey(t *testing.T, dir, name string, key []byte) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, key, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func randomKey(t *testing.T) []byte {
	t.Helper()
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		t.Fatal(err)
	}
	return key
}

func fileProvider(t *testing.T, source secrets.FileMasterKeySource) tenantkeys.Provider {
	t.Helper()
	p, err := tenantkeys.NewFileProvider(source)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// newProvider is a file provider with one random version-1 key.
func newProvider(t *testing.T) tenantkeys.Provider {
	t.Helper()
	path := writeKey(t, t.TempDir(), "master.key", randomKey(t))
	return fileProvider(t, secrets.FileMasterKeySource{CurrentPath: path, CurrentVersion: 1})
}

func fixedTenant(id tenant.ID) func(context.Context) (tenant.ID, error) {
	return func(context.Context) (tenant.ID, error) { return id, nil }
}

func mustSeal(t *testing.T, s *Sealer, f Field, row RowKey, pt []byte) []byte {
	t.Helper()
	sealed, err := s.Seal(context.Background(), f, row, pt)
	if err != nil {
		t.Fatal(err)
	}
	return sealed
}

func TestFieldNames(t *testing.T) {
	for _, tc := range []struct {
		f             Field
		table, column string
	}{
		{BodyText, "node_message_bodies", "body"},
		{BodyHTML, "node_message_bodies", "html_body"},
		{DraftBody, "node_drafts", "body"},
		{DraftMarkdown, "node_drafts", "markdown_body"},
		{DraftRFC5322, "node_drafts", "rfc5322"},
		{OperationCanonical, "node_operations", "canonical_bytes"},
		{UserRecordPayload, "node_user_records", "payload"},
		{TenantRecordPayload, "node_tenant_records", "payload"},
		{ConversationObjectPayload, "node_conversation_objects", "payload"},
		{NotificationPreview, "node_notification_events", "preview"},
		{DraftUploadChunk, "node_draft_upload_chunks", "content"},
	} {
		if tc.f.Table() != tc.table || tc.f.Column() != tc.column {
			t.Errorf("field = %s.%s, want %s.%s", tc.f.Table(), tc.f.Column(), tc.table, tc.column)
		}
	}
	if SegmentBytes != 524288 { // postgres.DraftUploadChunkBytes; postgres imports this package
		t.Fatalf("SegmentBytes = %d, want 524288", SegmentBytes)
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	for _, size := range []int{1, 1 << 20} {
		pt := make([]byte, size)
		rand.Read(pt)
		row := Row("acct", "m1")
		sealed := mustSeal(t, s, BodyText, row, pt)
		if len(sealed) != len(pt)+Overhead {
			t.Fatalf("len(sealed) = %d, want %d", len(sealed), len(pt)+Overhead)
		}
		if got := hex.EncodeToString(sealed[:14]); got != "02"+"0000000000000001"+"00"+"00000000" {
			t.Fatalf("header = %s, want format 0x02, version 1, tenant scope", got)
		}
		v, err := Version(sealed)
		if err != nil || v != 1 {
			t.Fatalf("Version = %d, %v; want 1", v, err)
		}
		current, err := s.CurrentVersion(ctx)
		if err != nil || current != 1 {
			t.Fatalf("CurrentVersion = %d, %v; want 1", current, err)
		}
		got, err := s.Open(ctx, BodyText, row, sealed)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, pt) {
			t.Fatalf("size %d: opened value differs", size)
		}
	}
}

func TestSealEmptyIsNil(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	for _, pt := range [][]byte{nil, {}} {
		sealed, err := s.Seal(context.Background(), BodyText, Row("a", "b"), pt)
		if sealed != nil || err != nil {
			t.Fatalf("Seal(%v) = %v, %v; want nil, nil", pt, sealed, err)
		}
		sealed, err = s.SealSegmented(context.Background(), DraftRFC5322, Row("a", "b"), pt)
		if sealed != nil || err != nil {
			t.Fatalf("SealSegmented(%v) = %v, %v; want nil, nil", pt, sealed, err)
		}
	}
}

func TestSealIsRandomized(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	a := mustSeal(t, s, BodyText, Row("a", "b"), []byte("same input"))
	b := mustSeal(t, s, BodyText, Row("a", "b"), []byte("same input"))
	if bytes.Equal(a, b) {
		t.Fatal("two seals of the same input are identical")
	}
}

func TestOpenRejectsMovedCiphertext(t *testing.T) {
	keys := newProvider(t)
	a := New(keys, fixedTenant(tenant.NewID()))
	b := New(keys, fixedTenant(tenant.NewID())) // same key bytes, other tenant
	row := Row("acct", "m1")
	sealed := mustSeal(t, a, BodyText, row, []byte("the body of m1"))
	if got, err := a.Open(context.Background(), BodyText, row, sealed); err != nil || string(got) != "the body of m1" {
		t.Fatalf("baseline open = %q, %v", got, err)
	}
	mutate := func(fn func([]byte) []byte) []byte { return fn(bytes.Clone(sealed)) }
	for _, tc := range []struct {
		name   string
		s      *Sealer
		f      Field
		row    RowKey
		sealed []byte
	}{
		{"other tenant", b, BodyText, row, sealed},
		{"other column", a, BodyHTML, row, sealed},
		{"other table", a, DraftBody, row, sealed},
		{"other row", a, BodyText, Row("acct", "m2"), sealed},
		{"row framing moved", a, BodyText, Row("acctm", "1"), sealed},
		{"row extra empty part", a, BodyText, Row("acct", "m1", ""), sealed},
		{"flipped tag byte", a, BodyText, row, mutate(func(v []byte) []byte { v[len(v)-1] ^= 0x01; return v })},
		{"flipped nonce byte", a, BodyText, row, mutate(func(v []byte) []byte { v[20] ^= 0x80; return v })},
		{"flipped ciphertext byte", a, BodyText, row, mutate(func(v []byte) []byte { v[40] ^= 0x80; return v })},
		{"flipped version", a, BodyText, row, mutate(func(v []byte) []byte { v[8] = 2; return v })},
		{"truncated to the overhead", a, BodyText, row, sealed[:Overhead]},
		{"format byte 0x01 (no scope)", a, BodyText, row, mutate(func(v []byte) []byte { v[0] = 0x01; return v })},
		{"format byte 0x03", a, BodyText, row, mutate(func(v []byte) []byte { v[0] = 0x03; return v })},
		{"scope logical mailbox (reserved)", a, BodyText, row, mutate(func(v []byte) []byte { v[9] = 0x01; return v })},
		{"scope principal (reserved)", a, BodyText, row, mutate(func(v []byte) []byte { v[9] = 0x02; return v })},
		{"unknown scope kind", a, BodyText, row, mutate(func(v []byte) []byte { v[9] = 0x7f; return v })},
		{"tenant scope with an ID length", a, BodyText, row, mutate(func(v []byte) []byte { v[13] = 0x01; return v })},
		{"empty", a, BodyText, row, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.s.Open(context.Background(), tc.f, tc.row, tc.sealed)
			if !errors.Is(err, ErrCorrupt) || got != nil {
				t.Fatalf("Open = %q, %v; want nil, ErrCorrupt", got, err)
			}
		})
	}
}

func TestOpenUsesPreviousVersion(t *testing.T) {
	dir := t.TempDir()
	v1 := writeKey(t, dir, "v1.key", randomKey(t))
	v2 := writeKey(t, dir, "v2.key", randomKey(t))
	v3 := writeKey(t, dir, "v3.key", randomKey(t))
	id := tenant.NewID()
	row := Row("acct", "m1")
	old := New(fileProvider(t, secrets.FileMasterKeySource{CurrentPath: v1, CurrentVersion: 1}), fixedTenant(id))
	now := New(fileProvider(t, secrets.FileMasterKeySource{CurrentPath: v2, CurrentVersion: 2, PreviousPath: v1, PreviousVersion: 1}), fixedTenant(id))
	future := New(fileProvider(t, secrets.FileMasterKeySource{CurrentPath: v3, CurrentVersion: 3, PreviousPath: v2, PreviousVersion: 2}), fixedTenant(id))

	sealedV1 := mustSeal(t, old, BodyText, row, []byte("sealed under v1"))
	got, err := now.Open(context.Background(), BodyText, row, sealedV1)
	if err != nil || string(got) != "sealed under v1" {
		t.Fatalf("open v1 value with current v2 = %q, %v", got, err)
	}
	sealedV2 := mustSeal(t, now, BodyText, row, []byte("sealed under v2"))
	if v, _ := Version(sealedV2); v != 2 {
		t.Fatalf("new seal version = %d, want 2", v)
	}
	if got, err := now.Open(context.Background(), BodyText, row, sealedV2); err != nil || string(got) != "sealed under v2" {
		t.Fatalf("open v2 value = %q, %v", got, err)
	}
	sealedV3 := mustSeal(t, future, BodyText, row, []byte("sealed under v3"))
	if got, err := now.Open(context.Background(), BodyText, row, sealedV3); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("open v3 value with current v2 = %q, %v; want ErrCorrupt", got, err)
	}
	if got, err := old.Open(context.Background(), BodyText, row, sealedV2); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("open v2 value with only v1 = %q, %v; want ErrCorrupt", got, err)
	}
}

// The golden values were computed by an independent pure-Python
// HKDF-SHA256 + XChaCha20-Poly1305 implementation (checked against the
// draft-irtf-cfrg-xchacha A.3.1 vector), not by this package.
func TestEnvelopeGoldenVector(t *testing.T) {
	key := make([]byte, 32)
	for i := range key {
		key[i] = byte(i)
	}
	path := writeKey(t, t.TempDir(), "master.key", key)
	id, err := tenant.ParseID("00112233-4455-6677-8899-aabbccddeeff")
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, 24)
	for i := range nonce {
		nonce[i] = byte(0x40 + i)
	}
	s := New(fileProvider(t, secrets.FileMasterKeySource{CurrentPath: path, CurrentVersion: 3}), fixedTenant(id))
	s.entropy = bytes.NewReader(nonce)

	const wantAAD = "00000014" + "506c61696e706f73742e436f6e74656e742e7631" + // lp("Plainpost.Content.v1")
		"00000010" + "00112233445566778899aabbccddeeff" + // lp(tenant UUID)
		"00000013" + "6e6f64655f6d6573736167655f626f64696573" + // lp("node_message_bodies")
		"00000004" + "626f6479" + // lp("body")
		"00000002" + // two row-key parts
		"00000004" + "61636374" + // lp("acct")
		"00000002" + "6d31" + // lp("m1")
		"02" + "0000000000000003" + // format, key version
		"00" + "00000000" // tenant scope kind, lp(empty scope ID)
	if got := hex.EncodeToString(additionalData(id, BodyText, Row("acct", "m1"), 3)); got != wantAAD {
		t.Fatalf("aad =\n%s\nwant\n%s", got, wantAAD)
	}
	const wantSealed = "02" + "0000000000000003" + "00" + "00000000" + "404142434445464748494a4b4c4d4e4f5051525354555657" +
		"74755144dcdb694af6f719e9fdf94186" + // ciphertext of "hello, plainpost"
		"1b6aff9d120e822527bd8a8ad30e6f2a" // tag
	sealed := mustSeal(t, s, BodyText, Row("acct", "m1"), []byte("hello, plainpost"))
	if got := hex.EncodeToString(sealed); got != wantSealed {
		t.Fatalf("sealed =\n%s\nwant\n%s", got, wantSealed)
	}
	got, err := s.Open(context.Background(), BodyText, Row("acct", "m1"), sealed)
	if err != nil || string(got) != "hello, plainpost" {
		t.Fatalf("Open = %q, %v", got, err)
	}
}

type failingProvider struct{ err error }

func (p failingProvider) Create(context.Context, tenant.ID) error { return p.err }
func (p failingProvider) DataKey(context.Context, tenant.ID) (tenantkeys.DataKey, error) {
	return tenantkeys.DataKey{}, p.err
}
func (p failingProvider) Destroy(context.Context, tenant.ID) error { return p.err }
func (p failingProvider) Forget(tenant.ID)                         {}

func TestSealPropagatesUnavailable(t *testing.T) {
	good := New(newProvider(t), fixedTenant(tenant.NewID()))
	sealed := mustSeal(t, good, BodyText, Row("a", "b"), []byte("x"))
	segSealed, err := good.SealSegmented(context.Background(), DraftRFC5322, Row("a", "b"), []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []error{tenantkeys.ErrUnavailable, tenantkeys.ErrDestroyed} {
		s := New(failingProvider{err: want}, fixedTenant(tenant.NewID()))
		ctx := context.Background()
		if _, err := s.Seal(ctx, BodyText, Row("a", "b"), []byte("x")); !errors.Is(err, want) {
			t.Errorf("Seal err = %v, want %v", err, want)
		}
		if _, err := s.SealSegmented(ctx, DraftRFC5322, Row("a", "b"), []byte("x")); !errors.Is(err, want) {
			t.Errorf("SealSegmented err = %v, want %v", err, want)
		}
		if _, err := s.Open(ctx, BodyText, Row("a", "b"), sealed); !errors.Is(err, want) {
			t.Errorf("Open err = %v, want %v", err, want)
		}
		if _, err := s.OpenSegments(ctx, DraftRFC5322, Row("a", "b"), segSealed, 0, 1, 1); !errors.Is(err, want) {
			t.Errorf("OpenSegments err = %v, want %v", err, want)
		}
		if _, err := s.CurrentVersion(ctx); !errors.Is(err, want) {
			t.Errorf("CurrentVersion err = %v, want %v", err, want)
		}
	}
	// A key evicted while the caller holds its DataKey surfaces ErrUnavailable.
	evicted := New(failingProvider{err: nil}, fixedTenant(tenant.NewID()))
	if _, err := evicted.Seal(context.Background(), BodyText, Row("a", "b"), []byte("x")); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Errorf("Seal with an empty DataKey err = %v, want ErrUnavailable", err)
	}
	// A tenant lookup failure passes through too.
	noTenant := New(newProvider(t), func(context.Context) (tenant.ID, error) { return tenant.ID{}, tenantkeys.ErrUnavailable })
	if _, err := noTenant.Seal(context.Background(), BodyText, Row("a", "b"), []byte("x")); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Errorf("Seal with failing tenantOf err = %v, want ErrUnavailable", err)
	}
	zeroTenant := New(newProvider(t), fixedTenant(tenant.ID{}))
	if _, err := zeroTenant.Seal(context.Background(), BodyText, Row("a", "b"), []byte("x")); err == nil {
		t.Error("Seal under the zero tenant succeeded")
	}
}

func TestSegmentCountAndOffset(t *testing.T) {
	for _, tc := range []struct {
		n    int64
		want int
	}{{0, 0}, {1, 1}, {SegmentBytes, 1}, {SegmentBytes + 1, 2}, {35 << 20, 70}} {
		if got := SegmentCount(tc.n); got != tc.want {
			t.Errorf("SegmentCount(%d) = %d, want %d", tc.n, got, tc.want)
		}
	}
	if SegmentOffset(0) != 0 || SegmentOffset(3) != 3*(SegmentBytes+Overhead) {
		t.Fatalf("SegmentOffset(3) = %d", SegmentOffset(3))
	}
}

func TestSegmentedRoundTrip(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	row := Row("acct", "draft-1")
	for _, size := range []int{1, SegmentBytes, SegmentBytes + 1, 35 << 20} {
		pt := make([]byte, size)
		rand.Read(pt)
		sealed, err := s.SealSegmented(ctx, DraftRFC5322, row, pt)
		if err != nil {
			t.Fatal(err)
		}
		n := SegmentCount(int64(size))
		if len(sealed) != size+Overhead*n {
			t.Fatalf("size %d: len(sealed) = %d, want %d", size, len(sealed), size+Overhead*n)
		}
		if v, err := Version(sealed); err != nil || v != 1 {
			t.Fatalf("Version = %d, %v", v, err)
		}
		got, err := s.OpenSegments(ctx, DraftRFC5322, row, sealed, 0, n, n)
		if err != nil || !bytes.Equal(got, pt) {
			t.Fatalf("size %d: whole open differs (err %v)", size, err)
		}
		if n >= 3 {
			got, err := s.OpenSegments(ctx, DraftRFC5322, row, sealed[SegmentOffset(1):SegmentOffset(3)], 1, 2, n)
			if err != nil || !bytes.Equal(got, pt[SegmentBytes:3*SegmentBytes]) {
				t.Fatalf("size %d: segments 1..2 differ (err %v)", size, err)
			}
			last, err := s.OpenSegments(ctx, DraftRFC5322, row, sealed[SegmentOffset(n-1):], n-1, 1, n)
			if err != nil || !bytes.Equal(last, pt[(n-1)*SegmentBytes:]) {
				t.Fatalf("size %d: last segment differs (err %v)", size, err)
			}
		}
		if n == 2 {
			last, err := s.OpenSegments(ctx, DraftRFC5322, row, sealed[SegmentOffset(1):], 1, 1, 2)
			if err != nil || !bytes.Equal(last, pt[SegmentBytes:]) {
				t.Fatalf("size %d: short last segment differs (err %v)", size, err)
			}
		}
	}
}

func TestSegmentedRejectsSplicing(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	row := Row("acct", "draft-1")
	pt := make([]byte, 3*SegmentBytes+100) // 4 segments
	rand.Read(pt)
	sealed, err := s.SealSegmented(ctx, DraftRFC5322, row, pt)
	if err != nil {
		t.Fatal(err)
	}
	n := SegmentCount(int64(len(pt)))
	seg := func(v []byte, i int) []byte {
		end := SegmentOffset(i + 1)
		if end > int64(len(v)) {
			end = int64(len(v))
		}
		return v[SegmentOffset(i):end]
	}
	other, err := s.SealSegmented(ctx, DraftRFC5322, Row("acct", "draft-2"), pt)
	if err != nil {
		t.Fatal(err)
	}
	two, err := s.SealSegmented(ctx, DraftRFC5322, row, pt[:2*SegmentBytes])
	if err != nil {
		t.Fatal(err)
	}
	plainEnvelope := func() []byte {
		id, key, err := s.dataKey(ctx)
		if err != nil {
			t.Fatal(err)
		}
		aead, err := contentAEAD(key)
		if err != nil {
			t.Fatal(err)
		}
		v, err := s.sealInto(nil, aead, additionalData(id, DraftRFC5322, row, key.Version()), key.Version(), pt[:10])
		if err != nil {
			t.Fatal(err)
		}
		return v
	}()
	swapped := append(append(append(bytes.Clone(seg(sealed, 1)), seg(sealed, 0)...), seg(sealed, 2)...), seg(sealed, 3)...)
	spliced := append(append(append(bytes.Clone(seg(sealed, 0)), seg(other, 1)...), seg(sealed, 2)...), seg(sealed, 3)...)
	for _, tc := range []struct {
		name                string
		sealed              []byte
		first, count, total int
	}{
		{"segments 0 and 1 swapped", swapped, 0, n, n},
		{"last segment dropped, opened as n-1", sealed[:SegmentOffset(n-1)], 0, n - 1, n - 1},
		{"last segment dropped, whole read of n", sealed[:SegmentOffset(n-1)], 0, n, n},
		{"range claims more segments than it has", sealed[SegmentOffset(1):SegmentOffset(3)], 1, 3, n},
		{"range claims fewer segments than it has", sealed[SegmentOffset(1):SegmentOffset(3)], 1, 1, n},
		{"segment 1 of another row's value", spliced, 0, n, n},
		{"segment 1 alone from another row", seg(other, 1), 1, 1, n},
		{"wrong first index", seg(sealed, 1), 2, 1, n},
		{"2-segment value opened as 3", two, 0, 2, 3},
		{"2-segment value's first segment opened as 3", seg(two, 0), 0, 1, 3},
		{"plain envelope bytes as a segment", plainEnvelope, 0, 1, 1},
		{"first beyond total", seg(sealed, 0), n, 1, n},
		{"range past total", seg(sealed, 0), n - 1, 2, n},
		{"negative first", seg(sealed, 0), -1, 1, n},
		{"zero count", seg(sealed, 0), 0, 0, n},
		{"zero total", seg(sealed, 0), 0, 1, 0},
		{"empty input", nil, 0, n, n},
		{"truncated last segment", sealed[:len(sealed)-1], 0, n, n},
		{"trailing byte", append(bytes.Clone(sealed), 0), 0, n, n},
		{"short non-final segment", seg(sealed, 0)[:100], 0, 1, n},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.OpenSegments(ctx, DraftRFC5322, row, tc.sealed, tc.first, tc.count, tc.total)
			if !errors.Is(err, ErrCorrupt) || got != nil {
				t.Fatalf("OpenSegments = %d bytes, %v; want nil, ErrCorrupt", len(got), err)
			}
		})
	}
}

func TestFieldModesAreExclusive(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	row := Row("acct", "draft-1")
	segmented, err := s.SealSegmented(ctx, DraftRFC5322, row, []byte("rfc5322 bytes"))
	if err != nil {
		t.Fatal(err)
	}
	single := mustSeal(t, s, DraftBody, row, []byte("draft body"))
	if v, err := s.Seal(ctx, DraftRFC5322, row, []byte("x")); err == nil || v != nil {
		t.Errorf("Seal(DraftRFC5322) = %v, %v; want a refusal", v, err)
	}
	if v, err := s.Open(ctx, DraftRFC5322, row, segmented); err == nil || v != nil {
		t.Errorf("Open(DraftRFC5322) = %v, %v; want a refusal", v, err)
	}
	for _, f := range []Field{BodyText, BodyHTML, DraftBody, DraftMarkdown, OperationCanonical, UserRecordPayload, TenantRecordPayload, ConversationObjectPayload, NotificationPreview, DraftUploadChunk} {
		if v, err := s.SealSegmented(ctx, f, row, []byte("x")); err == nil || v != nil {
			t.Errorf("SealSegmented(%s.%s) = %v, %v; want a refusal", f.Table(), f.Column(), v, err)
		}
		if v, err := s.OpenSegments(ctx, f, row, single, 0, 1, 1); err == nil || v != nil {
			t.Errorf("OpenSegments(%s.%s) = %v, %v; want a refusal", f.Table(), f.Column(), v, err)
		}
	}
}

func TestOpenSegmentsRequiresOneVersion(t *testing.T) {
	dir := t.TempDir()
	v1 := writeKey(t, dir, "v1.key", randomKey(t))
	v2 := writeKey(t, dir, "v2.key", randomKey(t))
	id := tenant.NewID()
	ctx := context.Background()
	row := Row("acct", "draft-1")
	old := New(fileProvider(t, secrets.FileMasterKeySource{CurrentPath: v1, CurrentVersion: 1}), fixedTenant(id))
	now := New(fileProvider(t, secrets.FileMasterKeySource{CurrentPath: v2, CurrentVersion: 2, PreviousPath: v1, PreviousVersion: 1}), fixedTenant(id))
	pt := make([]byte, SegmentBytes+100)
	rand.Read(pt)
	sealedV1, err := old.SealSegmented(ctx, DraftRFC5322, row, pt)
	if err != nil {
		t.Fatal(err)
	}
	sealedV2, err := now.SealSegmented(ctx, DraftRFC5322, row, pt)
	if err != nil {
		t.Fatal(err)
	}
	for name, v := range map[string][]byte{"v1": sealedV1, "v2": sealedV2} {
		if got, err := now.OpenSegments(ctx, DraftRFC5322, row, v, 0, 2, 2); err != nil || !bytes.Equal(got, pt) {
			t.Fatalf("%s value: err %v", name, err)
		}
	}
	mixed := append(bytes.Clone(sealedV1[:SegmentOffset(1)]), sealedV2[SegmentOffset(1):]...)
	if got, err := now.OpenSegments(ctx, DraftRFC5322, row, mixed, 0, 2, 2); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("mixed key versions = %d bytes, %v; want ErrCorrupt", len(got), err)
	}
	// Two revisions under one key version are independently valid; mixing
	// them is not detected (revisions are unbound, Decision 3) but each
	// segment is still authentic. Only the cross-version mix is refused.
}

func TestOpenRejectsEmptyEnvelope(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	row := Row("acct", "m1")
	id, key, err := s.dataKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := contentAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	empty, err := s.sealInto(nil, aead, additionalData(id, BodyText, row, key.Version()), key.Version(), nil)
	if err != nil || len(empty) != Overhead {
		t.Fatalf("authentic empty envelope: %d bytes, %v", len(empty), err)
	}
	if got, err := s.Open(ctx, BodyText, row, empty); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("Open(%d-byte envelope) = %v, %v; want ErrCorrupt", Overhead, got, err)
	}
	segAAD := additionalData(id, DraftRFC5322, segmentRow(row, 0, 1), key.Version())
	emptySeg, err := s.sealInto(nil, aead, segAAD, key.Version(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.OpenSegments(ctx, DraftRFC5322, row, emptySeg, 0, 1, 1); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("OpenSegments(%d-byte segment) = %v, %v; want ErrCorrupt", Overhead, got, err)
	}
}

func TestOpenRejectsVersionDowngrade(t *testing.T) {
	dir := t.TempDir()
	v1 := writeKey(t, dir, "v1.key", randomKey(t))
	v2 := writeKey(t, dir, "v2.key", randomKey(t))
	s := New(fileProvider(t, secrets.FileMasterKeySource{CurrentPath: v2, CurrentVersion: 2, PreviousPath: v1, PreviousVersion: 1}), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	row := Row("acct", "m1")
	sealed := mustSeal(t, s, BodyText, row, []byte("sealed under v2"))
	downgraded := bytes.Clone(sealed)
	downgraded[8] = 1 // header version 2 -> 1; the v1 previous key is present
	if v, _ := Version(downgraded); v != 1 {
		t.Fatalf("rewritten version = %d", v)
	}
	if got, err := s.Open(ctx, BodyText, row, downgraded); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("Open(downgraded) = %q, %v; want ErrCorrupt", got, err)
	}
	segmented, err := s.SealSegmented(ctx, DraftRFC5322, row, []byte("rfc5322"))
	if err != nil {
		t.Fatal(err)
	}
	segmented[8] = 1
	if got, err := s.OpenSegments(ctx, DraftRFC5322, row, segmented, 0, 1, 1); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("OpenSegments(downgraded) = %q, %v; want ErrCorrupt", got, err)
	}
}

func TestVersionRejectsMalformed(t *testing.T) {
	withScope := func(kind byte) []byte {
		v := append([]byte{0x02}, make([]byte, Overhead)...)
		v[9] = kind
		return v
	}
	for _, v := range [][]byte{nil, make([]byte, Overhead-1), append([]byte{0x01}, make([]byte, Overhead)...),
		withScope(0x01), withScope(0x02), withScope(0xff)} {
		if _, err := Version(v); !errors.Is(err, ErrCorrupt) {
			t.Errorf("Version(%x…) err = %v, want ErrCorrupt", v[:min(len(v), 10)], err)
		}
	}
	if v, err := Version(withScope(0x00)); err != nil || v != 0 {
		t.Fatalf("Version(tenant scope) = %d, %v", v, err)
	}
}

// The additional data binds the scope: a value sealed with a mailbox scope in
// its additional data does not open once its header is rewritten to the
// tenant scope, under the same key. Reserved kinds never reach the AEAD.
func TestAdditionalDataBindsTheScope(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	row := Row("acct", "m1")
	id, key, err := s.dataKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	aead, err := contentAEAD(key)
	if err != nil {
		t.Fatal(err)
	}
	tenantAAD := additionalData(id, BodyText, row, key.Version())
	mailboxID := bytes.Repeat([]byte{0xab}, 32)
	mailboxAAD := append(bytes.Clone(tenantAAD[:len(tenantAAD)-5]), byte(ScopeLogicalMailbox))
	mailboxAAD = lp(mailboxAAD, mailboxID)
	forged, err := s.sealInto(nil, aead, mailboxAAD, key.Version(), []byte("mailbox-scoped"))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := s.Open(ctx, BodyText, row, forged); !errors.Is(err, ErrCorrupt) || got != nil {
		t.Fatalf("Open(mailbox-scope AAD under a tenant header) = %q, %v; want ErrCorrupt", got, err)
	}
	honest := mustSeal(t, s, BodyText, row, []byte("tenant-scoped"))
	honest[9] = byte(ScopeLogicalMailbox)
	if got, err := s.Open(ctx, BodyText, row, honest); !errors.Is(err, errReservedScope) || got != nil {
		t.Fatalf("Open(mailbox scope header) = %q, %v; want the reserved-scope error", got, err)
	}
}

// A tampered stored length can name far more segments than the value holds;
// OpenSegments refuses it before allocating anything sized by the count.
func TestOpenSegmentsRefusesACountTheValueCannotHold(t *testing.T) {
	s := New(newProvider(t), fixedTenant(tenant.NewID()))
	ctx := context.Background()
	row := Row("acct", "draft")
	sealed, err := s.SealSegmented(ctx, DraftRFC5322, row, []byte("short draft"))
	if err != nil {
		t.Fatal(err)
	}
	for _, count := range []int{2, 1 << 40, math.MaxInt} {
		if got, err := s.OpenSegments(ctx, DraftRFC5322, row, sealed, 0, count, count); !errors.Is(err, ErrCorrupt) || got != nil {
			t.Fatalf("OpenSegments(count %d over a %d-byte value) = %v, %v; want ErrCorrupt", count, len(sealed), got, err)
		}
	}
	if allocs := testing.AllocsPerRun(10, func() { _, _ = s.OpenSegments(ctx, DraftRFC5322, row, sealed, 0, 1<<40, 1<<40) }); allocs != 0 {
		t.Fatalf("a refused count allocated %v times", allocs)
	}
}

// TestForgetDropsTheContentKey: the content key is cached beside the data
// key, so Forget wipes it, and the next use derives it again from the
// reloaded data key.
func TestForgetDropsTheContentKey(t *testing.T) {
	provider := newProvider(t)
	id := tenant.NewID()
	s := New(provider, fixedTenant(id))
	ctx := context.Background()
	row := Row("acct", "m1")
	sealed := mustSeal(t, s, BodyText, row, []byte("hello"))
	before, err := provider.DataKey(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	provider.Forget(id)
	if _, err := contentAEAD(before); !errors.Is(err, tenantkeys.ErrUnavailable) {
		t.Fatalf("content key of a forgotten data key: %v", err)
	}
	opened, err := s.Open(ctx, BodyText, row, sealed)
	if err != nil || string(opened) != "hello" {
		t.Fatalf("open after Forget = %q, %v", opened, err)
	}
}
