package ffi

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/api"
	"github.com/allhappy-labs/plainpost/services/core/store"
	"github.com/allhappy-labs/plainpost/services/core/store/sqlite"
)

// Opening a conversation (client-runtime C2, issue 32): ConversationOpen answers in one read what ThreadDetail and
// MessageAccount, ReadThread, MailSources and MessageAttachments per message answered (3 + 3N calls), with each body
// inline up to a limit; MessageBody reads a larger one, inline, as a tmp file, or into a file the host names.
// AttachmentBytes' destination (reads_rows.go) writes an attachment the same way. DebugSeedConversation seeds the
// vectors' conversations.

// defaultInlineBodyBytes is ConversationOpen's inline limit when the request names none.
const defaultInlineBodyBytes = 64 << 10

func init() {
	registerBounds("conversationOpen", func(r api.Request, b *bounds) {
		if o := r.ConversationOpen; o != nil {
			b.atMost("messageID", o.MessageID, api.ConversationOpenMessageIDMaxLength)
			stringsBounds(b, "scope.ids", o.Scope.Ids, api.AccountFilterIdsMaxItems, api.AccountFilterIdsItemMaxLength)
			b.optionalNumber("inlineBodyBytes", o.InlineBodyBytes, api.ConversationOpenInlineBodyBytesMinimum,
				api.ConversationOpenInlineBodyBytesMaximum)
			b.optionalNumber("maxBytes", o.MaxBytes, api.ConversationOpenMaxBytesMinimum, api.ConversationOpenMaxBytesMaximum)
			b.optionalNumber("inlineNewest", o.InlineNewest, api.ConversationOpenInlineNewestMinimum,
				api.ConversationOpenInlineNewestMaximum)
		}
	})
	registerRead(readSpec{
		Kind: api.ConversationOpenKind,
		Has:  func(r api.Request) bool { return r.ConversationOpen != nil },
		Answer: func(ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			o := r.ConversationOpen
			limit := int64(defaultInlineBodyBytes)
			if o.InlineBodyBytes != nil {
				limit = *o.InlineBodyBytes
			}
			budget := sqlite.NoOpenBudget
			if o.MaxBytes != nil {
				budget.MaxBytes = *o.MaxBytes
			}
			if o.InlineNewest != nil {
				budget.Newest = int(*o.InlineNewest)
			}
			open, err := db.ConversationOpen(ctx, o.MessageID, accountFilter(o.Scope), limit, budget)
			if err != nil {
				return api.Result{}, err
			}
			return api.Result{ConversationOpenResult: conversationOpenResult(open)}, nil
		},
	})
	registerBounds("messageBody", func(r api.Request, b *bounds) {
		if m := r.MessageBody; m != nil {
			b.atMost("messageID", m.MessageID, api.MessageBodyMessageIDMaxLength)
			b.optionalText("destination", m.Destination, api.MessageBodyDestinationMinLength, api.MessageBodyDestinationMaxLength)
		}
	})
	registerRead(readSpec{
		Kind:        api.MessageBodyKind,
		Uncancelled: always,
		Has:         func(r api.Request) bool { return r.MessageBody != nil },
		Validate:    func(r api.Request) error { return checkDestination(r.MessageBody.Destination) },
		AnswerFiles: func(c *core, ctx context.Context, db *sqlite.DB, r api.Request) (api.Result, error) {
			m := r.MessageBody
			text, found, has, err := db.MessageBodyPart(ctx, m.MessageID, m.Part == api.BodyPartHtml)
			if err != nil {
				return api.Result{}, err
			}
			if !found {
				return api.Result{}, notFound("no stored message " + m.MessageID)
			}
			result := &api.MessageBodyResult{}
			if !has {
				return api.Result{MessageBodyResult: result}, nil
			}
			result.ByteCount = int64(len(text))
			if m.Destination != nil {
				if err := writeDestination(*m.Destination, []byte(text)); err != nil {
					return api.Result{}, err
				}
				return api.Result{MessageBodyResult: result}, nil
			}
			bytes, err := c.handOver([]byte(text))
			if err != nil {
				return api.Result{}, err
			}
			result.Bytes = &bytes
			return api.Result{MessageBodyResult: result}, nil
		},
	})

	registerBounds("debugSeedConversation", func(r api.Request, b *bounds) {
		if s := r.DebugSeedConversation; s != nil {
			b.items("messages", len(s.Messages), api.DebugSeedConversationMessagesMinItems, api.DebugSeedConversationMessagesMaxItems)
			b.items("drafts", len(s.Drafts), 0, api.DebugSeedConversationDraftsMaxItems)
			for _, m := range s.Messages {
				b.text("messages[].id", m.ID, api.SeedConversationMessageIDMinLength, api.SeedConversationMessageIDMaxLength)
				b.text("messages[].threadID", m.ThreadID, api.SeedConversationMessageThreadIDMinLength,
					api.SeedConversationMessageThreadIDMaxLength)
				b.optionalText("messages[].accountID", m.AccountID, api.SeedConversationMessageAccountIDMinLength,
					api.SeedConversationMessageAccountIDMaxLength)
				b.items("messages[].attachments", len(m.Attachments), 0, api.SeedConversationMessageAttachmentsMaxItems)
				for _, a := range m.Attachments {
					b.number("messages[].attachments[].byteCount", a.ByteCount, api.AttachmentMetadataByteCountMinimum,
						math.MaxInt64)
				}
			}
			for _, d := range s.Drafts {
				b.text("drafts[].id", d.ID, api.SeedConversationDraftIDMinLength, api.SeedConversationDraftIDMaxLength)
				b.items("drafts[].to", len(d.To), 0, api.SeedConversationDraftToMaxItems)
			}
		}
	})
	registerSubmit(submitSpec{Kind: api.DebugSeedConversationKind, Has: func(r api.Request) bool { return r.DebugSeedConversation != nil },
		DebugOnly: true,
		Answer: func(c *core, ctx context.Context, request api.Request, submitted bool) api.ResponseEnvelope {
			defer c.useStore()()
			if c.config.Role != api.CoreRoleWriter || c.sync.store == nil {
				return errorResponse(api.CoreErrorCodeForbidden, "DebugSeedConversation needs the writer core")
			}
			if ctx == nil {
				ctx = c.ctx
			}
			seed := request.DebugSeedConversation
			messages := make([]sqlite.SeedConversationMessage, len(seed.Messages))
			for i, m := range seed.Messages {
				account := "acct"
				if m.AccountID != nil {
					account = *m.AccountID
				}
				attachments := make([]store.AttachmentMetadata, len(m.Attachments))
				for j, a := range m.Attachments {
					attachments[j] = store.AttachmentMetadata{PartPath: a.PartPath, Filename: a.Filename, MIMEType: a.MimeType,
						ByteCount: a.ByteCount, SHA256: a.Sha256, ContentID: a.ContentID}
				}
				messages[i] = sqlite.SeedConversationMessage{ID: m.ID, ThreadID: m.ThreadID, AccountID: account, Body: m.Body,
					BodyHTML: m.BodyHTML, SentAt: m.SentAt, Attachments: attachments}
			}
			drafts := make([]sqlite.SeedConversationDraft, len(seed.Drafts))
			for i, d := range seed.Drafts {
				drafts[i] = sqlite.SeedConversationDraft{ID: d.ID, To: d.To, BodyText: d.BodyText}
			}
			last, err := c.sync.store.SeedConversation(ctx, messages, drafts, float64(time.Now().UnixNano())/1e9)
			if err != nil {
				return readFailure(ctx, err)
			}
			return okResponse(api.Result{DebugSeedConversationResult: &api.DebugSeedConversationResult{LastSeq: last}})
		},
	})
}

func conversationOpenResult(open sqlite.OpenedConversation) *api.ConversationOpenResult {
	result := &api.ConversationOpenResult{AccountID: open.Owner, Messages: make([]api.OpenedMessage, len(open.Messages)),
		Drafts: make([]api.ThreadDraft, len(open.Drafts))}
	if open.Owner != nil {
		generation := open.Generation
		result.SourceGeneration = &generation
	}
	if t := open.Thread; t != nil {
		result.Thread = &api.MailThread{ID: t.ID, AccountID: t.AccountID, SubjectNormalized: t.SubjectNormalized,
			ParticipantEmails: nonNil(t.ParticipantEmails)}
	}
	if open.Anchor != "" {
		anchor := open.Anchor
		result.Anchor, result.KeySet = &anchor, open.KeySet
	}
	for i, m := range open.Messages {
		attachments := make([]api.AttachmentMetadata, len(m.Attachments))
		for j, a := range m.Attachments {
			attachments[j] = api.AttachmentMetadata{PartPath: a.PartPath, Filename: a.Filename, MimeType: a.MIMEType,
				ByteCount: a.ByteCount, Sha256: a.SHA256, ContentID: a.ContentID, Pending: pendingFlag(a.Pending)}
		}
		opened := api.OpenedMessage{Message: messageSummary(m.Summary), Attachments: attachments}
		if m.Refs.Plain {
			opened.BodyRefs = append(opened.BodyRefs, api.BodyPartPlain)
		}
		if m.Refs.HTML {
			opened.BodyRefs = append(opened.BodyRefs, api.BodyPartHtml)
		}
		result.Messages[i] = opened
	}
	for i, draft := range open.Drafts {
		result.Drafts[i] = api.ThreadDraft{Message: messageSummary(draft.Message), AccountID: draft.AccountID,
			MailboxPath: draft.MailboxPath, UID: draft.UID, DraftID: draft.DraftID}
	}
	return result
}

// notFoundError is a read of something the store doesn't have (not_found).
type notFoundError string

func (e notFoundError) Error() string { return string(e) }

func (e notFoundError) response() api.ResponseEnvelope {
	return errorResponse(api.CoreErrorCodeNotFound, string(e))
}

func notFound(message string) error { return notFoundError(message) }

// checkDestination refuses a destination that isn't a clean absolute file path (invalid_request).
func checkDestination(destination *string) error {
	if destination == nil {
		return nil
	}
	if !filepath.IsAbs(*destination) || filepath.Clean(*destination) != *destination {
		return invalidRead("destination must be a clean absolute file path")
	}
	return nil
}

// writeDestination writes data to a temporary file beside destination (0600), then renames it into place; nothing
// is left behind on a failure (as NodeAttachmentFetch places a download).
func writeDestination(destination string, data []byte) error {
	file, err := os.CreateTemp(filepath.Dir(destination), ".pp-bytes-*")
	if err != nil {
		return fmt.Errorf("writing the destination: %w", err)
	}
	temp := file.Name()
	_, writeErr := file.Write(data)
	err = errors.Join(writeErr, file.Chmod(0o600), file.Sync(), file.Close())
	if err == nil {
		err = os.Rename(temp, destination)
	}
	if err != nil {
		_ = os.Remove(temp)
		return fmt.Errorf("writing the destination: %w", err)
	}
	return nil
}
