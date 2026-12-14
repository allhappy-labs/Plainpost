package sqlite

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// A Sync Node account's message change that its provider or its Node confirmed is the device's state from
// that moment (port of Sources/PlainpostDB/SQLiteMailStore+ConfirmedMailChanges.swift; the rule for "newer"
// is documented there). It is written locally at confirmation, whatever the route, and the mirror never undoes
// it with a Node copy that has not caught up yet: while a Node read still lists a coordinate the change
// removed, that coordinate is left out; a read that lists none of them ends the hold. A flag holds until a
// Node read shows it. A placement the Node was only asked to make (a rule run's Junk move) ends at its
// expiresAt whatever the Node shows.
//
// The core always has `mail_confirmed_changes` with `expires_at`, so Swift's tableExists and holdsExpire
// probes are true here.

// confirmedMailChange is one message's confirmed change the Node may not show yet (Swift's ConfirmedMailChange).
type confirmedMailChange struct {
	MessageID   string
	AccountID   string
	OperationID string
	// Destination is the folder a placement change put the message in; nil when it is not known.
	Destination *string
	// HasRemoved says whether a placement is held (Swift's removedKeys != nil); RemovedKeys are the provider
	// coordinates the placement change removed.
	HasRemoved  bool
	RemovedKeys []StableMessageKey
	// DestinationKeys are the provider coordinates already in Destination before the change.
	DestinationKeys []StableMessageKey
	// Flagged is the flag the user set; nil when no flag is held.
	Flagged     *bool
	ConfirmedAt float64
	// ExpiresAt is when the placement stops being held whatever the Node shows; nil holds it until a Node
	// read shows it.
	ExpiresAt *float64
}

func (c confirmedMailChange) isEmpty() bool { return !c.HasRemoved && c.Flagged == nil }

func (c *confirmedMailChange) clearPlacement() {
	c.HasRemoved = false
	c.RemovedKeys = nil
	c.Destination = nil
	c.DestinationKeys = nil
	c.ExpiresAt = nil
}

// holdingConfirmedChanges is Swift's holdingConfirmedChanges with now = o.Now(): the memberships of a Node read
// of messageID that may be written, inside the mirror's write. A read older than the held change loses the
// coordinates the change removed (possibly all of them: the local placement then stays as it is) and shows the
// held flag; a read that reflects the change, or is newer, forgets it. A placement past its expiresAt is
// forgotten whatever the read.
func holdingConfirmedChanges(o *OpTx, messageID string, memberships []MirroredMembership) ([]MirroredMembership, error) {
	change, err := loadConfirmedChange(o, messageID)
	if err != nil || change == nil {
		return memberships, err
	}
	kept := memberships
	if change.HasRemoved {
		// A new copy in the destination doesn't make the read current: a generic IMAP Node finds a Trash copy
		// on its next page but the INBOX expunge only on a reconcile, minutes later. Only a read without the
		// removed coordinates ends the hold.
		removed := map[StableMessageKey]bool{}
		for _, key := range change.RemovedKeys {
			removed[key] = true
		}
		stale := map[StableMessageKey]bool{}
		for _, membership := range memberships {
			if removed[membership.Key] {
				stale[membership.Key] = true
			}
		}
		expired := change.ExpiresAt != nil && *change.ExpiresAt <= o.Seconds()
		if len(stale) == 0 || expired {
			change.clearPlacement()
		} else {
			filtered := make([]MirroredMembership, 0, len(memberships))
			for _, membership := range memberships {
				if !stale[membership.Key] {
					filtered = append(filtered, membership)
				}
			}
			kept = filtered
		}
	}
	if change.Flagged != nil {
		if ordered := inboxFirstMemberships(kept); len(ordered) > 0 {
			flagged := *change.Flagged
			if ordered[0].has("flagged") == flagged {
				change.Flagged = nil
			} else {
				shown := make([]MirroredMembership, 0, len(kept))
				for _, membership := range kept {
					others := make([]string, 0, len(membership.Flags)+1)
					for _, flag := range membership.Flags {
						if flag != "flagged" {
							others = append(others, flag)
						}
					}
					if flagged {
						others = append(others, "flagged")
					}
					shown = append(shown, NewMirroredMembership(membership.Key, others))
				}
				kept = shown
			}
		}
	}
	if err := saveConfirmedChange(o, *change); err != nil {
		return nil, err
	}
	return kept, nil
}

// keepConfirmedChangeExpiryAudit is Swift's keepConfirmedChangeExpiryAudit: the mirror cleared the link's audit
// retry after a Node read; a hold that read left in place (it still ends at expires_at) keeps its look at
// that time.
func keepConfirmedChangeExpiryAudit(o *OpTx, accountID, nodeMessageID, messageID string) error {
	var expiresAt sql.NullFloat64
	err := o.QueryRow(
		"SELECT expires_at FROM mail_confirmed_changes WHERE message_id = ? AND removed_keys IS NOT NULL", messageID,
	).Scan(&expiresAt)
	if err == sql.ErrNoRows || (err == nil && !expiresAt.Valid) {
		return nil
	}
	if err != nil {
		return err
	}
	_, err = o.Exec(`
		UPDATE node_mirror_message_links SET audit_retry_at = MIN(COALESCE(audit_retry_at, ?), ?)
		WHERE account_id = ? AND node_message_id = ?`,
		expiresAt.Float64, expiresAt.Float64, accountID, nodeMessageID)
	return err
}

// forgetConfirmedChange is Swift's forgetConfirmedChange: the Node removed the message, so whatever was held
// for it is settled.
func forgetConfirmedChange(o *OpTx, messageID string) error {
	_, err := o.Exec("DELETE FROM mail_confirmed_changes WHERE message_id = ?", messageID)
	return err
}

// loadConfirmedChange is Swift's confirmedChange(_:messageID:): the message's held change, nil when none.
func loadConfirmedChange(o *OpTx, messageID string) (*confirmedMailChange, error) {
	var (
		accountID, operationID   string
		destination, removedKeys sql.NullString
		destinationKeys          sql.NullString
		flagged                  sql.NullBool
		confirmedAt              float64
		expiresAt                sql.NullFloat64
	)
	err := o.QueryRow(`
		SELECT account_id, operation_id, destination, removed_keys, destination_keys, flagged, confirmed_at, expires_at
		FROM mail_confirmed_changes WHERE message_id = ?`, messageID,
	).Scan(&accountID, &operationID, &destination, &removedKeys, &destinationKeys, &flagged, &confirmedAt, &expiresAt)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	change := &confirmedMailChange{MessageID: messageID, AccountID: accountID, OperationID: operationID, ConfirmedAt: confirmedAt}
	if destination.Valid {
		value := destination.String
		change.Destination = &value
	}
	if removedKeys.Valid {
		change.HasRemoved = true
		change.RemovedKeys = decodeConfirmedKeys(removedKeys.String, accountID)
	}
	keysText := "[]"
	if destinationKeys.Valid {
		keysText = destinationKeys.String
	}
	change.DestinationKeys = decodeConfirmedKeys(keysText, accountID)
	if flagged.Valid {
		value := flagged.Bool
		change.Flagged = &value
	}
	if expiresAt.Valid {
		value := expiresAt.Float64
		change.ExpiresAt = &value
	}
	return change, nil
}

// saveConfirmedChange is Swift's saveConfirmedChange: an empty change deletes the row, otherwise it is upserted
// (with expires_at written by its own statement, as Swift does).
func saveConfirmedChange(o *OpTx, change confirmedMailChange) error {
	if change.isEmpty() {
		_, err := o.Exec("DELETE FROM mail_confirmed_changes WHERE message_id = ?", change.MessageID)
		return err
	}
	var destination, removed, flagged, expires any
	if change.Destination != nil {
		destination = *change.Destination
	}
	if change.HasRemoved {
		removed = encodeConfirmedKeys(change.RemovedKeys)
	}
	if change.Flagged != nil {
		flagged = *change.Flagged
	}
	if change.ExpiresAt != nil {
		expires = *change.ExpiresAt
	}
	if _, err := o.Exec(`
		INSERT INTO mail_confirmed_changes (
			message_id, account_id, operation_id, destination, removed_keys, destination_keys, flagged, confirmed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(message_id) DO UPDATE SET
			account_id = excluded.account_id, operation_id = excluded.operation_id,
			destination = excluded.destination, removed_keys = excluded.removed_keys,
			destination_keys = excluded.destination_keys, flagged = excluded.flagged,
			confirmed_at = excluded.confirmed_at`,
		change.MessageID, change.AccountID, change.OperationID, destination, removed,
		encodeConfirmedKeys(change.DestinationKeys), flagged, change.ConfirmedAt,
	); err != nil {
		return err
	}
	_, err := o.Exec("UPDATE mail_confirmed_changes SET expires_at = ? WHERE message_id = ?", expires, change.MessageID)
	return err
}

// encodeConfirmedKeys is Swift's encodeKeys: `[[path,uidValidity,uid],…]` sorted by path, UIDVALIDITY and UID,
// in JSONSerialization's text (no spaces, "/" written as `\/`).
func encodeConfirmedKeys(keys []StableMessageKey) string {
	sorted := append([]StableMessageKey{}, keys...)
	sort.SliceStable(sorted, func(i, j int) bool { return stableKeyLess(sorted[i], sorted[j]) })
	var out strings.Builder
	out.WriteByte('[')
	for index, key := range sorted {
		if index > 0 {
			out.WriteByte(',')
		}
		fmt.Fprintf(&out, "[%s,%d,%d]", foundationJSONString(key.MailboxPath), key.UIDValidity, key.UID)
	}
	out.WriteByte(']')
	return out.String()
}

// decodeConfirmedKeys is Swift's decodeKeys: rows that aren't [string, int, int] are skipped; text that isn't
// a JSON array of arrays is no keys.
func decodeConfirmedKeys(text, accountID string) []StableMessageKey {
	rows, ok := decodeJSONRows(text)
	if !ok {
		return []StableMessageKey{}
	}
	keys := make([]StableMessageKey, 0, len(rows))
	for _, row := range rows {
		if len(row) != 3 {
			continue
		}
		path, ok1 := row[0].(string)
		validity, ok2 := jsonInt(row[1])
		uid, ok3 := jsonInt(row[2])
		if !ok1 || !ok2 || !ok3 {
			continue
		}
		keys = append(keys, StableMessageKey{AccountID: accountID, MailboxPath: path, UIDValidity: validity, UID: uid})
	}
	return keys
}

// stableKeyLess orders keys as Swift's (mailboxPath, uidValidity, uid) tuple comparison.
func stableKeyLess(left, right StableMessageKey) bool {
	if left.MailboxPath != right.MailboxPath {
		return left.MailboxPath < right.MailboxPath
	}
	if left.UIDValidity != right.UIDValidity {
		return left.UIDValidity < right.UIDValidity
	}
	return left.UID < right.UID
}

// decodeJSONRows decodes text as Swift's `JSONSerialization.jsonObject(...) as? [[Any]]`: false unless every
// element is an array.
func decodeJSONRows(text string) ([][]any, bool) {
	decoder := json.NewDecoder(bytes.NewReader([]byte(text)))
	decoder.UseNumber()
	var value any
	if err := decoder.Decode(&value); err != nil {
		return nil, false
	}
	if decoder.More() {
		return nil, false
	}
	list, ok := value.([]any)
	if !ok {
		return nil, false
	}
	rows := make([][]any, 0, len(list))
	for _, element := range list {
		row, ok := element.([]any)
		if !ok {
			return nil, false
		}
		rows = append(rows, row)
	}
	return rows, true
}

// jsonInt is a JSON number as Swift's `as? Int`: an integral value only.
func jsonInt(value any) (int64, bool) {
	number, ok := value.(json.Number)
	if !ok {
		return 0, false
	}
	if integer, err := number.Int64(); err == nil {
		return integer, true
	}
	float, err := number.Float64()
	if err != nil || float != float64(int64(float)) {
		return 0, false
	}
	return int64(float), true
}

// foundationJSONString writes s as Foundation's JSONSerialization does: `"` and `\` escaped, "/" as `\/`,
// \b \f \n \r \t, other control characters as lower-case \u00xx, everything else (non-ASCII included) as is.
func foundationJSONString(s string) string {
	var out strings.Builder
	out.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			out.WriteString(`\"`)
		case '\\':
			out.WriteString(`\\`)
		case '/':
			out.WriteString(`\/`)
		case '\b':
			out.WriteString(`\b`)
		case '\f':
			out.WriteString(`\f`)
		case '\n':
			out.WriteString(`\n`)
		case '\r':
			out.WriteString(`\r`)
		case '\t':
			out.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(&out, `\u%04x`, r)
			} else {
				out.WriteRune(r)
			}
		}
	}
	out.WriteByte('"')
	return out.String()
}
