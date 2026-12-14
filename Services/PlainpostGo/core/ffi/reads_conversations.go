package ffi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// MailboxRows, a list's conversation rows a keyset page at a time, and DebugSeedMailbox, its vectors' seeding
// (client-runtime design §4.2, slice C1; core/store/sqlite/query_conversations.go).

func init() {
	registerRead(readSpec{
		Kind: api.MailboxRowsKind,
		Has:  func(r api.Request) bool { return r.MailboxRows != nil },
		Validate: func(r api.Request) error {
			q := r.MailboxRows.Query
			if after := r.MailboxRows.After; after != nil && (len(*after) < api.MailboxRowsAfterMinLength || len(*after) > api.MailboxRowsAfterMaxLength) {
				return fmt.Errorf("after is %d bytes, outside %d…%d", len(*after), api.MailboxRowsAfterMinLength, api.MailboxRowsAfterMaxLength)
			}
			if q.Limit < 1 || q.Limit > 1000 {
				return fmt.Errorf("MailboxRows' limit %d is outside 1…1000", q.Limit)
			}
			if q.List == api.MailboxQueryListSmartInbox {
				return fmt.Errorf("MailboxRows doesn't list %s (it has no conversations)", q.List)
			}
			if _, err := rowsGrouping(r.MailboxRows.Grouping, q.List); err != nil {
				return err
			}
			return checkMailboxQuery(q)
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			q := r.MailboxRows.Query
			grouping, err := rowsGrouping(r.MailboxRows.Grouping, q.List)
			if err != nil {
				return api.Result{}, err
			}
			rows, err := rowsQuery(q, grouping)
			if err != nil {
				return api.Result{}, err
			}
			page, err := db.MailboxRows(ctx, rows, deref(r.MailboxRows.After), rowsFingerprint(q, grouping))
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.ConversationRow, len(page.Rows))
			for i, row := range page.Rows {
				out[i] = conversationRow(row)
			}
			return api.Result{MailboxRowsResult: &api.MailboxRowsResult{Rows: out, Next: optional(page.Next),
				Older: olderMailState(page.Older)}}, nil
		},
	})

	registerBounds("debugSeedMailbox", func(r api.Request, b *bounds) {
		if s := r.DebugSeedMailbox; s != nil {
			b.items("messages", len(s.Messages), 0, api.DebugSeedMailboxMessagesMaxItems)
			for _, m := range s.Messages {
				b.text("messages[].id", m.ID, 1, 256)
				b.text("messages[].mailboxPath", m.MailboxPath, 1, 1024)
			}
			b.items("olderMail", len(s.OlderMail), 0, api.DebugSeedMailboxOlderMailMaxItems)
			for _, o := range s.OlderMail {
				b.text("olderMail[].accountID", o.AccountID, api.DebugSeedOlderMailAccountIDMinLength, api.DebugSeedOlderMailAccountIDMaxLength)
				b.items("olderMail[].folders", len(o.Folders), 0, api.DebugSeedOlderMailFoldersMaxItems)
				for _, f := range o.Folders {
					b.text("olderMail[].folders[].path", f.Path, api.DebugSeedOlderMailFolderPathMinLength, api.DebugSeedOlderMailFolderPathMaxLength)
					b.items("olderMail[].folders[].roots", len(f.Roots), 0, api.DebugSeedOlderMailFolderRootsMaxItems)
					for _, root := range f.Roots {
						b.text("olderMail[].folders[].roots[]", root, api.DebugSeedOlderMailFolderRootsItemMinLength,
							api.DebugSeedOlderMailFolderRootsItemMaxLength)
					}
				}
			}
			b.items("labelAssignments", len(s.LabelAssignments), 0, api.DebugSeedMailboxLabelAssignmentsMaxItems)
			for _, l := range s.LabelAssignments {
				b.text("labelAssignments[].labelID", l.LabelID, api.DebugSeedLabelLabelIDMinLength, api.DebugSeedLabelLabelIDMaxLength)
				b.items("labelAssignments[].messageIDs", len(l.MessageIDs), 0, api.DebugSeedLabelMessageIDsMaxItems)
				for _, id := range l.MessageIDs {
					b.text("labelAssignments[].messageIDs[]", id, api.DebugSeedLabelMessageIDsItemMinLength,
						api.DebugSeedLabelMessageIDsItemMaxLength)
				}
			}
		}
	})
	registerSubmit(submitSpec{Kind: api.DebugSeedMailboxKind, Has: func(r api.Request) bool { return r.DebugSeedMailbox != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			if c.config.Role != api.CoreRoleWriter || c.sync.store == nil {
				return errorResponse(api.CoreErrorCodeForbidden, "DebugSeedMailbox needs the writer core")
			}
			if ctx == nil {
				ctx = c.ctx
			}
			messages := make([]store.MailboxListMessage, len(request.DebugSeedMailbox.Messages))
			for i, m := range request.DebugSeedMailbox.Messages {
				messages[i] = store.MailboxListMessage(m)
			}
			// The older-mail state first: the messages' mailboxChanged entry then follows it.
			seeds := make([]sqlite.OlderMailSeed, len(request.DebugSeedMailbox.OlderMail))
			for i, seed := range request.DebugSeedMailbox.OlderMail {
				direct := seed.Direct != nil && *seed.Direct
				if seed.Cut == nil && !direct {
					return errorResponse(api.CoreErrorCodeInvalidRequest, "olderMail[].cut: a Sync Node account's seed needs its window's floor")
				}
				seeds[i] = sqlite.OlderMailSeed{AccountID: seed.AccountID, Direct: direct,
					NoViewPages: seed.ViewPages != nil && !*seed.ViewPages}
				if seed.Cut != nil {
					seeds[i].Cut = *seed.Cut
				}
				for _, folder := range seed.Folders {
					folderSeed := sqlite.OlderMailFolderSeed{Path: folder.Path, Roots: folder.Roots, Cut: folder.Cut,
						Exhausted: folder.Exhausted != nil && *folder.Exhausted, FailedAt: folder.FailedAt}
					if folder.View != nil {
						folderSeed.View = string(*folder.View)
					}
					seeds[i].Folders = append(seeds[i].Folders, folderSeed)
				}
			}
			if err := c.sync.store.SeedOlderMail(ctx, seeds); err != nil {
				return readFailure(ctx, err)
			}
			labels := make([]sqlite.LabelSeed, len(request.DebugSeedMailbox.LabelAssignments))
			for i, l := range request.DebugSeedMailbox.LabelAssignments {
				labels[i] = sqlite.LabelSeed{LabelID: l.LabelID, MessageIDs: l.MessageIDs}
			}
			last, err := c.sync.store.SeedMailboxLabels(ctx, messages, labels, float64(time.Now().UnixNano())/1e9)
			if err != nil {
				return readFailure(ctx, err)
			}
			return okResponse(api.Result{DebugSeedMailboxResult: &api.DebugSeedMailboxResult{LastSeq: last}})
		},
	})
}

// rowsQuery is q as the store's MailboxRows query (q.Limit rows a page).
func rowsQuery(q api.MailboxQuery, grouping sqlite.Grouping) (sqlite.RowsQuery, error) {
	rows := sqlite.RowsQuery{Limit: int(q.Limit), Grouping: grouping}
	if q.List == api.MailboxQueryListSplit {
		split, err := splitQuery(q)
		if err != nil {
			return sqlite.RowsQuery{}, err
		}
		rows.Split = &split
		return rows, nil
	}
	list, err := mailboxQuery(q)
	if err != nil {
		return sqlite.RowsQuery{}, err
	}
	rows.List = list
	if q.Triage != nil {
		tc := triageContext(*q.Triage)
		rows.Triage = &tc
	}
	return rows, nil
}

// olderMailState is a list's older mail on the wire (nil: none to load).
func olderMailState(older *sqlite.OlderMail) *api.OlderMail {
	if older == nil {
		return nil
	}
	if older.Failed {
		retryAfter := older.RetryAfter
		return &api.OlderMail{State: api.OlderMailStateFailed, RetryAfter: &retryAfter}
	}
	return &api.OlderMail{State: api.OlderMailStateAvailable}
}

// mailboxRow is a store row on the wire.
func conversationRow(r sqlite.ConversationRow) api.ConversationRow {
	m := r.Newest
	return api.ConversationRow{
		ID: m.ID, ThreadID: m.ThreadID, AccountID: m.AccountID, Sender: m.From, SenderDisplayName: m.FromDisplayName,
		Subject: m.Subject, Preview: m.Preview, Category: m.SmartCategory, SmartPriority: m.SmartPriority,
		RequiresAction: m.SmartRequiresAction, SmartConfidence: m.SmartConfidence, IsUnread: r.Unread,
		IsPinned: r.Pinned, HasEffectiveLabels: r.HasLabels, LabelTitles: nonNil(r.Labels), SentAt: m.SentAt,
		IsFlagged: m.IsFlagged, ReturnedReminderAt: r.ReturnedReminderAt, ThreadMessageCount: int64(r.Count),
	}
}

// rowsGrouping is a MailboxRows request's grouping (issue 97), for the lists that take it: by message the date lists
// mailbox, folder, flagged and sent, and an Inbox split tab; by newest the same date lists. Absent is conversation.
func rowsGrouping(g *api.MailboxRowsGrouping, list api.MailboxQueryList) (sqlite.Grouping, error) {
	dated := list == api.MailboxQueryListMailbox || list == api.MailboxQueryListFolder ||
		list == api.MailboxQueryListFlagged || list == api.MailboxQueryListSent
	switch {
	case g == nil || *g == api.MailboxRowsGroupingConversation:
		return sqlite.GroupConversations, nil
	case *g == api.MailboxRowsGroupingMessage && (dated || list == api.MailboxQueryListSplit):
		return sqlite.GroupMessages, nil
	case *g == api.MailboxRowsGroupingNewest && dated:
		return sqlite.GroupNewest, nil
	}
	return 0, invalidRead(fmt.Sprintf("list %s isn't read by %s", list, *g))
}

// rowsFingerprint names a MailboxRows query for its cursors: the query without its page size and the triage
// context's clock (a later page may ask for more rows, and the host's now moves between pages), and the grouping
// unless it is conversation (whose cursors predate it).
func rowsFingerprint(q api.MailboxQuery, grouping sqlite.Grouping) string {
	q.Limit = 0
	if q.Triage != nil {
		triage := *q.Triage
		triage.Now = 0
		q.Triage = &triage
	}
	switch grouping {
	case sqlite.GroupMessages:
		return cursorDigest("MailboxRows|message", q)
	case sqlite.GroupNewest:
		return cursorDigest("MailboxRows|newest", q)
	}
	return cursorDigest("MailboxRows", q)
}

// messagesFingerprint names a MessagesQuery for its cursors: its filter, order and bodies.
func messagesFingerprint(q api.MessagesQuery) string {
	q.Limit, q.After, q.MaxBytes = 0, nil, nil // issue 91: a caller may change the budget between pages
	return cursorDigest("MessagesQuery", q)
}

func cursorDigest(kind string, value any) string {
	data, err := json.Marshal(value)
	if err != nil { // the generated types always encode
		panic(err)
	}
	sum := sha256.Sum256(append([]byte(kind+"|"), data...))
	return hex.EncodeToString(sum[:])
}

// staleCursor answers a cursor the store can't continue (sqlite.ErrStaleCursor).
func staleCursor(err error) (api.ResponseEnvelope, bool) {
	if !errors.Is(err, sqlite.ErrStaleCursor) {
		return api.ResponseEnvelope{}, false
	}
	return errorResponse(api.CoreErrorCodeStaleCursor, "the cursor is stale: read the first page again"), true
}
