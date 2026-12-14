package postgres

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/allhappy-labs/plainpost/services/core/policy/convobjects"
	"github.com/allhappy-labs/plainpost/services/internal/node/contentseal"
	"github.com/allhappy-labs/plainpost/services/internal/node/convobject"
	"github.com/allhappy-labs/plainpost/services/protocol/identity"
)

// Conversation objects (0123): convobjects.Store's fold over node_conversation_objects, one
// revision sequence per (account, scope). Every statement names the context's tenant besides the
// row-level policy that enforces it.

// conversationObjectRow is the row key of node_conversation_objects: the account, the scope in
// hex and the object ID (the backfill binds the same text).
func conversationObjectRow(account string, scope []byte, objectID string) contentseal.RowKey {
	return contentseal.Row(account, hex.EncodeToString(scope), objectID)
}

const conversationObjectColumns = `object_id,conversation_key,keys,object_kind,owner,visibility,revision,base_revision,payload_sealed,actor,deleted,created_at,updated_at`

// ApplyConversationObjectWrite stores one write under the next revision of its scope (convobject.Store).
// The scope's head row lock orders every write to the scope, so the compare-and-set and the
// single-valued check across anchors (design §2.3) see every earlier write.
func (r *Repository) ApplyConversationObjectWrite(ctx context.Context, account identity.AccountID, write convobject.Write) (convobjects.WriteResult, error) {
	if r == nil || r.pool == nil || account.IsZero() || write.Validate() != nil {
		return convobjects.WriteResult{}, convobject.ErrInvalid
	}
	scope, err := identity.ParseLogicalMailboxID(write.Object.Scope)
	if err != nil {
		return convobjects.WriteResult{}, convobject.ErrInvalid
	}
	var result convobjects.WriteResult
	err = r.transact(ctx, func(tx pgx.Tx) error {
		var err error
		result, err = r.applyConversationObjectWrite(ctx, tx, account, scope.Bytes(), write)
		return err
	})
	var stale *convobject.RevisionConflict
	var refusal *convobject.Refusal
	switch {
	case errors.As(err, &stale):
		return convobjects.WriteResult{}, stale
	case errors.As(err, &refusal):
		return convobjects.WriteResult{}, refusal
	case errors.Is(err, convobject.ErrUnauthorized), errors.Is(err, convobject.ErrOperationConflict), errors.Is(err, convobject.ErrInvalid):
		return convobjects.WriteResult{}, err
	case err != nil:
		return convobjects.WriteResult{}, normalizeNodeError(err)
	}
	return result, nil
}

func (r *Repository) applyConversationObjectWrite(ctx context.Context, tx pgx.Tx, account identity.AccountID, scope []byte, write convobject.Write) (convobjects.WriteResult, error) {
	w := write.Object
	if w.Visibility == convobjects.VisibilityOwner && write.Writer != w.Owner {
		return convobjects.WriteResult{}, &convobject.Refusal{Err: convobjects.Error{Category: "unauthorized", Reason: "owner"}}
	}
	if err := r.lockConversationObjectScope(ctx, tx, account, scope); err != nil {
		return convobjects.WriteResult{}, err
	}
	if err := r.refuseDepartedWriter(ctx, tx, account, write.Writer, convobject.ErrUnauthorized); err != nil {
		return convobjects.WriteResult{}, err
	}
	digest := write.Digest()
	var storedDigest []byte
	var storedObject string
	var storedRevision int64
	var storedCreated, storedUpdated time.Time
	err := tx.QueryRow(ctx, `SELECT request_digest,object_id,result_revision,result_created_at,result_updated_at FROM node_conversation_object_operations
		WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND writer=$2 AND operation_id=$3`, account.String(), write.Writer, write.OperationID).
		Scan(&storedDigest, &storedObject, &storedRevision, &storedCreated, &storedUpdated)
	if err == nil {
		if !bytes.Equal(storedDigest, digest[:]) {
			return convobjects.WriteResult{}, convobject.ErrOperationConflict
		}
		return convobjects.WriteResult{ObjectID: storedObject, Revision: uint64(storedRevision), CreatedAt: storedCreated.UTC(), UpdatedAt: storedUpdated.UTC()}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return convobjects.WriteResult{}, err
	}
	current, err := r.conversationObjectsWhere(ctx, tx, account, scope, "object_id=$3", w.ObjectID)
	if err != nil {
		return convobjects.WriteResult{}, err
	}
	var existing *convobjects.Object
	if len(current) == 1 {
		existing = &current[0]
		if existing.ObjectKind != w.ObjectKind || existing.Owner != w.Owner || existing.Visibility != w.Visibility || existing.ConversationKey != w.ConversationKey {
			return convobjects.WriteResult{}, &convobject.Refusal{Err: convobjects.Error{Category: "invalid_request", Reason: "immutable"}}
		}
	}
	switch {
	case existing != nil && w.BaseRevision != existing.Revision:
		return convobjects.WriteResult{}, &convobject.RevisionConflict{Current: existing}
	case existing == nil && w.BaseRevision != "0":
		return convobjects.WriteResult{}, &convobject.RevisionConflict{}
	case existing == nil && w.Deleted:
		return convobjects.WriteResult{}, &convobject.Refusal{Err: convobjects.Error{Category: "invalid_request", Reason: "delete-absent"}}
	}
	if strings.HasPrefix(w.ObjectID, convobjects.SinglePrefix) && !w.Deleted {
		// The lowest ID among the live singles of this scope, kind and owner whose keys meet
		// the write's, as the fold names it.
		other, err := r.conversationObjectsWhere(ctx, tx, account, scope,
			`NOT deleted AND object_id LIKE 's.%' AND object_id<>$3 AND object_kind=$4 AND owner=$5 AND keys && $6::text[] ORDER BY object_id LIMIT 1`,
			w.ObjectID, w.ObjectKind, w.Owner, w.Keys)
		if err != nil {
			return convobjects.WriteResult{}, err
		}
		if len(other) == 1 {
			return convobjects.WriteResult{}, &convobject.RevisionConflict{Current: &other[0]}
		}
	}
	var head int64
	if err := tx.QueryRow(ctx, `UPDATE node_conversation_object_heads SET revision=revision+1
		WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND scope_id=$2 RETURNING revision`, account.String(), scope).Scan(&head); err != nil {
		return convobjects.WriteResult{}, err
	}
	at := write.At.UTC().Truncate(time.Second)
	created := at
	if existing != nil {
		created = existing.CreatedAt
		if at.Before(created) {
			at = created
		}
	}
	var sealed []byte
	if !w.Deleted {
		if sealed, err = r.sealBytes(ctx, contentseal.ConversationObjectPayload, conversationObjectRow(account.String(), scope, w.ObjectID), w.Payload); err != nil {
			return convobjects.WriteResult{}, err
		}
	}
	base, _ := strconv.ParseInt(w.BaseRevision, 10, 64)
	var device any
	if write.Device != (identity.DeviceID{}) {
		device = write.Device.String()
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_conversation_objects(account_id,scope_id,object_id,conversation_key,keys,object_kind,owner,visibility,revision,base_revision,
		payload,payload_sealed,actor,deleted,created_at,updated_at,writer,writer_device) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULL,$11,$12,$13,$14,$15,$16,$17)
		ON CONFLICT(tenant_id,account_id,scope_id,object_id) DO UPDATE SET keys=EXCLUDED.keys,revision=EXCLUDED.revision,base_revision=EXCLUDED.base_revision,
		payload_sealed=EXCLUDED.payload_sealed,actor=EXCLUDED.actor,deleted=EXCLUDED.deleted,updated_at=EXCLUDED.updated_at,writer=EXCLUDED.writer,writer_device=EXCLUDED.writer_device`,
		account.String(), scope, w.ObjectID, w.ConversationKey, w.Keys, w.ObjectKind, w.Owner, string(w.Visibility), head, base,
		sealed, []byte(w.Actor), w.Deleted, created, at, write.Writer, device); err != nil {
		return convobjects.WriteResult{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO node_conversation_object_operations(account_id,writer,operation_id,request_digest,scope_id,object_id,result_revision,result_created_at,result_updated_at)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9)`, account.String(), write.Writer, write.OperationID, digest[:], scope, w.ObjectID, head, created, at); err != nil {
		return convobjects.WriteResult{}, err
	}
	return convobjects.WriteResult{ObjectID: w.ObjectID, Revision: uint64(head), CreatedAt: created, UpdatedAt: at}, nil
}

// lockConversationObjectScope takes the scope's head row lock, creating the row on the scope's
// first write, or answers convobject.ErrUnauthorized when the scope is not a logical mailbox of
// the account (the scope check).
func (r *Repository) lockConversationObjectScope(ctx context.Context, tx pgx.Tx, account identity.AccountID, scope []byte) error {
	if err := r.requireConversationObjectScope(ctx, tx, account, scope); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO node_conversation_object_heads(account_id,scope_id) VALUES($1,$2) ON CONFLICT DO NOTHING", account.String(), scope); err != nil {
		return err
	}
	var head int64
	return tx.QueryRow(ctx, "SELECT revision FROM node_conversation_object_heads WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND scope_id=$2 FOR UPDATE",
		account.String(), scope).Scan(&head)
}

func (r *Repository) requireConversationObjectScope(ctx context.Context, tx pgx.Tx, account identity.AccountID, scope []byte) error {
	var found bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM node_logical_mailboxes WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND id=$2)",
		account.String(), scope).Scan(&found); err != nil {
		return err
	}
	if !found {
		return convobject.ErrUnauthorized
	}
	return nil
}

// ConversationObjectChanges is one scope's changes page for principal (convobject.Store): the
// records after since it may read, tombstones included, in revision order. Records it may not
// read are left out; the cursor passes them. A record whose payload does not open fails the page,
// as UserRecordChanges does: the device's cursor would move past it for good.
func (r *Repository) ConversationObjectChanges(ctx context.Context, account identity.AccountID, principal string, request convobjects.ChangesRequest) (convobjects.ChangesResult, error) {
	if r == nil || r.pool == nil || account.IsZero() || principal == "" || request.Validate() != nil {
		return convobjects.ChangesResult{}, convobject.ErrInvalid
	}
	logical, err := identity.ParseLogicalMailboxID(request.Scope)
	if err != nil {
		return convobjects.ChangesResult{}, convobject.ErrInvalid
	}
	scope := logical.Bytes()
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return convobjects.ChangesResult{}, normalizeNodeError(err)
	}
	defer tx.Rollback(ctx)
	if err := r.requireConversationObjectScope(ctx, tx, account, scope); err != nil {
		if errors.Is(err, convobject.ErrUnauthorized) {
			return convobjects.ChangesResult{}, err
		}
		return convobjects.ChangesResult{}, normalizeNodeError(err)
	}
	var head int64
	if err := tx.QueryRow(ctx, "SELECT revision FROM node_conversation_object_heads WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND scope_id=$2",
		account.String(), scope).Scan(&head); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return convobjects.ChangesResult{}, normalizeNodeError(err)
	}
	if request.Since > uint64(head) {
		return convobjects.ChangesResult{}, convobject.ErrStaleCursor
	}
	objects, err := r.conversationObjectsWhere(ctx, tx, account, scope, "revision>$3 AND (visibility='scope' OR owner=$4) ORDER BY revision LIMIT $5",
		int64(request.Since), principal, request.Limit+1)
	if err != nil {
		return convobjects.ChangesResult{}, normalizeNodeError(err)
	}
	result := convobjects.ChangesResult{Objects: objects, Revision: uint64(head)}
	if len(objects) > request.Limit {
		result.Objects, result.More = objects[:request.Limit], true
		result.Revision, _ = strconv.ParseUint(objects[request.Limit-1].Revision, 10, 64)
	}
	if result.Objects == nil {
		result.Objects = []convobjects.Object{}
	}
	return result, nil
}

// LiveConversationObjects lists the account's live objects for the data export, by scope then
// object ID, opened, owner-only ones included (the export is admin only and holds every person's
// data). It stops with ErrDataExportTooLarge once the plaintext payload bytes pass maxBytes.
func (r *Repository) LiveConversationObjects(ctx context.Context, account identity.AccountID, maxBytes int) ([]convobjects.Object, error) {
	if r == nil || r.pool == nil || account.IsZero() {
		return nil, convobject.ErrInvalid
	}
	rows, err := r.pool.Query(ctx, `SELECT scope_id,`+conversationObjectColumns+` FROM node_conversation_objects
		WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND NOT deleted ORDER BY scope_id,object_id`, account.String())
	if err != nil {
		return nil, normalizeNodeError(err)
	}
	return r.scanConversationObjects(ctx, account, nil, rows, maxBytes)
}

// conversationObjectsWhere reads the scope's records matching condition ($1 the account, $2 the
// scope, then args), opened.
func (r *Repository) conversationObjectsWhere(ctx context.Context, tx pgx.Tx, account identity.AccountID, scope []byte, condition string, args ...any) ([]convobjects.Object, error) {
	rows, err := tx.Query(ctx, `SELECT `+conversationObjectColumns+` FROM node_conversation_objects
		WHERE tenant_id=plainpost_current_tenant() AND account_id=$1 AND scope_id=$2 AND `+condition, append([]any{account.String(), scope}, args...)...)
	if err != nil {
		return nil, err
	}
	return r.scanConversationObjects(ctx, account, scope, rows, -1)
}

// scanConversationObjects reads rows of conversationObjectColumns, preceded by scope_id when scope
// is nil, and opens the payloads once the rows are closed. A negative maxBytes is unbounded.
func (r *Repository) scanConversationObjects(ctx context.Context, account identity.AccountID, scope []byte, rows pgx.Rows, maxBytes int) ([]convobjects.Object, error) {
	defer rows.Close()
	var objects []convobjects.Object
	var sealed [][]byte
	var scopes [][]byte
	total := 0
	for rows.Next() {
		var o convobjects.Object
		var visibility string
		var revision, base int64
		var payloadSealed, actor, rowScope []byte
		targets := []any{&o.ObjectID, &o.ConversationKey, &o.Keys, &o.ObjectKind, &o.Owner, &visibility, &revision, &base, &payloadSealed, &actor, &o.Deleted, &o.CreatedAt, &o.UpdatedAt}
		if scope == nil {
			targets = append([]any{&rowScope}, targets...)
		} else {
			rowScope = scope
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, normalizeNodeError(err)
		}
		if payloadSealed != nil {
			total += len(payloadSealed) - contentseal.Overhead
			if maxBytes >= 0 && total > maxBytes {
				return nil, ErrDataExportTooLarge
			}
		}
		logical, err := identity.NewLogicalMailboxID(rowScope)
		if err != nil {
			return nil, err
		}
		o.Scope = identity.EncodeLogicalMailboxID(logical)
		o.Visibility = convobjects.Visibility(visibility)
		o.Revision, o.BaseRevision = strconv.FormatInt(revision, 10), strconv.FormatInt(base, 10)
		o.Actor = actor
		o.CreatedAt, o.UpdatedAt = o.CreatedAt.UTC(), o.UpdatedAt.UTC()
		objects = append(objects, o)
		sealed = append(sealed, payloadSealed)
		scopes = append(scopes, rowScope)
	}
	if err := rows.Err(); err != nil {
		return nil, normalizeNodeError(err)
	}
	rows.Close()
	for i := range objects {
		if objects[i].Deleted {
			continue
		}
		payload, err := r.openBytes(ctx, contentseal.ConversationObjectPayload, conversationObjectRow(account.String(), scopes[i], objects[i].ObjectID), nil, sealed[i])
		if err != nil {
			return nil, err
		}
		objects[i].Payload = payload
	}
	return objects, nil
}

var _ convobject.Store = (*Repository)(nil)
