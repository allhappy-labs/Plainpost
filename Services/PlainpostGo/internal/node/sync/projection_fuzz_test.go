package sync

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// The Node's ingest of untrusted provider data (OPS-2): a message as the server
// sends it is normalized (MIME, headers, bodies, parts) and projected into the
// page's delta. Neither step may panic, whatever the bytes; a message that
// cannot be projected is an error or a quarantined skip, never a crash. The
// sync worker recovers a panic anyway, but a panic still costs the mailbox
// its sync until a fixed release.

func fuzzProjectionState(t *testing.T) mail.MailboxCheckpoint {
	t.Helper()
	logical, err := identity.NewLogicalMailboxID(bytes.Repeat([]byte{0x5f}, 32))
	if err != nil {
		t.Fatal(err)
	}
	return mail.MailboxCheckpoint{LogicalMailbox: logical, Provider: mail.ProviderMailbox{ID: "INBOX", Epoch: 1}, Cursor: "c1", Revision: 1, ObservedUIDValidity: 7}
}

func projectFuzzMessage(t *testing.T, state mail.MailboxCheckpoint, message *provider.NormalizedMessage) {
	t.Helper()
	change := provider.ProviderMessageChange{
		Kind:    provider.ChangeUpsert,
		Ref:     provider.ProviderMessageRef{Mailbox: provider.MailboxRef{Logical: state.LogicalMailbox, Provider: state.Provider}, RawID: "42"},
		Message: message,
	}
	delta, err := projectionDelta(state, "c2", 7, true, []provider.ProviderMessageChange{change}, rawProviderIdentities)
	if err != nil {
		return
	}
	if len(delta.Messages)+len(delta.Skipped) != 1 {
		t.Fatalf("one upsert projected to %d messages and %d skips", len(delta.Messages), len(delta.Skipped))
	}
}

var fuzzMIMESeeds = []string{
	"From: a@example.test\r\nTo: b@example.test\r\nSubject: hi\r\nMessage-ID: <1@x>\r\n\r\nbody\r\n",
	"From: =?utf-8?B?w6l0w6k=?= <a@example.test>\r\nSubject: =?utf-8?Q?caf=C3=A9?=\r\nContent-Type: multipart/alternative; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nplain\r\n--b\r\nContent-Type: text/html\r\n\r\n<p>html</p>\r\n--b--\r\n",
	"Content-Type: multipart/mixed; boundary=o\r\n\r\n--o\r\nContent-Type: multipart/related; boundary=i\r\n\r\n--i\r\nContent-Type: text/html\r\n\r\n<img src=cid:x>\r\n--i\r\nContent-Type: image/png\r\nContent-ID: <x>\r\nContent-Transfer-Encoding: base64\r\n\r\niVBORw0KGgo=\r\n--i--\r\n--o\r\nContent-Type: application/pdf; name=\"a.pdf\"\r\nContent-Disposition: attachment; filename*=UTF-8''%E2%82%AC.pdf\r\n\r\n%PDF\r\n--o--\r\n",
	"Content-Type: text/calendar; method=REQUEST\r\n\r\nBEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nRRULE:FREQ=MONTHLY;BYDAY=10FR\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n",
	"Subject: \xff\xfe bad utf8\r\nReferences: <a@x> <b@x\r\nIn-Reply-To: <<<>>>\r\nList-Unsubscribe: <mailto:u@x>, <https://x/u>\r\n\r\n",
	"Content-Type: multipart/mixed; boundary=\"\"\r\n\r\n--\r\n--\r\n",
	"Content-Transfer-Encoding: quoted-printable\r\nContent-Type: text/plain; charset=iso-2022-jp\r\n\r\n=1B$B=1B(B=\r\n",
	strings.Repeat("Content-Type: multipart/mixed; boundary=a\r\n\r\n--a\r\n", 40),
}

func FuzzProjectionOfAProviderMessage(f *testing.F) {
	for _, seed := range fuzzMIMESeeds {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 1<<16 {
			return
		}
		normalized, err := provider.NormalizeMIMEMessage(bytes.NewReader(raw))
		if err != nil {
			return
		}
		if normalized.ProviderStableID == "" {
			normalized.ProviderStableID = "stable-42"
		}
		if normalized.ProviderThreadID == "" {
			normalized.ProviderThreadID = "thread-42"
		}
		if normalized.ReceivedAt.IsZero() {
			normalized.ReceivedAt = time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC)
		}
		projectFuzzMessage(t, fuzzProjectionState(t), &normalized)
	})
}

// The projection's own bounds (addresses, message IDs, subject, labels, bodies)
// over arbitrary field values, as a provider's normalizer may hand them over.
func FuzzProjectionOfMessageFields(f *testing.F) {
	f.Add("stable", "thread", "<a@x>", "a@example.test", "A Name", "subject", "body", "label", uint8(1))
	f.Add("", "", "", "", "", "", "", "", uint8(0))
	f.Add("s\x00", "t\xff", strings.Repeat("<a@x>", 300), strings.Repeat("a", 400)+"@x", strings.Repeat("é", 300), strings.Repeat("s", 70000), "\xff", strings.Repeat("l", 300), uint8(255))
	f.Fuzz(func(t *testing.T, stable, thread, messageID, mailbox, name, subject, body, label string, repeat uint8) {
		addresses := make([]provider.Address, int(repeat)%40)
		for i := range addresses {
			addresses[i] = provider.Address{Mailbox: mailbox, DisplayName: name}
		}
		message := &provider.NormalizedMessage{
			RFCMessageID:     messageID,
			ProviderStableID: stable,
			ProviderThreadID: thread,
			InReplyTo:        []string{messageID},
			References:       strings.Fields(messageID),
			From:             addresses,
			To:               addresses,
			CC:               addresses,
			Subject:          subject,
			ReceivedAt:       time.Date(2026, 11, 16, 9, 0, 0, 0, time.UTC),
			Labels:           []provider.ProviderLabel{{ID: label, DisplayName: label}},
			TextBody:         provider.BodyValue{State: provider.BodyComplete, Value: body},
			HTMLBody:         provider.BodyValue{State: provider.BodyAbsent},
		}
		projectFuzzMessage(t, fuzzProjectionState(t), message)
	})
}
