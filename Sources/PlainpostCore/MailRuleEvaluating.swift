import Foundation
import os
import Synchronization

/// One message's rule outcome: the union of its matching rules' actions after Junk wins over
/// Skip Inbox (spec D9), and the IDs of the rules that matched, sorted.
public struct MailRuleOutcome: Equatable, Sendable {
    public let actions: Set<MailRuleAction>
    public let matchedRuleIDs: [String]

    public init(actions: Set<MailRuleAction>, matchedRuleIDs: [String]) {
        self.actions = actions
        self.matchedRuleIDs = matchedRuleIDs.sorted()
    }

    public static let none = MailRuleOutcome(actions: [], matchedRuleIDs: [])
}

/// Evaluates mail rules. The one implementation is the Go mail core's (`core/policy/rules`, the
/// Sync Node's evaluator), reached through `PlainpostCoreBridge`: this module can't link the
/// core, because the Notification Service Extension and the root-authority tool link modules
/// below it. Each app and executable installs the bridge's evaluator at composition
/// (`MailRuleEvaluation.install`); `Protocol/mail-rules-v1` is its acceptance test.
public protocol MailRuleEvaluating: Sendable {
    /// One outcome per candidate, in order. A rule the evaluator can't read is left out (and
    /// logged), as the Sync Node does; it doesn't fail the evaluation.
    func evaluate(_ rules: [MailRule], against candidates: [MailRuleCandidateMessage]) throws -> [MailRuleOutcome]
}

public extension MailRuleEvaluating {
    func outcome(for message: MessageSummary, accountID: AccountID, rules: [MailRule]) throws -> MailRuleOutcome {
        try evaluate(rules, against: [MailRuleCandidateMessage(message: message, accountID: accountID)]).first ?? .none
    }

    /// The combined actions of every matching rule. When rules disagree, Junk wins over Skip
    /// Inbox (spec D9); Mark as Read and Suppress Notification combine with either.
    func actions(for message: MessageSummary, accountID: AccountID, rules: [MailRule]) throws -> Set<MailRuleAction> {
        try outcome(for: message, accountID: accountID, rules: rules).actions
    }

    func matches(message: MessageSummary, accountID: AccountID, rule: MailRule) throws -> Bool {
        try outcome(for: message, accountID: accountID, rules: [rule]).matchedRuleIDs.contains(rule.id)
    }
}

public enum MailRuleEvaluationError: Error, Equatable, Sendable, LocalizedError {
    /// No evaluator was installed: the core didn't start, or the executable's composition
    /// didn't start it.
    case notInstalled
    /// The core refused the evaluation.
    case core(String)

    public var errorDescription: String? {
        switch self {
        case .notInstalled:
            "Mail rules can't be evaluated: this process didn't start the Plainpost core (PlainpostCoreBridge)."
        case .core(let message):
            "The Plainpost core couldn't evaluate mail rules: \(message)"
        }
    }
}

/// Whether this process's rules run (Spec A: the Go mail core evaluates them). When the core
/// didn't start, or its evaluations fail, rules are paused: no rule applies, and nothing is muted,
/// blocked or silenced, so new mail and its alerts arrive as if no rule matched. Mail and alerts
/// never go down with the core. Settings › Rules & Labels says so (`MailRulesStatus`).
public enum MailRuleAvailability: Equatable, Sendable {
    case available
    /// The core didn't open (or this process never opened one); the detail is for diagnostics.
    case coreDidNotStart(String)
    /// The core is open but its last evaluation failed; the next one that succeeds clears it.
    case evaluationFailed(String)

    public var isPaused: Bool { self != .available }
}

/// The process's mail rule evaluator, installed once at composition: the Mac service
/// (`PlainpostServiceComposition`), the Mac app and its seeded mode, the iPhone app
/// (`IOSLocalMailRuntimeDependencies`), and the test bundles that evaluate rules, each through
/// `PlainpostCoreRuntime`. Code that evaluates rules takes an evaluator parameter that defaults to
/// this one.
public enum MailRuleEvaluation {
    private static let current = Mutex<(any MailRuleEvaluating)?>(nil)
    private static let state = Mutex<MailRuleAvailability?>(nil)
    static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "rules")

    /// Posted (on no particular thread) when `availability` changes.
    public static let availabilityDidChange = Notification.Name("PlainpostMailRuleAvailabilityDidChange")

    public static func install(_ evaluator: any MailRuleEvaluating) {
        current.withLock { $0 = evaluator }
        setAvailability(.available)
    }

    public static var isInstalled: Bool { current.withLock { $0 != nil } }

    /// Whether rules run in this process now.
    public static var availability: MailRuleAvailability {
        if let known = state.withLock({ $0 }) { return known }
        return isInstalled ? .available : .coreDidNotStart("no mail core was started in this process")
    }

    /// The core didn't start: rules are paused until a later launch starts it.
    public static func markCoreDidNotStart(_ detail: String) {
        logger.fault("Mail rules are paused: the mail core didn't start: \(detail, privacy: .public)")
        setAvailability(.coreDidNotStart(detail))
    }

    /// The installed evaluator, degrading: an evaluation that fails (the core isn't there, or
    /// it refused) answers "no rule matched" for every message, is logged, and pauses rules
    /// (`availability`); it never throws. A missing core never falls back to another
    /// evaluator, and never takes mail or its alerts down with it.
    public static var installed: any MailRuleEvaluating {
        degrading(current.withLock { $0 } ?? MissingMailRuleEvaluator())
    }

    /// The installed evaluator itself, which throws when it fails: contract vectors and tests that
    /// must not pass by degrading to "no rule matched". nil when none is installed.
    public static var undegraded: (any MailRuleEvaluating)? { current.withLock { $0 } }

    /// `evaluator`, degrading as `installed` does. Callers that take an evaluator wrap it in this
    /// where an evaluation failure must not silence or hide mail.
    public static func degrading(_ evaluator: any MailRuleEvaluating) -> any MailRuleEvaluating {
        if evaluator is DegradingMailRuleEvaluator { return evaluator }
        return DegradingMailRuleEvaluator(base: evaluator)
    }

    static func evaluationSucceeded() {
        guard state.withLock({ $0 }).map({ if case .evaluationFailed = $0 { true } else { false } }) == true else { return }
        logger.info("Mail rules run again: the mail core answered.")
        setAvailability(.available)
    }

    static func evaluationFailed(_ error: any Error) {
        if case .coreDidNotStart? = state.withLock({ $0 }) { return }
        if case .notInstalled? = error as? MailRuleEvaluationError {
            markCoreDidNotStart(error.localizedDescription)
            return
        }
        let detail = error.localizedDescription
        if state.withLock({ $0 }) != .evaluationFailed(detail) {
            logger.error("Mail rules are paused: \(detail, privacy: .public)")
        }
        setAvailability(.evaluationFailed(detail))
    }

    private static func setAvailability(_ value: MailRuleAvailability) {
        let changed = state.withLock { known in
            defer { known = value }
            return known != value
        }
        if changed { NotificationCenter.default.post(name: availabilityDidChange, object: nil) }
    }

    #if DEBUG
    /// Tests: forgets the installed evaluator and the availability.
    public static func resetForTesting(installing evaluator: (any MailRuleEvaluating)? = nil) {
        current.withLock { $0 = evaluator }
        state.withLock { $0 = nil }
        NotificationCenter.default.post(name: availabilityDidChange, object: nil)
    }
    #endif
}

/// Answers "no rule matched" when its evaluator fails (`MailRuleEvaluation.degrading`).
struct DegradingMailRuleEvaluator: MailRuleEvaluating {
    let base: any MailRuleEvaluating

    func evaluate(_ rules: [MailRule], against candidates: [MailRuleCandidateMessage]) -> [MailRuleOutcome] {
        guard !rules.isEmpty, !candidates.isEmpty else { return candidates.map { _ in .none } }
        do {
            let outcomes = try base.evaluate(rules, against: candidates)
            guard outcomes.count == candidates.count else {
                throw MailRuleEvaluationError.core("\(outcomes.count) outcomes for \(candidates.count) messages")
            }
            MailRuleEvaluation.evaluationSucceeded()
            return outcomes
        } catch {
            MailRuleEvaluation.evaluationFailed(error)
            return candidates.map { _ in .none }
        }
    }
}

private struct MissingMailRuleEvaluator: MailRuleEvaluating {
    func evaluate(_ rules: [MailRule], against candidates: [MailRuleCandidateMessage]) throws -> [MailRuleOutcome] {
        guard rules.isEmpty || candidates.isEmpty else { throw MailRuleEvaluationError.notInstalled }
        return candidates.map { _ in .none }
    }
}
