package sqlite

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// The confirmed-change ops (FamilyQueued): ports of the writes in SQLiteMailStore+ConfirmedMailChanges.swift.

// Mail intent kinds and routes (Swift's MailIntentKind and MailIntentRoute raw values).
const (
	intentArchive = "archive"
	intentDelete  = "delete"
	intentMove    = "move"
	intentFlag    = "flag"
	intentUnflag  = "unflag"

	routeNode   = "node"
	routeDirect = "direct"
)

var mailIntentKinds = map[string]bool{
	"mark_read": true, "mark_unread": true, intentArchive: true, intentDelete: true, intentFlag: true,
	intentUnflag: true, intentMove: true, "save_draft": true, "send": true, "credential_push": true,
}

// confirmedChangeKinds are the kinds a confirmed or queued change holds (Swift's queuedChangeKinds; the guard of
// recordConfirmedMailChange).
var confirmedChangeKinds = map[string]bool{intentArchive: true, intentDelete: true, intentMove: true, intentFlag: true, intentUnflag: true}

// placementKinds are Swift's placementKinds.
var placementKinds = map[string]bool{intentArchive: true, intentDelete: true, intentMove: true}

// nodeRuleRunHoldLifetime is Swift's nodeRuleRunHoldLifetime: how long a rule run's Junk move shows before its
// Node has made it (seconds).
const nodeRuleRunHoldLifetime = 600.0

func init() {
	RegisterOp(FamilyQueued, "RecordConfirmedMailChange", Op(recordConfirmedMailChangeOp))
	RegisterOp(FamilyQueued, "ShowNodeMailRuleRun", Op(showNodeMailRuleRunOp))
}

func checkIntentKind(kind string) error {
	if !mailIntentKinds[kind] {
		return &InvalidOpError{Message: fmt.Sprintf("unknown mail intent kind %q", kind)}
	}
	return nil
}

// RecordConfirmedMailChangeOp is SQLiteMailStore.recordConfirmedMailChange: records a message change its route
// confirmed, and shows it now.
//
//   - before: the message's copies before the change left. A direct route already wrote the provider's result
//     locally, so the coordinates it removed are before minus what is there now. A node route wrote nothing: the
//     copies leave here, to the destination folder under a local placeholder the mirror later replaces with the
//     Node's coordinate (or, with no known destination, they go).
//   - Read state is not recorded here: the caller wrote its seen intent before dispatch.
//
// Nothing for a kind that isn't a placement or a star, or for a message that's gone.
type RecordConfirmedMailChangeOp struct {
	OperationID string             `json:"operationID"`
	Kind        string             `json:"intentKind"`
	MessageID   string             `json:"messageID"`
	Folder      *string            `json:"folder,omitempty"`
	Route       string             `json:"route"`
	Before      []StableMessageKey `json:"before"`
	Now         float64            `json:"now"`
}

// queuedKindResult is the result of a FamilyQueued op whose Swift method returns nothing.
type queuedKindResult struct {
	Kind string `json:"kind"`
}

func recordConfirmedMailChangeOp(o *OpTx, in RecordConfirmedMailChangeOp) (any, error) {
	result := queuedKindResult{Kind: "RecordConfirmedMailChangeResult"}
	if err := checkIntentKind(in.Kind); err != nil {
		return nil, err
	}
	if in.Route != routeNode && in.Route != routeDirect {
		return nil, &InvalidOpError{Message: fmt.Sprintf("unknown mail intent route %q", in.Route)}
	}
	if !confirmedChangeKinds[in.Kind] {
		return result, nil
	}
	changed, err := recordConfirmedChange(o, in.OperationID, in.Kind, in.MessageID, in.Folder, in.Route, in.Before, in.Now, nil)
	if err != nil {
		return nil, err
	}
	if changed {
		o.Changed(ChangeMailbox, in.MessageID)
	}
	return result, nil
}

// recordConfirmedChange is Swift's recordConfirmedChange: recordConfirmedMailChange inside the caller's write.
// expiresAt bounds the placement hold (nil: until a Node read shows it); a flag change leaves an earlier bound as
// it is. Returns whether the message exists.
func recordConfirmedChange(
	o *OpTx, operationID, kind, messageID string, folder *string, route string, before []StableMessageKey,
	now float64, expiresAt *float64,
) (bool, error) {
	var accountID sql.NullString
	err := o.QueryRow("SELECT account_id FROM messages WHERE id = ?", messageID).Scan(&accountID)
	if err == sql.ErrNoRows || (err == nil && !accountID.Valid) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	change, err := loadConfirmedChange(o, messageID)
	if err != nil {
		return false, err
	}
	if change == nil {
		change = &confirmedMailChange{MessageID: messageID, AccountID: accountID.String}
	}
	change.OperationID = operationID
	switch kind {
	case intentFlag, intentUnflag:
		if err := setFlagged(o, messageID, kind == intentFlag); err != nil {
			return false, err
		}
		flagged := kind == intentFlag
		change.Flagged = &flagged
	default:
		current, err := mailboxKeys(o, messageID)
		if err != nil {
			return false, err
		}
		var removed []StableMessageKey
		var destination *string
		// Whether an Inbox copy was here before the change: the provider's answer (direct) already took it out of
		// current; a Node change takes it out below.
		hadInbox := hasInboxKey(current)
		if route == routeDirect {
			hadInbox = hasInboxKey(before)
			for _, key := range before {
				if !containsKey(current, key) {
					removed = append(removed, key)
				}
			}
			for _, key := range current {
				if !containsKey(before, key) {
					landed := key.MailboxPath
					destination = &landed
					break
				}
			}
			if destination == nil {
				if destination, err = confirmedDestination(o, accountID.String, kind, folder); err != nil {
					return false, err
				}
			}
		} else {
			if destination, err = confirmedDestination(o, accountID.String, kind, folder); err != nil {
				return false, err
			}
			removed = copiesLeaving(current, kind, destination)
			if err := moveLocally(o, removed, messageID, destination); err != nil {
				return false, err
			}
		}
		if hadInbox {
			// A store-first change took it out of this device's Inbox (Archive, Trash, a move; a person or a rule):
			// Auto Done never takes it again, as when a sync sees it go (decision 5's leftInbox). The sync that follows
			// no longer finds the Inbox copy, so this is the only place that sees it leave.
			if err := noteAutoDoneLeftInbox(o.Ctx, o.Tx, messageID); err != nil {
				return false, err
			}
		}
		// An earlier held coordinate stays held unless this change put the message back there.
		held := append([]StableMessageKey{}, change.RemovedKeys...)
		for _, key := range removed {
			if key.UIDValidity > 0 {
				held = append(held, key)
			}
		}
		var kept []StableMessageKey
		for _, key := range held {
			if destination == nil || key.MailboxPath != *destination {
				kept = append(kept, key)
			}
		}
		if len(kept) == 0 {
			change.HasRemoved, change.RemovedKeys, change.Destination, change.ExpiresAt = false, nil, nil, nil
		} else {
			change.HasRemoved, change.RemovedKeys, change.Destination, change.ExpiresAt = true, uniqueKeys(kept), destination, expiresAt
		}
		change.DestinationKeys = nil
		for _, key := range before {
			if destination != nil && key.MailboxPath == *destination && key.UIDValidity > 0 {
				change.DestinationKeys = append(change.DestinationKeys, key)
			}
		}
	}
	change.ConfirmedAt = now
	if err := saveConfirmedChange(o, *change); err != nil {
		return false, err
	}
	if err := projectSearchRefresh(o, messageID); err != nil {
		return false, err
	}
	return true, nil
}

// ShowNodeMailRuleRunOp is SQLiteMailStore.showNodeMailRuleRun (called by acknowledgeMailRuleSyncChanges inside
// its write): the Node took existing-mail run runID's request (`mail_rule_apply.v1`), its Undo window is over and
// the Node moves the run's mail next. Each `node` item that goes to Junk leaves the Inbox here now, as an
// ordinary Node move would (an archive to the account's Junk folder: only its Inbox copies leave), held against
// Node reads that haven't caught up until nodeRuleRunHoldLifetime from now. The mirror re-coordinates each
// message when its hold ends.
//
// Left as they are: mail of an account that isn't following its Node now, mail the mirror hasn't linked, mail no
// longer in the Inbox, and an account with no single Junk folder here.
//
// App-DB split: Swift picks each account's Junk folder with PlainpostCore's JunkMailbox.path(in:) over the
// account's mailboxes, a folder policy the core doesn't carry. The Swift wrapper supplies it as junkFolders
// (one entry per account that has a single Junk folder; an account it leaves out has none). acknowledgeMailRuleSyncChanges'
// own rows (mail_rule_sync_pending, mail_rule_sync_remote) stay in the app DB: Swift writes them, then runs this
// op for each acknowledged run.
type ShowNodeMailRuleRunOp struct {
	RunID       string              `json:"runID"`
	JunkFolders []RuleRunJunkFolder `json:"junkFolders"`
	Now         float64             `json:"now"`
}

// RuleRunJunkFolder is one account's Junk folder (Swift's JunkMailbox.path(in:) over its mailboxes).
type RuleRunJunkFolder struct {
	AccountID string `json:"accountID"`
	Path      string `json:"path"`
}

// ShowNodeMailRuleRunResult says whether any message moved.
type ShowNodeMailRuleRunResult struct {
	Kind  string `json:"kind"`
	Shown bool   `json:"shown"`
}

func showNodeMailRuleRunOp(o *OpTx, in ShowNodeMailRuleRunOp) (any, error) {
	junkFolders := make(map[string]string, len(in.JunkFolders))
	for _, folder := range in.JunkFolders {
		junkFolders[folder.AccountID] = folder.Path
	}
	shown, err := showNodeMailRuleRun(o, in.RunID, junkFolders, in.Now)
	if err != nil {
		return nil, err
	}
	return ShowNodeMailRuleRunResult{Kind: "ShowNodeMailRuleRunResult", Shown: shown}, nil
}

func showNodeMailRuleRun(o *OpTx, runID string, junkFolders map[string]string, now float64) (bool, error) {
	type item struct{ messageID, accountID, actions string }
	rows, err := o.Query(`
		SELECT item.message_id, item.account_id, item.actions_json FROM mail_rule_run_items item
		JOIN account_mail_sources source ON source.account_id = item.account_id
		WHERE item.run_id = ? AND item.state = 'node' AND source.kind = 'node_backed' AND source.mode = 'node'
		ORDER BY item.ordinal`, runID)
	if err != nil {
		return false, err
	}
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.messageID, &it.accountID, &it.actions); err != nil {
			rows.Close()
			return false, err
		}
		items = append(items, it)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, err
	}
	shown := false
	for _, it := range items {
		var actions []string
		if json.Unmarshal([]byte(it.actions), &actions) != nil {
			actions = nil
		}
		if !containsString(actions, "moveToJunk") {
			continue
		}
		var nodeMessageID string
		err := o.QueryRow(`
			SELECT node_message_id FROM node_mirror_message_links
			WHERE account_id = ? AND message_id = ? ORDER BY node_message_id LIMIT 1`, it.accountID, it.messageID,
		).Scan(&nodeMessageID)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return false, err
		}
		junk, ok := junkFolders[it.accountID]
		if !ok {
			continue
		}
		before, err := mailboxKeys(o, it.messageID)
		if err != nil {
			return false, err
		}
		inInbox := false
		for _, key := range before {
			if strings.EqualFold(key.MailboxPath, "INBOX") {
				inInbox = true
				break
			}
		}
		if !inInbox {
			continue
		}
		expiresAt := now + nodeRuleRunHoldLifetime
		recorded, err := recordConfirmedChange(o, runID, intentArchive, it.messageID, &junk, routeNode, before, now, &expiresAt)
		if err != nil {
			return false, err
		}
		if !recorded {
			continue
		}
		if _, err := o.Exec(`
			UPDATE node_mirror_message_links SET audit_retry_at = MIN(COALESCE(audit_retry_at, ?), ?)
			WHERE account_id = ? AND node_message_id = ?`, expiresAt, expiresAt, it.accountID, nodeMessageID); err != nil {
			return false, err
		}
		o.Changed(ChangeMailbox, it.messageID)
		shown = true
	}
	return shown, nil
}

// mailboxKeys is Swift's mailboxKeys(_:messageID:): the message's copies (provider coordinates, and local
// placeholders with UIDVALIDITY 0).
func mailboxKeys(o *OpTx, messageID string) ([]StableMessageKey, error) {
	memberships, err := queuedMembershipRows(o, messageID)
	if err != nil {
		return nil, err
	}
	keys := make([]StableMessageKey, len(memberships))
	for index, membership := range memberships {
		keys[index] = membership.Key
	}
	return keys, nil
}

// confirmedDestination is Swift's confirmedDestination: where the change puts the message. A move's folder; an
// archive's requested folder, else the account's Archive (or Gmail's All Mail); a delete's Trash. Nil when the
// account has no such folder.
func confirmedDestination(o *OpTx, accountID, kind string, folder *string) (*string, error) {
	if folder != nil && *folder != "" && kind != intentDelete {
		value := *folder
		return &value, nil
	}
	var uses []string
	switch kind {
	case intentDelete:
		uses = []string{`\Trash`}
	case intentArchive:
		uses = []string{`\Archive`, `\All`}
	}
	for _, use := range uses {
		var path string
		err := o.QueryRow(
			"SELECT path FROM mailboxes WHERE account_id = ? AND special_use = ? COLLATE NOCASE ORDER BY path LIMIT 1",
			accountID, use,
		).Scan(&path)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		return &path, nil
	}
	return nil, nil
}

// hasInboxKey is whether keys hold an Inbox copy.
func hasInboxKey(keys []StableMessageKey) bool {
	for _, key := range keys {
		if isInboxPath(key.MailboxPath) {
			return true
		}
	}
	return false
}

// copiesLeaving is Swift's copiesLeaving: the copies a Node change takes out of where they are. An archive
// leaves the Inbox; a delete or a move takes every copy outside its destination.
func copiesLeaving(current []StableMessageKey, kind string, destination *string) []StableMessageKey {
	var leaving []StableMessageKey
	for _, key := range current {
		outside := destination == nil || key.MailboxPath != *destination
		if kind == intentArchive {
			if strings.EqualFold(key.MailboxPath, "INBOX") && outside {
				leaving = append(leaving, key)
			}
		} else if outside {
			leaving = append(leaving, key)
		}
	}
	return leaving
}

// moveLocally is Swift's moveLocally: each key moves to destination under a local placeholder (or, with no
// destination, goes); a message left with no copy is marked deleted.
func moveLocally(o *OpTx, keys []StableMessageKey, messageID string, destination *string) error {
	for _, key := range keys {
		if destination != nil {
			if err := moveConfirmedMembershipLocally(o, key, messageID, *destination); err != nil {
				return err
			}
			continue
		}
		if _, err := o.Exec(`
			DELETE FROM mailbox_messages
			WHERE message_id = ? AND account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			messageID, key.AccountID, key.MailboxPath, key.UIDValidity, key.UID); err != nil {
			return err
		}
	}
	_, err := o.Exec(`
		UPDATE messages SET is_deleted = 1 WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM mailbox_messages WHERE message_id = ?)`, messageID, messageID)
	return err
}

// moveConfirmedMembershipLocally is Swift's moveConfirmedMembership with no provider key and no duplicate UIDs
// (the only way moveLocally calls it): the copy moves to destination under a local key (UIDVALIDITY 0, the next
// negative UID) unless the destination already holds the message; the moved copy and any local-key copy leave the
// source; with no copy left there, the message's own folder follows.
func moveConfirmedMembershipLocally(o *OpTx, key StableMessageKey, messageID, destination string) error {
	var (
		flags        sql.NullString
		internalDate sql.NullFloat64
		byteSize     sql.NullInt64
	)
	err := o.QueryRow(`
		SELECT flags, internal_date, byte_size FROM mailbox_messages
		WHERE account_id = ? AND message_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
		key.AccountID, messageID, key.MailboxPath, key.UIDValidity, key.UID,
	).Scan(&flags, &internalDate, &byteSize)
	if err == sql.ErrNoRows {
		// Swift throws ConfirmedMailboxActionConflict.membershipChanged.
		return fmt.Errorf("core store: confirmed mailbox membership changed (%s %s %d %d)", messageID, key.MailboxPath, key.UIDValidity, key.UID)
	}
	if err != nil {
		return err
	}
	var destinationHasMessage bool
	if err := o.QueryRow(`
		SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND message_id = ? AND mailbox_path = ?)`,
		key.AccountID, messageID, destination).Scan(&destinationHasMessage); err != nil {
		return err
	}
	if !destinationHasMessage {
		var minimum sql.NullInt64
		if err := o.QueryRow(`
			SELECT MIN(uid) FROM mailbox_messages
			WHERE account_id = ? AND mailbox_path = ? COLLATE NOCASE AND uid_validity = 0 AND uid < 0`,
			key.AccountID, destination).Scan(&minimum); err != nil {
			return err
		}
		var kept []string
		for _, flag := range strings.Split(flags.String, " ") {
			if flag != "" && !strings.EqualFold(flag, `\Deleted`) {
				kept = append(kept, flag)
			}
		}
		var date, size any
		if internalDate.Valid {
			date = internalDate.Float64
		}
		if byteSize.Valid {
			size = byteSize.Int64
		}
		if _, err := o.Exec(`
			INSERT INTO mailbox_messages (
				account_id, mailbox_path, uid_validity, uid, message_id, flags, internal_date, byte_size
			) VALUES (?, ?, 0, ?, ?, ?, ?, ?)`,
			key.AccountID, destination, minimum.Int64-1, messageID, strings.Join(kept, " "), date, size); err != nil {
			return err
		}
	}
	if _, err := o.Exec(`
		DELETE FROM mailbox_messages
		WHERE account_id = ? AND message_id = ? AND mailbox_path = ?
		  AND ((uid_validity = ? AND uid IN (?)) OR uid_validity = 0)`,
		key.AccountID, messageID, key.MailboxPath, key.UIDValidity, key.UID); err != nil {
		return err
	}
	var sourceKeepsACopy bool
	if err := o.QueryRow(`
		SELECT EXISTS(SELECT 1 FROM mailbox_messages WHERE account_id = ? AND message_id = ? AND mailbox_path = ?)`,
		key.AccountID, messageID, key.MailboxPath).Scan(&sourceKeepsACopy); err != nil {
		return err
	}
	if sourceKeepsACopy {
		return nil
	}
	_, err = o.Exec("UPDATE messages SET mailbox_path = ?, account_id = ? WHERE id = ? AND mailbox_path = ?",
		destination, key.AccountID, messageID, key.MailboxPath)
	return err
}

// setFlagged is Swift's setFlagged: every copy's stored flags gain `\flagged`, or lose every flag ending in
// "flagged"; the flags are lower-cased, de-duplicated and sorted.
func setFlagged(o *OpTx, messageID string, flagged bool) error {
	memberships, err := queuedMembershipRows(o, messageID)
	if err != nil {
		return err
	}
	for _, membership := range memberships {
		set := map[string]bool{}
		for _, flag := range strings.Split(membership.Flags, " ") {
			if flag != "" {
				set[strings.ToLower(flag)] = true
			}
		}
		if flagged {
			set[`\flagged`] = true
		} else {
			for flag := range set {
				if strings.HasSuffix(flag, "flagged") {
					delete(set, flag)
				}
			}
		}
		list := make([]string, 0, len(set))
		for flag := range set {
			list = append(list, flag)
		}
		sort.Strings(list)
		if _, err := o.Exec(`
			UPDATE mailbox_messages SET flags = ?
			WHERE account_id = ? AND mailbox_path = ? AND uid_validity = ? AND uid = ?`,
			strings.Join(list, " "), membership.Key.AccountID, membership.Key.MailboxPath,
			membership.Key.UIDValidity, membership.Key.UID); err != nil {
			return err
		}
	}
	return nil
}

func containsKey(keys []StableMessageKey, key StableMessageKey) bool {
	for _, candidate := range keys {
		if candidate == key {
			return true
		}
	}
	return false
}

func containsString(list []string, value string) bool {
	for _, candidate := range list {
		if candidate == value {
			return true
		}
	}
	return false
}

func uniqueKeys(keys []StableMessageKey) []StableMessageKey {
	seen := map[StableMessageKey]bool{}
	unique := make([]StableMessageKey, 0, len(keys))
	for _, key := range keys {
		if !seen[key] {
			seen[key] = true
			unique = append(unique, key)
		}
	}
	return unique
}
