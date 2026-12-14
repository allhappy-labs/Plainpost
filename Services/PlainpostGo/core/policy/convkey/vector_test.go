package convkey

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Go readers of Protocol/conversation-key-v1 (minimalFetch cases: core/provider). Swift has no reader: it reads
// the key through core-api-v1.

type vectorHeaders struct {
	MessageID        string   `json:"messageID"`
	InReplyTo        []string `json:"inReplyTo"`
	References       []string `json:"references"`
	Date             string   `json:"date"`
	From             string   `json:"from"`
	Subject          string   `json:"subject"`
	AccountID        string   `json:"accountID"`
	ProviderStableID string   `json:"providerStableID"`
}

func (h vectorHeaders) message(t *testing.T) Message {
	t.Helper()
	m := Message{MessageID: h.MessageID, InReplyTo: h.InReplyTo, References: h.References, From: h.From,
		Subject: h.Subject, AccountID: h.AccountID, ProviderStableID: h.ProviderStableID}
	if h.Date != "" {
		date, err := time.Parse(time.RFC3339Nano, h.Date)
		if err != nil {
			t.Fatalf("date %q: %v", h.Date, err)
		}
		m.Date = date
	}
	return m
}

func errorCode(err error) string {
	switch {
	case errors.Is(err, ErrLocalKeyNeedsIdentity):
		return "local-key-needs-identity"
	case errors.Is(err, ErrGmailAliasNeedsIdentity):
		return "gmail-alias-needs-identity"
	default:
		return err.Error()
	}
}

func TestVectorConversationKey(t *testing.T) {
	result := contracttest.Run(t, "conversation-key-v1", "message-key-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			Op             string        `json:"op"`
			Message        vectorHeaders `json:"message"`
			AccountAddress string        `json:"accountAddress"`
			GmailThreadID  string        `json:"gmailThreadID"`
			Headers        []string      `json:"headers"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Key   string `json:"key"`
			Error string `json:"error"`
		}
		c.DecodeExpect(t, &expect)
		var got string
		var err error
		switch in.Op {
		case "key":
			message := in.Message.message(t)
			got, err = Key(message)
			if err == nil && !IsLocal(got) {
				// The key hashes no account: any other account's copy has the same one.
				other := message
				other.AccountID, other.ProviderStableID = "acc2_ffeeddccbbaa99887766554433221100", "other"
				if again, _ := Key(other); again != got {
					t.Fatalf("key %q depends on the account: %q", got, again)
				}
			}
		case "gmailAlias":
			got, err = GmailThreadAlias(in.AccountAddress, in.GmailThreadID)
		case "minimalFetch":
			t.Skip("read by core/provider TestVectorConversationKeyMinimalFetch, which syncs the message")
		default:
			t.Fatalf("op %q has no reader here", in.Op)
		}
		if expect.Error != "" {
			if err == nil {
				t.Fatalf("key %q, want error %s", got, expect.Error)
			}
			if code := errorCode(err); code != expect.Error {
				t.Fatalf("error %s, want %s", code, expect.Error)
			}
			return
		}
		if err != nil {
			t.Fatalf("error %v, want key %s", err, expect.Key)
		}
		if got != expect.Key {
			t.Fatalf("key %s, want %s", got, expect.Key)
		}
		if !Valid(got) {
			t.Fatalf("key %s is not a valid form", got)
		}
	})
	if result.Ran == 0 {
		t.Fatal("no message-key-v1 case ran")
	}
}

func TestVectorConversationKeySets(t *testing.T) {
	result := contracttest.Run(t, "conversation-key-v1", "key-set-v1.json", func(t *testing.T, c contracttest.Case) {
		var in struct {
			AccountID      string `json:"accountID"`
			AccountAddress string `json:"accountAddress"`
			Messages       []struct {
				vectorHeaders
				Key           string `json:"key"`
				GmailThreadID string `json:"gmailThreadID"`
			} `json:"messages"`
		}
		c.DecodeInput(t, &in)
		type conversation struct {
			Messages []string `json:"messages"`
			Anchor   string   `json:"anchor"`
			Keys     []string `json:"keys"`
		}
		var expect struct {
			Conversations []conversation `json:"conversations"`
		}
		c.DecodeExpect(t, &expect)
		stored := make([]StoredMessage, len(in.Messages))
		for i, m := range in.Messages {
			message := m.message(t)
			message.AccountID = in.AccountID
			stored[i] = StoredMessage{Key: m.Key, Message: message, GmailThreadID: m.GmailThreadID}
		}
		for _, order := range arrivalOrders(stored) {
			conversations, err := KeySets(in.AccountID, in.AccountAddress, order)
			if err != nil {
				t.Fatal(err)
			}
			got := make([]conversation, len(conversations))
			for i, c := range conversations {
				got[i] = conversation{Messages: c.Messages, Anchor: c.Anchor, Keys: c.Keys}
			}
			if !reflect.DeepEqual(got, expect.Conversations) {
				t.Fatalf("order %s:\n got %+v\nwant %+v", orderKeys(order), got, expect.Conversations)
			}
		}
	})
	if result.Ran == 0 {
		t.Fatal("no key-set-v1 case ran")
	}
}

// arrivalOrders is every order of a set of at most six messages, else the given order, its reverse and its
// rotations by a third and two thirds.
func arrivalOrders(messages []StoredMessage) [][]StoredMessage {
	if len(messages) > 6 {
		n := len(messages)
		reversed := make([]StoredMessage, n)
		for i, m := range messages {
			reversed[n-1-i] = m
		}
		rotate := func(by int) []StoredMessage {
			return append(append([]StoredMessage{}, messages[by:]...), messages[:by]...)
		}
		return [][]StoredMessage{messages, reversed, rotate(n / 3), rotate(2 * n / 3)}
	}
	var orders [][]StoredMessage
	var permute func(prefix, rest []StoredMessage)
	permute = func(prefix, rest []StoredMessage) {
		if len(rest) == 0 {
			orders = append(orders, append([]StoredMessage{}, prefix...))
			return
		}
		for i := range rest {
			next := append(append([]StoredMessage{}, rest[:i]...), rest[i+1:]...)
			permute(append(prefix, rest[i]), next)
		}
	}
	permute(nil, messages)
	return orders
}

func orderKeys(messages []StoredMessage) string {
	keys := make([]string, len(messages))
	for i, m := range messages {
		keys[i] = m.Key
	}
	return strings.Join(keys, ",")
}
