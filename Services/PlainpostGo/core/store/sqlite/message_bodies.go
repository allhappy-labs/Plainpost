package sqlite

// A message's bodies live in message_bodies, out of its messages row (schema 25, ST-8). With them inline every row
// was as fat as its mail, and a list or a count that reads no body still paged through them: 2 to 10 times slower
// with real bodies. The row goes with its message (ON DELETE CASCADE).

// messageBodyUpsertSQL writes a message's bodies: its ID, its text, and its HTML or NULL.
const messageBodyUpsertSQL = `INSERT INTO message_bodies (message_id, body_text, body_html) VALUES (?, ?, ?)
    ON CONFLICT(message_id) DO UPDATE SET body_text = excluded.body_text, body_html = excluded.body_html`

// bodyTextOf and bodyHTMLOf are a message's body columns as an expression over its ID, for a read that selects
// them beside the row: a lookup by primary key, made only for the rows the read returns. A message without a
// bodies row reads as it did with the columns' defaults, an empty text and no HTML.
func bodyTextOf(messageID string) string {
	return "COALESCE((SELECT body_text FROM message_bodies WHERE message_id = " + messageID + "), '')"
}

func bodyHTMLOf(messageID string) string {
	return "(SELECT body_html FROM message_bodies WHERE message_id = " + messageID + ")"
}
