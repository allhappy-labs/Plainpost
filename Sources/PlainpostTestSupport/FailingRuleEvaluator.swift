import PlainpostCore

/// A rule evaluator that refuses every evaluation that has rules, as a mail core that's failing
/// does: tests of the degraded path (no rule applies, nothing is silenced).
public struct FailingRuleEvaluator: MailRuleEvaluating {
    public init() {}

    public func evaluate(_ rules: [MailRule], against candidates: [MailRuleCandidateMessage]) throws -> [MailRuleOutcome] {
        guard rules.isEmpty || candidates.isEmpty else { throw MailRuleEvaluationError.core("the test's core refuses") }
        return candidates.map { _ in .none }
    }
}
