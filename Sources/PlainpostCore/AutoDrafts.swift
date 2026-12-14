import Foundation

/// One alternative reply of an Auto Draft, exactly as the model wrote it.
public struct AutoDraftReply: Codable, Equatable, Sendable {
    public let label: String
    public let body: String

    public init(label: String, body: String) {
        self.label = label
        self.body = body
    }
}

/// Reply alternatives written ahead of time for a message that needs an answer. Local to this
/// Mac and never sent on its own.
public struct AutoDraft: Equatable, Sendable {
    public let messageID: MessageID
    public let accountID: AccountID
    /// `MailThreading.listGroupKey`.
    public let threadKey: String
    public let replies: [AutoDraftReply]
    public let providerID: String
    public let modelID: String
    public let createdAt: Date

    public init(
        messageID: MessageID, accountID: AccountID, threadKey: String, replies: [AutoDraftReply],
        providerID: String, modelID: String, createdAt: Date
    ) {
        self.messageID = messageID
        self.accountID = accountID
        self.threadKey = threadKey
        self.replies = replies
        self.providerID = providerID
        self.modelID = modelID
        self.createdAt = createdAt
    }
}

/// What decides whether a message gets an Auto Draft (`AutoDraftEligibility`).
public struct AutoDraftFacts: Equatable, Sendable {
    public var inbox: Bool
    public var newestInThread: Bool
    public var fromSelf: Bool
    /// The Important tab lists its conversation.
    public var splitIsImportant: Bool
    public var requiresAction: Bool
    public var hasListUnsubscribe: Bool
    public var receivedAt: Date
    public var hasUserReplyDraft: Bool
    public var dismissed: Bool
    public var muted: Bool

    public init(
        inbox: Bool, newestInThread: Bool, fromSelf: Bool, splitIsImportant: Bool, requiresAction: Bool,
        hasListUnsubscribe: Bool, receivedAt: Date, hasUserReplyDraft: Bool, dismissed: Bool, muted: Bool
    ) {
        self.inbox = inbox
        self.newestInThread = newestInThread
        self.fromSelf = fromSelf
        self.splitIsImportant = splitIsImportant
        self.requiresAction = requiresAction
        self.hasListUnsubscribe = hasListUnsubscribe
        self.receivedAt = receivedAt
        self.hasUserReplyDraft = hasUserReplyDraft
        self.dismissed = dismissed
        self.muted = muted
    }
}

public enum AutoDraftEligibility {
    public static let window: TimeInterval = 48 * 3_600

    public static func isEligible(_ facts: AutoDraftFacts, now: Date) -> Bool {
        facts.inbox && facts.newestInThread && !facts.fromSelf && facts.splitIsImportant && facts.requiresAction
            && !facts.hasListUnsubscribe && facts.receivedAt >= now.addingTimeInterval(-window)
            && !facts.hasUserReplyDraft && !facts.dismissed && !facts.muted
    }
}

/// The daily limit on a paid provider's Auto Draft calls.
public enum AutoDraftBudget {
    public static let defaultCap = 30
    public static let range = 0...200

    /// The local calendar day a call counts on, "yyyy-MM-dd".
    public static func day(for date: Date, calendar: Calendar) -> String {
        let parts = calendar.dateComponents([.year, .month, .day], from: date)
        return String(format: "%04d-%02d-%02d", parts.year ?? 0, parts.month ?? 0, parts.day ?? 0)
    }

    /// Which of a pass's candidates (best first) get a job, and which are skipped for good: over
    /// the cap, counting calls made today and jobs still waiting to make theirs.
    public static func admit(
        _ candidates: [MessageID], isPaid: Bool, cap: Int, used: Int, unfinished: Int
    ) -> (enqueue: [MessageID], skip: [MessageID]) {
        guard isPaid else { return (candidates, []) }
        // A limit of 0 means "not now": nothing is used up, so raising it still reaches them.
        guard cap > 0 else { return ([], []) }
        let room = max(0, cap - used - unfinished)
        return (Array(candidates.prefix(room)), Array(candidates.dropFirst(room)))
    }
}

/// Settings › AI › Auto Drafts, per device.
public struct AutoDraftSettings: Equatable, Sendable {
    public static let enabledKey = "Plainpost.ai.autoDrafts.enabled"
    public static let dailyCapKey = "Plainpost.ai.autoDrafts.dailyCap"
    public static let selectedProviderKey = "Plainpost.ai.selectedProviderID"

    public var isEnabled: Bool
    public var dailyCap: Int
    /// The provider chosen now, when one is stored.
    public var selectedProviderID: String?

    public init(isEnabled: Bool, dailyCap: Int, selectedProviderID: String? = nil) {
        self.isEnabled = isEnabled
        self.dailyCap = dailyCap
        self.selectedProviderID = selectedProviderID
    }

    /// The job was queued for `providerID` and that is still the choice. Mail doesn't go to a
    /// provider the user just left, and a privacy line never stops being true.
    public func stillSelects(_ providerID: String) -> Bool {
        selectedProviderID.map { $0 == providerID } ?? true
    }

    public static func load(from defaults: UserDefaults?) -> AutoDraftSettings {
        let cap = defaults?.object(forKey: dailyCapKey) == nil
            ? AutoDraftBudget.defaultCap
            : defaults?.integer(forKey: dailyCapKey) ?? AutoDraftBudget.defaultCap
        return AutoDraftSettings(
            isEnabled: defaults?.bool(forKey: enabledKey) ?? false,
            dailyCap: min(max(cap, AutoDraftBudget.range.lowerBound), AutoDraftBudget.range.upperBound),
            selectedProviderID: defaults?.string(forKey: selectedProviderKey)
        )
    }
}
