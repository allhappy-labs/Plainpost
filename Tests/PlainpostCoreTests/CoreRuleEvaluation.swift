import PlainpostCore
import PlainpostCoreBridge

/// The rule evaluator these tests use: the Go core's (PlainpostCoreBridge), the one the apps
/// install, without the degrading wrapper, so a failing core fails the test instead of answering
/// "no rule matched".
enum CoreRules {
    static var evaluator: any MailRuleEvaluating {
        PlainpostCoreMailRuleEvaluator(core: PlainpostCoreRuntime.startForTesting())
    }
}
