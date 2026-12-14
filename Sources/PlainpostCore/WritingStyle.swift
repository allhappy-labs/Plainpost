import Foundation

public enum WritingStyleOrigin: String, Codable, Sendable {
    case learned
    case edited
}

public enum WritingStyleValidationError: Error, Equatable {
    case empty
    case tooLong
}

/// Why the last learning run didn't save a style.
public enum WritingStyleLearningFailure: String, Codable, Sendable {
    case interrupted
    case notEnoughMail
    case failed
}

/// How the user writes, as instructions to a writer: learned from their sent mail or written by
/// hand. One per user. Every AI reply draft is written in it, and Sync Node users sync it as the
/// `writing_style.v1` user record `default`.
public struct WritingStyle: Equatable, Codable, Sendable {
    public static let recordKind = "writing_style.v1"
    public static let recordID = "default"
    public static let maximumTextLength = 4_000

    public var text: String
    public var origin: WritingStyleOrigin
    public var learnedAt: Date?
    public var sampleCount: Int?
    public var provider: String?
    public var updatedAt: Date

    public init(
        text: String, origin: WritingStyleOrigin, learnedAt: Date? = nil, sampleCount: Int? = nil,
        provider: String? = nil, updatedAt: Date
    ) {
        self.text = text
        self.origin = origin
        self.learnedAt = learnedAt
        self.sampleCount = sampleCount
        self.provider = provider
        self.updatedAt = updatedAt
    }

    /// The text trimmed; refused when that leaves nothing or more than `maximumTextLength`.
    public func validated() throws -> WritingStyle {
        var copy = self
        copy.text = text.trimmingCharacters(in: .whitespacesAndNewlines)
        if copy.text.isEmpty { throw WritingStyleValidationError.empty }
        if copy.text.count > Self.maximumTextLength { throw WritingStyleValidationError.tooLong }
        return copy
    }

    /// The `writing_style.v1` payload, encoded like `MailTemplate.payload()`.
    public func payload() throws -> Data {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .secondsSince1970
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(self)
    }

    public static func decode(payload: Data) throws -> WritingStyle {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .secondsSince1970
        return try decoder.decode(WritingStyle.self, from: payload)
    }
}

/// What this device remembers about learning and syncing the style.
public struct WritingStyleState: Equatable, Sendable {
    /// The user cleared the style (here or on another device): don't learn on its own again.
    public let autoLearnDisabled: Bool
    public let lastAutomaticAttemptAt: Date?
    /// The first pull from the current Sync Node is done.
    public let nodeChecked: Bool
    public let lastFailure: WritingStyleLearningFailure?

    public init(autoLearnDisabled: Bool, lastAutomaticAttemptAt: Date?, nodeChecked: Bool, lastFailure: WritingStyleLearningFailure?) {
        self.autoLearnDisabled = autoLearnDisabled
        self.lastAutomaticAttemptAt = lastAutomaticAttemptAt
        self.nodeChecked = nodeChecked
        self.lastFailure = lastFailure
    }
}
