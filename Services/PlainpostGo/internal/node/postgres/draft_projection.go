package postgres

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// draftRecord is the one conversion boundary between the structured draft
// model and PostgreSQL's JSONB columns. Keeping it here prevents delimiter
// strings, ad-hoc JSON, and field-by-field conversion drift across CAS paths.
type draftRecord struct {
	ID                    mail.DraftID
	Revision              uint64
	Subject               string
	Body                  string
	UpdatedAt             time.Time
	LogicalMailbox        []byte
	From                  string
	To                    string
	CC                    string
	BCC                   string
	MarkdownBody          *string
	RFCMessageID          *string
	RFC5322               []byte
	ContentDigest         []byte
	SourceThread          *string
	InReplyTo             string
	References            string
	ProviderID            *string
	ProviderEpoch         *uint64
	ProviderRawID         *string
	PreviousProviderID    *string
	PreviousProviderEpoch *uint64
	PreviousProviderRawID *string
	SyncState             string
	DeletedAt             *time.Time
	Attachments           string
	// The sealed columns (0077). A sealed row holds '' or NULL in the
	// plaintext column beside its envelope; RFC5322Bytes is the sealed RFC
	// 5322 plaintext size.
	BodySealed     []byte
	MarkdownSealed []byte
	RFC5322Sealed  []byte
	RFC5322Bytes   *int64
}

// draftColumns is the select list draftRecord.scanTargets reads.
const draftColumns = "id,revision,subject,body,updated_at,logical_mailbox,from_addresses::text,to_addresses::text,cc_addresses::text,bcc_addresses::text,markdown_body,rfc_message_id,rfc5322,content_digest,source_thread_id,in_reply_to::text,message_references::text,provider_mailbox_id,provider_epoch,provider_raw_id,previous_provider_mailbox_id,previous_provider_epoch,previous_provider_raw_id,provider_sync_state,deleted_at,attachments::text,body_sealed,markdown_body_sealed,rfc5322_sealed,rfc5322_bytes"

func (record *draftRecord) scanTargets() []any {
	return []any{&record.ID, &record.Revision, &record.Subject, &record.Body, &record.UpdatedAt, &record.LogicalMailbox, &record.From, &record.To, &record.CC, &record.BCC, &record.MarkdownBody, &record.RFCMessageID, &record.RFC5322, &record.ContentDigest, &record.SourceThread, &record.InReplyTo, &record.References, &record.ProviderID, &record.ProviderEpoch, &record.ProviderRawID, &record.PreviousProviderID, &record.PreviousProviderEpoch, &record.PreviousProviderRawID, &record.SyncState, &record.DeletedAt, &record.Attachments, &record.BodySealed, &record.MarkdownSealed, &record.RFC5322Sealed, &record.RFC5322Bytes}
}

func draftRecordFor(draft mail.Draft) (draftRecord, error) {
	if draft.Revision == 0 || draft.Validate(draft.Revision-1) != nil {
		return draftRecord{}, mail.ErrConflict
	}
	from, err := encodeDraftJSON(draft.From)
	if err != nil {
		return draftRecord{}, err
	}
	to, err := encodeDraftJSON(draft.To)
	if err != nil {
		return draftRecord{}, err
	}
	cc, err := encodeDraftJSON(draft.CC)
	if err != nil {
		return draftRecord{}, err
	}
	bcc, err := encodeDraftJSON(draft.BCC)
	if err != nil {
		return draftRecord{}, err
	}
	inReplyTo, err := encodeDraftJSON(draft.InReplyTo)
	if err != nil {
		return draftRecord{}, err
	}
	references, err := encodeDraftJSON(draft.References)
	if err != nil {
		return draftRecord{}, err
	}
	// The model accepts an omitted disposition for compatibility with older
	// callers, while the durable JSON contract deliberately stores one explicit
	// domain value. Normalize at this single conversion boundary so a valid
	// draft never fails the stricter database check and reads back canonically.
	attachmentsForRecord := append([]mail.Attachment{}, draft.Attachments...)
	for index := range attachmentsForRecord {
		if attachmentsForRecord[index].Disposition == "" {
			attachmentsForRecord[index].Disposition = mail.DispositionNone
		}
		// encoding/json represents a nil []byte as null, but the durable
		// descriptor grammar intentionally admits only canonical base64 strings.
		// Empty and nil both mean an unhydrated attachment in the domain, so
		// persist the sole canonical empty representation.
		if attachmentsForRecord[index].ContentDigest == nil {
			attachmentsForRecord[index].ContentDigest = []byte{}
		}
	}
	attachments, err := encodeDraftJSON(attachmentsForRecord)
	if err != nil {
		return draftRecord{}, err
	}
	rfc5322 := append([]byte(nil), draft.RFC5322...)
	if rfc5322 == nil {
		// node_drafts stores an empty local composition as the canonical empty
		// byte string, never SQL NULL (the historical column is NOT NULL).
		rfc5322 = []byte{}
	}
	record := draftRecord{
		ID: draft.ID, Revision: draft.Revision, Subject: draft.Subject, Body: draft.Body, UpdatedAt: draft.UpdatedAt.UTC(),
		From: from, To: to, CC: cc, BCC: bcc, RFC5322: rfc5322, ContentDigest: append([]byte(nil), draft.ContentDigest...),
		InReplyTo: inReplyTo, References: references, SyncState: string(draft.SyncState), Attachments: attachments,
	}
	if record.SyncState == "" {
		record.SyncState = string(mail.DraftLocal)
	}
	if draft.LogicalMailbox != (identity.LogicalMailboxID{}) {
		record.LogicalMailbox = draft.LogicalMailbox.Bytes()
	}
	record.MarkdownBody = optionalString(draft.MarkdownBody)
	record.RFCMessageID = optionalString(draft.RFCMessageID)
	record.SourceThread = optionalString(draft.SourceThreadID)
	if draft.ProviderRef != nil {
		id, epoch, raw := draft.ProviderRef.Mailbox.ID, draft.ProviderRef.Mailbox.Epoch, draft.ProviderRef.RawID
		record.ProviderID, record.ProviderEpoch, record.ProviderRawID = &id, &epoch, &raw
	}
	if draft.PreviousProviderRef != nil {
		id, epoch, raw := draft.PreviousProviderRef.Mailbox.ID, draft.PreviousProviderRef.Mailbox.Epoch, draft.PreviousProviderRef.RawID
		record.PreviousProviderID, record.PreviousProviderEpoch, record.PreviousProviderRawID = &id, &epoch, &raw
	}
	if draft.DeletedAt != nil {
		deleted := draft.DeletedAt.UTC()
		record.DeletedAt = &deleted
	}
	return record, nil
}

func (record draftRecord) Draft() (mail.Draft, error) {
	if record.Revision == 0 || record.SyncState == "" {
		return mail.Draft{}, mail.ErrConflict
	}
	var from, to, cc, bcc []mail.Address
	var inReplyTo, references []string
	var attachments []mail.Attachment
	for _, decode := range []struct {
		encoded string
		target  any
	}{
		{record.From, &from}, {record.To, &to}, {record.CC, &cc}, {record.BCC, &bcc},
		{record.InReplyTo, &inReplyTo}, {record.References, &references}, {record.Attachments, &attachments},
	} {
		if err := decodeDraftJSON(decode.encoded, decode.target); err != nil {
			return mail.Draft{}, mail.ErrConflict
		}
	}
	draft := mail.Draft{
		ID: record.ID, Revision: record.Revision, Subject: record.Subject, Body: record.Body, UpdatedAt: record.UpdatedAt,
		// The record is a fresh scan (pgx copies bytea into a new slice), so a draft of up
		// to 35 MiB takes its bytes without another copy.
		From: from, To: to, CC: cc, BCC: bcc, RFC5322: record.RFC5322, ContentDigest: record.ContentDigest,
		InReplyTo: inReplyTo, References: references, SyncState: mail.DraftSyncState(record.SyncState), Attachments: attachments,
	}
	if len(record.LogicalMailbox) != 0 {
		logical, err := identity.NewLogicalMailboxID(record.LogicalMailbox)
		if err != nil {
			return mail.Draft{}, mail.ErrConflict
		}
		draft.LogicalMailbox = logical
	}
	draft.MarkdownBody = dereferenceString(record.MarkdownBody)
	draft.RFCMessageID = dereferenceString(record.RFCMessageID)
	draft.SourceThreadID = dereferenceString(record.SourceThread)
	if record.DeletedAt != nil {
		deleted := record.DeletedAt.UTC()
		draft.DeletedAt = &deleted
	}
	if record.ProviderID != nil || record.ProviderEpoch != nil || record.ProviderRawID != nil {
		if record.ProviderID == nil || record.ProviderEpoch == nil || record.ProviderRawID == nil {
			return mail.Draft{}, mail.ErrConflict
		}
		draft.ProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: *record.ProviderID, Epoch: *record.ProviderEpoch}, RawID: *record.ProviderRawID}
	}
	if record.PreviousProviderID != nil || record.PreviousProviderEpoch != nil || record.PreviousProviderRawID != nil {
		if record.PreviousProviderID == nil || record.PreviousProviderEpoch == nil || record.PreviousProviderRawID == nil {
			return mail.Draft{}, mail.ErrConflict
		}
		draft.PreviousProviderRef = &mail.DraftProviderReference{Mailbox: mail.ProviderMailbox{ID: *record.PreviousProviderID, Epoch: *record.PreviousProviderEpoch}, RawID: *record.PreviousProviderRawID}
	}
	if err := draft.Validate(draft.Revision - 1); err != nil {
		return mail.Draft{}, mail.ErrConflict
	}
	return draft, nil
}

func (record draftRecord) arguments(account identity.AccountID) []any {
	return []any{
		account.String(), string(record.ID), record.Revision, record.Subject, record.Body, record.UpdatedAt,
		record.LogicalMailbox, record.From, record.To, record.CC, record.BCC, record.MarkdownBody, record.RFCMessageID,
		record.RFC5322, record.ContentDigest, record.SourceThread, record.InReplyTo, record.References,
		record.ProviderID, record.ProviderEpoch, record.ProviderRawID, record.PreviousProviderID, record.PreviousProviderEpoch, record.PreviousProviderRawID, record.SyncState, record.DeletedAt, record.Attachments,
		record.BodySealed, record.MarkdownSealed, record.RFC5322Sealed, record.RFC5322Bytes,
	}
}

func encodeDraftJSON[T any](values []T) (string, error) {
	if values == nil {
		values = []T{}
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

func decodeDraftJSON(encoded string, target any) error {
	if encoded == "" || target == nil {
		return errors.New("draft JSON is unavailable")
	}
	decoder := json.NewDecoder(bytes.NewReader([]byte(encoded)))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("draft JSON has trailing values")
	}
	return nil
}

func optionalString(value string) *string {
	if value == "" {
		return nil
	}
	copy := value
	return &copy
}

func dereferenceString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}
