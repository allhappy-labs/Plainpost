package postgres

import (
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
)

// The Node's inputs to conversation-key-v1 (issue #23): the root of References, else In-Reply-To, else the
// Message-ID; with none, the Date (sent_at) and the first From addr-spec; with neither, the account and the Node
// message ID. Expects are worked out from the formulas (Protocol/conversation-key-v1/README.md), not from the code.
func TestMessageConversationKeyReadsTheNodesColumns(t *testing.T) {
	sent := time.Date(2026, 3, 4, 5, 6, 7, 900_000_000, time.UTC)
	carol := []mail.Address{{DisplayName: "Carol", Mailbox: "carol@x.example"}, {Mailbox: "dave@x.example"}}
	const account = "00000000-0000-0000-0000-000000000001"
	for _, tc := range []struct {
		name       string
		id         mail.MessageID
		messageID  string
		inReplyTo  []string
		references []string
		sentAt     *time.Time
		from       []mail.Address
		want       string
	}{
		{"references root", "m1", "<m9@x.example>", []string{"<m8@x.example>"}, []string{"<m1@x.example>", "<m8@x.example>"}, &sent, carol, "cv1_e29e6c859690347cdbadfcbbd18f391c9533705f"},
		{"in-reply-to root", "m2", "<m9@x.example>", []string{"<M1@X.example>"}, nil, nil, nil, "cv1_e29e6c859690347cdbadfcbbd18f391c9533705f"},
		{"own message-id", "m3", " <m1@x.example> ", nil, nil, nil, nil, "cv1_e29e6c859690347cdbadfcbbd18f391c9533705f"},
		{"synthetic: date to the second, first from", "m4", "", nil, nil, &sent, carol, "cv1s_e3831a0a9e0a99133bb8f180477cb0ff1406c61d"},
		{"local: no date", "m4", "", nil, nil, nil, carol, "cvl_d47f1cbd7be5bf1f5ea3b971f946dbf6090dde42"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := messageConversationKey(account, tc.id, tc.messageID, tc.inReplyTo, tc.references, tc.sentAt, tc.from, "Re: Plan")
			if got == nil || *got != tc.want {
				t.Fatalf("key = %v, want %s", got, tc.want)
			}
		})
	}
	if got := messageConversationKey("", "", "", nil, nil, nil, nil, ""); got != nil {
		t.Fatalf("a message with no identity at all got key %s", *got)
	}
}
