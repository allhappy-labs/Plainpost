package notification

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type contentVector struct {
	Name, MailboxToken, ThreadToken, MessageToken, Sender, Subject, Preview, ReplayHex, PlaintextHex string
	Kind, Badge                                                                                      int
	IssuedAt, ExpiresAt                                                                              int64
	AccountAddress, FromAddress                                                                      string
	ListUnsubscribe, DecodeOnly                                                                      bool
}

func loadContentVectors(t *testing.T) []contentVector {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "Protocol", "node-notification-v1", "fixtures", "content-v3.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct{ Vectors []contentVector }
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	return file.Vectors
}

func TestContentVectorsMatchBothFormats(t *testing.T) {
	for _, v := range loadContentVectors(t) {
		var replay [32]byte
		decoded, _ := hex.DecodeString(v.ReplayHex)
		copy(replay[:], decoded)
		content := Content{Kind: Kind(v.Kind), MailboxToken: v.MailboxToken, ThreadToken: v.ThreadToken, MessageToken: v.MessageToken, Sender: v.Sender, Subject: v.Subject, Preview: v.Preview, Badge: uint16(v.Badge), Hints: ContentHints{AccountAddress: v.AccountAddress, FromAddress: v.FromAddress, ListUnsubscribe: v.ListUnsubscribe}}
		plaintext, err := hex.DecodeString(v.PlaintextHex)
		if err != nil {
			t.Fatal(err)
		}
		if !v.DecodeOnly {
			if strings.HasPrefix(v.PlaintextHex, "02a4") && len(plaintext) != MaxPlaintextBytes {
				t.Fatalf("%s: a written 0xA4 vector is %d bytes", v.Name, len(plaintext))
			}
			// A decode-only vector carries what this version doesn't write.
			marshalled, err := marshalContent(content, replay, time.Unix(v.IssuedAt, 0).UTC(), time.Unix(v.ExpiresAt, 0).UTC())
			if err != nil || hex.EncodeToString(marshalled) != v.PlaintextHex {
				t.Fatalf("%s: %x, %v", v.Name, marshalled, err)
			}
		}
		got, _, _, _, err := unmarshalContent(plaintext)
		if err != nil || got != content {
			t.Fatalf("%s round trip: %#v, %v", v.Name, got, err)
		}
	}
}

func TestContentV2BytesAreUnchanged(t *testing.T) {
	var replay [32]byte
	issued := time.Unix(1_787_227_320, 0).UTC()
	content := Content{MailboxToken: "m", ThreadToken: "t", MessageToken: "x", Sender: "s", Subject: "j", Badge: 1}
	plaintext, err := marshalContent(content, replay, issued, issued.Add(envelopeLifetime))
	if err != nil || plaintext[1] != 0xA2 {
		t.Fatalf("new mail must stay 0xA2: %x %v", plaintext[:2], err)
	}
}

func TestUnknownOrNewMailKindInsideA3IsMalformed(t *testing.T) {
	var replay [32]byte
	issued := time.Unix(1_787_227_320, 0).UTC()
	plaintext, _ := marshalContent(Content{Kind: KindFollowUpDue, MailboxToken: "m", ThreadToken: "t", MessageToken: "x", Sender: "s", Subject: "j"}, replay, issued, issued.Add(envelopeLifetime))
	for _, kind := range []byte{0, 9} {
		mutated := append([]byte(nil), plaintext...)
		mutated[2] = kind
		if _, _, _, _, err := unmarshalContent(mutated); err == nil {
			t.Fatalf("kind byte %d accepted", kind)
		}
	}
	if _, err := marshalContent(Content{Kind: Kind(9), MailboxToken: "m", ThreadToken: "t", MessageToken: "x", Sender: "s", Subject: "j"}, replay, issued, issued.Add(envelopeLifetime)); err == nil {
		t.Fatal("marshalled an unknown kind")
	}
}

func TestKindNamesRoundTrip(t *testing.T) {
	for kind := KindNewMail; kind <= KindServiceNotice; kind++ {
		parsed, ok := ParseKind(kind.String())
		if !ok || parsed != kind || kind.GenericText() == "" {
			t.Fatalf("%d: %q", kind, kind.String())
		}
	}
}

func TestKindByteValues(t *testing.T) {
	for kind, want := range map[Kind]uint8{KindNewMail: 0, KindFollowUpDue: 1, KindSnoozeReturned: 2, KindScheduledSendSent: 3, KindScheduledSendFailed: 4, KindScheduledSendLate: 5, KindServiceNotice: 6} {
		if uint8(kind) != want {
			t.Fatalf("%s = %d, want %d", kind, kind, want)
		}
	}
	if KindServiceNotice.String() != "service_notice" {
		t.Fatalf("name = %q", KindServiceNotice)
	}
	found := false
	for _, vector := range loadContentVectors(t) {
		found = found || vector.Kind == int(KindServiceNotice)
	}
	if !found {
		t.Fatal("no content vector for the service notice")
	}
}

func hintedContent() Content {
	return Content{MailboxToken: "m", ThreadToken: "t", MessageToken: "x", Sender: "s", Subject: "j", Badge: 1, Hints: ContentHints{AccountAddress: "me@example.test", FromAddress: "news@example.test", ListUnsubscribe: true}}
}

func TestHintsSelectFormatA4AndAbsentHintsKeepA2Bytes(t *testing.T) {
	var replay [32]byte
	issued := time.Unix(1_787_227_320, 0).UTC()
	hinted, err := marshalContent(hintedContent(), replay, issued, issued.Add(envelopeLifetime))
	if err != nil || hinted[1] != 0xA4 {
		t.Fatalf("hints must encode as 0xA4: %x %v", hinted[:2], err)
	}
	got, _, _, _, err := unmarshalContent(hinted)
	if err != nil || got != hintedContent() {
		t.Fatalf("round trip: %#v %v", got, err)
	}
	plain := hintedContent()
	plain.Hints = ContentHints{}
	bare, err := marshalContent(plain, replay, issued, issued.Add(envelopeLifetime))
	if err != nil || bare[1] != 0xA2 {
		t.Fatalf("no hints must stay 0xA2: %x %v", bare[:2], err)
	}
}

func TestHintsAreRefusedOnTypedKinds(t *testing.T) {
	content := hintedContent()
	content.Kind = KindFollowUpDue
	if err := ValidateContent(content); err == nil {
		t.Fatal("a typed event carried classifier hints")
	}
}

func TestHintAddressBounds(t *testing.T) {
	long := strings.Repeat("a", 250) + "@b.c"
	for _, testCase := range []struct {
		name  string
		value string
		valid bool
	}{
		{"exact bound", long[:254], true},
		{"over bound", long[:254] + "x", false},
		{"nul", "a\x00@b", false},
		{"newline", "a\n@b", false},
		{"format control", "a‮@b", false},
		{"invalid utf8", "a\xff@b", false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			content := hintedContent()
			content.Hints.FromAddress = testCase.value
			if got := ValidateContent(content) == nil; got != testCase.valid {
				t.Fatalf("ValidateContent()=%t, want %t", got, testCase.valid)
			}
		})
	}
}

func TestNewContentHintsNormalizesAndDropsWhatCannotTravel(t *testing.T) {
	got := NewContentHints(" Me@Example.TEST ", "News@List.Example.test", true)
	if got != (ContentHints{AccountAddress: "me@example.test", FromAddress: "news@list.example.test", ListUnsubscribe: true}) {
		t.Fatalf("normalized: %#v", got)
	}
	got = NewContentHints(strings.Repeat("a", 255), "a\x00@b", false)
	if got != (ContentHints{}) {
		t.Fatalf("unusable addresses must be left out, not refuse the alert: %#v", got)
	}
}

func TestHintBlockFraming(t *testing.T) {
	var replay [32]byte
	issued := time.Unix(1_787_227_320, 0).UTC()
	bare := hintedContent()
	bare.Hints = ContentHints{}
	base, err := marshalContent(bare, replay, issued, issued.Add(envelopeLifetime))
	if err != nil {
		t.Fatal(err)
	}
	build := func(declared int, block ...byte) []byte {
		value := append([]byte(nil), base...)
		value[1] = 0xA4
		value = append(value, byte(declared>>8), byte(declared))
		return append(value, block...)
	}
	account := append([]byte{1, 3}, "a@b"...)
	for _, testCase := range []struct {
		name  string
		value []byte
		valid bool
		want  ContentHints
	}{
		{"missing block length", append(append([]byte(nil), base[:1]...), append([]byte{0xA4}, base[2:]...)...), false, ContentHints{}},
		{"empty block", build(0), true, ContentHints{}},
		{"unknown tag skipped", build(5, 0x7f, 3, 9, 9, 9), true, ContentHints{}},
		{"unknown tag with known", build(10, append([]byte{0x7f, 3, 9, 9, 9}, account...)...), true, ContentHints{AccountAddress: "a@b"}},
		{"unknown flag bit ignored", build(3, 3, 1, 0x81), true, ContentHints{ListUnsubscribe: true}},
		{"declared past end", build(6, account...), false, ContentHints{}},
		{"declared short of end", build(4, account...), false, ContentHints{}},
		{"entry past block", build(2, 1, 9), false, ContentHints{}},
		{"lone tag", build(1, 1), false, ContentHints{}},
		{"duplicate known tag", build(10, append(append([]byte(nil), account...), account...)...), false, ContentHints{}},
		{"empty address", build(2, 1, 0), false, ContentHints{}},
		{"empty flags", build(2, 3, 0), false, ContentHints{}},
		{"address with NUL", build(5, 2, 3, 'a', 0, 'b'), false, ContentHints{}},
		{"address invalid utf8", build(5, 2, 3, 'a', 0xff, 'b'), false, ContentHints{}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			got, _, _, _, err := unmarshalContent(testCase.value)
			if (err == nil) != testCase.valid {
				t.Fatalf("err=%v, want valid=%t", err, testCase.valid)
			}
			if testCase.valid && got.Hints != testCase.want {
				t.Fatalf("hints=%#v want %#v", got.Hints, testCase.want)
			}
		})
	}
	tooLong := build(0)
	tooLong = tooLong[:len(tooLong)-2]
	tooLong = append(tooLong, 0x03, 0xE9)
	tooLong = append(tooLong, bytes.Repeat([]byte{0}, 1001)...)
	if _, _, _, _, err := unmarshalContent(tooLong); err == nil {
		t.Fatal("a plaintext past the bound was accepted")
	}
}

func TestHintedPlaintextIsAlwaysTheFixedSize(t *testing.T) {
	var replay [32]byte
	issued := time.Unix(1_787_227_320, 0).UTC()
	// Every free size from none to plenty, past a padding entry's 255 bytes.
	for previewBytes := 0; previewBytes <= 240; previewBytes++ {
		for _, fromBytes := range []int{1, 60, 254} {
			content := hintedContent()
			content.Sender, content.Subject, content.Preview = strings.Repeat("s", 160), strings.Repeat("j", 200), strings.Repeat("p", previewBytes)
			content.Hints.AccountAddress, content.Hints.FromAddress = strings.Repeat("a", 254), strings.Repeat("f", fromBytes)
			plaintext, err := marshalContent(content, replay, issued, issued.Add(envelopeLifetime))
			if overflow := ContentPlaintextOverflow(content); overflow > 0 {
				if err == nil {
					t.Fatalf("preview %d from %d: marshalled with overflow %d", previewBytes, fromBytes, overflow)
				}
				continue
			}
			if err != nil || len(plaintext) != MaxPlaintextBytes {
				t.Fatalf("preview %d from %d: %d bytes, %v", previewBytes, fromBytes, len(plaintext), err)
			}
			got, _, _, _, err := unmarshalContent(plaintext)
			if err != nil || got != content {
				t.Fatalf("preview %d from %d round trip: %v", previewBytes, fromBytes, err)
			}
		}
	}
	short := hintedContent()
	plaintext, err := marshalContent(short, replay, issued, issued.Add(envelopeLifetime))
	if err != nil || len(plaintext) != MaxPlaintextBytes {
		t.Fatalf("short content: %d bytes, %v", len(plaintext), err)
	}
}

func TestBareContentKeepsItsOwnLength(t *testing.T) {
	var replay [32]byte
	issued := time.Unix(1_787_227_320, 0).UTC()
	content := hintedContent()
	content.Hints = ContentHints{}
	plaintext, err := marshalContent(content, replay, issued, issued.Add(envelopeLifetime))
	if err != nil || len(plaintext) >= MaxPlaintextBytes {
		t.Fatalf("0xA2 was padded: %d bytes, %v", len(plaintext), err)
	}
}

func TestContentPlaintextOverflowCountsTheSmallestPadding(t *testing.T) {
	content := hintedContent()
	content.Sender, content.Subject, content.Preview = strings.Repeat("s", 160), strings.Repeat("j", 200), strings.Repeat("p", 240)
	content.Hints.AccountAddress, content.Hints.FromAddress = strings.Repeat("a", 254), strings.Repeat("f", 254)
	if ContentPlaintextOverflow(content) <= 0 {
		t.Fatal("oversized content reports no overflow")
	}
	// Exactly full leaves room only for an empty padding entry.
	content.Preview = strings.Repeat("p", 240-ContentPlaintextOverflow(content))
	if ContentPlaintextOverflow(content) != 0 {
		t.Fatalf("overflow=%d", ContentPlaintextOverflow(content))
	}
	var replay [32]byte
	issued := time.Unix(1_787_227_320, 0).UTC()
	plaintext, err := marshalContent(content, replay, issued, issued.Add(envelopeLifetime))
	if err != nil || len(plaintext) != MaxPlaintextBytes || !bytes.HasSuffix(plaintext, []byte{0xFF, 0}) {
		t.Fatalf("%d bytes, %v", len(plaintext), err)
	}
}
