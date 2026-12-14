import Foundation
import PlainpostCore
import PlainpostDB

/// The core's answers about one rules list (`RuleIndex`, phase 5 decision 13), kept until the rules change. Menus
/// and rows ask whether a conversation, a sender or a domain is muted or blocked on every redraw, so each question
/// goes to the core once per rules list, carrying that list, and is then a dictionary lookup. Mute and Block share
/// it: the policy is the core's, and this holds only what it answered.
@MainActor
final class MailRuleLookups {
    let policy: CoreMailRulePolicy
    /// The rules the answers are about; nil until a list is read.
    private(set) var rules: [MailRule]?
    /// The lookup-less answer over `rules`: the mutes and the block rules.
    private(set) var index = MailRuleIndex.empty
    /// Bumps each time `rules` changes, so a cache of answers derived from these knows to read again.
    private(set) var revision = 0
    private var answers: [MailRuleLookup: MailRuleLookupAnswer] = [:]

    init(policy: CoreMailRulePolicy) {
        self.policy = policy
    }

    /// Takes the rules as the store has them now; true when they changed. When the core can't answer, the last list
    /// and its answers stay.
    @discardableResult
    func update(rules fresh: [MailRule]) -> Bool {
        guard fresh != rules else { return false }
        guard let freshIndex = try? policy.index(rules: fresh) else { return false }
        rules = fresh
        index = freshIndex
        answers = [:]
        revision += 1
        return true
    }

    /// The core's answer to `lookup` over `rules`. A question the core couldn't answer reads as "no rule" until the
    /// rules change, so a failing core isn't asked again on every redraw.
    func answer(_ lookup: MailRuleLookup) -> MailRuleLookupAnswer {
        if let known = answers[lookup] { return known }
        guard let rules else { return MailRuleLookupAnswer(ruleID: nil, ruleIDs: []) }
        let answer = (try? policy.index(rules: rules, lookups: [lookup]).answers.first)
            ?? MailRuleLookupAnswer(ruleID: nil, ruleIDs: [])
        answers[lookup] = answer
        return answer
    }

    /// The rule `lookup` finds, from `rules`.
    func rule(_ lookup: MailRuleLookup) -> MailRule? {
        guard let id = answer(lookup).ruleID else { return nil }
        return rules?.first { $0.id == id }
    }
}
