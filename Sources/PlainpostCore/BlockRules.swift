import Foundation

/// What the message menu's Block entries block: one sender address, or everyone at a domain.
///
/// Blocking is an ordinary mail rule (spec D1): one `From` condition, Move to Junk and
/// Suppress Notification, named "Blocked: <value>". It shows and edits in Rules & Labels
/// like any other rule. The factory, the recogniser (a rule Block made, or one shaped exactly
/// like it; a richer rule is the user's own and is never offered for Unblock), its copies and
/// the index are the core's (`core/policy/triage`, phase 5 decision 13): `CoreMailRulePolicy`
/// in PlainpostDB.
public enum BlockTarget: Equatable, Sendable {
    case sender(String)
    case domain(String)
}
