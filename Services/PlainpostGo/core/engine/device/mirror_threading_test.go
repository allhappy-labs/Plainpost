package device

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/allhappy-labs/plainpost/services/core/provider"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The Node mirror uses the Direct Gmail rule for raw X-GM-THRID, and the header rule for gm2. IDs
// (Spec A phase 6, decision 12). Every case runs in every arrival order; stored IDs, header IDs,
// thread rows, search documents and logged moves must agree with the pure rule and vector grouping.

const mirrorNodeID = "abcdef00-0000-4000-8000-000000000901"

// mirrorLogical is account n's logical mailbox ID (a Node binds each account to its own).
func mirrorLogical(n int) string {
	return base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{byte(n), byte(n >> 8)}, 16))
}

type mirrorThreadingCaseMessage struct {
	threadingCaseMessage
	ProviderThreadID string `json:"providerThreadID"`
}

func mirrorCaseMessages(messages []mirrorThreadingCaseMessage) []threadingCaseMessage {
	out := make([]threadingCaseMessage, len(messages))
	for i, message := range messages {
		out[i] = message.threadingCaseMessage
	}
	return out
}

func TestVectorMirroredMailIsThreadedByTheAccountRuleInEveryArrivalOrder(t *testing.T) {
	vectors, err := contracttest.Load("threading-v1", "grouping-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	nodeVectors, err := contracttest.Load("threading-v1", "node-mirror-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	vectors.Cases = append(vectors.Cases, nodeVectors.Cases...)
	ran, logged, gmail := 0, 0, 0
	for _, c := range vectors.Cases {
		var in struct {
			Provider string                       `json:"provider"`
			Messages []mirrorThreadingCaseMessage `json:"messages"`
		}
		c.DecodeInput(t, &in)
		var expect struct {
			Threads [][]string `json:"threads"`
		}
		c.DecodeExpect(t, &expect)
		if len(in.Messages) > 4 {
			t.Fatalf("[%s] %d messages: every arrival order is only tried for up to 4", c.ID, len(in.Messages))
		}
		isGmail := in.Provider == string(provider.ProviderGmail)
		ran++
		t.Run(c.ID, func(t *testing.T) {
			db, err := sqlite.Open(context.Background(), t.TempDir(), store.Writer)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			orders := 0
			permutations(len(in.Messages), func(order []int) {
				for _, oneBatch := range []bool{false, true} {
					orders++
					account := fmt.Sprintf("acc-%d", orders)
					logical := mirrorLogical(orders)
					mirrorNodeBacked(t, db, account, logical)
					messages := make([]store.IncomingMessage, len(in.Messages))
					nodeThreads := make([]string, len(in.Messages))
					for index, message := range in.Messages {
						messages[index] = vectorIncoming(t, account, index, message.threadingCaseMessage, isGmail)
						// The Node's thread ID: X-GM-THRID for a Gmail message, else the message's own identity.
						nodeThreads[index] = fmt.Sprintf("%064x", index+1)
						if isGmail && message.GmailThreadID != "" {
							nodeThreads[index] = message.GmailThreadID
						}
						if message.ProviderThreadID != "" {
							nodeThreads[index] = message.ProviderThreadID
							if !strings.HasPrefix(message.ProviderThreadID, "gm2.") {
								messages[index].ProviderThreadID = message.ProviderThreadID
							}
						}
					}
					if oneBatch {
						ops := make([]map[string]any, 0, len(order))
						for _, index := range order {
							ops = append(ops, mirroredCommitOp(account, logical, messages[index], index, nodeThreads[index]))
						}
						applyMirrorOps(t, db, sqlite.FamilyMirror, ops...)
					} else {
						for _, index := range order {
							commitMirrored(t, db, account, logical, messages[index], index, nodeThreads[index])
						}
					}
					want, wantHeaders := pureThreadIDs(account, messages)
					got := storedThreadIDs(t, db, account)
					if !reflect.DeepEqual(got, want) {
						t.Fatalf("order %v: stored %v, the account rule over the set gives %v", order, got, want)
					}
					if headers := storedHeaderIDs(t, db, account); !reflect.DeepEqual(headers, wantHeaders) {
						t.Fatalf("order %v: header IDs %v, the header rule gives %v", order, headers, wantHeaders)
					}
					checkThreadRowsAndDocuments(t, db, account, want)
					moves := movesLogged(t, db, messages)
					if oneBatch && moves != 0 {
						t.Fatalf("one batch logged %d moves of inserted messages", moves)
					}
					logged += moves
					stored := storedProviderThreads(t, db, account)
					for index, m := range messages {
						wantProvider := ""
						if isGmail && in.Messages[index].GmailThreadID != "" {
							wantProvider = in.Messages[index].GmailThreadID
						}
						if in.Messages[index].ProviderThreadID != "" {
							wantProvider = in.Messages[index].ProviderThreadID
						}
						if wantProvider != "" {
							gmail++
						}
						if stored[m.ID] != wantProvider {
							t.Fatalf("%s: provider thread %q, want %q", m.ID, stored[m.ID], wantProvider)
						}
					}
					if c.Pending.Go == "" {
						if groups := groupByThread(mirrorCaseMessages(in.Messages), messages, got); !reflect.DeepEqual(groups, expect.Threads) {
							t.Fatalf("order %v: threads %v, want %v", order, groups, expect.Threads)
						}
					}
				}
			})
		})
	}
	if ran == 0 {
		t.Fatal("no threading-v1 case ran")
	}
	if logged == 0 {
		t.Fatal("no arrival order moved a mirrored message: the cases no longer exercise a joined chain")
	}
	if gmail == 0 {
		t.Fatal("no Gmail thread ID was stored")
	}
}

// mirrorNodeBacked makes account a Sync Node account in Node mode, as a flip does.
func mirrorNodeBacked(t *testing.T, db *sqlite.DB, account, logical string) {
	t.Helper()
	applyMirrorOp(t, db, sqlite.FamilyJournal, map[string]any{
		"kind": "ReplaceMailSource", "expectedGeneration": 0, "deliveryJobsUnresolved": false, "jobsUnresolved": false,
		"deletionPending": false,
		"source": map[string]any{"accountID": account, "kind": "node_backed", "mode": "node", "nodeID": mirrorNodeID,
			"logicalMailboxID": logical, "providerIdentity": account + "@example.test", "generation": 1},
	})
}

// commitMirrored commits m into account as the Node mirror does, at UID index+1.
func commitMirrored(t *testing.T, db *sqlite.DB, account, logical string, m store.IncomingMessage, index int, nodeThread string) {
	t.Helper()
	applyMirrorOp(t, db, sqlite.FamilyMirror, mirroredCommitOp(account, logical, m, index, nodeThread))
}

func mirroredCommitOp(account, logical string, m store.IncomingMessage, index int, nodeThread string) map[string]any {
	message := map[string]any{"id": m.ID, "from": m.FromEmail, "subject": m.Subject, "preview": m.Preview,
		"body": m.BodyText, "isSeen": false, "mailboxPath": "INBOX", "isDeleted": false,
		"references": nonNil(m.References), "to": nonNil(m.To), "cc": nonNil(m.CC)}
	for key, value := range map[string]*string{"rfcMessageID": m.RFCMessageID, "inReplyTo": m.InReplyTo} {
		if value != nil {
			message[key] = *value
		}
	}
	if m.SentAt != nil {
		message["sentAt"] = *m.SentAt
	}
	return map[string]any{
		"kind": "CommitMirroredMessage", "message": message,
		"metadata":      map[string]any{"to": nonNil(m.To), "cc": nonNil(m.CC), "bcc": []string{}, "attachments": []any{}, "messageIdentifiers": nonNil(m.SearchIdentifiers)},
		"scope":         map[string]any{"accountID": account, "nodeID": mirrorNodeID, "logicalMailboxID": logical},
		"nodeMessageID": fmt.Sprintf("node-%d", index), "notification": map[string]any{"kind": "ineligible"},
		"memberships": []any{map[string]any{"key": map[string]any{"accountID": account, "mailboxPath": "INBOX",
			"uidValidity": 1, "uid": index + 1}, "flags": []string{}}},
		"preserveExistingBodies": false, "hydration": "complete", "nodeAttachmentIDs": []string{},
		"providerThreadID": nodeThread,
	}
}

func applyMirrorOp(t *testing.T, db *sqlite.DB, family sqlite.OpFamily, op map[string]any) {
	t.Helper()
	applyMirrorOps(t, db, family, op)
}

func applyMirrorOps(t *testing.T, db *sqlite.DB, family sqlite.OpFamily, ops ...map[string]any) {
	t.Helper()
	raws := make([]json.RawMessage, len(ops))
	for i, op := range ops {
		raw, err := json.Marshal(op)
		if err != nil {
			t.Fatal(err)
		}
		raws[i] = raw
	}
	if _, err := db.ApplyOps(context.Background(), family, raws, nil); err != nil {
		t.Fatalf("mirror ops: %v", err)
	}
}

func storedProviderThreads(t *testing.T, db *sqlite.DB, account string) map[string]string {
	t.Helper()
	rows, err := db.DumpRows(context.Background(), `SELECT id, provider_thread_id FROM messages WHERE account_id = ?`, account)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, row := range rows {
		thread, _ := row["provider_thread_id"].(string)
		out[row["id"].(string)] = thread
	}
	return out
}

func nonNil(values []string) []string {
	if values == nil {
		return []string{}
	}
	return values
}
