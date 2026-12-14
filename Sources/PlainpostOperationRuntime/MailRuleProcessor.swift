import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostOperations

/// Which new-mail alerts the rules silence (the Mac service's awaiting-rules alerts): the account's enabled rules,
/// evaluated by the core. It reads the same rules as the core's sync pass and silences on every route, so where the
/// rules run (this device or the account's Sync Node, CR-9) never changes which alerts are silenced. It records
/// nothing.
public enum MailRuleNotificationPolicy {
    public static func evaluate(
        messageIDs: [MessageID],
        accountID: AccountID,
        store: SQLiteMailStore,
        evaluator: any MailRuleEvaluating = MailRuleEvaluation.installed
    ) throws -> Set<MessageID> {
        let orderedIDs = Array(Set(messageIDs)).sorted { $0.rawValue < $1.rawValue }
        let rules = try store.mailRules(effectiveFor: accountID).filter(\.isEnabled)
        let messages = try store.messageSummaries(ids: orderedIDs)
        // Degrading: an evaluator that fails answers "no rule matched", so a broken core never
        // silences new mail (MailRuleEvaluation.degrading).
        let outcomes = try MailRuleEvaluation.degrading(evaluator).evaluate(
            rules, against: messages.map { MailRuleCandidateMessage(message: $0, accountID: accountID) }
        )
        return Set(zip(messages, outcomes).compactMap { message, outcome in
            !outcome.matchedRuleIDs.isEmpty && outcome.actions.contains(.suppressNotification) ? message.id : nil
        })
    }
}

/// Apply to Existing and Block's existing mail (CR-9, #82; core-account-registry design §3): a thin client of the
/// core. The core decides where each account's rules run, previews a rule (`PreviewRuleOnExisting`) and runs it on
/// existing mail (`ApplyRuleToExisting`: the device's matches, the Undo hold, a Node's request through its user-record
/// outbox); new mail gets its rules in the core's sync pass. Nothing here evaluates rules, fences a source or picks a
/// mode.
public final class MailRuleProcessor: @unchecked Sendable {
    private let store: SQLiteMailStore

    public init(store: SQLiteMailStore) {
        self.store = store
    }

    /// The Inbox mail `rule` would act on now, as the core previews it (`PreviewRuleOnExisting`): a Direct
    /// account's matches run on this device; a Sync Node account whose Node runs rules counts only with
    /// `includingNodeAccounts` (Block's existing mail), and its Node moves them, deciding Junk folders and mail a
    /// rule already acted on for itself. An account whose rules nobody runs here (an older Node, one not read yet)
    /// is left out.
    public func previewExisting(rule: MailRule, includingNodeAccounts: Bool = false) throws -> MailRuleExistingPreview {
        try store.previewMailRuleOnExisting(rule, nodeAccounts: includingNodeAccounts)
    }

    /// Runs `rule` on existing mail in the core (`ApplyRuleToExisting`), which previews it again: what runs is what
    /// is still to do now. With `includingNodeAccounts` (Block), a Sync Node account's matches go to its Node as
    /// one request, held until `availableAt` so Undo withdraws it before it leaves; the device's moves are held
    /// until then too. A refusal throws `MailRuleRunRefusal`.
    public func applyExisting(
        rule: MailRule, includingNodeAccounts: Bool = false, availableAt: Date? = nil
    ) throws -> MailRuleRun {
        try store.applyMailRuleToExisting(rule, nodeAccounts: includingNodeAccounts, availableAt: availableAt)
    }
}
