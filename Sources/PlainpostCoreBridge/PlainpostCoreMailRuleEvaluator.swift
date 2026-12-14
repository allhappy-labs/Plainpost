import Foundation
import os
import PlainpostCore
import PlainpostProtocolTypes
import Synchronization

/// Mail rules evaluated by the Go core (`EvaluateRules`, `core/policy/rules`): the evaluator the
/// apps install at composition (`MailRuleEvaluation.install`). Pinned by Protocol/mail-rules-v1.
public final class PlainpostCoreMailRuleEvaluator: MailRuleEvaluating {
    /// Messages per EvaluateRules call: under the schema's bound, small enough for a bounded call.
    static let batchSize = 2000

    public let core: PlainpostCore
    private let reportedRejections = Mutex<Set<String>>([])

    public init(core: PlainpostCore) {
        self.core = core
    }

    public func evaluate(_ rules: [MailRule], against candidates: [MailRuleCandidateMessage]) throws -> [MailRuleOutcome] {
        guard !rules.isEmpty, !candidates.isEmpty else { return candidates.map { _ in .none } }
        let records = rules.map(Self.record)
        var outcomes: [MailRuleOutcome] = []
        outcomes.reserveCapacity(candidates.count)
        for start in stride(from: 0, to: candidates.count, by: Self.batchSize) {
            let batch = candidates[start..<min(start + Self.batchSize, candidates.count)]
            let messages = batch.enumerated().map { offset, candidate in Self.message(candidate, id: String(offset)) }
            let result: CoreAPIV1.Result
            do {
                result = try core.call(.evaluateRules(.init(rules: records, messages: messages)))
            } catch {
                throw MailRuleEvaluationError.core(error.localizedDescription)
            }
            guard case .evaluateRulesResult(let evaluated) = result, evaluated.results.count == messages.count else {
                throw MailRuleEvaluationError.core("EvaluateRules answered \(result)")
            }
            report(evaluated.rejectedRules)
            for (offset, outcome) in evaluated.results.enumerated() {
                guard outcome.id == String(offset) else {
                    throw MailRuleEvaluationError.core("EvaluateRules answered message \(outcome.id) at \(offset)")
                }
                outcomes.append(MailRuleOutcome(
                    actions: Set(outcome.actions.compactMap { MailRuleAction(rawValue: $0.rawValue) }),
                    matchedRuleIDs: outcome.matchedRuleIDs
                ))
            }
        }
        return outcomes
    }

    /// A rule the core can't read is left out, as the Sync Node leaves it out; it's logged once.
    private func report(_ rejected: [CoreAPIV1.RejectedRule]) {
        for rule in rejected where reportedRejections.withLock({ $0.insert(rule.id).inserted }) {
            CoreDiagnostics.logger.error("The Plainpost core can't read mail rule \(rule.id, privacy: .public); it doesn't apply.")
        }
    }

    /// The rule as its mail_rule.v1 record (the shape `MailRuleRecordV1.encode` writes).
    static func record(_ rule: MailRule) -> CoreAPIV1.MailRuleRecord {
        let scope: CoreAPIV1.MailRuleScope = switch rule.scope {
        case .allAccounts: .init(type: .allAccounts)
        case .account(let id): .init(type: .account, accountID: id.rawValue)
        }
        return CoreAPIV1.MailRuleRecord(
            id: rule.id, name: rule.name, isEnabled: rule.isEnabled, scope: scope,
            conditions: rule.conditions.map {
                .init(id: $0.id, field: .init(rawValue: $0.field.rawValue), operator: .init(rawValue: $0.operator.rawValue), value: $0.value)
            },
            actions: rule.actions.map(\.rawValue).sorted().map { .init(rawValue: $0) },
            labelIDs: Array(Set(rule.labelIDs)).sorted(),
            createdAt: MailRuleRecordV1.timestamp(from: rule.createdAt),
            updatedAt: MailRuleRecordV1.timestamp(from: rule.updatedAt)
        )
    }

    static func message(_ candidate: MailRuleCandidateMessage, id: String) -> CoreAPIV1.RuleMessage {
        let message = candidate.message
        return CoreAPIV1.RuleMessage(
            id: id, accountID: candidate.accountID.rawValue, from: message.from.rawValue,
            to: message.to.map(\.rawValue), cc: message.cc.map(\.rawValue), subject: message.subject,
            rfcMessageID: message.rfcMessageID, inReplyTo: message.inReplyTo, references: message.references
        )
    }
}
