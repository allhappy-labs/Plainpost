//go:build !cgo || libsqlite3 || sqlite_fts5 || fts5

package sqlite

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/protocol/contracttest"
)

// The reader of Protocol/direct-sync-holds-v1 (client-runtime design §2.2 item 5, slice A3): a change shown as the
// router shows it, settled or withdrawn, then the IMAP pages a Direct sync commits (RecordMailboxGeneration, then
// CommitSyncPage), observed after each step. Go only: the Swift sync is gone.

const (
	holdsAccount   = "acc-holds"
	holdsOperation = "00000000-0000-4000-8000-0000000000a3"
)

// holdsNow is the cases' clock (a page's Now; no reader looks at the wall clock).
var holdsNow = time.Unix(1_800_000_000, 0).UTC()

type holdsCopy struct {
	Path        string   `json:"path"`
	UIDValidity int64    `json:"uidValidity"`
	UID         int64    `json:"uid"`
	Flags       []string `json:"flags"`
}

type holdsInput struct {
	Folders []struct {
		Path string `json:"path"`
		Use  string `json:"use"`
	} `json:"folders"`
	Messages []struct {
		Ref    string      `json:"ref"`
		Copies []holdsCopy `json:"copies"`
	} `json:"messages"`
	Change struct {
		Message string  `json:"message"`
		Intent  string  `json:"intent"`
		Folder  *string `json:"folder"`
		State   string  `json:"state"`
	} `json:"change"`
	Passes []struct {
		Mailbox     string `json:"mailbox"`
		UIDValidity uint32 `json:"uidValidity"`
		Upserts     []struct {
			Message string   `json:"message"`
			UID     uint32   `json:"uid"`
			Flags   []string `json:"flags"`
		} `json:"upserts"`
		Flags []struct {
			UID   uint32   `json:"uid"`
			Flags []string `json:"flags"`
		} `json:"flags"`
		Removed []uint32 `json:"removed"`
	} `json:"passes"`
}

func TestVectorDirectSyncHolds(t *testing.T) {
	requireSQLite(t)
	contracttest.Run(t, "direct-sync-holds-v1", "holds-v1.json", func(t *testing.T, c contracttest.Case) {
		var in holdsInput
		decoder := json.NewDecoder(bytes.NewReader(c.Input))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&in); err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		db := openStore(t, t.TempDir(), store.Writer)
		folders := in.Folders
		if folders == nil {
			for _, f := range [][2]string{{"INBOX", ""}, {"Archive", `\Archive`}, {"Trash", `\Trash`}, {"Projects", ""}} {
				folders = append(folders, struct {
					Path string `json:"path"`
					Use  string `json:"use"`
				}{f[0], f[1]})
			}
		}
		for _, f := range folders {
			var use any
			if f.Use != "" {
				use = f.Use
			}
			if _, err := db.db.Exec(`INSERT INTO mailboxes (id, account_id, name, path, special_use) VALUES (?, ?, ?, ?, ?)`,
				holdsAccount+":"+f.Path, holdsAccount, f.Path, f.Path, use); err != nil {
				t.Fatal(err)
			}
		}
		refs := []string{}
		generations := map[string]int64{}
		for _, m := range in.Messages {
			refs = append(refs, m.Ref)
			if len(m.Copies) == 0 {
				continue
			}
			if _, err := db.db.Exec(`INSERT INTO messages (id, account_id, from_email, subject, preview, smart_category, mailbox_path,
				rfc_message_id) VALUES (?, ?, 'a@example.test', 'Hi', 'Hi', 'personal', ?, ?)`,
				holdsMessageID(m.Ref), holdsAccount, m.Copies[0].Path, "<"+m.Ref+"@example.test>"); err != nil {
				t.Fatal(err)
			}
			for _, cp := range m.Copies {
				if _, err := db.db.Exec(`INSERT INTO mailbox_messages (account_id, mailbox_path, uid_validity, uid, message_id, flags)
					VALUES (?, ?, ?, ?, ?, ?)`, holdsAccount, cp.Path, cp.UIDValidity, cp.UID, holdsMessageID(m.Ref), lowerFlags(cp.Flags)); err != nil {
					t.Fatal(err)
				}
				generations[cp.Path] = cp.UIDValidity
			}
		}
		for path, validity := range generations {
			if _, err := db.db.Exec(`INSERT INTO mailbox_sync_state (account_id, mailbox_path, uid_validity, baseline_complete, updated_at)
				VALUES (?, ?, ?, 1, 0)`, holdsAccount, path, validity); err != nil {
				t.Fatal(err)
			}
		}
		applyQueued := func(op map[string]any) {
			t.Helper()
			raw, _ := json.Marshal(op)
			if _, err := db.ApplyOps(ctx, FamilyQueued, []json.RawMessage{raw}, func() time.Time { return holdsNow }); err != nil {
				t.Fatalf("%s: %v", op["kind"], err)
			}
		}
		show := map[string]any{"kind": "ShowQueuedMailChange", "operationID": holdsOperation, "intentKind": in.Change.Intent,
			"messageID": holdsMessageID(in.Change.Message), "now": TimeSeconds(holdsNow)}
		if in.Change.Folder != nil {
			show["folder"] = *in.Change.Folder
		}
		applyQueued(show)
		switch in.Change.State {
		case "pending":
		case "confirmed":
			applyQueued(map[string]any{"kind": "SettleQueuedMailChange", "operationID": holdsOperation})
		case "withdrawn":
			applyQueued(map[string]any{"kind": "WithdrawQueuedMailChange", "operationID": holdsOperation, "now": TimeSeconds(holdsNow)})
		default:
			t.Fatalf("unknown state %q", in.Change.State)
		}
		observe := func(membership []int64) map[string]any {
			t.Helper()
			copies, flagged := map[string]any{}, map[string]any{}
			for _, ref := range refs {
				list, star := holdsCopies(t, db, holdsMessageID(ref))
				copies[ref], flagged[ref] = list, star
			}
			out := map[string]any{"copies": copies, "flagged": flagged, "held": []string{}, "heldStar": nil}
			var change *confirmedMailChange
			if err := db.Update(ctx, func(tx *sql.Tx) error {
				var err error
				change, err = loadConfirmedChange(holdTx(ctx, tx, TimeSeconds(holdsNow)), holdsMessageID(in.Change.Message))
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if change != nil {
				held := []string{}
				if change.HasRemoved {
					for _, key := range change.RemovedKeys {
						held = append(held, fmt.Sprintf("%s %d %d", key.MailboxPath, key.UIDValidity, key.UID))
					}
				}
				sort.Strings(held)
				out["held"] = held
				if change.Flagged != nil {
					out["heldStar"] = *change.Flagged
				}
			}
			if membership != nil {
				out["membership"] = membership
			}
			return out
		}
		got := map[string]any{"shown": observe(nil)}
		passes := []any{}
		for _, pass := range in.Passes {
			raw, err := db.MembershipUIDs(ctx, holdsAccount, pass.Mailbox, pass.UIDValidity)
			if err != nil {
				t.Fatal(err)
			}
			membership := []int64{}
			for _, uid := range raw {
				var value int64
				fmt.Sscan(uid, &value)
				membership = append(membership, value)
			}
			if _, _, err := db.RecordMailboxGeneration(ctx, holdsAccount, pass.Mailbox, pass.UIDValidity); err != nil {
				t.Fatal(err)
			}
			commit := store.SyncPageCommit{AccountID: holdsAccount, MailboxPath: pass.Mailbox, UIDValidity: pass.UIDValidity,
				Removed: pass.Removed, Cursor: store.MailboxSyncCursor{UIDValidity: pass.UIDValidity}, Now: TimeSeconds(holdsNow)}
			for _, u := range pass.Upserts {
				rfc := "<" + u.Message + "@example.test>"
				commit.Messages = append(commit.Messages, store.IncomingMessage{UID: u.UID, ID: holdsMessageID(u.Message), FromEmail: "a@example.test",
					Subject: "Hi", Preview: "Hi", BodyText: "Hi", SmartCategory: "personal", RFCMessageID: &rfc, ThreadSubject: "hi",
					Participants: []string{"a@example.test"}, Flags: lowerList(u.Flags), SearchIdentifiers: []string{rfc}})
			}
			for _, f := range pass.Flags {
				commit.Flags = append(commit.Flags, store.FlagUpdate{UID: f.UID, Flags: f.Flags})
			}
			if _, err := db.CommitSyncPage(ctx, commit, nil); err != nil {
				t.Fatal(err)
			}
			passes = append(passes, observe(membership))
		}
		got["passes"] = passes
		compareHoldsJSON(t, got, c.Expect)
	})
}

func holdsMessageID(ref string) string { return "msg-" + ref }

func lowerList(flags []string) []string {
	out := []string{}
	for _, flag := range flags {
		out = append(out, strings.ToLower(flag))
	}
	return out
}

func lowerFlags(flags []string) string {
	list := lowerList(flags)
	sort.Strings(list)
	return strings.Join(list, " ")
}

// holdsCopies is a message's copies ("<path> <validity> <uid>", a placeholder "<path> (local)") and whether one is
// flagged; a soft-deleted message has none.
func holdsCopies(t *testing.T, db *DB, messageID string) ([]string, bool) {
	t.Helper()
	rows, err := db.db.Query(`SELECT mm.mailbox_path, mm.uid_validity, mm.uid, mm.flags FROM mailbox_messages mm
		JOIN messages m ON m.id = mm.message_id WHERE mm.message_id = ? AND m.is_deleted = 0`, messageID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	list := []string{}
	flagged := false
	for rows.Next() {
		var path, flags string
		var validity, uid int64
		if err := rows.Scan(&path, &validity, &uid, &flags); err != nil {
			t.Fatal(err)
		}
		if validity == 0 {
			list = append(list, path+" (local)")
		} else {
			list = append(list, fmt.Sprintf("%s %d %d", path, validity, uid))
		}
		flagged = flagged || isFlagged(flags)
	}
	sort.Strings(list)
	return list, flagged
}

func compareHoldsJSON(t *testing.T, got any, expect json.RawMessage) {
	t.Helper()
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	var gotValue, wantValue any
	_ = json.Unmarshal(raw, &gotValue)
	if err := json.Unmarshal(expect, &wantValue); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(gotValue, wantValue) {
		pretty := func(v any) string { out, _ := json.MarshalIndent(v, "", " "); return string(out) }
		t.Fatalf("mismatch\n got: %s\nwant: %s", pretty(gotValue), pretty(wantValue))
	}
}
