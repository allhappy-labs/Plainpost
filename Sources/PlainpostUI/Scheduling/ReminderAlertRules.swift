import Foundation
import PlainpostCore
import PlainpostDB

/// Whether a reminder's alert keeps quiet for its message's rules, on both apps: the Mac's alert for a Node return
/// (`ReminderReturnNotifier`) and a Direct reminder's local notification (`LocalReminderNotifier`).
enum ReminderAlertRules {
    /// Whether new-mail delivery would keep quiet about this message: any enabled rule that
    /// matches it now has Suppress Notification (a mute, a block, a rule the user wrote). A
    /// message or rules the store can't read stay quiet. When the rules can't be evaluated (the
    /// mail core didn't start, or failed) nothing is silenced, as new-mail delivery does: the
    /// alert goes out as if no rule matched (`MailRuleEvaluation.degrading`).
    static func silence(
        _ messageID: MessageID, accountID: AccountID, in store: SQLiteMailStore,
        evaluator: any MailRuleEvaluating = MailRuleEvaluation.installed
    ) -> Bool {
        guard let message = (try? store.messageSummary(id: messageID)) ?? nil,
              let rules = try? store.mailRules(effectiveFor: accountID).filter(\.isEnabled) else { return true }
        let actions = (try? MailRuleEvaluation.degrading(evaluator).actions(for: message, accountID: accountID, rules: rules)) ?? []
        return actions.contains(.suppressNotification)
    }
}
