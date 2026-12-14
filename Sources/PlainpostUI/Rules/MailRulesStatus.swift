import Combine
import Foundation
import PlainpostCore
import SwiftUI

/// What Settings › Rules & Labels says about whether rules run, on the Mac and the iPhone alike:
/// nothing while they run, one plain line while they're paused (`MailRuleAvailability`).
public struct MailRulesStatus: Equatable, Sendable {
    public let message: String

    public static let coreDidNotStartMessage =
        "Rules are paused because Plainpost's mail core couldn't start. Restart Plainpost; if this keeps happening, send diagnostics."
    public static let evaluationFailedMessage =
        "Rules are paused because Plainpost's mail core couldn't check them. Restart Plainpost; if this keeps happening, send diagnostics."

    /// The line for an availability; nil while rules run.
    public static func line(for availability: MailRuleAvailability) -> MailRulesStatus? {
        switch availability {
        case .available: nil
        case .coreDidNotStart: MailRulesStatus(message: coreDidNotStartMessage)
        case .evaluationFailed: MailRulesStatus(message: evaluationFailedMessage)
        }
    }

    /// This process's line now.
    public static var current: MailRulesStatus? { line(for: MailRuleEvaluation.availability) }
}

/// Follows `MailRuleEvaluation.availability` for the status line.
@MainActor
final class MailRulesStatusModel: ObservableObject {
    @Published private(set) var status: MailRulesStatus?
    private var observer: AnyCancellable?

    init(center: NotificationCenter = .default) {
        status = MailRulesStatus.current
        observer = center.publisher(for: MailRuleEvaluation.availabilityDidChange)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in self?.status = MailRulesStatus.current }
    }
}

/// The status line itself: shown only while rules are paused.
struct MailRulesStatusLine: View {
    @StateObject private var model = MailRulesStatusModel()

    var body: some View {
        if let status = model.status {
            FormStatus(.attention, status.message)
                .accessibilityIdentifier("rules-status-paused")
        }
    }
}
