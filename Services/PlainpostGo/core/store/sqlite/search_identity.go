package sqlite

import "strings"

// StableMessageIdentity is MailSearchStableIdentity.message, for search rows built outside the engine (the Node
// phase, P6-n): "message|" and the account and message IDs' UTF-8 bytes in upper-case hex.
func StableMessageIdentity(accountID, messageID string) string {
	return stableMessageIdentity(accountID, messageID)
}

// StableThreadIdentity is MailSearchStableIdentity.thread: "thread|" and the account and thread IDs' UTF-8 bytes in
// upper-case hex.
func StableThreadIdentity(accountID, threadID string) string {
	return stableThreadPrefix + strings.ToUpper(hexString(accountID)) + "|" + strings.ToUpper(hexString(threadID))
}
