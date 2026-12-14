package sqlite

import "strings"

// A local message is every folder copy of one RFC message, and the copies can disagree: mail to yourself is unread
// in the Inbox and read in Sent, a copy waiting for its expunge is \Deleted while another is not. The message has
// one read state and one deleted state, so one copy decides: the Inbox copy when there is one, else the first by
// folder path (bytes), UIDVALIDITY and UID. Direct sync and the Node mirror both took the state from whichever copy
// they wrote last, so it flipped with the order of the writes (DS-4, MR-3). Mark Read and Mark Unread store on every
// server copy, so the copies converge.
//
// decidingCopyFlagsSQL reads that copy's stored flags for a message ID.
const decidingCopyFlagsSQL = `SELECT flags FROM mailbox_messages WHERE message_id = ?
	ORDER BY (mailbox_path = 'INBOX' COLLATE NOCASE) DESC, CAST(mailbox_path AS BLOB), uid_validity, uid
	LIMIT 1`

// copyState is the read and deleted state stored flags say (`\seen \flagged`, any case; "" for none yet).
func copyState(flags string) (seen, deleted bool) {
	for _, flag := range strings.Split(swiftLowercased(flags), " ") {
		switch flag {
		case `\seen`:
			seen = true
		case `\deleted`:
			deleted = true
		}
	}
	return seen, deleted
}
