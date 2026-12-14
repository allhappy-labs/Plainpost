#if DEBUG
import Foundation
import PlainpostCore
import PlainpostDB

/// Mute and block rules for test fixtures, made by the core's factories as the apps make them (`MakeMuteRule`,
/// `MakeBlockRules`; P5-T2b): a "rule_" + UUID ID, `now` at whole seconds.
public enum TestMailRules {
    public static func mute(_ target: MuteTarget, now: Date) -> MailRule {
        do {
            return try TestCoreGrammar.mailRules.muteRule(for: target, now: now)
        } catch {
            preconditionFailure("The core didn't make the mute rule: \(error)")
        }
    }

    public static func block(_ target: BlockTarget, scope: MailRuleScope, now: Date) -> MailRule {
        do {
            return try TestCoreGrammar.mailRules.blockRule(for: target, scope: scope, now: now)
        } catch {
            preconditionFailure("The core didn't make the block rule: \(error)")
        }
    }

    /// Skip Inbox and Suppress Notification: exactly what a mute rule does.
    public static let muteActions: Set<MailRuleAction> = [.skipInbox, .suppressNotification]
}
#endif
