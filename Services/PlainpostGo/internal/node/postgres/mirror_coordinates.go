package postgres

import (
	"bytes"
	"context"
	"sort"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/mail"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

const (
	// mirrorCoordinateIDLimit matches the wire request bound.
	mirrorCoordinateIDLimit = 200
	// mirrorCoordinateRowLimit bounds one read: at most 200 memberships for
	// each of 200 messages is all the wire family can carry.
	mirrorCoordinateRowLimit = mirrorCoordinateIDLimit * mirrorCoordinateIDLimit
)

// MirrorCoordinateRow is the provider coordinate set of one projected message
// for the mail-mode mirror route (spec Amendment 3). It is Node-to-trusted-
// device material only; legacy client families never carry these fields.
type MirrorCoordinateRow struct {
	MessageID    mail.MessageID
	RFCMessageID string // empty when the message has none
	Memberships  []MirrorMembershipRow
}

// MirrorMembershipRow is one addressable membership: an active provider
// mailbox epoch with an observed UIDVALIDITY and a canonical decimal UID.
type MirrorMembershipRow struct {
	LogicalMailbox identity.LogicalMailboxID
	MailboxPath    string // provider mailbox ID (IMAP LIST name)
	UIDValidity    uint32
	UID            uint32
	Flags          []mail.MessageFlag
}

// MirrorCoordinates reads the coordinates of the named messages of one
// Plainpost account from one read-only repeatable-read snapshot. Only active
// provider mailbox epochs with an observed UIDVALIDITY and raw IDs that are
// canonical decimal UIDs count; a provider-confirmed tombstone has none. A
// message without any coordinate, an unknown ID and another account's
// message are all omitted alike, so the result never reveals whether a
// foreign ID exists. Rows are sorted by message ID bytes; memberships by
// logical mailbox bytes, then mailbox path bytes, then UID.
func (r *Repository) MirrorCoordinates(ctx context.Context, account identity.AccountID, ids []mail.MessageID) ([]MirrorCoordinateRow, error) {
	if r == nil || r.pool == nil || ctx == nil || account.IsZero() || len(ids) == 0 || len(ids) > mirrorCoordinateIDLimit {
		return nil, mail.ErrConflict
	}
	filter := make([]string, len(ids))
	requested := make(map[mail.MessageID]struct{}, len(ids))
	for index, id := range ids {
		if err := id.Validate(); err != nil {
			return nil, mail.ErrConflict
		}
		filter[index] = string(id)
		requested[id] = struct{}{}
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	rows, err := tx.Query(ctx, mirrorCoordinatesSQL, account.String(), filter, mirrorCoordinateRowLimit+1)
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	defer rows.Close()
	byID := map[mail.MessageID]*MirrorCoordinateRow{}
	count := 0
	for rows.Next() {
		count++
		if count > mirrorCoordinateRowLimit {
			return nil, mail.ErrConflict
		}
		var id mail.MessageID
		var rfcMessageID, mailboxPath, rawID, encodedFlags string
		var rawLogical []byte
		var uidValidity uint32
		if err := rows.Scan(&id, &rfcMessageID, &rawLogical, &mailboxPath, &uidValidity, &rawID, &encodedFlags); err != nil {
			return nil, normalizeNodeError(err)
		}
		if _, ok := requested[id]; !ok {
			return nil, mail.ErrConflict
		}
		uid, ok := canonicalMirrorUID(rawID)
		if !ok || uidValidity == 0 {
			continue
		}
		logical, err := identity.NewLogicalMailboxID(rawLogical)
		if err != nil {
			return nil, mail.ErrConflict
		}
		var flags []mail.MessageFlag
		if err := decodeProjectionJSON(encodedFlags, &flags); err != nil {
			return nil, mail.ErrConflict
		}
		for _, flag := range flags {
			if err := flag.Validate(); err != nil {
				return nil, mail.ErrConflict
			}
		}
		sort.Slice(flags, func(left, right int) bool { return flags[left] < flags[right] })
		row := byID[id]
		if row == nil {
			row = &MirrorCoordinateRow{MessageID: id, RFCMessageID: rfcMessageID}
			byID[id] = row
		}
		row.Memberships = append(row.Memberships, MirrorMembershipRow{LogicalMailbox: logical, MailboxPath: mailboxPath, UIDValidity: uidValidity, UID: uid, Flags: flags})
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	rows.Close()
	if err := tx.Commit(ctx); err != nil {
		return nil, normalizeNodeError(err)
	}
	result := make([]MirrorCoordinateRow, 0, len(byID))
	for _, row := range byID {
		memberships := row.Memberships
		sort.Slice(memberships, func(left, right int) bool {
			if order := bytes.Compare(memberships[left].LogicalMailbox.Bytes(), memberships[right].LogicalMailbox.Bytes()); order != 0 {
				return order < 0
			}
			if memberships[left].MailboxPath != memberships[right].MailboxPath {
				return memberships[left].MailboxPath < memberships[right].MailboxPath
			}
			return memberships[left].UID < memberships[right].UID
		})
		result = append(result, *row)
	}
	sort.Slice(result, func(left, right int) bool { return result[left].MessageID < result[right].MessageID })
	return result, nil
}

// canonicalMirrorUID accepts only the decimal form IMAP sync stores for a
// UID: 1...4294967295 without sign or leading zeros.
func canonicalMirrorUID(raw string) (uint32, bool) {
	if raw == "" || raw[0] < '1' || raw[0] > '9' {
		return 0, false
	}
	value, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || strconv.FormatUint(value, 10) != raw {
		return 0, false
	}
	return uint32(value), true
}

// mirrorCoordinatesSQL joins memberships only to active provider epochs with
// an observed UIDVALIDITY; the regular expression pre-filters raw IDs so the
// row bound counts candidate coordinates only (Go re-checks the exact range).
const mirrorCoordinatesSQL = `SELECT message.id,COALESCE(message.rfc_message_id,''),membership.logical_mailbox,membership.provider_mailbox_id,
		provider.observed_uid_validity,membership.raw_id,membership.flags::text
	FROM node_messages AS message
	JOIN node_memberships AS membership
		ON membership.account_id=message.account_id
		AND membership.message_id=message.id
	JOIN node_provider_mailboxes AS provider
		ON provider.account_id=membership.account_id
		AND provider.logical_mailbox=membership.logical_mailbox
		AND provider.provider_mailbox_id=membership.provider_mailbox_id
		AND provider.epoch=membership.epoch
		AND provider.active
		AND provider.observed_uid_validity IS NOT NULL
	WHERE message.account_id=$1 AND message.id=ANY($2::text[])
		AND membership.raw_id ~ '^[1-9][0-9]{0,9}$'
		AND NOT EXISTS (SELECT 1 FROM node_tombstones AS tombstone WHERE tombstone.account_id=message.account_id AND tombstone.message_id=message.id AND tombstone.provider_confirmed)
	ORDER BY message.id,membership.logical_mailbox,membership.provider_mailbox_id,membership.raw_id
	LIMIT $3`
