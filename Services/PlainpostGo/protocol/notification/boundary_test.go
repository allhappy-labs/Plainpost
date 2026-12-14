package notification

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestContentUTF8ByteBoundariesMatchSwift(t *testing.T) {
	base := Content{MailboxToken: "mailbox", ThreadToken: "thread", MessageToken: "message", Sender: "sender", Subject: "subject", Preview: "preview"}
	for _, testCase := range []struct {
		name  string
		value string
		valid bool
	}{
		{name: "sender emoji exactly 160 bytes", value: strings.Repeat("🙂", 40), valid: true},
		{name: "sender emoji over 160 bytes", value: strings.Repeat("🙂", 41), valid: false},
		{name: "subject emoji exactly 200 bytes", value: strings.Repeat("🙂", 50), valid: true},
		{name: "subject emoji over 200 bytes", value: strings.Repeat("🙂", 51), valid: false},
		{name: "deep link emoji exactly 256 bytes", value: strings.Repeat("🙂", 64), valid: true},
		{name: "deep link emoji over 256 bytes", value: strings.Repeat("🙂", 65), valid: false},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			candidate := base
			switch {
			case strings.HasPrefix(testCase.name, "sender"):
				candidate.Sender = testCase.value
			case strings.HasPrefix(testCase.name, "subject"):
				candidate.Subject = testCase.value
			default:
				candidate.MailboxToken = testCase.value
			}
			got := ValidateContent(candidate) == nil
			if got != testCase.valid {
				t.Fatalf("ValidateContent()=%t, want %t; bytes=%d", got, testCase.valid, len(testCase.value))
			}
		})
	}
}

func TestNodeEnvelopeFacadeHasNoSecondWireImplementation(t *testing.T) {
	_, sourceFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate protocol package")
	}
	nodePath := filepath.Join(filepath.Dir(sourceFile), "..", "..", "internal", "node", "notification", "envelope.go")
	source, err := os.ReadFile(nodePath)
	if err != nil {
		t.Fatal(err)
	}
	text := string(source)
	for _, forbidden := range []string{
		"crypto/aes", "crypto/cipher", "cipher.NewGCM", "aes.NewCipher", "hkdf.Key",
		"ecdsa.Sign", "binary.BigEndian", "signatureDomain", "hkdfDomain",
		"func validateInput",
	} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("Node envelope facade contains wire implementation %q", forbidden)
		}
	}
	if !strings.Contains(text, "protocol \"github.com/allhappy-labs/plainpost/services/protocol/notification\"") {
		t.Fatal("Node envelope facade does not import the canonical protocol")
	}
}
