package postgres

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/rivo/uniseg"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/internal/node/notification"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

func TestNotificationPolicyValidationIsClosedAndVersioned(t *testing.T) {
	for _, test := range []struct {
		name string
		mode notification.PolicyMode
		ver  uint16
		ok   bool
	}{
		{"rich", notification.PolicyRich, 1, true},
		{"sender-subject", notification.PolicySenderSubject, 2, true},
		{"generic", notification.PolicyGeneric, 3, true},
		{"off", notification.PolicyOff, 4, true},
		{"wire-maximum", notification.PolicyRich, ^uint16(0), true},
		{"zero-version", notification.PolicyRich, 0, false},
		{"unknown", notification.PolicyMode("private"), 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := validateNotificationPolicy(notification.MailboxPolicy{Mode: test.mode, Version: test.ver})
			if (err == nil) != test.ok {
				t.Fatalf("validation ok=%t err=%v", test.ok, err)
			}
		})
	}
}

func TestNotificationContentRejectsUnavailableRepository(t *testing.T) {
	if _, eligible, err := (*Repository)(nil).NotificationContent(nil, identity.AccountID{1}, mail.ProjectionChange{}); err == nil || eligible {
		t.Fatalf("nil repository result eligible=%t err=%v", eligible, err)
	}
}

func TestBoundNotificationTextIsUTF8AndBounded(t *testing.T) {
	value := boundNotificationText(strings.Repeat("é", 200), 160)
	if utf8.RuneCountInString(value) > 160 || !strings.HasPrefix(value, "é") {
		t.Fatalf("bounded notification text characters=%d", utf8.RuneCountInString(value))
	}
}

func TestBoundNotificationTextUsesCharacterLimitForMultibyteText(t *testing.T) {
	value := boundNotificationText(strings.Repeat("é", 200), 160)
	if got := utf8.RuneCountInString(value); got != 160 {
		t.Fatalf("bounded notification text characters=%d, want 160", got)
	}
	if !utf8.ValidString(value) {
		t.Fatal("bounded notification text is not valid UTF-8")
	}
}

func TestBoundNotificationTextDoesNotSplitGraphemeClusters(t *testing.T) {
	cluster := "👩‍👩‍👧‍👦"
	value := boundNotificationText(strings.Repeat(cluster, 3), 2)
	if value != strings.Repeat(cluster, 2) {
		t.Fatalf("bounded notification text split a grapheme cluster: %q", value)
	}
	if got := uniseg.GraphemeClusterCount(value); got != 2 {
		t.Fatalf("bounded notification grapheme count=%d, want 2", got)
	}
}

func TestPlainNotificationTextRemovesMarkupAndNormalizesWhitespace(t *testing.T) {
	if got := notification.PlainText("<p>Hello&nbsp;<b>mail</b></p>\n next"); got != "Hello mail next" {
		t.Fatalf("plain notification text = %q", got)
	}
}

func TestPlainNotificationTextStripsRemoteContentControlsAndQuotedHistory(t *testing.T) {
	value := "Hello\x00\x7f\u200b <script>steal()</script><img src=\"https://remote.invalid/pixel\">\n> quoted history\nOn Tue, someone wrote: old"
	if got := notification.PlainText(value); got != "Hello" {
		t.Fatalf("sanitized notification text = %q, want quoted-free plain text", got)
	}
}

func TestPlainNotificationTextPreservesJoinersInUnicodeContent(t *testing.T) {
	value := "क\u200cष 👩‍👩‍👧‍👦"
	if got := notification.PlainText(value); got != value {
		t.Fatalf("sanitized notification text removed meaningful joiners: %q", got)
	}
}

func TestNotificationDeepLinkTokenIsOpaqueAndStable(t *testing.T) {
	logical := testNotificationLogicalMailbox(t, 4)
	first := notificationDeepLinkToken(logical, "provider", 2, "message", "thread")
	second := notificationDeepLinkToken(logical, "provider", 2, "message", "thread")
	if first == "" || first != second || first == "message" || strings.Contains(first, "provider") {
		t.Fatalf("deep link token is not stable opaque identity: %q/%q", first, second)
	}
	for _, test := range []struct {
		name string
		got  string
	}{
		{"mailbox", notificationDeepLinkToken(testNotificationLogicalMailbox(t, 5), "provider", 2, "message", "thread")},
		{"provider", notificationDeepLinkToken(logical, "other-provider", 2, "message", "thread")},
		{"message", notificationDeepLinkToken(logical, "provider", 2, "other-message", "thread")},
		{"thread", notificationDeepLinkToken(logical, "provider", 2, "message", "other-thread")},
	} {
		if test.got == first {
			t.Fatalf("%s identity did not affect opaque token", test.name)
		}
	}
}

func TestNotificationIdentityTokensAreSeparateAndEpochIndependent(t *testing.T) {
	logical := testNotificationLogicalMailbox(t, 4)
	first := notificationIdentityTokens(logical, "message-1", "thread-1")
	second := notificationIdentityTokens(logical, "message-2", "thread-1")
	epochChange := notificationIdentityTokens(logical, "message-1", "thread-1")
	if first.Mailbox == "" || first.Thread == "" || first.Message == "" {
		t.Fatal("notification identities must all be present")
	}
	if first.Mailbox == first.Thread || first.Thread == first.Message || first.Mailbox == first.Message {
		t.Fatal("notification identities must be independently derived")
	}
	if first.Message != epochChange.Message || first.Thread != epochChange.Thread || first.Mailbox != epochChange.Mailbox {
		t.Fatal("notification identities changed without a durable coordinate change")
	}
	if first.Message == second.Message {
		t.Fatal("different messages must not share a message identity")
	}
}

func testNotificationLogicalMailbox(t *testing.T, fill byte) identity.LogicalMailboxID {
	t.Helper()
	value := make([]byte, 32)
	for index := range value {
		value[index] = fill
	}
	logical, err := identity.NewLogicalMailboxID(value)
	if err != nil {
		t.Fatal(err)
	}
	return logical
}

// The envelope bounds sender, subject and preview in bytes, so multibyte text
// is cut to whole characters within the byte limit too.
func TestFitNotificationTextStaysWithinTheEnvelopeByteLimit(t *testing.T) {
	value := fitNotificationText(strings.Repeat("é", 200), 160, 240)
	if len(value) > 240 || !utf8.ValidString(value) || value != strings.Repeat("é", 120) {
		t.Fatalf("fitted text bytes=%d", len(value))
	}
	cluster := "👩‍👩‍👧‍👦"
	if got := fitNotificationText(strings.Repeat(cluster, 30), 240, 240); len(got) > 240 || uniseg.GraphemeClusterCount(got)*len(cluster) != len(got) {
		t.Fatalf("fitted emoji split a cluster: %d bytes", len(got))
	}
}
