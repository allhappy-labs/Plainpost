package ffi

import (
	"context"
	"errors"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// A message's thread and parts (P4-e1): ThreadDetail, MessageAccount, ReadThread and MessageAttachments.

func init() {
	registerRead(readSpec{
		Kind: api.ThreadDetailKind,
		Has:  func(r api.Request) bool { return r.ThreadDetail != nil },
		Validate: func(r api.Request) error {
			return errors.Join(checkReadFilter("scope", r.ThreadDetail.Scope),
				checkReadLength("messageID", r.ThreadDetail.MessageID, api.ThreadDetailMessageIDMaxLength))
		},
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			rows, drafts, err := db.ThreadDetailWithDrafts(ctx, r.ThreadDetail.MessageID, accountFilter(r.ThreadDetail.Scope))
			if err != nil {
				return api.Result{}, err
			}
			messages := make([]api.MessageSummary, len(rows))
			for i, row := range rows {
				messages[i] = messageSummary(row)
			}
			offered := make([]api.ThreadDraft, len(drafts))
			for i, draft := range drafts {
				offered[i] = api.ThreadDraft{Message: messageSummary(draft.Message), AccountID: draft.AccountID,
					MailboxPath: draft.MailboxPath, UID: draft.UID, DraftID: draft.DraftID}
			}
			return api.Result{ThreadDetailResult: &api.ThreadDetailResult{Messages: messages, Drafts: offered}}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.MessageAccountKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.MessageAccount != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			account, found, err := db.MessageAccountID(ctx, r.MessageAccount.MessageID)
			if err != nil {
				return api.Result{}, err
			}
			result := api.MessageAccountResult{}
			if found {
				result.AccountID = &account
			}
			return api.Result{MessageAccountResult: &result}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.ReadThreadKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.ReadThread != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			thread, err := db.Thread(ctx, r.ReadThread.ThreadID)
			if err != nil {
				return api.Result{}, err
			}
			result := api.ReadThreadResult{}
			if thread != nil {
				result.Thread = &api.MailThread{ID: thread.ID, AccountID: thread.AccountID,
					SubjectNormalized: thread.SubjectNormalized, ParticipantEmails: nonNil(thread.ParticipantEmails)}
			}
			return api.Result{ReadThreadResult: &result}, nil
		},
	})
	registerRead(readSpec{
		Kind:        api.MessageAttachmentsKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.MessageAttachments != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			rows, err := db.MessageAttachments(ctx, r.MessageAttachments.MessageID)
			if err != nil {
				return api.Result{}, err
			}
			attachments := make([]api.AttachmentMetadata, len(rows))
			for i, row := range rows {
				attachments[i] = api.AttachmentMetadata{PartPath: row.PartPath, Filename: row.Filename, MimeType: row.MIMEType,
					ByteCount: row.ByteCount, Sha256: row.SHA256, ContentID: row.ContentID, Pending: pendingFlag(row.Pending)}
			}
			return api.Result{MessageAttachmentsResult: &api.MessageAttachmentsResult{Attachments: attachments}}, nil
		},
	})
}

func messageSummary(m store.MessageSummary) api.MessageSummary {
	out := api.MessageSummary{ID: m.ID, ThreadID: m.ThreadID, From: m.From, FromDisplayName: m.FromDisplayName,
		Subject: m.Subject, Preview: m.Preview, Body: m.Body, BodyHTML: m.BodyHTML, SmartCategory: m.SmartCategory,
		Labels: nonNil(m.Labels), IsSeen: m.IsSeen, IsFlagged: m.IsFlagged, Bcc: nonNil(m.Bcc),
		MailboxPath: m.MailboxPath, IsDeleted: m.IsDeleted, SentAt: m.SentAt, RfcMessageID: m.RFCMessageID,
		InReplyTo: m.InReplyTo, References: nonNil(m.References), ReplyTo: m.ReplyTo, To: nonNil(m.To), Cc: nonNil(m.Cc),
		ConversationKey: m.ConversationKey}
	if u := m.ListUnsubscribe; u != nil {
		out.ListUnsubscribe = &api.ListUnsubscribe{HTTPSURL: u.HTTPSURL, Mailto: u.Mailto, OneClick: u.OneClick}
	}
	return out
}
