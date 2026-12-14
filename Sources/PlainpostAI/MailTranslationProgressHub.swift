import Foundation
import PlainpostCore

/// Carries a translation's progress from the code doing it to the reader showing the
/// message, when both run in the same process. Nothing crosses a process boundary: on macOS
/// the background service translates, so the app's hub stays silent and the reader shows
/// the result when it is done.
public final class MailTranslationProgressHub: @unchecked Sendable {
    public static let shared = MailTranslationProgressHub()

    private struct Key: Hashable {
        let messageID: MessageID
        let targetLanguageID: String
    }

    private typealias Listener = @Sendable (MailTranslationProgress) -> Void

    private let lock = NSLock()
    private var listeners: [Key: [UUID: Listener]] = [:]

    public init() {}

    /// Hands `progress` to everyone listening for its message and language.
    public func publish(_ progress: MailTranslationProgress) {
        let key = Key(messageID: progress.messageID, targetLanguageID: progress.targetLanguageID)
        let current = lock.withLock { listeners[key].map { Array($0.values) } ?? [] }
        current.forEach { $0(progress) }
    }

    /// Runs `operation`, passing `onProgress` whatever is published for the message and
    /// language while it runs.
    public func listening<Value>(
        messageID: MessageID,
        targetLanguageID: String,
        onProgress: @escaping @Sendable (MailTranslationProgress) -> Void,
        during operation: () async throws -> Value
    ) async rethrows -> Value {
        let key = Key(messageID: messageID, targetLanguageID: targetLanguageID)
        let id = UUID()
        lock.withLock { listeners[key, default: [:]][id] = onProgress }
        defer {
            lock.withLock {
                listeners[key]?[id] = nil
                if listeners[key]?.isEmpty == true { listeners[key] = nil }
            }
        }
        return try await operation()
    }
}
