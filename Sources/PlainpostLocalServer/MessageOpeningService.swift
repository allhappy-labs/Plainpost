import Foundation
import PlainpostCore

/// Opens a message: the Mac app's open (the message, marked read where it was unread: the person's `mail.mark_read`
/// `PerformAction` on the service's core, which routes it Direct or Node), or the Local API's `mail.open`, which only
/// reads it (the browser extension's native host sends its read state as its own signed `PerformAction`, agent-actions
/// design, section 16).
public final class MessageOpeningService: @unchecked Sendable {
    public typealias Open = @Sendable (MessageID) async throws -> MessageSummary

    private let openMessage: Open

    public init(open: @escaping Open) {
        openMessage = open
    }

    public func open(_ messageID: MessageID) async throws -> MessageSummary {
        try await openMessage(messageID)
    }
}
