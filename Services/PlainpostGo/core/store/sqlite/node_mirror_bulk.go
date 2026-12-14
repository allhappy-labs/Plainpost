package sqlite

// Node bulk mail jobs' hidden rows (FamilyMirror): ports of hideForNodeBulkJob, markNodeBulkJobScheduled and
// releaseNodeBulkJob in SQLiteMailStore+NodeBulkHidden.swift. A `bulk_mail` job the device hands to its Node hides
// its rows from every list until the job is settled.

func init() {
	RegisterOp(FamilyMirror, "HideForNodeBulkJob", Op(hideForNodeBulkJob))
	RegisterOp(FamilyMirror, "MarkNodeBulkJobScheduled", Op(markNodeBulkJobScheduled))
	RegisterOp(FamilyMirror, "ReleaseNodeBulkJob", Op(releaseNodeBulkJob))
}

// NodeBulkHiddenRow is Swift's NodeBulkHiddenRow: one message a Node bulk job took out of the lists, with its
// conversation.
type NodeBulkHiddenRow struct {
	MessageID       string `json:"messageID"`
	ConversationKey string `json:"conversationKey"`
}

// NodeBulkHiddenJob is Swift's NodeBulkHiddenJob. createdAt defaults to dueAt, as Swift's init does.
type NodeBulkHiddenJob struct {
	JobID       string              `json:"jobID"`
	AccountID   string              `json:"accountID"`
	MailboxPath string              `json:"mailboxPath"`
	Payload     []byte              `json:"payload"`
	DueAt       float64             `json:"dueAt"`
	CreatedAt   *float64            `json:"createdAt,omitempty"`
	Scheduled   bool                `json:"scheduled"`
	Rows        []NodeBulkHiddenRow `json:"rows"`
}

// HideForNodeBulkJobOp is hideForNodeBulkJob(_:).
type HideForNodeBulkJobOp struct {
	Job NodeBulkHiddenJob `json:"job"`
}

// hideForNodeBulkJob ports hideForNodeBulkJob: records the job and hides its rows, in one transaction, before the
// job is scheduled. A job ID already recorded is a storage error (Swift's databaseError).
func hideForNodeBulkJob(o *OpTx, in HideForNodeBulkJobOp) (any, error) {
	job := in.Job
	createdAt := job.DueAt
	if job.CreatedAt != nil {
		createdAt = *job.CreatedAt
	}
	payload := job.Payload
	if payload == nil {
		payload = []byte{}
	}
	if _, err := o.Exec("INSERT INTO node_bulk_jobs(job_id, account_id, mailbox_path, payload, due_at, scheduled, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)",
		job.JobID, job.AccountID, job.MailboxPath, payload, job.DueAt, job.Scheduled, createdAt); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(job.Rows))
	for _, row := range job.Rows {
		if _, err := o.Exec("INSERT OR IGNORE INTO node_bulk_hidden(job_id, message_id, conversation_key) VALUES (?, ?, ?)",
			job.JobID, row.MessageID, row.ConversationKey); err != nil {
			return nil, err
		}
		ids = append(ids, row.MessageID)
	}
	o.Changed(ChangeMailbox, ids...)
	return KindResult{Kind: "HideForNodeBulkJobResult"}, nil
}

// MarkNodeBulkJobScheduledOp is markNodeBulkJobScheduled(jobID:).
type MarkNodeBulkJobScheduledOp struct {
	JobID string `json:"jobID"`
}

// markNodeBulkJobScheduled ports markNodeBulkJobScheduled: the Node answered the job's schedule.
func markNodeBulkJobScheduled(o *OpTx, in MarkNodeBulkJobScheduledOp) (any, error) {
	if _, err := o.Exec("UPDATE node_bulk_jobs SET scheduled = 1 WHERE job_id = ?", in.JobID); err != nil {
		return nil, err
	}
	return KindResult{Kind: "MarkNodeBulkJobScheduledResult"}, nil
}

// ReleaseNodeBulkJobOp is releaseNodeBulkJob(jobID:).
type ReleaseNodeBulkJobOp struct {
	JobID string `json:"jobID"`
}

// ReleaseNodeBulkJobResult carries the released rows still in the job's mailbox.
type ReleaseNodeBulkJobResult struct {
	Kind string              `json:"kind"`
	Rows []NodeBulkHiddenRow `json:"rows"`
}

// releaseNodeBulkJob ports releaseNodeBulkJob: settles the job, so its rows show again, and returns the rows still
// in the job's mailbox (the Node didn't move them), in the order they were hidden.
func releaseNodeBulkJob(o *OpTx, in ReleaseNodeBulkJobOp) (any, error) {
	left, err := nodeBulkRowsStillInMailbox(o, in.JobID)
	if err != nil {
		return nil, err
	}
	hidden, err := mirrorQueryStrings(o, "SELECT message_id FROM node_bulk_hidden WHERE job_id = ? ORDER BY rowid", in.JobID)
	if err != nil {
		return nil, err
	}
	if _, err := o.Exec("DELETE FROM node_bulk_jobs WHERE job_id = ?", in.JobID); err != nil {
		return nil, err
	}
	if len(hidden) > 0 {
		o.Changed(ChangeMailbox, hidden...)
	}
	return ReleaseNodeBulkJobResult{Kind: "ReleaseNodeBulkJobResult", Rows: left}, nil
}

// nodeBulkRowsStillInMailbox is Swift's rowsStillInMailbox: the job's live rows still in its mailbox (a
// membership there, or with none at all, the message's own mailbox path).
func nodeBulkRowsStillInMailbox(o *OpTx, jobID string) ([]NodeBulkHiddenRow, error) {
	paths, err := mirrorQueryStrings(o, "SELECT mailbox_path FROM node_bulk_jobs WHERE job_id = ?", jobID)
	if err != nil {
		return nil, err
	}
	list := []NodeBulkHiddenRow{}
	if len(paths) == 0 {
		return list, nil
	}
	path := paths[0]
	rows, err := o.Query(`
		SELECT h.message_id, h.conversation_key FROM node_bulk_hidden h
		JOIN messages m ON m.id = h.message_id AND m.is_deleted = 0
		WHERE h.job_id = ? AND (
		    EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id AND mm.mailbox_path = ? COLLATE NOCASE)
		    OR (NOT EXISTS (SELECT 1 FROM mailbox_messages mm WHERE mm.message_id = m.id)
		        AND m.mailbox_path = ? COLLATE NOCASE)
		)
		ORDER BY h.rowid`, jobID, path, path)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var row NodeBulkHiddenRow
		if err := rows.Scan(&row.MessageID, &row.ConversationKey); err != nil {
			return nil, err
		}
		list = append(list, row)
	}
	return list, rows.Err()
}
