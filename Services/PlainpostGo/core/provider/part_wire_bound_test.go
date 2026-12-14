package provider

import "testing"

// PRV-6: a part's IMAP literal is bounded by its transfer encoding and its BODYSTRUCTURE size, not by four times
// the decoded cap (200 MiB) whatever the part.
func TestPartWireMaximum(t *testing.T) {
	part := func(encoding string, declared uint64) synchronizedPart {
		return synchronizedPart{descriptor: PartDescriptor{DeclaredSize: declared}, transferEncoding: encoding}
	}
	base64Max := partWireMaximum(part("base64", 0))
	if base64Max < int64(maxPartBytes)*4/3 || base64Max > 70<<20 {
		t.Fatalf("base64 bound %d: want room for a 50 MiB part (about 68.4 MiB) and no more than 70 MiB", base64Max)
	}
	if got := partWireMaximum(part("BASE64 ", 0)); got != base64Max {
		t.Fatalf("encoding names aren't normalized: %d", got)
	}
	if got := partWireMaximum(part("7bit", 0)); got != maxPartBytes+64<<10 {
		t.Fatalf("7bit bound %d", got)
	}
	if got := partWireMaximum(part("", 0)); got != maxPartBytes+64<<10 {
		t.Fatalf("default (8bit) bound %d", got)
	}
	qp := partWireMaximum(part("quoted-printable", 0))
	if qp < 3*maxPartBytes || qp > 160<<20 {
		t.Fatalf("quoted-printable bound %d", qp)
	}
	if got := partWireMaximum(part("base64", 1000)); got != 2000+64<<10 {
		t.Fatalf("declared 1000 bytes: bound %d, want twice that plus 64 KiB", got)
	}
	if got := partWireMaximum(part("base64", 1<<40)); got != base64Max {
		t.Fatalf("an absurd declared size can't raise the bound: %d", got)
	}
	if got := partWireMaximum(part("binary", 30<<20)); got != maxPartBytes+64<<10 {
		t.Fatalf("declared size above the encoding bound: %d", got)
	}
}
