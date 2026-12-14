package ffi

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// The Rows requests (phase 5 plan, P5-r1): Messages, MessagesQuery, Threads, Memberships, AttachmentBytes,
// InlineImageParts, SeenIntents, MessageCounts, NotificationMessages and MessageArrivals, over core/store/sqlite's
// query_rows.go. The Swift store's message, thread, membership, attachment, seen and count reads call them through
// its read seam (SQLiteMailStore.coreReads()).

func init() {
	registerRead(readSpec{
		Kind:        api.MessagesKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.Messages.Ids)) },
		Has:         func(r api.Request) bool { return r.Messages != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			m := r.Messages
			if m.MaxBytes == nil && m.After == nil {
				rows, err := db.Messages(ctx, m.Ids, bodies(m.Bodies))
				if err != nil {
					return api.Result{}, err
				}
				return api.Result{MessagesResult: &api.MessagesResult{Messages: messageSummaries(rows)}}, nil
			}
			// Issue 91: a page under maxBytes, continued by after (the reply bound's default without maxBytes).
			budget := sqlite.PageBudget{MaxBytes: defaultPageBudget(ctx), Refs: m.MaxBytes != nil && bodies(m.Bodies)}
			if m.MaxBytes != nil {
				budget.MaxBytes = *m.MaxBytes
			}
			rows, next, refs, err := db.MessagesPageByIDs(ctx, m.Ids, bodies(m.Bodies), budget, deref(m.After),
				messagesIDsFingerprint(*m))
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{MessagesResult: &api.MessagesResult{Messages: messageSummaries(rows), Next: optional(next),
				BodyRefs: messageBodyRefs(rows, refs)}}, nil
		},
	})
	registerRead(readSpec{
		Kind:     api.MessagesQueryKind,
		Has:      func(r api.Request) bool { return r.MessagesQuery != nil },
		Validate: func(r api.Request) error { _, err := messagesFilter(r.MessagesQuery.Filter); return err },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			q := r.MessagesQuery
			filter, _ := messagesFilter(q.Filter)
			// Issue 91: a page with bodies stops at maxBytes, else at the reply bound's default share; with maxBytes a
			// part that can't fit comes by reference.
			var budget sqlite.PageBudget
			switch {
			case q.MaxBytes != nil:
				budget = sqlite.PageBudget{MaxBytes: *q.MaxBytes, Refs: bodies(q.Bodies)}
			case bodies(q.Bodies):
				budget = sqlite.PageBudget{MaxBytes: defaultPageBudget(ctx)}
			}
			rows, next, refs, err := db.MessagesPage(ctx, filter, sqlite.MessagesOrder(q.Order), int(q.Limit), bodies(q.Bodies),
				deref(q.After), messagesFingerprint(*q), budget)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{MessagesResult: &api.MessagesResult{Messages: messageSummaries(rows), Next: optional(next),
				BodyRefs: messageBodyRefs(rows, refs)}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.ThreadsKind,
		Has:  func(r api.Request) bool { return r.Threads != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, _ api.Request) (api.Result, error) {
			threads, err := db.Threads(ctx)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.MailThread, len(threads))
			for i, t := range threads {
				out[i] = api.MailThread{ID: t.ID, AccountID: t.AccountID, SubjectNormalized: t.SubjectNormalized,
					ParticipantEmails: nonNil(t.ParticipantEmails)}
			}
			return api.Result{ThreadsResult: &api.ThreadsResult{Threads: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:     api.MembershipsKind,
		Has:      func(r api.Request) bool { return r.Memberships != nil },
		Validate: func(r api.Request) error { _, err := membershipQuery(*r.Memberships); return err },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			q, _ := membershipQuery(*r.Memberships)
			rows, err := db.Memberships(ctx, q)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.MailboxMembership, len(rows))
			for i, m := range rows {
				out[i] = api.MailboxMembership{AccountID: m.AccountID, MailboxPath: m.MailboxPath,
					UIDValidity: m.UIDValidity, UID: m.UID, MessageID: m.MessageID}
			}
			return api.Result{MembershipsResult: &api.MembershipsResult{Memberships: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.AttachmentBytesKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.AttachmentBytes != nil },
		Validate:    func(r api.Request) error { return checkDestination(r.AttachmentBytes.Destination) },
		AnswerFiles: func(c *core, ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			a := r.AttachmentBytes
			data, found, err := db.AttachmentBytes(ctx, a.MessageID, a.PartPath, a.Offset, a.Length)
			if err != nil || !found {
				return api.Result{AttachmentBytesResult: &api.AttachmentBytesResult{}}, err
			}
			// Client-runtime C2: into the host's file, one read of the range (SQLite loads a blob whole for substr,
			// so reading it a chunk at a time loads it once per chunk), with nothing in the core's tmp directory.
			if a.Destination != nil {
				if err := writeDestination(*a.Destination, data); err != nil {
					return api.Result{}, err
				}
				count := int64(len(data))
				return api.Result{AttachmentBytesResult: &api.AttachmentBytesResult{ByteCount: &count}}, nil
			}
			bytes, err := c.handOver(data)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{AttachmentBytesResult: &api.AttachmentBytesResult{Bytes: &bytes}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.InlineImagePartsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.InlineImageParts != nil },
		AnswerFiles: func(c *core, ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			parts, err := db.InlineImageParts(ctx, r.InlineImageParts.MessageID, r.InlineImageParts.MaximumBytes)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.InlineImagePart, len(parts))
			for i, p := range parts {
				bytes, err := c.handOver(p.Data)
				if err != nil {
					c.removeHandedOver(out[:i])
					return api.Result{}, err
				}
				out[i] = api.InlineImagePart{ContentID: p.ContentID, Filename: p.Filename, MimeType: p.MIMEType, Bytes: bytes,
					Pending: pendingFlag(p.Pending)}
			}
			return api.Result{InlineImagePartsResult: &api.InlineImagePartsResult{Parts: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.SeenIntentsKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.SeenIntents.MessageIDs)) },
		Has:         func(r api.Request) bool { return r.SeenIntents != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			intents, err := db.SeenIntents(ctx, r.SeenIntents.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.SeenIntent, len(intents))
			for i, s := range intents {
				out[i] = api.SeenIntent{MessageID: s.MessageID, DesiredSeen: s.Desired}
			}
			return api.Result{SeenIntentsResult: &api.SeenIntentsResult{Intents: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind: api.MessageCountsKind,
		Has:  func(r api.Request) bool { return r.MessageCounts != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			active, perAccount, err := db.MessageCounts(ctx, r.MessageCounts.AccountIDs)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.AccountMessageCount, len(r.MessageCounts.AccountIDs))
			for i, accountID := range r.MessageCounts.AccountIDs {
				out[i] = api.AccountMessageCount{AccountID: accountID, Active: int64(perAccount[i])}
			}
			return api.Result{MessageCountsResult: &api.MessageCountsResult{Active: int64(active), Accounts: out}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.NotificationMessagesKind,
		Uncancelled: func(r api.Request) bool { return r.NotificationMessages.Accounts.All },
		Has:         func(r api.Request) bool { return r.NotificationMessages != nil },
		Validate:    func(r api.Request) error { return checkReadFilter("accounts", r.NotificationMessages.Accounts) },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			n := r.NotificationMessages
			ids, err := db.NotificationMessageIDs(ctx, accountFilter(n.Accounts), n.After, int(n.Limit))
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{NotificationMessagesResult: &api.NotificationMessagesResult{MessageIDs: ids}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.MessageArrivalsKind,
		Uncancelled: func(r api.Request) bool { return fewItems(len(r.MessageArrivals.MessageIDs)) },
		Has:         func(r api.Request) bool { return r.MessageArrivals != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			arrivals, err := db.MessageArrivals(ctx, r.MessageArrivals.MessageIDs)
			if err != nil {
				return api.Result{}, err
			}
			out := make([]api.MessageArrival, len(arrivals))
			for i, a := range arrivals {
				out[i] = api.MessageArrival{MessageID: a.MessageID, AccountID: a.AccountID, ArrivedAt: a.ArrivedAt}
			}
			return api.Result{MessageArrivalsResult: &api.MessageArrivalsResult{Arrivals: out}}, nil
		},
	})
}

// defaultPageBudget is a body page's budget without maxBytes (issue 91): three quarters of the reply bound, so the
// page's own encoding and the envelope stay under it; 0 (no budget) for a read that doesn't answer the host.
func defaultPageBudget(ctx context.Context) int64 {
	bound, ok := store.ReplyBound(ctx)
	if !ok {
		return 0
	}
	return bound / 4 * 3
}

// messageBodyRefs are refs as MessagesResult.bodyRefs, in rows' order; nil when there are none.
func messageBodyRefs(rows []store.MessageSummary, refs map[string]sqlite.BodyRefs) []api.MessageBodyRef {
	var out []api.MessageBodyRef
	for _, m := range rows {
		r, ok := refs[m.ID]
		if !ok || (!r.Plain && !r.HTML) {
			continue
		}
		ref := api.MessageBodyRef{MessageID: m.ID}
		if r.Plain {
			ref.Parts = append(ref.Parts, api.BodyPartPlain)
		}
		if r.HTML {
			ref.Parts = append(ref.Parts, api.BodyPartHtml)
		}
		out = append(out, ref)
	}
	return out
}

// messagesIDsFingerprint is a budgeted Messages request's cursor fingerprint: its ids (as a set) and bodies.
func messagesIDsFingerprint(m api.Messages) string {
	ids := slices.Clone(m.Ids)
	slices.Sort(ids)
	return cursorDigest("Messages", struct {
		Ids    []string `json:"ids"`
		Bodies bool     `json:"bodies"`
	}{slices.Compact(ids), bodies(m.Bodies)})
}

func messageSummaries(rows []store.MessageSummary) []api.MessageSummary {
	out := make([]api.MessageSummary, len(rows))
	for i, row := range rows {
		out[i] = messageSummary(row)
	}
	return out
}

// needs refuses a member a kind doesn't read, and one it needs that is absent.
type needs struct {
	kind     string
	problems []error
}

func (n *needs) member(name string, present, needed bool) {
	switch {
	case needed && !present:
		n.problems = append(n.problems, fmt.Errorf("%s needs %s", n.kind, name))
	case !needed && present:
		n.problems = append(n.problems, fmt.Errorf("%s doesn't read %s", n.kind, name))
	}
}

func (n *needs) err() error {
	if len(n.problems) == 0 {
		return nil
	}
	return invalidRead(errors.Join(n.problems...).Error())
}

// messagesFilter checks a filter's members against its kind and maps it.
func messagesFilter(f api.MessagesFilter) (sqlite.MessagesFilter, error) {
	n := needs{kind: "filter " + string(f.Kind)}
	if f.Kind != api.MessagesFilterKindAttachmentsFrom && (f.Sender != nil || f.AccountIDs != nil) {
		return sqlite.MessagesFilter{}, invalidRead("filter " + string(f.Kind) + " reads no sender or accountIDs")
	}
	account, thread, path, rfc := false, false, false, false
	optionalAccount := false
	switch f.Kind {
	case api.MessagesFilterKindAll:
	case api.MessagesFilterKindAccount:
		account = true
	case api.MessagesFilterKindThread:
		thread, optionalAccount = true, true
	case api.MessagesFilterKindMailbox:
		path, optionalAccount = true, true
	case api.MessagesFilterKindRfcMessageID:
		account, rfc = true, true
	case api.MessagesFilterKindOwned, api.MessagesFilterKindConversation, api.MessagesFilterKindKnowledge:
		return aiMessagesFilter(f) // reads_ai.go (P5-r6)
	case api.MessagesFilterKindAttachmentsFrom:
		return listsMessagesFilter(f) // reads_lists.go (P5-r2)
	default:
		return sqlite.MessagesFilter{}, invalidRead("filter kind " + string(f.Kind) + " is unknown")
	}
	if !optionalAccount {
		n.member("accountID", f.AccountID != nil, account)
	}
	n.member("threadID", f.ThreadID != nil, thread)
	n.member("path", f.Path != nil, path)
	n.member("rfcMessageID", f.RfcMessageID != nil, rfc)
	n.member("conversationKey", f.ConversationKey != nil, false)
	n.member("knowledge", f.Knowledge != nil, false)
	return sqlite.MessagesFilter{Kind: sqlite.MessagesFilterKind(f.Kind), AccountID: deref(f.AccountID),
		ThreadID: deref(f.ThreadID), Path: deref(f.Path), RFCMessageID: deref(f.RfcMessageID)}, n.err()
}

// membershipQuery checks a Memberships request's members against its pick and maps it.
func membershipQuery(m api.Memberships) (sqlite.MembershipQuery, error) {
	n := needs{kind: "pick " + string(m.Pick)}
	var message, account, path, validity, uid bool
	optionalPathAndUID := false
	switch m.Pick {
	case api.MembershipsPickCopies, api.MembershipsPickFirst:
		message = true
	case api.MembershipsPickAction:
		message, optionalPathAndUID = true, true
	case api.MembershipsPickAccount, api.MembershipsPickInbox:
		message, account = true, true
	case api.MembershipsPickExact, api.MembershipsPickDuplicates:
		message, account, path, validity, uid = true, true, true, true, true
	case api.MembershipsPickMailbox:
		account, path, validity = true, true, true
	default:
		return sqlite.MembershipQuery{}, invalidRead("pick " + string(m.Pick) + " is unknown")
	}
	n.member("messageID", m.MessageID != nil, message)
	n.member("accountID", m.AccountID != nil, account)
	n.member("uidValidity", m.UIDValidity != nil, validity)
	if optionalPathAndUID {
		if m.UID != nil && m.MailboxPath == nil {
			n.problems = append(n.problems, errors.New("pick action reads uid only with mailboxPath"))
		}
	} else {
		n.member("mailboxPath", m.MailboxPath != nil, path)
		n.member("uid", m.UID != nil, uid)
	}
	q := sqlite.MembershipQuery{Pick: sqlite.MembershipPick(m.Pick), MessageID: deref(m.MessageID),
		AccountID: deref(m.AccountID), MailboxPath: deref(m.MailboxPath), HasPath: m.MailboxPath != nil,
		HasUID: m.UID != nil}
	if m.UIDValidity != nil {
		q.UIDValidity = *m.UIDValidity
	}
	if m.UID != nil {
		q.UID = *m.UID
	}
	return q, n.err()
}

// inlineBytesMaximum is the most bytes coreBytes.inlineBase64 carries; larger ones go through a tmp file.
const inlineBytesMaximum = 64 << 10

// handOver gives the host data: inline up to 64 KiB, else in a new file directly inside <dataDir>/tmp/, named
// <role>-<random>.bin (prepareTmpDir's prefix, so a file the host never read goes at a later open), which the host
// reads and deletes.
func (c *core) handOver(data []byte) (api.CoreBytes, error) {
	if len(data) <= inlineBytesMaximum {
		encoded := base64.StdEncoding.EncodeToString(data)
		return api.CoreBytes{InlineBase64: &encoded}, nil
	}
	tmp := filepath.Join(filepath.Clean(c.config.DataDir), TmpDirName)
	if err := os.Mkdir(tmp, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return api.CoreBytes{}, fmt.Errorf("core bytes: %w", err)
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return api.CoreBytes{}, fmt.Errorf("core bytes: %w", err)
	}
	path := filepath.Join(tmp, string(c.config.Role)+"-"+hex.EncodeToString(random[:])+".bin")
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return api.CoreBytes{}, fmt.Errorf("core bytes: %w", err)
	}
	_, writeErr := file.Write(data)
	closeErr := file.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(path)
		return api.CoreBytes{}, fmt.Errorf("core bytes: %w", err)
	}
	return api.CoreBytes{Path: &path}, nil
}

// removeHandedOver deletes the files of parts already handed over when a later part fails.
func (c *core) removeHandedOver(parts []api.InlineImagePart) {
	for _, p := range parts {
		if p.Bytes.Path != nil {
			_ = os.Remove(*p.Bytes.Path)
		}
	}
}

// pendingFlag is a part's `pending` member: true for a part whose bytes wait for their download (issue #60), absent
// otherwise.
func pendingFlag(pending bool) *bool {
	if !pending {
		return nil
	}
	return &pending
}
