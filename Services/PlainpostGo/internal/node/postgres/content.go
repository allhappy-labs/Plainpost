package postgres

import (
	"context"
	"encoding/hex"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// draftContentBytesSQL is a draft's RFC 5322 size whether or not the row is
// sealed yet: rfc5322_bytes for a sealed row, the plaintext length otherwise.
// Every SQL length test of a draft's content reads it.
const draftContentBytesSQL = "COALESCE(rfc5322_bytes, octet_length(rfc5322))"

// sealOverheadSQL is contentseal.Overhead as an SQL literal: a sealed
// column's plaintext length is octet_length minus it.
var sealOverheadSQL = strconv.Itoa(contentseal.Overhead)

// Content columns (0077) are written sealed: the plaintext column holds ''
// or NULL and its _sealed twin the envelope. A row written before 0077 still
// holds plaintext and a NULL envelope, so reads take the envelope when there
// is one and the plaintext otherwise.

// sealText seals value for (f, row). It returns ("", sealed) for a non-empty
// value and (value, nil) only for an empty one, which is never sealed.
func (r *Repository) sealText(ctx context.Context, f contentseal.Field, row contentseal.RowKey, value string) (plain string, sealed []byte, err error) {
	if value == "" {
		return "", nil, nil
	}
	sealed, err = r.sealBytes(ctx, f, row, []byte(value))
	if err != nil {
		return "", nil, err
	}
	return "", sealed, nil
}

// openText is the value of a content column read as (plain, sealed): the
// opened envelope when sealed is not NULL, else plain.
func (r *Repository) openText(ctx context.Context, f contentseal.Field, row contentseal.RowKey, plain string, sealed []byte) (string, error) {
	if sealed == nil {
		return plain, nil
	}
	opened, err := r.ContentSealer().Open(ctx, f, row, sealed)
	if err != nil {
		return "", err
	}
	return string(opened), nil
}

// sealBytes seals a non-empty value for (f, row); an empty value seals to nil.
func (r *Repository) sealBytes(ctx context.Context, f contentseal.Field, row contentseal.RowKey, value []byte) ([]byte, error) {
	return r.ContentSealer().Seal(ctx, f, row, value)
}

// openBytes is openText for a bytea column: the opened envelope when sealed
// is not NULL, else plain (which may itself be NULL).
func (r *Repository) openBytes(ctx context.Context, f contentseal.Field, row contentseal.RowKey, plain, sealed []byte) ([]byte, error) {
	if sealed == nil {
		return plain, nil
	}
	return r.ContentSealer().Open(ctx, f, row, sealed)
}

// messageBodyRow is the row key of node_message_bodies.
func messageBodyRow(account, messageID string) contentseal.RowKey {
	return contentseal.Row(account, messageID)
}

// userRecordRow is the row key of node_user_records.
func userRecordRow(account, kind, recordID string) contentseal.RowKey {
	return contentseal.Row(account, kind, recordID)
}

// notificationEventRow is the row key of node_notification_events;
// notification.EventPublisher seals with the same parts.
func notificationEventRow(account, eventID string) contentseal.RowKey {
	return contentseal.Row(account, eventID)
}

// operationRow is the row key of node_operations.
func operationRow(account, id string) contentseal.RowKey {
	return contentseal.Row(account, id)
}

// draftRow is the row key of node_drafts.
func draftRow(account, id string) contentseal.RowKey {
	return contentseal.Row(account, id)
}

// draftUploadChunkRow is the row key of node_draft_upload_chunks: the digest
// as lower-case hex, the size and index as decimal.
func draftUploadChunkRow(account string, key DraftUploadKey, index int) contentseal.RowKey {
	return contentseal.Row(account, hex.EncodeToString(key.Digest[:]), strconv.FormatInt(key.TotalBytes, 10), strconv.Itoa(index))
}

// openDraftSegments opens count segments of a draft's sealed RFC 5322 from
// first, of a value with total segments (a whole value: 0, n, n).
func (r *Repository) openDraftSegments(ctx context.Context, row contentseal.RowKey, sealed []byte, first, count, total int) ([]byte, error) {
	opened, err := r.ContentSealer().OpenSegments(ctx, contentseal.DraftRFC5322, row, sealed, first, count, total)
	if err != nil {
		return nil, err
	}
	r.segmentsOpened.Add(int64(count))
	return opened, nil
}

// openDraftContent opens a draft's whole RFC 5322 bytes: sealed (of size
// bytes) when not NULL, else plain.
func (r *Repository) openDraftContent(ctx context.Context, row contentseal.RowKey, plain, sealed []byte, size *int64) ([]byte, error) {
	if sealed == nil {
		return plain, nil
	}
	if size == nil || *size < 1 {
		return nil, contentseal.ErrCorrupt
	}
	n := contentseal.SegmentCount(*size)
	opened, err := r.openDraftSegments(ctx, row, sealed, 0, n, n)
	if err != nil {
		return nil, err
	}
	if int64(len(opened)) != *size {
		clear(opened)
		return nil, contentseal.ErrCorrupt
	}
	return opened, nil
}

// sealDraftRecord moves a draft record's body, Markdown and RFC 5322 bytes
// into their sealed columns. Empty values stay as they are, unsealed.
func (r *Repository) sealDraftRecord(ctx context.Context, account identity.AccountID, record *draftRecord) error {
	row := draftRow(account.String(), string(record.ID))
	var err error
	if record.Body, record.BodySealed, err = r.sealText(ctx, contentseal.DraftBody, row, record.Body); err != nil {
		return err
	}
	if record.MarkdownBody != nil {
		_, sealed, err := r.sealText(ctx, contentseal.DraftMarkdown, row, *record.MarkdownBody)
		if err != nil {
			return err
		}
		if sealed != nil {
			record.MarkdownBody, record.MarkdownSealed = nil, sealed
		}
	}
	if len(record.RFC5322) > 0 {
		sealed, err := r.ContentSealer().SealSegmented(ctx, contentseal.DraftRFC5322, row, record.RFC5322)
		if err != nil {
			return err
		}
		size := int64(len(record.RFC5322))
		record.RFC5322, record.RFC5322Sealed, record.RFC5322Bytes = []byte{}, sealed, &size
	}
	return nil
}

// openDraftRecord is sealDraftRecord's inverse for a scanned row; a row
// written before 0077 holds plaintext and reads as it is.
func (r *Repository) openDraftRecord(ctx context.Context, account identity.AccountID, record *draftRecord) error {
	row := draftRow(account.String(), string(record.ID))
	var err error
	if record.Body, err = r.openText(ctx, contentseal.DraftBody, row, record.Body, record.BodySealed); err != nil {
		return err
	}
	if record.MarkdownSealed != nil {
		if record.MarkdownBody != nil {
			return contentseal.ErrCorrupt
		}
		markdown, err := r.openText(ctx, contentseal.DraftMarkdown, row, "", record.MarkdownSealed)
		if err != nil {
			return err
		}
		record.MarkdownBody = &markdown
	}
	if record.RFC5322Sealed != nil {
		if len(record.RFC5322) != 0 {
			return contentseal.ErrCorrupt
		}
		if record.RFC5322, err = r.openDraftContent(ctx, row, nil, record.RFC5322Sealed, record.RFC5322Bytes); err != nil {
			return err
		}
	}
	record.BodySealed, record.MarkdownSealed, record.RFC5322Sealed = nil, nil, nil
	return nil
}

// storeListUnsubscribe seals a message's List-Unsubscribe headers into its
// node_message_bodies row. A copy that carries neither header (a minimal
// message, a provider that dropped them) keeps what an earlier copy stored;
// one that carries either replaces both, so the pair stays one message's.
func (r *Repository) storeListUnsubscribe(ctx context.Context, tx pgx.Tx, account, messageID string, row contentseal.RowKey, header, post string) error {
	if header == "" && post == "" {
		return nil
	}
	_, headerSealed, err := r.sealText(ctx, contentseal.ListUnsubscribe, row, header)
	if err != nil {
		return err
	}
	_, postSealed, err := r.sealText(ctx, contentseal.ListUnsubscribePost, row, post)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, listUnsubscribeUpdateSQL, account, messageID, headerSealed, postSealed)
	return normalizeNodeError(err)
}

const listUnsubscribeUpdateSQL = "UPDATE node_message_bodies SET list_unsubscribe=NULL,list_unsubscribe_sealed=$3,list_unsubscribe_post=NULL,list_unsubscribe_post_sealed=$4 WHERE account_id=$1 AND message_id=$2"

// queueListUnsubscribe is storeListUnsubscribe for a page commit's batch: the same statement, queued behind the
// message's body row.
func (r *Repository) queueListUnsubscribe(ctx context.Context, batch *pgx.Batch, account, messageID string, row contentseal.RowKey, header, post string) error {
	if header == "" && post == "" {
		return nil
	}
	_, headerSealed, err := r.sealText(ctx, contentseal.ListUnsubscribe, row, header)
	if err != nil {
		return err
	}
	_, postSealed, err := r.sealText(ctx, contentseal.ListUnsubscribePost, row, post)
	if err != nil {
		return err
	}
	batch.Queue(listUnsubscribeUpdateSQL, account, messageID, headerSealed, postSealed)
	return nil
}
