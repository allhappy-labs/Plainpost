package sqlite

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/allhappy-labs/plainpost/services/core/mail/bodytext"
	"github.com/allhappy-labs/plainpost/services/core/policy/searchrank"
)

// The search projection (mail_search_documents; its FTS5 index follows through the triggers in schemaSQL), as
// Swift's SQLiteMailSearchProjectionWriter.upsert writes it. The core writes it from phase 4 (decision 15) and,
// since phase 5, answers every search over it (search_run.go).

// errUnreadableSearchSource marks a stored value the projection can't decode (a message's labels_json, a document's
// attachment JSON): the row's data is bad, not the store. The repair pass skips such a message.
var errUnreadableSearchSource = errors.New("unreadable search source")

// searchMetadata is Swift's IncomingMessageSearchMetadata: what a sync knows that the messages row doesn't keep.
type searchMetadata struct {
	to, cc, bcc []string
	attachments []attachmentMeta
	identifiers []string
}

// attachmentMeta is Swift's IncomingMessageAttachmentMetadata, encoded with MailSearchJSON (sorted keys, no
// escaped slashes; a nil MIME type is left out).
type attachmentMeta struct {
	Filename string  `json:"filename"`
	MIMEType *string `json:"mimeType,omitempty"`
}

// retainedSearch is what the current projection row keeps (currentProjectionMetadata); found is false when the
// message has no row.
type retainedSearch struct {
	to, cc, bcc, filenames, identifiers string
	attachments                         []attachmentMeta
	found                               bool
}

// refreshSearchIfIndexable is Swift's refreshSearchProjectionIfIndexable: the row is written when the message has
// an account (its own, a membership's or its thread's), else removed.
func refreshSearchIfIndexable(ctx context.Context, tx sqlTx, messageID string) error {
	indexable, err := searchIndexable(ctx, tx, messageID)
	if err != nil {
		return err
	}
	if !indexable {
		_, err := tx.ExecContext(ctx, `DELETE FROM mail_search_documents WHERE message_id = ?`, messageID)
		return err
	}
	return upsertSearch(ctx, tx, messageID, nil)
}

// searchIndexable reports whether the message has an account: its own, a membership's or its thread's.
func searchIndexable(ctx context.Context, tx sqlTx, messageID string) (bool, error) {
	var indexable bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(
            SELECT 1 FROM messages m
            WHERE m.id = ?
              AND COALESCE(
                  NULLIF(m.account_id, ''),
                  (SELECT MIN(mm.account_id) FROM mailbox_messages mm WHERE mm.message_id = m.id),
                  (SELECT t.account_id FROM threads t WHERE t.id = m.thread_id LIMIT 1)
              ) IS NOT NULL)`, messageID).Scan(&indexable)
	if err != nil {
		return false, fmt.Errorf("core store: search indexable: %w", err)
	}
	return indexable, nil
}

// upsertSearch is SQLiteMailSearchProjectionWriter.upsert with persistsAttachmentMetadata. metadata is the sync's
// (nil on a refresh, which keeps what the row has).
func upsertSearch(ctx context.Context, tx sqlTx, messageID string, metadata *searchMetadata) error {
	_, err := writeSearchDocument(ctx, tx, messageID, metadata, false)
	return err
}

// writeSearchDocument is upsertSearch, reporting whether it wrote the row (the upsert skips a row that wouldn't
// change). keepSyncMetadata is the repair pass's (search_repair.go): a stored row keeps its to, cc and bcc as they
// are, where a refresh would take the messages row's lists, so the pass recomputes only what the canonical rows
// decide.
func writeSearchDocument(ctx context.Context, tx sqlTx, messageID string, metadata *searchMetadata, keepSyncMetadata bool) (bool, error) {
	return writeSearchDocumentOver(ctx, tx, messageID, metadata, keepSyncMetadata, nil)
}

// writeSearchDocumentOver is writeSearchDocument; a refresh (metadata nil) with stored set reads stored as the row's
// retained metadata instead of the stored row's (a mirror commit's deferred write, OpTx.flushSearch).
func writeSearchDocumentOver(ctx context.Context, tx sqlTx, messageID string, metadata *searchMetadata, keepSyncMetadata bool,
	stored *retainedSearch) (bool, error) {
	var (
		accountID, threadID, senderDisplayName, bodyHTML sql.NullString
		senderEmail, subject, preview, bodyText          string
		labelsJSON, toEmails, ccEmails                   string
		isSeen, isDeleted                                int64
		sentAt                                           sql.NullFloat64
		sortDate                                         float64
	)
	err := tx.QueryRowContext(ctx, `WITH resolved_message AS (
            SELECT m.*,
                COALESCE(
                    NULLIF(m.account_id, ''),
                    (SELECT MIN(mm.account_id) FROM mailbox_messages mm WHERE mm.message_id = m.id),
                    (SELECT t.account_id FROM threads t WHERE t.id = m.thread_id LIMIT 1)
                ) AS resolved_account_id
            FROM messages m WHERE m.id = ?
        )
        SELECT m.resolved_account_id, m.thread_id, m.from_email, m.from_display_name, m.subject, m.preview,
            `+bodyTextOf("m.id")+`, `+bodyHTMLOf("m.id")+`, m.labels_json, m.is_seen, m.is_deleted, m.sent_at, m.to_emails, m.cc_emails,
            COALESCE(m.sent_at, (SELECT MAX(mm.internal_date) FROM mailbox_messages mm
                WHERE mm.message_id = m.id AND mm.account_id = m.resolved_account_id), 0)
        FROM resolved_message m`, messageID).Scan(&accountID, &threadID, &senderEmail, &senderDisplayName, &subject,
		&preview, &bodyText, &bodyHTML, &labelsJSON, &isSeen, &isDeleted, &sentAt, &toEmails, &ccEmails, &sortDate)
	if err != nil {
		return false, fmt.Errorf("core store: search source %s: %w", messageID, err)
	}
	if !accountID.Valid || accountID.String == "" {
		return false, fmt.Errorf("core store: search: message %s has no account", messageID)
	}
	var labels []string
	if err := json.Unmarshal([]byte(labelsJSON), &labels); err != nil {
		return false, fmt.Errorf("core store: search: labels of %s: %w: %w", messageID, errUnreadableSearchSource, err)
	}
	normalizedLabels := uniqueSortedFold(labels)
	labelTokens := map[string]bool{}
	for _, label := range normalizedLabels {
		labelTokens[normalizedToken(label)] = true
	}

	rows, err := tx.QueryContext(ctx, `SELECT mm.mailbox_path, mm.flags, mb.id,
            COALESCE(NULLIF(mb.name, ''), mm.mailbox_path), COALESCE(NULLIF(mb.path, ''), mm.mailbox_path), mb.special_use
        FROM mailbox_messages mm
        LEFT JOIN mailboxes mb ON mb.account_id = mm.account_id AND mb.path = mm.mailbox_path COLLATE NOCASE
        WHERE mm.message_id = ? AND mm.account_id = ?
        ORDER BY COALESCE(mb.id, ''), mm.mailbox_path, mm.uid`, messageID, accountID.String)
	if err != nil {
		return false, fmt.Errorf("core store: search memberships: %w", err)
	}
	var mailboxIDs, mailboxNames []string
	isInbox, isSent, isTrash := false, false, false
	isFlagged, isDelegated := labelTokens["flagged"], labelTokens["delegated"]
	for rows.Next() {
		var (
			membershipPath, flags, name, canonicalPath string
			mailboxID, specialUse                      sql.NullString
		)
		if err := rows.Scan(&membershipPath, &flags, &mailboxID, &name, &canonicalPath, &specialUse); err != nil {
			rows.Close()
			return false, fmt.Errorf("core store: search memberships: %w", err)
		}
		if mailboxID.Valid && mailboxID.String != "" {
			mailboxIDs = append(mailboxIDs, mailboxID.String)
		}
		if name != "" {
			mailboxNames = append(mailboxNames, name)
		}
		var special *string
		if specialUse.Valid {
			special = &specialUse.String
		}
		inbox, sent, trash := mailboxRoleTokens(special, name, canonicalPath)
		isInbox, isSent, isTrash = isInbox || inbox, isSent || sent, isTrash || trash
		for _, token := range strings.FieldsFunc(flags, isFlagSeparator) {
			switch normalizedToken(token) {
			case "flagged":
				isFlagged = true
			case "delegated":
				isDelegated = true
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("core store: search memberships: %w", err)
	}

	var retained retainedSearch
	if stored != nil {
		retained = *stored
	} else if retained, err = currentSearchMetadata(ctx, tx, messageID); err != nil {
		return false, err
	}
	var toValue, ccValue, bccValue, filenames, identifiers string
	var attachments []attachmentMeta
	if metadata != nil {
		toValue = strings.Join(uniqueSortedFold(metadata.to), " ")
		ccValue = strings.Join(uniqueSortedFold(metadata.cc), " ")
		bccValue = strings.Join(uniqueSortedFold(metadata.bcc), " ")
		attachments = metadata.attachments
		names := make([]string, 0, len(metadata.attachments))
		for _, a := range metadata.attachments {
			names = append(names, a.Filename)
		}
		filenames = strings.Join(uniqueSortedFold(names), " ")
		identifiers = strings.Join(uniqueSortedFold(metadata.identifiers), " ")
	} else {
		toValue, ccValue, bccValue = retained.to, retained.cc, retained.bcc
		if v := nonEmpty(toEmails); v != "" && !(keepSyncMetadata && retained.found) {
			toValue = v
		}
		if v := nonEmpty(ccEmails); v != "" && !(keepSyncMetadata && retained.found) {
			ccValue = v
		}
		attachments, filenames, identifiers = retained.attachments, retained.filenames, retained.identifiers
	}
	attachments = normalizedAttachments(attachments)
	hasAttachments := len(attachments) > 0 || strings.TrimFunc(filenames, unicode.IsSpace) != ""
	hasDocuments := false
	if len(attachments) == 0 {
		for _, name := range strings.Fields(filenames) {
			if isDocument(name, nil) {
				hasDocuments = true
				break
			}
		}
	} else {
		for _, a := range attachments {
			if isDocument(a.Filename, a.MIMEType) {
				hasDocuments = true
				break
			}
		}
	}
	attachmentJSON, err := mailSearchJSON(attachments)
	if err != nil {
		return false, err
	}
	var senderParts []string
	if senderDisplayName.Valid {
		if v := nonEmpty(senderDisplayName.String); v != "" {
			senderParts = append(senderParts, v)
		}
	}
	if v := nonEmpty(senderEmail); v != "" {
		senderParts = append(senderParts, v)
	}
	searchText, fingerprint := searchableBody(bodyText, bodyHTML)

	result, err := tx.ExecContext(ctx, `INSERT INTO mail_search_documents (
            message_id, thread_id, account_id, sent_at, sort_date,
            sender, sender_email, sender_display_name, to_value, cc_value, bcc_value,
            subject, preview, body_text, body_source_fingerprint, filenames, attachment_metadata_json, identifiers,
            labels, mailbox_ids, mailbox_names, is_seen, is_flagged, is_delegated, is_deleted,
            is_trash, is_inbox, is_sent, has_attachments, has_documents
        ) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
        ON CONFLICT(message_id) DO UPDATE SET
            thread_id = excluded.thread_id, account_id = excluded.account_id, sent_at = excluded.sent_at,
            sort_date = excluded.sort_date, sender = excluded.sender, sender_email = excluded.sender_email,
            sender_display_name = excluded.sender_display_name, to_value = excluded.to_value,
            cc_value = excluded.cc_value, bcc_value = excluded.bcc_value, subject = excluded.subject,
            preview = excluded.preview, body_text = excluded.body_text,
            body_source_fingerprint = excluded.body_source_fingerprint, filenames = excluded.filenames,
            attachment_metadata_json = excluded.attachment_metadata_json, identifiers = excluded.identifiers,
            labels = excluded.labels, mailbox_ids = excluded.mailbox_ids, mailbox_names = excluded.mailbox_names,
            is_seen = excluded.is_seen, is_flagged = excluded.is_flagged, is_delegated = excluded.is_delegated,
            is_deleted = excluded.is_deleted, is_trash = excluded.is_trash, is_inbox = excluded.is_inbox,
            is_sent = excluded.is_sent, has_attachments = excluded.has_attachments,
            has_documents = excluded.has_documents
        WHERE mail_search_documents.thread_id IS NOT excluded.thread_id
           OR mail_search_documents.account_id IS NOT excluded.account_id
           OR mail_search_documents.sent_at IS NOT excluded.sent_at
           OR mail_search_documents.sort_date IS NOT excluded.sort_date
           OR mail_search_documents.sender IS NOT excluded.sender
           OR mail_search_documents.sender_email IS NOT excluded.sender_email
           OR mail_search_documents.sender_display_name IS NOT excluded.sender_display_name
           OR mail_search_documents.to_value IS NOT excluded.to_value
           OR mail_search_documents.cc_value IS NOT excluded.cc_value
           OR mail_search_documents.bcc_value IS NOT excluded.bcc_value
           OR mail_search_documents.subject IS NOT excluded.subject
           OR mail_search_documents.preview IS NOT excluded.preview
           OR mail_search_documents.body_text IS NOT excluded.body_text
           OR mail_search_documents.body_source_fingerprint IS NOT excluded.body_source_fingerprint
           OR mail_search_documents.filenames IS NOT excluded.filenames
           OR mail_search_documents.attachment_metadata_json IS NOT excluded.attachment_metadata_json
           OR mail_search_documents.identifiers IS NOT excluded.identifiers
           OR mail_search_documents.labels IS NOT excluded.labels
           OR mail_search_documents.mailbox_ids IS NOT excluded.mailbox_ids
           OR mail_search_documents.mailbox_names IS NOT excluded.mailbox_names
           OR mail_search_documents.is_seen IS NOT excluded.is_seen
           OR mail_search_documents.is_flagged IS NOT excluded.is_flagged
           OR mail_search_documents.is_delegated IS NOT excluded.is_delegated
           OR mail_search_documents.is_deleted IS NOT excluded.is_deleted
           OR mail_search_documents.is_trash IS NOT excluded.is_trash
           OR mail_search_documents.is_inbox IS NOT excluded.is_inbox
           OR mail_search_documents.is_sent IS NOT excluded.is_sent
           OR mail_search_documents.has_attachments IS NOT excluded.has_attachments
           OR mail_search_documents.has_documents IS NOT excluded.has_documents`,
		messageID, threadID, accountID.String, sentAt, sortDate,
		strings.Join(senderParts, " "), senderEmail, senderDisplayName, toValue, ccValue, bccValue,
		subject, preview, searchText, fingerprint, filenames, attachmentJSON, identifiers,
		strings.Join(normalizedLabels, " "), strings.Join(uniqueSortedFold(mailboxIDs), " "),
		strings.Join(uniqueSortedFold(mailboxNames), " "), isSeen, boolInt(isFlagged), boolInt(isDelegated), isDeleted,
		boolInt(isTrash), boolInt(isInbox), boolInt(isSent), boolInt(hasAttachments), boolInt(hasDocuments))
	if err != nil {
		return false, fmt.Errorf("core store: search upsert %s: %w", messageID, err)
	}
	written, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("core store: search upsert %s: %w", messageID, err)
	}
	return written > 0, nil
}

// storedSearchMetadata is what currentSearchMetadata reads back after an upsert with metadata wrote the row.
func storedSearchMetadata(metadata *searchMetadata) retainedSearch {
	names := make([]string, 0, len(metadata.attachments))
	for _, a := range metadata.attachments {
		names = append(names, a.Filename)
	}
	return retainedSearch{
		to: strings.Join(uniqueSortedFold(metadata.to), " "), cc: strings.Join(uniqueSortedFold(metadata.cc), " "),
		bcc: strings.Join(uniqueSortedFold(metadata.bcc), " "), filenames: strings.Join(uniqueSortedFold(names), " "),
		identifiers: strings.Join(uniqueSortedFold(metadata.identifiers), " "),
		attachments: normalizedAttachments(metadata.attachments), found: true,
	}
}

func currentSearchMetadata(ctx context.Context, tx sqlTx, messageID string) (retainedSearch, error) {
	var r retainedSearch
	var attachmentJSON string
	err := tx.QueryRowContext(ctx, `SELECT to_value, cc_value, bcc_value, filenames, identifiers, attachment_metadata_json
        FROM mail_search_documents WHERE message_id = ?`, messageID).Scan(&r.to, &r.cc, &r.bcc, &r.filenames,
		&r.identifiers, &attachmentJSON)
	if err == sql.ErrNoRows {
		return retainedSearch{}, nil
	}
	if err != nil {
		return retainedSearch{}, fmt.Errorf("core store: search row: %w", err)
	}
	r.found = true
	if attachmentJSON != "" {
		if err := json.Unmarshal([]byte(attachmentJSON), &r.attachments); err != nil {
			return retainedSearch{}, fmt.Errorf("core store: search attachments of %s: %w: %w", messageID, errUnreadableSearchSource, err)
		}
	}
	return r, nil
}

// searchableBody is the projection's body text and the fingerprint of the HTML it came from (nil for the plain
// part): Swift's searchableBody without its process cache, which only saves renders.
func searchableBody(bodyText string, bodyHTML sql.NullString) (string, any) {
	if bodyText != "" || !bodyHTML.Valid || bodyHTML.String == "" {
		return bodyText, nil
	}
	return bodytext.HTMLText(bodyHTML.String), htmlFingerprint(bodyHTML.String)
}

// htmlFingerprint is HTMLSearchTextCache.fingerprint: the UTF-8 byte count, then the first 8 bytes of the SHA-256.
func htmlFingerprint(html string) string {
	digest := sha256.Sum256([]byte(html))
	return fmt.Sprintf("%d:%s", len(html), hex.EncodeToString(digest[:8]))
}

// mailboxRoleTokens is SQLiteMailSearchProjectionWriter.mailboxRoleTokens.
func mailboxRoleTokens(specialUse *string, name, path string) (inbox, sent, trash bool) {
	special := ""
	if specialUse != nil {
		special = lettersLowered(*specialUse)
	}
	fallbacks := []string{lettersLowered(name), lettersLowered(path)}
	inbox = special == "inbox" || slices.Contains(fallbacks, "inbox")
	sent = special == "sent" || slices.ContainsFunc(fallbacks, func(v string) bool {
		return v == "sent" || v == "sentitems" || v == "sentmessages"
	})
	trash = special == "trash" || isTrashMailbox(path, specialUse)
	return inbox, sent, trash
}

func lettersLowered(value string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(value) {
		if unicode.IsLetter(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// trashNames are TrashMailbox.knownNames.
var trashNames = []string{
	"trash", "deleted messages", "deleted items", "bin", "deleted",
	"papierkorb", "gelöschte elemente", "gelöschte objekte",
	"corbeille", "éléments supprimés",
	"papelera", "elementos eliminados",
	"cestino", "posta eliminata", "elementi eliminati",
	"lixeira", "lixo", "itens excluídos", "itens eliminados",
	"prullenbak", "verwijderde items",
	"papperskorgen", "borttagna objekt",
	"papirkurv", "slettede elementer", "slettet post",
	"roskakori", "poistetut",
	"kosz", "elementy usunięte",
	"koš", "odstraněná pošta",
	"корзина", "удаленные", "удалённые",
	"çöp kutusu", "çöp",
	"ゴミ箱", "削除済みアイテム",
	"垃圾桶", "已删除邮件", "已删除",
	"휴지통",
}

// isTrashMailbox is TrashMailbox.isTrash(path:specialUse:).
func isTrashMailbox(mailboxPath string, specialUse *string) bool {
	if specialUse != nil && strings.EqualFold(*specialUse, `\Trash`) {
		return true
	}
	if specialUse != nil && *specialUse != "" {
		return false
	}
	name, ok := trashCandidateName(mailboxPath)
	return ok && slices.Contains(trashNames, strings.ToLower(name))
}

func trashCandidateName(raw string) (string, bool) {
	decoded := decodeModifiedUTF7(raw)
	for _, parent := range []string{"[Gmail]/", "[Google Mail]/", "INBOX/", "INBOX."} {
		if len([]rune(decoded)) > len([]rune(parent)) && strings.HasPrefix(strings.ToUpper(decoded), strings.ToUpper(parent)) {
			name := string([]rune(decoded)[len([]rune(parent)):])
			if strings.Contains(name, "/") {
				return "", false
			}
			return name, true
		}
	}
	if strings.Contains(decoded, "/") {
		return "", false
	}
	return decoded, true
}

// decodeModifiedUTF7 is TrashMailbox.decodeModifiedUTF7 (RFC 3501 5.1.3); undecodable input comes back unchanged.
func decodeModifiedUTF7(value string) string {
	if !strings.Contains(value, "&") {
		return value
	}
	var out strings.Builder
	for i := 0; i < len(value); {
		if value[i] != '&' {
			out.WriteByte(value[i])
			i++
			continue
		}
		end := strings.IndexByte(value[i:], '-')
		if end < 0 {
			return value
		}
		encoded := value[i+1 : i+end]
		if encoded == "" {
			out.WriteByte('&')
		} else {
			decoded, ok := decodeUTF16Base64(strings.ReplaceAll(encoded, ",", "/"))
			if !ok {
				return value
			}
			out.WriteString(decoded)
		}
		i += end + 1
	}
	return out.String()
}

func decodeUTF16Base64(encoded string) (string, bool) {
	for len(encoded)%4 != 0 {
		encoded += "="
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data)%2 != 0 {
		return "", false
	}
	units := make([]uint16, len(data)/2)
	for i := range units {
		units[i] = uint16(data[2*i])<<8 | uint16(data[2*i+1])
	}
	return string(utf16.Decode(units)), true
}

// isDocument is searchrank.IsDocument (MailSearchDocumentClassifier.isDocument).
func isDocument(filename string, mimeType *string) bool {
	return searchrank.IsDocument(filename, mimeType)
}

func normalizedAttachments(list []attachmentMeta) []attachmentMeta {
	seen := map[string]bool{}
	out := []attachmentMeta{}
	for _, a := range list {
		key := a.Filename + "\x00"
		if a.MIMEType != nil {
			key += "1" + *a.MIMEType
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, a)
	}
	order := localizedOrder()
	slices.SortStableFunc(out, func(l, r attachmentMeta) int {
		if c := order(l.Filename, r.Filename); c != 0 {
			return c
		}
		return strings.Compare(deref(l.MIMEType), deref(r.MIMEType))
	})
	return out
}

// mailSearchJSON is MailSearchJSON's encoding: sorted keys, slashes and HTML characters as they are.
func mailSearchJSON(value any) (string, error) {
	var b bytes.Buffer
	encoder := json.NewEncoder(&b)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(value); err != nil {
		return "", fmt.Errorf("core store: search json: %w", err)
	}
	return strings.TrimSuffix(b.String(), "\n"), nil
}

// uniqueSortedFold is the projection's uniqueSorted: trimmed, non-empty, distinct, in Swift's
// localizedCaseInsensitiveCompare order (localizedOrder). P5-S1's repair gate found the simple case folding this
// approximated it with disagreeing with Swift on punctuation ("a_b" sorts before "a-b" and "a.b" there), so a pass over
// Swift's documents would have rewritten every list that held such values.
func uniqueSortedFold(values []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, value := range values {
		v := nonEmpty(value)
		if v == "" || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	slices.SortFunc(out, localizedOrder())
	return out
}

// localizedOrder is Swift's localizedCaseInsensitiveCompare (localizedCaseInsensitiveOrder), with values it finds
// the same ordered by their bytes: Swift's order for them depends on a Set's, which no port can follow.
func localizedOrder() func(l, r string) int {
	order := localizedCaseInsensitiveOrder()
	return func(l, r string) int {
		if c := order(l, r); c != 0 {
			return c
		}
		return strings.Compare(l, r)
	}
}

func compareFold(l, r string) int {
	if c := strings.Compare(strings.ToLower(l), strings.ToLower(r)); c != 0 {
		return c
	}
	return strings.Compare(l, r)
}

func nonEmpty(value string) string {
	return strings.TrimFunc(value, unicode.IsSpace)
}

// normalizedToken trims what isn't alphanumeric from both ends and lowercases.
func normalizedToken(value string) string {
	return strings.ToLower(strings.TrimFunc(value, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }))
}

func isFlagSeparator(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune(",()[]", r)
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

func deref(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}
