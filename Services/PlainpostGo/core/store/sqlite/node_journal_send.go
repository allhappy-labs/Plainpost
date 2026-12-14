package sqlite

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
)

// Node send reservations (P4-e2, family journal): the ports of reserveNodeSend and settleNodeSend in
// SQLiteMailStore+NodeSendIntent.swift. A reservation fences the account's source transitions until the Node's
// authenticated result settles it. Bookkeeping: they log no change (Swift posts none).

// Swift's NodeSendIntentError cases, thrown by these two methods (inside and before their transactions).
const (
	RefusalNodeSendMissingReservation  Refusal = "nodeSendMissingReservation"
	RefusalNodeSendOperationMismatch   Refusal = "nodeSendOperationMismatch"
	RefusalNodeSendTerminalReservation Refusal = "nodeSendTerminalReservation"
)

// maxNodeSendOperation is Swift's 1 MiB cap on a stored canonical send operation.
const maxNodeSendOperation = 1_048_576

func init() {
	RegisterOp(FamilyJournal, "ReserveNodeSend", Op(reserveNodeSend))
	RegisterOp(FamilyJournal, "SettleNodeSend", Op(settleNodeSend))
}

// ReserveNodeSendOp is reserveNodeSend's arguments.
type ReserveNodeSendOp struct {
	AccountID                string `json:"accountID"`
	ExpectedGeneration       int64  `json:"expectedGeneration"`
	NodeID                   string `json:"nodeID"`
	LogicalMailboxID         string `json:"logicalMailboxID"`
	IdempotencyKey           string `json:"idempotencyKey"`
	CanonicalOperationSHA256 []byte `json:"canonicalOperationSHA256"`
	CanonicalOperation       []byte `json:"canonicalOperation,omitempty"`
}

// reserveNodeSend ports reserveNodeSend(accountID:expectedGeneration:nodeID:logicalMailboxID:idempotencyKey:
// canonicalOperationSHA256:canonicalOperation:): called before a signed Node send leaves the process. The
// account's source must be the Node-backed one at the expected generation, Node and mailbox (generationConflict).
// Repeating the same idempotency key is allowed only for the same exact canonical operation at the same source
// generation, while the reservation is unresolved; it may then gain its bytes. No message body is stored.
func reserveNodeSend(o *OpTx, in ReserveNodeSendOp) (any, error) {
	if in.IdempotencyKey == "" {
		return nil, Refuse(RefusalNodeSendMissingReservation)
	}
	if len(in.CanonicalOperationSHA256) != 32 {
		return nil, Refuse(RefusalNodeSendOperationMismatch)
	}
	if in.CanonicalOperation != nil {
		digest := sha256.Sum256(in.CanonicalOperation)
		if len(in.CanonicalOperation) == 0 || len(in.CanonicalOperation) > maxNodeSendOperation ||
			!bytes.Equal(digest[:], in.CanonicalOperationSHA256) {
			return nil, Refuse(RefusalNodeSendOperationMismatch)
		}
	}
	if err := requireNodeSendSource(o, in.AccountID, in.ExpectedGeneration, &in.NodeID, &in.LogicalMailboxID); err != nil {
		return nil, err
	}
	const kind = "ReserveNodeSendResult"
	var (
		existingGeneration int64
		existingDigest     []byte
		existingOperation  []byte
		state              string
	)
	err := o.QueryRow(`SELECT source_generation, canonical_operation_sha256, canonical_operation, state FROM node_send_intents
		WHERE account_id = ? AND idempotency_key = ?`, in.AccountID, in.IdempotencyKey).
		Scan(&existingGeneration, &existingDigest, &existingOperation, &state)
	switch {
	case err == nil:
		if existingGeneration != in.ExpectedGeneration {
			return nil, Refuse(RefusalGenerationConflict)
		}
		if !bytes.Equal(existingDigest, in.CanonicalOperationSHA256) {
			return nil, Refuse(RefusalNodeSendOperationMismatch)
		}
		if state != "reserved" && state != "pending" && state != "uncertain" {
			return nil, Refuse(RefusalNodeSendTerminalReservation)
		}
		if in.CanonicalOperation != nil {
			if existingOperation != nil && !bytes.Equal(existingOperation, in.CanonicalOperation) {
				return nil, Refuse(RefusalNodeSendOperationMismatch)
			}
			if _, err := o.Exec(`UPDATE node_send_intents SET canonical_operation = ?
				WHERE account_id = ? AND idempotency_key = ?`, in.CanonicalOperation, in.AccountID, in.IdempotencyKey); err != nil {
				return nil, err
			}
		}
		return JournalVoidResult{Kind: kind}, nil
	case err != sql.ErrNoRows:
		return nil, err
	}
	now := o.Seconds()
	if _, err := o.Exec(`INSERT INTO node_send_intents (account_id, source_generation,
			idempotency_key, canonical_operation_sha256, canonical_operation, state, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, 'reserved', ?, ?)`,
		in.AccountID, in.ExpectedGeneration, in.IdempotencyKey, in.CanonicalOperationSHA256, in.CanonicalOperation,
		now, now); err != nil {
		return nil, err
	}
	return JournalVoidResult{Kind: kind}, nil
}

// requireNodeSendSource is the source check both methods make: the account's stored source is Node-backed at
// generation (and, when given, on that Node and logical mailbox), else generationConflict.
func requireNodeSendSource(o *OpTx, accountID string, generation int64, nodeID, logicalMailboxID *string) error {
	var (
		kind                      string
		storedGeneration          int64
		storedNode, storedLogical sql.NullString
	)
	err := o.QueryRow(`SELECT kind, generation, node_id, logical_mailbox_id FROM account_mail_sources WHERE account_id = ?`,
		accountID).Scan(&kind, &storedGeneration, &storedNode, &storedLogical)
	if err == sql.ErrNoRows {
		return Refuse(RefusalGenerationConflict)
	}
	if err != nil {
		return err
	}
	if kind != sourceNodeBacked || storedGeneration != generation ||
		(nodeID != nil && !sourceNullEquals(storedNode, nodeID)) ||
		(logicalMailboxID != nil && !sourceNullEquals(storedLogical, logicalMailboxID)) {
		return Refuse(RefusalGenerationConflict)
	}
	return nil
}

// SettleNodeSendOp is settleNodeSend's arguments. State is Swift's NodeSendSettlement raw value.
type SettleNodeSendOp struct {
	AccountID                string `json:"accountID"`
	ExpectedGeneration       int64  `json:"expectedGeneration"`
	IdempotencyKey           string `json:"idempotencyKey"`
	CanonicalOperationSHA256 []byte `json:"canonicalOperationSHA256"`
	State                    string `json:"state"`
}

// settleNodeSend ports settleNodeSend(accountID:expectedGeneration:idempotencyKey:canonicalOperationSHA256:state:):
// invoked only after an authenticated Node result with the matching idempotency key (transport errors don't
// settle delivery). Moves an unresolved reservation to the result's state (`delivery_uncertain` is stored as
// `uncertain`); a missing or already-terminal reservation is nodeSendMissingReservation, another digest
// nodeSendOperationMismatch.
func settleNodeSend(o *OpTx, in SettleNodeSendOp) (any, error) {
	var mapped string
	switch in.State {
	case "pending", "applied", "rejected", "conflicted":
		mapped = in.State
	case "delivery_uncertain":
		mapped = "uncertain"
	default:
		return nil, journalInvalidEnum("settlement", in.State)
	}
	if len(in.CanonicalOperationSHA256) != 32 {
		return nil, Refuse(RefusalNodeSendOperationMismatch)
	}
	if err := requireNodeSendSource(o, in.AccountID, in.ExpectedGeneration, nil, nil); err != nil {
		return nil, err
	}
	var digest []byte
	err := o.QueryRow(`SELECT canonical_operation_sha256 FROM node_send_intents
		WHERE account_id = ? AND source_generation = ? AND idempotency_key = ?`,
		in.AccountID, in.ExpectedGeneration, in.IdempotencyKey).Scan(&digest)
	if err == sql.ErrNoRows {
		return nil, Refuse(RefusalNodeSendMissingReservation)
	}
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(digest, in.CanonicalOperationSHA256) {
		return nil, Refuse(RefusalNodeSendOperationMismatch)
	}
	result, err := o.Exec(`UPDATE node_send_intents SET state = ?, updated_at = ?
		WHERE account_id = ? AND source_generation = ? AND idempotency_key = ?
		  AND state IN ('reserved', 'pending', 'uncertain')`,
		mapped, o.Seconds(), in.AccountID, in.ExpectedGeneration, in.IdempotencyKey)
	if err != nil {
		return nil, err
	}
	if n, err := result.RowsAffected(); err != nil {
		return nil, err
	} else if n != 1 {
		return nil, Refuse(RefusalNodeSendMissingReservation)
	}
	return JournalVoidResult{Kind: "SettleNodeSendResult"}, nil
}
