import Foundation
import PlainpostCore

enum WritingStylePlatform: Equatable, Sendable {
    case mac
    case iPhone

    static var current: WritingStylePlatform {
        #if os(iOS)
        .iPhone
        #else
        .mac
        #endif
    }
}

/// When the writing style is learned without the user asking (spec §3, "When it runs").
enum WritingStyleAutoLearnPolicy {
    static let retryInterval: TimeInterval = 24 * 3_600

    /// Once, in the background, when there is no style: with a remote vendor (Anthropic, OpenAI, OpenRouter) on any device, or any
    /// provider on the Mac. Never on the iPhone's on-device model (dozens of small batches), never
    /// after the user cleared the style, never before a Node user's first pull (the Node may
    /// already have one), and at most once a day after a failed or interrupted run.
    static func shouldLearn(
        hasStyle: Bool, state: WritingStyleState, isNodeUser: Bool, providerID: String,
        platform: WritingStylePlatform, isRunning: Bool, now: Date
    ) -> Bool {
        if hasStyle || state.autoLearnDisabled || isRunning { return false }
        if isNodeUser, !state.nodeChecked { return false }
        if providerID == "disabled" || providerID == AIProviderSelection.offProviderID { return false }
        if platform == .iPhone, AIProviderSelection.remoteVendor(providerID) == nil { return false }
        if let attempt = state.lastAutomaticAttemptAt, now.timeIntervalSince(attempt) < retryInterval { return false }
        return true
    }
}
