package sqlite

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"

	"github.com/allhappy-labs/plainpost/services/core/policy/rules"
	"github.com/allhappy-labs/plainpost/services/core/policy/triage"
	"github.com/allhappy-labs/plainpost/services/core/store"
)

// The device's account writes into the moved tables (P4-f1b): ports of the parts of SQLiteMailStore's account
// setup (cacheAccountSetup), sync preferences (saveSyncPreferences, saveMailboxSyncPreference), account
// deletion (deleteAccountData with LocalAccountDeletion's message and rule-run surgeries, and the
// store_split_account_deleted cascade) and a Sync Node account's read/unread (markSeen(schedulesDirectFlag:
// false)) that write `core-mail.sqlite`. The `accounts`, `account_authentication`, audit and other Swift-owned
// rows stay in the app DB: the Swift wrapper runs the core op first, then its own part (plan decision 10).

func init() {
	RegisterOp(FamilyJournal, "CacheAccountSetup", Op(cacheAccountSetup))
	RegisterOp(FamilyJournal, "SaveSyncPreferences", Op(saveSyncPreferences))
	RegisterOp(FamilyJournal, "SaveMailboxSyncPreference", Op(saveMailboxSyncPreference))
	RegisterOp(FamilyJournal, "PurgeAccountMail", Op(purgeAccountMail))
	RegisterOp(FamilyJournal, "AdoptImplicitDirectSources", Op(adoptImplicitDirectSources))
	RegisterOp(FamilyMirror, "RecordDesiredSeen", Op(recordDesiredSeen))
}

// SetupInbox is the setup's INBOX row (Swift's Mailbox as cacheAccountSetup writes it).
type SetupInbox struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Path       string  `json:"path"`
	SpecialUse *string `json:"specialUse,omitempty"`
}

// CacheAccountSetupOp is cacheAccountSetup's moved-table part: the account's inbox and, with DirectSource, its
// Direct source at generation 1. The wrapper checks first that the app DB has no `accounts` row of the account
// when it publishes a source (Swift's invalidSource), and writes the `accounts` and `account_authentication`
// rows after this op.
type CacheAccountSetupOp struct {
	AccountID    string     `json:"accountID"`
	Inbox        SetupInbox `json:"inbox"`
	DirectSource bool       `json:"directSource"`
}

// CacheAccountSetupResult says whether this op inserted the source (false: it was already there from an
// earlier run whose app-DB part didn't finish, or none was asked for).
type CacheAccountSetupResult struct {
	Kind          string `json:"kind"`
	CreatedSource bool   `json:"createdSource"`
}

// cacheAccountSetup upserts the inbox (Swift's `ON CONFLICT(id) DO UPDATE`) and inserts the Direct source.
// Swift inserted the source without a conflict clause, in the transaction of the `accounts` row; here the two
// are in separate files, so a Direct source at generation 1 already stored (a crash after this op, before the
// app-DB row) is kept and the retry succeeds. Any other stored source refuses invalidMailSource.
func cacheAccountSetup(o *OpTx, in CacheAccountSetupOp) (any, error) {
	result := CacheAccountSetupResult{Kind: "CacheAccountSetupResult"}
	if in.AccountID == "" || in.Inbox.ID == "" {
		return nil, Refuse(RefusalInvalidMailSource)
	}
	if _, err := o.Exec(`INSERT INTO mailboxes (id, account_id, name, path, special_use)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			account_id = excluded.account_id,
			name = excluded.name,
			path = excluded.path,
			special_use = excluded.special_use`,
		in.Inbox.ID, in.AccountID, in.Inbox.Name, in.Inbox.Path, sourceSQLString(in.Inbox.SpecialUse)); err != nil {
		return nil, err
	}
	if in.DirectSource {
		var kind string
		var generation int64
		err := o.QueryRow(`SELECT kind, generation FROM account_mail_sources WHERE account_id = ?`, in.AccountID).Scan(&kind, &generation)
		switch {
		case err == nil:
			if kind != sourceDirect || generation != 1 {
				return nil, Refuse(RefusalInvalidMailSource, "the account has another mail source")
			}
		case errors.Is(err, sql.ErrNoRows):
			if _, err := o.Exec(`INSERT INTO account_mail_sources (
					account_id, kind, mode, node_id, logical_mailbox_id,
					provider_identity, generation, mode_changed_at
				) VALUES (?, 'direct', NULL, NULL, NULL, NULL, 1, ?)`, in.AccountID, o.Seconds()); err != nil {
				return nil, err
			}
			result.CreatedSource = true
			o.SourceChanged(store.SourceChange{Account: in.AccountID, To: sourceDirect, Generation: 1})
		default:
			return nil, err
		}
	}
	o.Changed(ChangeAccounts, in.AccountID)
	return result, nil
}

// AdoptImplicitDirectSourcesOp lists the accounts whose source the host wants stored: the app DB's accounts, less
// those being deleted.
type AdoptImplicitDirectSourcesOp struct {
	AccountIDs []string `json:"accountIDs"`
}

// AdoptImplicitDirectSourcesResult names the accounts the op gave a source, in the request's order.
type AdoptImplicitDirectSourcesResult struct {
	Kind              string   `json:"kind"`
	AdoptedAccountIDs []string `json:"adoptedAccountIDs"`
}

// adoptImplicitDirectSources gives each listed account without an account_mail_sources row the Direct source at
// generation 1, exactly as cacheAccountSetup inserts it. An account added before the table existed has no row: the
// core reads it as implicit Direct (DirectSource.Eligible), but Swift's requireDirectMailSource and checkSource's
// pinned generation need the row, so every Direct action on it was refused. A stored row of any kind is left as it
// is (a Sync Node account, a released one at a later generation), so it repeats and changes nothing the second time.
func adoptImplicitDirectSources(o *OpTx, in AdoptImplicitDirectSourcesOp) (any, error) {
	result := AdoptImplicitDirectSourcesResult{Kind: "AdoptImplicitDirectSourcesResult", AdoptedAccountIDs: []string{}}
	if len(in.AccountIDs) == 0 {
		return nil, &InvalidOpError{Message: "AdoptImplicitDirectSources needs accountIDs"}
	}
	for _, accountID := range in.AccountIDs {
		if accountID == "" {
			return nil, &InvalidOpError{Message: "AdoptImplicitDirectSources needs non-empty accountIDs"}
		}
	}
	now := o.Seconds()
	for _, accountID := range in.AccountIDs {
		// An account whose purge is pending is being deleted: it gets no source back (account_purge.go).
		if purging, err := accountPurgePending(o.Ctx, o.Tx, accountID); err != nil || purging {
			if err != nil {
				return nil, err
			}
			continue
		}
		inserted, err := o.Exec(`INSERT INTO account_mail_sources (
				account_id, kind, mode, node_id, logical_mailbox_id,
				provider_identity, generation, mode_changed_at
			) VALUES (?, 'direct', NULL, NULL, NULL, NULL, 1, ?)
			ON CONFLICT(account_id) DO NOTHING`, accountID, now)
		if err != nil {
			return nil, err
		}
		count, err := inserted.RowsAffected()
		if err != nil {
			return nil, err
		}
		if count == 0 {
			continue
		}
		result.AdoptedAccountIDs = append(result.AdoptedAccountIDs, accountID)
		o.SourceChanged(store.SourceChange{Account: accountID, To: sourceDirect, Generation: 1})
		o.Changed(ChangeAccounts, accountID)
	}
	return result, nil
}

// DefaultSyncKeepDays is the default time-based "Keep on this device" window (1 month = 30 days).
const DefaultSyncKeepDays = 30

// syncKeepDaysMetaPrefix stores an account's optional time-based "Keep on this device" window (days) in
// core_store_meta under carriedMetaPrefix so it survives schema carry-over without requiring a schema bump.
const syncKeepDaysMetaPrefix = carriedMetaPrefix + "sync_preferences.keep_days."

// legacySyncKeepDaysMetaPrefix was written before keep_days moved under carriedMetaPrefix; read as a fallback
// and cleaned up on save or account purge.
const legacySyncKeepDaysMetaPrefix = "sync_preferences.keep_days."

// SaveSyncPreferencesOp is saveSyncPreferences(_:) (MailSyncPreferences; Swift clamps the limit to 1…10000).
type SaveSyncPreferencesOp struct {
	AccountID                 string `json:"accountID"`
	DownloadCompleteHistory   bool   `json:"downloadCompleteHistory"`
	RecentMessageLimit        int64  `json:"recentMessageLimit"`
	RealTimeMonitoringEnabled bool   `json:"realTimeMonitoringEnabled"`
	KeepDays                  *int64 `json:"keepDays,omitempty"`
}

// saveSyncPreferences ports saveSyncPreferences: the account's row, upserted. The device engine reads it on
// its next pass (SyncPreferences).
func saveSyncPreferences(o *OpTx, in SaveSyncPreferencesOp) (any, error) {
	if _, err := o.Exec(`INSERT INTO sync_preferences (account_id, download_complete_history, recent_message_limit, real_time_monitoring_enabled)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(account_id) DO UPDATE SET
			download_complete_history = excluded.download_complete_history,
			recent_message_limit = excluded.recent_message_limit,
			real_time_monitoring_enabled = excluded.real_time_monitoring_enabled`,
		in.AccountID, boolInt(in.DownloadCompleteHistory), min(max(in.RecentMessageLimit, 1), 10_000),
		boolInt(in.RealTimeMonitoringEnabled)); err != nil {
		return nil, err
	}
	if in.KeepDays != nil {
		days := min(max(*in.KeepDays, 1), 3650)
		if _, err := o.Exec(`INSERT INTO core_store_meta (key, value) VALUES (?, ?)
			ON CONFLICT(key) DO UPDATE SET value = excluded.value`,
			syncKeepDaysMetaPrefix+in.AccountID, strconv.FormatInt(days, 10)); err != nil {
			return nil, err
		}
	} else {
		if _, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, syncKeepDaysMetaPrefix+in.AccountID); err != nil {
			return nil, err
		}
	}
	if _, err := o.Exec(`DELETE FROM core_store_meta WHERE key = ?`, legacySyncKeepDaysMetaPrefix+in.AccountID); err != nil {
		return nil, err
	}
	o.Changed(ChangeAccounts, in.AccountID)
	return KindResult{Kind: "SaveSyncPreferencesResult"}, nil
}

// SaveMailboxSyncPreferenceOp is saveMailboxSyncPreference(_:): mode is MailboxSyncMode's raw value.
type SaveMailboxSyncPreferenceOp struct {
	AccountID   string `json:"accountID"`
	MailboxPath string `json:"mailboxPath"`
	Mode        string `json:"mode"`
}

// saveMailboxSyncPreference ports saveMailboxSyncPreference: the mailbox's mode, upserted.
func saveMailboxSyncPreference(o *OpTx, in SaveMailboxSyncPreferenceOp) (any, error) {
	switch in.Mode {
	case "off", "recent", "complete":
	default:
		return nil, &InvalidOpError{Message: fmt.Sprintf("unknown mailbox sync mode %q", in.Mode)}
	}
	if _, err := o.Exec(`INSERT INTO mailbox_sync_preferences (account_id, mailbox_path, mode) VALUES (?, ?, ?)
		ON CONFLICT(account_id, mailbox_path) DO UPDATE SET mode = excluded.mode`,
		in.AccountID, in.MailboxPath, in.Mode); err != nil {
		return nil, err
	}
	o.Changed(ChangeAccounts, in.AccountID)
	return KindResult{Kind: "SaveMailboxSyncPreferenceResult"}, nil
}

// PurgeAccountMailOp is account deletion's moved-table part. ExpectedDirectGeneration is
// deleteDirectAccountData's fence (the source must be direct at that generation), ExpectedNodeGeneration
// deleteNodeBackedAccountData's (node_backed at that generation). A missing source passes either fence: the
// account has none any more because an earlier run of this op purged it and the app-DB part didn't finish.
type PurgeAccountMailOp struct {
	AccountID                string `json:"accountID"`
	ExpectedDirectGeneration *int64 `json:"expectedDirectGeneration,omitempty"`
	ExpectedNodeGeneration   *int64 `json:"expectedNodeGeneration,omitempty"`
}

// PurgeAccountMailResult names what went, for the Swift half: RemovedMessageIDs lost their row (their
// Swift-owned rows go), PreservedMessageIDs stay under another account (their Auto Drafts go), DraftIDs and
// LabelIDs are the account's drafts and labels the purge deleted.
type PurgeAccountMailResult struct {
	Kind                string   `json:"kind"`
	RemovedMessageIDs   []string `json:"removedMessageIDs"`
	PreservedMessageIDs []string `json:"preservedMessageIDs"`
	DraftIDs            []string `json:"draftIDs"`
	LabelIDs            []string `json:"labelIDs"`
}

// The tables store_split_account_deleted (Swift's TEMP trigger on `accounts`, for the keys v109 dropped)
// cleared by account_id.
var accountCascadeTables = []string{
	"account_mail_sources", "account_sync_readiness", "direct_send_intents", "mail_confirmed_changes",
	"mail_intent_batch_operations", "mail_intent_bulk_jobs", "mail_intent_journal", "node_mirror_account_bootstrap",
	"node_mirror_message_links", "node_mirror_unread_counts", "node_send_intents",
}

// firstRetainedMembership is the lowest other account holding a copy of the message and that account's first
// copy's mailbox (ORDER BY account_id, mailbox_path COLLATE BINARY, uid_validity, uid), or "". An account whose purge
// is pending holds nothing: it can't keep a message (account_purge.go).
func firstRetainedMembership(o *OpTx, messageID, accountID string) (owner, path string, err error) {
	err = o.QueryRow(`SELECT account_id, mailbox_path FROM mailbox_messages
		WHERE message_id = ? AND account_id <> ? AND `+visible("")+`
		ORDER BY account_id, mailbox_path COLLATE BINARY, uid_validity, uid LIMIT 1`, messageID, accountID).Scan(&owner, &path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	return owner, path, err
}

// retainedCanonicalMailboxPath is LocalAccountDeletion's: the owner's mailbox at the message's path, else its
// first by path bytes.
func retainedCanonicalMailboxPath(o *OpTx, preferred, owner string) (string, error) {
	var path string
	err := o.QueryRow(`SELECT path FROM mailboxes WHERE account_id = ?
		ORDER BY CASE WHEN path = ? COLLATE BINARY THEN 0 ELSE 1 END, path COLLATE BINARY, id
		LIMIT 1`, owner, preferred).Scan(&path)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errors.New("A retained canonical message has no valid retained mailbox.")
	}
	return path, err
}

// retainedThreadDetachment is LocalAccountDeletion's: a thread of the deleted account is left (returned); any
// other thread must exist and be the retained owner's.
func retainedThreadDetachment(o *OpTx, threadID, retained, deleted string) (*string, error) {
	var owner string
	err := o.QueryRow(`SELECT account_id FROM threads WHERE id = ?`, threadID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errors.New("A retained canonical message references a missing thread.")
	}
	if err != nil {
		return nil, err
	}
	if owner == deleted {
		return &threadID, nil
	}
	if owner != retained {
		return nil, errors.New("A retained canonical message thread conflicts with its retained owner.")
	}
	return nil, nil
}

func purgeStrings(o *OpTx, query string, args ...any) ([]string, error) {
	rows, err := o.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []string{}
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		out = append(out, value)
	}
	sort.Strings(out)
	return out, rows.Err()
}

// RecordDesiredSeenOp is markSeen(_:seen:actor:schedulesDirectFlag: false)'s moved-table part: a Sync Node
// account's read/unread shown at once, before its Node answers (DeviceNodeInboxMailActionHandler).
type RecordDesiredSeenOp struct {
	MessageID   string `json:"messageID"`
	DesiredSeen bool   `json:"desiredSeen"`
}

// recordDesiredSeen ports persistHumanDesiredSeen without its flag job: is_seen, the search row and the durable
// seen intent the mirror acknowledges once it observes the provider state. The wrapper checks the message's
// owner and flag membership first and writes the audit after. Value false: the message isn't there (or is
// deleted), nothing written (Swift's notFound).
func recordDesiredSeen(o *OpTx, in RecordDesiredSeenOp) (any, error) {
	result := BoolResult{Kind: "RecordDesiredSeenResult"}
	var deleted bool
	err := o.QueryRow(`SELECT is_deleted FROM messages WHERE id = ?`, in.MessageID).Scan(&deleted)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && deleted) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	if _, err := o.Exec(`UPDATE messages SET is_seen = ? WHERE id = ?`, boolInt(in.DesiredSeen), in.MessageID); err != nil {
		return nil, err
	}
	if err := projectSearchRefresh(o, in.MessageID); err != nil {
		return nil, err
	}
	if _, err := o.Exec(`INSERT INTO message_seen_intents (message_id, desired_seen, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			desired_seen = excluded.desired_seen,
			updated_at = excluded.updated_at`, in.MessageID, boolInt(in.DesiredSeen), o.Seconds()); err != nil {
		return nil, err
	}
	o.Changed(ChangeMailbox, in.MessageID)
	result.Value = true
	return result, nil
}

// forgetAccountDefinitionSync drops, in the account-removal transaction, the user-record sync rows of an account's
// definitions: its rules' and its labels' `label.<id>` splits' waiting changes, Node state and statuses, those
// splits themselves (no tab for a label that isn't here; no tombstone: other devices keep the label), and every
// waiting change or parked record whose payload names the account. Run before the rules go.
func forgetAccountDefinitionSync(o *OpTx, accountID string, labelIDs []string) error {
	ruleIDs, err := purgeStrings(o, `SELECT id FROM core_mail_rules WHERE scope_account_id = ? ORDER BY id`, accountID)
	if err != nil {
		return err
	}
	// The Node's statuses of other rules that name the account (noJunkFolderAccountIDs, lastError) go too, as the
	// app DB's deletion did; their Node state with them, so the next pull brings them back without it.
	namedStatuses, err := purgeStrings(o, `SELECT rule_id FROM core_mail_rule_status
        WHERE payload_json IS NOT NULL AND instr(payload_json, ?) > 0 ORDER BY rule_id`, `"`+accountID+`"`)
	if err != nil {
		return err
	}
	statusIDs := append(slices.Clone(ruleIDs), namedStatuses...)
	splitIDs := make([]string, len(labelIDs))
	for i, id := range labelIDs {
		splitIDs[i] = "label." + id
	}
	for _, group := range []struct {
		kind string
		ids  []string
	}{{rules.RecordKind, ruleIDs}, {rules.StatusRecordKind, statusIDs}, {triage.SplitRecordKind, splitIDs}} {
		for _, id := range group.ids {
			for _, statement := range []string{
				`DELETE FROM core_user_record_outbox WHERE kind = ? AND record_id = ?`,
				`DELETE FROM core_user_record_remote WHERE kind = ? AND record_id = ?`,
			} {
				if _, err := o.Exec(statement, group.kind, id); err != nil {
					return err
				}
			}
		}
	}
	for _, id := range statusIDs {
		if _, err := o.Exec(`DELETE FROM core_mail_rule_status WHERE rule_id = ?`, id); err != nil {
			return err
		}
	}
	for _, id := range splitIDs {
		if _, err := o.Exec(`DELETE FROM core_inbox_splits WHERE id = ?`, id); err != nil {
			return err
		}
	}
	quoted := `"` + accountID + `"`
	for _, statement := range []string{
		`DELETE FROM core_user_record_outbox WHERE payload IS NOT NULL AND instr(CAST(payload AS TEXT), ?) > 0`,
		`DELETE FROM core_user_record_remote WHERE parked_payload IS NOT NULL AND instr(CAST(parked_payload AS TEXT), ?) > 0`,
	} {
		if _, err := o.Exec(statement, quoted); err != nil {
			return err
		}
	}
	return nil
}
