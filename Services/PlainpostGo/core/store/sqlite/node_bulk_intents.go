package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// A Node account's bulk intents (schema 33, #46; core/nodeclient/router bulk_intent.go): one batch change of one kind
// over many messages of one Node account goes to its Node as one bulk_mail job. Each message keeps its own journal
// row; mail_intent_bulk_jobs is the job and mail_intent_bulk_members ties the rows to it (schema.go's #46 block).
//
// A member row is `pending` (no route) while the job waits out its undo window, so it is cancelled or undone like any
// change. When the job is begun, its rows go `pending → admitted(node)` with no bytes of their own (the job holds the
// signed schedule_job): nothing replays or re-signs them as single changes, a cancel no longer takes them, and their
// outcome is the Node's per-message one, recorded by the router as each one ends. A member not ready when the job is
// begun (its message not linked yet, an earlier change to it pending) leaves the job and goes on as a single change.

func init() {
	RegisterOp(FamilyBulk, "JournalBulkMailIntent", Op(journalBulkMailIntent))
	RegisterOp(FamilyBulk, "BeginBulkMailJob", Op(beginBulkMailJob))
	RegisterOp(FamilyBulk, "SetBulkMailJobState", Op(setBulkMailJobState))
}

// BulkMailJobState is a bulk job's state.
type BulkMailJobState string

const (
	BulkJobPending     BulkMailJobState = "pending"
	BulkJobDispatching BulkMailJobState = "dispatching"
	BulkJobSubmitted   BulkMailJobState = "submitted"
	BulkJobDone        BulkMailJobState = "done"
	BulkJobFailed      BulkMailJobState = "failed"
	BulkJobCancelled   BulkMailJobState = "cancelled"
	BulkJobDissolved   BulkMailJobState = "dissolved"
)

// Live is whether the job still holds or may still change its members (pending, dispatching or submitted).
func (s BulkMailJobState) Live() bool {
	return s == BulkJobPending || s == BulkJobDispatching || s == BulkJobSubmitted
}

// BulkIntentKinds are the intent kinds a bulk job carries.
func BulkIntentKind(kind MailIntentKind) bool {
	switch kind {
	case MailIntentMarkRead, MailIntentMarkUnread, MailIntentArchive, MailIntentDelete, MailIntentMove:
		return true
	}
	return false
}

// BulkMailJobRecord is one mail_intent_bulk_jobs row.
type BulkMailJobRecord struct {
	JobID              string           `json:"jobID"`
	AccountID          string           `json:"accountID"`
	Kind               MailIntentKind   `json:"intentKind"`
	Folder             *string          `json:"folder,omitempty"`
	IdempotencyKey     string           `json:"idempotencyKey"`
	State              BulkMailJobState `json:"state"`
	CanonicalOperation []byte           `json:"canonicalOperation,omitempty"`
	NotBefore          *float64         `json:"notBefore,omitempty"`
	NextReadAt         *float64         `json:"nextReadAt,omitempty"`
	CreatedAt          float64          `json:"createdAt"`
	UpdatedAt          float64          `json:"updatedAt"`
}

// BulkMailMember is one member row: its journal row and the Node messages the job names for it (nil until begun).
type BulkMailMember struct {
	OperationID    string   `json:"operationID"`
	NodeMessageIDs []string `json:"nodeMessageIDs,omitempty"`
}

const bulkJobColumns = `job_id, account_id, kind, folder, idempotency_key, state, canonical_operation, not_before, next_read_at,
	created_at, updated_at`

func scanBulkJob(row journalScanner) (BulkMailJobRecord, error) {
	var r BulkMailJobRecord
	var kind, state string
	var folder sql.NullString
	var notBefore, nextRead sql.NullFloat64
	if err := row.Scan(&r.JobID, &r.AccountID, &kind, &folder, &r.IdempotencyKey, &state, &r.CanonicalOperation, &notBefore,
		&nextRead, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return BulkMailJobRecord{}, err
	}
	r.Kind, r.State = MailIntentKind(kind), BulkMailJobState(state)
	if folder.Valid {
		r.Folder = &folder.String
	}
	if notBefore.Valid {
		r.NotBefore = &notBefore.Float64
	}
	if nextRead.Valid {
		r.NextReadAt = &nextRead.Float64
	}
	return r, nil
}

func fetchBulkJob(o *OpTx, jobID string) (*BulkMailJobRecord, error) {
	r, err := scanBulkJob(o.QueryRow(`SELECT `+bulkJobColumns+` FROM mail_intent_bulk_jobs WHERE job_id = ?`, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// BulkMailJobResult is a bulk op's answer: the job as it is now and its member rows.
type BulkMailJobResult struct {
	Kind    string             `json:"kind"`
	Job     BulkMailJobRecord  `json:"job"`
	Records []MailIntentRecord `json:"records"`
}

func bulkJobResult(o *OpTx, kind, jobID string) (any, error) {
	job, err := fetchBulkJob(o, jobID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, Refuse(RefusalMailIntentNotFound, jobID)
	}
	records, err := queryMailIntents(o, `WHERE operation_id IN (SELECT operation_id FROM mail_intent_bulk_members WHERE job_id = ?)
		ORDER BY created_at, operation_id`, jobID)
	// created_at follows the batch's order (journalBulkMailIntent), so the rows come back in it.
	if err != nil {
		return nil, err
	}
	return BulkMailJobResult{Kind: kind, Job: *job, Records: records}, nil
}

// JournalBulkMailIntentOp is journalBulkMailIntent's arguments.
type JournalBulkMailIntentOp struct {
	JobID          string                   `json:"jobID"`
	IdempotencyKey string                   `json:"idempotencyKey"`
	AccountID      string                   `json:"accountID"`
	Kind           MailIntentKind           `json:"intentKind"`
	Folder         *string                  `json:"folder,omitempty"`
	Entries        []JournalMailIntentEntry `json:"entries"`
	// NotBefore is when the job may leave (its undo window); nil leaves at once. Actor is who made every row's change.
	NotBefore *float64 `json:"notBefore,omitempty"`
	Actor     *string  `json:"actor,omitempty"`
	Now       float64  `json:"now"`
}

// journalBulkMailIntent journals a bulk job and one `pending` row per entry, all in one write. Journaling the same
// job again (a retried caller) returns it as it is; an entry's operation ID already journaled fails the whole op.
func journalBulkMailIntent(o *OpTx, in JournalBulkMailIntentOp) (any, error) {
	if !in.Kind.valid() {
		return nil, journalInvalidEnum("intentKind", in.Kind)
	}
	if !BulkIntentKind(in.Kind) || !hasValidFolder(in.Kind, in.Folder) || in.JobID == "" || len(in.JobID) > 128 ||
		!isValidOperationID(in.IdempotencyKey) || len(in.Entries) == 0 {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	const kind = "JournalBulkMailIntentResult"
	existing, err := fetchBulkJob(o, in.JobID)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		if existing.AccountID != in.AccountID || existing.Kind != in.Kind || !journalEqualOptional(existing.Folder, in.Folder) {
			return nil, Refuse(RefusalGenerationConflict)
		}
		return bulkJobResult(o, kind, in.JobID)
	}
	if _, err := o.Exec(`INSERT INTO mail_intent_bulk_jobs (job_id, account_id, kind, folder, idempotency_key, state, not_before,
			created_at, updated_at) VALUES (?, ?, ?, ?, ?, 'pending', ?, ?, ?)`,
		in.JobID, in.AccountID, string(in.Kind), in.Folder, in.IdempotencyKey, in.NotBefore, in.Now, in.Now); err != nil {
		return nil, err
	}
	ids, operations := make([]string, 0, len(in.Entries)), make([]string, 0, len(in.Entries))
	for index, entry := range in.Entries {
		// Each row a microsecond after the one before: the batch drains, and is undone, in the order it was given.
		created := in.Now + float64(index)*1e-6
		if !isValidOperationID(entry.OperationID) || entry.AccountID != in.AccountID || entry.MessageID == "" {
			return nil, Refuse(RefusalInvalidMailIntent)
		}
		if _, err := o.Exec(`INSERT INTO mail_intent_journal (
				operation_id, account_id, kind, route, state, message_id, draft_id,
				created_at, updated_at, content_hash, archive_mailbox, not_before, actor
			) VALUES (?, ?, ?, NULL, 'pending', ?, NULL, ?, ?, NULL, ?, ?, ?)`,
			entry.OperationID, in.AccountID, string(in.Kind), entry.MessageID, created, created, in.Folder, in.NotBefore, in.Actor); err != nil {
			return nil, err
		}
		if _, err := o.Exec(`INSERT INTO mail_intent_bulk_members (operation_id, job_id) VALUES (?, ?)`, entry.OperationID, in.JobID); err != nil {
			return nil, err
		}
		ids = append(ids, entry.MessageID)
		operations = append(operations, entry.OperationID)
	}
	o.Changed(ChangeMailbox, ids...)
	o.Changed(ChangeIntentChanged, operations...)
	return bulkJobResult(o, kind, in.JobID)
}

// BeginBulkMailJobOp is beginBulkMailJob's arguments: the members the job carries (with their Node messages), its
// signed schedule_job and key.
type BeginBulkMailJobOp struct {
	JobID              string           `json:"jobID"`
	Carried            []BulkMailMember `json:"carried"`
	CanonicalOperation []byte           `json:"canonicalOperation"`
	IdempotencyKey     string           `json:"idempotencyKey"`
	Now                float64          `json:"now"`
}

// beginBulkMailJob is `pending → dispatching` for the job, in one write: the signed bytes are stored on the job, each
// carried row goes `pending → admitted(node)` (no bytes or key of its own), and every member not carried leaves the
// job (it goes on as a single change). A carried row that is no longer `pending` and unrouted, or a job that isn't
// `pending`, fails the whole write (generationConflict).
func beginBulkMailJob(o *OpTx, in BeginBulkMailJobOp) (any, error) {
	if len(in.Carried) == 0 || len(in.CanonicalOperation) == 0 || !isValidOperationID(in.IdempotencyKey) {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	job, err := fetchBulkJob(o, in.JobID)
	if err != nil {
		return nil, err
	}
	if job == nil {
		return nil, Refuse(RefusalMailIntentNotFound, in.JobID)
	}
	if job.State != BulkJobPending {
		return nil, Refuse(RefusalGenerationConflict)
	}
	carried := make([]any, 0, len(in.Carried))
	marks := make([]string, 0, len(in.Carried))
	for _, member := range in.Carried {
		ids, err := json.Marshal(member.NodeMessageIDs)
		if err != nil || len(member.NodeMessageIDs) == 0 {
			return nil, Refuse(RefusalInvalidMailIntent)
		}
		if err := journalExecOne(o, `UPDATE mail_intent_bulk_members SET node_message_ids = ? WHERE operation_id = ? AND job_id = ?`,
			string(ids), member.OperationID, in.JobID); err != nil {
			return nil, err
		}
		if err := journalExecOne(o, `UPDATE mail_intent_journal
			SET state = 'admitted', route = 'node', updated_at = ?, canonical_operation = NULL, idempotency_key = NULL,
				send_revision = NULL, next_attempt_at = NULL
			WHERE operation_id = ? AND state = 'pending' AND route IS NULL AND account_id = ?`,
			in.Now, member.OperationID, job.AccountID); err != nil {
			return nil, err
		}
		if err := clearDirectDeferrals(o, member.OperationID); err != nil {
			return nil, err
		}
		carried = append(carried, member.OperationID)
		marks = append(marks, "?")
	}
	args := append([]any{in.JobID}, carried...)
	if _, err := o.Exec(`DELETE FROM mail_intent_bulk_members WHERE job_id = ? AND operation_id NOT IN (`+strings.Join(marks, ", ")+`)`,
		args...); err != nil {
		return nil, err
	}
	if err := journalExecOne(o, `UPDATE mail_intent_bulk_jobs SET state = 'dispatching', canonical_operation = ?, idempotency_key = ?,
		updated_at = ? WHERE job_id = ? AND state = 'pending'`, in.CanonicalOperation, in.IdempotencyKey, in.Now, in.JobID); err != nil {
		return nil, err
	}
	result, err := bulkJobResult(o, "BeginBulkMailJobResult", in.JobID)
	if err != nil {
		return nil, err
	}
	changedIntents(o, result.(BulkMailJobResult).Records...)
	return result, nil
}

// SetBulkMailJobStateOp is setBulkMailJobState's arguments. CanonicalOperation and IdempotencyKey replace the job's
// bytes and key (a re-sign after the authority epoch moved: dispatching → dispatching); NextReadAt is when its outcomes
// are read next.
type SetBulkMailJobStateOp struct {
	JobID              string           `json:"jobID"`
	From               BulkMailJobState `json:"from"`
	State              BulkMailJobState `json:"state"`
	CanonicalOperation []byte           `json:"canonicalOperation,omitempty"`
	IdempotencyKey     string           `json:"idempotencyKey,omitempty"`
	NextReadAt         *float64         `json:"nextReadAt,omitempty"`
	Now                float64          `json:"now"`
}

// bulkJobMoves are the job's allowed moves.
var bulkJobMoves = map[BulkMailJobState][]BulkMailJobState{
	BulkJobPending:     {BulkJobDissolved, BulkJobCancelled},
	BulkJobDispatching: {BulkJobDispatching, BulkJobSubmitted, BulkJobFailed},
	BulkJobSubmitted:   {BulkJobSubmitted, BulkJobDone, BulkJobFailed},
}

// setBulkMailJobState moves the job From → State (a compare-and-swap: another state is a generationConflict). A job
// dissolved or cancelled drops its members (their rows go on, or were cancelled, as single changes). Member rows are
// the router's to settle, one by one.
func setBulkMailJobState(o *OpTx, in SetBulkMailJobStateOp) (any, error) {
	allowed := false
	for _, to := range bulkJobMoves[in.From] {
		allowed = allowed || to == in.State
	}
	resign := in.CanonicalOperation != nil || in.IdempotencyKey != ""
	if !allowed || (resign && (in.From != BulkJobDispatching || in.State != BulkJobDispatching || len(in.CanonicalOperation) == 0 ||
		!isValidOperationID(in.IdempotencyKey))) {
		return nil, Refuse(RefusalInvalidMailIntent)
	}
	query := `UPDATE mail_intent_bulk_jobs SET state = ?, next_read_at = ?, updated_at = ?`
	args := []any{string(in.State), in.NextReadAt, in.Now}
	if resign {
		query += `, canonical_operation = ?, idempotency_key = ?`
		args = append(args, in.CanonicalOperation, in.IdempotencyKey)
	}
	query += ` WHERE job_id = ? AND state = ?`
	args = append(args, in.JobID, string(in.From))
	if err := journalExecOne(o, query, args...); err != nil {
		return nil, err
	}
	if in.State == BulkJobDissolved || in.State == BulkJobCancelled {
		if _, err := o.Exec(`DELETE FROM mail_intent_bulk_members WHERE job_id = ?`, in.JobID); err != nil {
			return nil, err
		}
	}
	return bulkJobResult(o, "SetBulkMailJobStateResult", in.JobID)
}

// BulkMailJob is the job with the ID, or nil.
func (d *DB) BulkMailJob(ctx context.Context, jobID string) (*BulkMailJobRecord, error) {
	r, err := scanBulkJob(d.db.QueryRowContext(ctx, `SELECT `+bulkJobColumns+` FROM mail_intent_bulk_jobs WHERE job_id = ?`, jobID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// BulkMailJobs are the account's jobs in states, oldest first (journal order).
func (d *DB) BulkMailJobs(ctx context.Context, accountID string, states ...BulkMailJobState) ([]BulkMailJobRecord, error) {
	if len(states) == 0 {
		return []BulkMailJobRecord{}, nil
	}
	args := []any{accountID}
	marks := make([]string, len(states))
	for index, state := range states {
		marks[index] = "?"
		args = append(args, string(state))
	}
	rows, err := d.db.QueryContext(ctx, `SELECT `+bulkJobColumns+` FROM mail_intent_bulk_jobs WHERE account_id = ? AND state IN (`+
		strings.Join(marks, ", ")+`) ORDER BY created_at, rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	jobs := []BulkMailJobRecord{}
	for rows.Next() {
		job, err := scanBulkJob(rows)
		if err != nil {
			return nil, err
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// BulkMailJobByKey is the job signed under key, or nil (a retained receipt names its key).
func (d *DB) BulkMailJobByKey(ctx context.Context, key string) (*BulkMailJobRecord, error) {
	r, err := scanBulkJob(d.db.QueryRowContext(ctx, `SELECT `+bulkJobColumns+` FROM mail_intent_bulk_jobs WHERE idempotency_key = ?`, key))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// BulkMailJobOfOperation is the job the journal row is a member of, or nil.
func (d *DB) BulkMailJobOfOperation(ctx context.Context, operationID string) (*BulkMailJobRecord, error) {
	r, err := scanBulkJob(d.db.QueryRowContext(ctx, `SELECT `+bulkJobColumns+` FROM mail_intent_bulk_jobs
		WHERE job_id = (SELECT job_id FROM mail_intent_bulk_members WHERE operation_id = ?)`, operationID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// BulkMailJobMembers are the job's members, in drain order of their rows.
func (d *DB) BulkMailJobMembers(ctx context.Context, jobID string) ([]BulkMailMember, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT m.operation_id, m.node_message_ids FROM mail_intent_bulk_members m
		JOIN mail_intent_journal j ON j.operation_id = m.operation_id WHERE m.job_id = ? ORDER BY j.created_at, j.operation_id`, jobID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	members := []BulkMailMember{}
	for rows.Next() {
		var member BulkMailMember
		var ids sql.NullString
		if err := rows.Scan(&member.OperationID, &ids); err != nil {
			return nil, err
		}
		if ids.Valid {
			if err := json.Unmarshal([]byte(ids.String), &member.NodeMessageIDs); err != nil {
				return nil, err
			}
		}
		members = append(members, member)
	}
	return members, rows.Err()
}

// BulkMailHeldOperations are the account's journal rows a live job holds before it leaves (pending or dispatching):
// the single-change drain leaves them to the job.
func (d *DB) BulkMailHeldOperations(ctx context.Context, accountID string) (map[string]bool, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT m.operation_id FROM mail_intent_bulk_members m JOIN mail_intent_bulk_jobs b
		ON b.job_id = m.job_id WHERE b.account_id = ? AND b.state IN ('pending', 'dispatching')`, accountID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	held := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		held[id] = true
	}
	return held, rows.Err()
}

// BulkMailChangeInFlight is whether a bulk job that left (dispatching or submitted) still has a change to messageID
// running (its row admitted), other than operationID's own: a change that hasn't left yet waits until the Node reports
// that one ended (the job orders nothing on the Node). Such a row left before any change still pending, so it is the
// older one whatever the rows' creation times say.
func (d *DB) BulkMailChangeInFlight(ctx context.Context, messageID, operationID string) (bool, error) {
	var found int
	err := d.db.QueryRowContext(ctx, `SELECT 1 FROM mail_intent_journal j
		JOIN mail_intent_bulk_members m ON m.operation_id = j.operation_id
		JOIN mail_intent_bulk_jobs b ON b.job_id = m.job_id
		WHERE j.message_id = ? AND j.state = 'admitted' AND j.operation_id != ? AND b.state IN ('dispatching', 'submitted')
		LIMIT 1`, messageID, operationID).Scan(&found)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// AccountsWithBulkWork are the accounts with a live job, each with the earliest time it is due (its window's end or
// its next outcome read; now when neither is set).
func (d *DB) AccountsWithBulkWork(ctx context.Context) (map[string]float64, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT account_id, MIN(COALESCE(CASE state WHEN 'pending' THEN not_before ELSE next_read_at END, 0))
		FROM mail_intent_bulk_jobs WHERE state IN ('pending', 'dispatching', 'submitted') GROUP BY account_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]float64{}
	for rows.Next() {
		var account string
		var due float64
		if err := rows.Scan(&account, &due); err != nil {
			return nil, err
		}
		out[account] = due
	}
	return out, rows.Err()
}
