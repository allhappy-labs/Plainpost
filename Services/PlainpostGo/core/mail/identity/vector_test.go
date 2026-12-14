package identity

import (
	"testing"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go readers of Protocol/message-identity-v1's message-ids-v1.json and node-mirror-v1.json. The Swift twins are
// Tests/PlainpostDBTests/MessageIdentityVectorTests.swift and
// Tests/PlainpostNodeMailModeTests/NodeMirrorIdentityVectorTests.swift; thread IDs are core/policy/threading's reader.

type idInput struct {
	Op           string    `json:"op"`
	AccountID    string    `json:"accountID"`
	RFCMessageID *string   `json:"rfcMessageID"`
	MailboxPath  *string   `json:"mailboxPath"`
	UIDValidity  *int64    `json:"uidValidity"`
	UID          *int64    `json:"uid"`
	RequestID    string    `json:"requestID"`
	DraftID      string    `json:"draftID"`
	ListedPaths  *[]string `json:"listedPaths"`
}

func TestVectorMessageIDs(t *testing.T) {
	result := contracttest.Run(t, "message-identity-v1", "message-ids-v1.json", func(t *testing.T, c contracttest.Case) {
		var in idInput
		c.DecodeInput(t, &in)
		var expect struct {
			ID string `json:"id"`
		}
		c.DecodeExpect(t, &expect)
		var got string
		switch in.Op {
		case "canonical":
			got = CanonicalMessageID(in.AccountID, *in.RFCMessageID)
		case "local":
			got = LocalMessageID(in.AccountID, *in.MailboxPath, *in.UIDValidity, *in.UID)
			if in.ListedPaths != nil {
				got = LocalMessageIDAmong(in.AccountID, *in.MailboxPath, *in.ListedPaths, *in.UIDValidity, *in.UID)
				if listedID := LocalMessageIDWithComponent(in.AccountID, MailboxComponents(append(*in.ListedPaths, *in.MailboxPath))[*in.MailboxPath], *in.UIDValidity, *in.UID); listedID != got {
					t.Fatalf("[%s] MailboxComponents gives %q, LocalMessageIDAmong %q", c.ID, listedID, got)
				}
			}
		case "mailbox":
			got = MailboxID(in.AccountID, *in.MailboxPath)
			if in.ListedPaths != nil {
				got = MailboxIDAmong(in.AccountID, *in.MailboxPath, *in.ListedPaths)
				if listedID := MailboxIDs(in.AccountID, append(*in.ListedPaths, *in.MailboxPath))[*in.MailboxPath]; listedID != got {
					t.Fatalf("[%s] MailboxIDs gives %q, MailboxIDAmong %q", c.ID, listedID, got)
				}
			}
		case "sent":
			got = SentMessageID(in.AccountID, in.DraftID)
		case "directSent":
			got = DirectSentMessageID(in.AccountID, in.DraftID)
		default:
			t.Fatalf("[%s] unknown op %q", c.ID, in.Op)
		}
		if got != expect.ID {
			t.Fatalf("[%s] id %q, want %q", c.ID, got, expect.ID)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no message-ids-v1 case ran")
	}
}

func TestVectorNodeMirrorIdentity(t *testing.T) {
	result := contracttest.Run(t, "message-identity-v1", "node-mirror-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			AccountID    string `json:"accountID"`
			RFCMessageID string `json:"rfcMessageID"`
			Memberships  []struct {
				MailboxPath string `json:"mailboxPath"`
				UIDValidity int64  `json:"uidValidity"`
				UID         int64  `json:"uid"`
			} `json:"memberships"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			MessageID   *string `json:"messageID"`
			MailboxPath *string `json:"mailboxPath"`
		}
		c.DecodeExpect(t, &expect)
		memberships := make([]Membership, 0, len(in.Memberships))
		for _, membership := range in.Memberships {
			memberships = append(memberships, Membership(membership))
		}
		var gotID, gotPath *string
		if id, ok := MirrorMessageID(in.AccountID, in.RFCMessageID, memberships); ok {
			gotID = &id
		}
		if preferred, ok := PreferredMembership(memberships); ok {
			gotPath = &preferred.MailboxPath
		}
		if show(gotID) != show(expect.MessageID) || show(gotPath) != show(expect.MailboxPath) {
			t.Fatalf("[%s] got (%s, %s), want (%s, %s)", c.ID, show(gotID), show(gotPath), show(expect.MessageID), show(expect.MailboxPath))
		}
	})
	if result.Ran == 0 {
		t.Fatal("no node-mirror-v1 case ran")
	}
}

func show(value *string) string {
	if value == nil {
		return "null"
	}
	return "\"" + *value + "\""
}
