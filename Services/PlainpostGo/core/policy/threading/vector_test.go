package threading

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go readers of Protocol/message-identity-v1's thread-ids-v1.json (Go only since P5-h2) and
// normalized-subject-v1.json (whose Swift twin is Tests/PlainpostDBTests/MessageIdentityVectorTests.swift). Grouping from raw headers (threading-v1) is read in
// core/provider, where the header normaliser lives.

func TestVectorThreadIDs(t *testing.T) {
	result := contracttest.Run(t, "message-identity-v1", "thread-ids-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			AccountID  string   `json:"accountID"`
			MessageID  string   `json:"messageID"`
			InReplyTo  string   `json:"inReplyTo"`
			References []string `json:"references"`
			Subject    string   `json:"subject"`
			Sender     string   `json:"sender"`
			// GmailThreadID: a Gmail thread that doesn't keep its header ID, whose ID is SplitThreadID's.
			GmailThreadID string `json:"gmailThreadID"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			ThreadID          string `json:"threadID"`
			NormalizedSubject string `json:"normalizedSubject"`
		}
		c.DecodeExpect(t, &expect)
		got := ThreadID(in.AccountID, in.MessageID, in.InReplyTo, in.References, in.Subject, in.Sender)
		if in.GmailThreadID != "" {
			got = SplitThreadID(in.AccountID, in.GmailThreadID)
		}
		if got != expect.ThreadID {
			t.Fatalf("[%s] thread ID %q, want %q", c.ID, got, expect.ThreadID)
		}
		if got := NormalizedSubject(in.Subject); got != expect.NormalizedSubject {
			t.Fatalf("[%s] normalized subject %q, want %q", c.ID, got, expect.NormalizedSubject)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no thread-ids-v1 case ran")
	}
}

func TestVectorNormalizedSubjects(t *testing.T) {
	result := contracttest.Run(t, "message-identity-v1", "normalized-subject-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Subject string `json:"subject"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			NormalizedSubject string `json:"normalizedSubject"`
		}
		c.DecodeExpect(t, &expect)
		if got := NormalizedSubject(in.Subject); got != expect.NormalizedSubject {
			t.Fatalf("[%s] normalized subject %q, want %q", c.ID, got, expect.NormalizedSubject)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no normalized-subject-v1 case ran")
	}
}
