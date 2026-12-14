import Foundation

/// What Mute mutes: one conversation (by its root's Message-ID, in the account it is in), or
/// every future message from one address.
///
/// Muting is an ordinary mail rule (spec §5.4): one thread or `From` condition, Skip Inbox and
/// Suppress Notification, named "Muted: <subject>" or "Muted: <address>". Muted mail is not
/// marked read. It shows and edits in Rules & Labels like any other rule. The factory, the
/// recogniser (a rule Mute made, or one shaped exactly like it) and the index are the core's
/// (`core/policy/triage`, phase 5 decision 13): `CoreMailRulePolicy` in PlainpostDB.
public enum MuteTarget: Equatable, Sendable {
    case thread(rootMessageID: String, subject: String, accountID: AccountID)
    case sender(address: String)
}
