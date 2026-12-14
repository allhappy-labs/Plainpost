import Foundation

/// The `bulk_mail` Node job payload the app writes (spec 2026-11-03 Node bulk mail jobs): Get Me
/// To Zero's archive by its settings (`sweep`), where the backend has no store-first route. The
/// payloads that name messages (a selection's Done, Trash, Move, Mark Read or Unread) are the
/// core's since #46 (`core/policy/schedule`), so the app writes none.
public struct NodeBulkMailPayload: Encodable, Equatable, Sendable {
    /// A sweep's action: the Node archives what the settings select.
    public enum Action: String, Encodable, Sendable { case archive }

    /// Get Me To Zero's selection: Inbox conversations whose newest message is older than
    /// `cutoff`, without those with unread mail or a starred message when asked.
    public struct Sweep: Encodable, Equatable, Sendable {
        public let cutoff: Date
        public let keepUnread: Bool
        public let keepStarred: Bool

        public init(cutoff: Date, keepUnread: Bool, keepStarred: Bool) {
            self.cutoff = cutoff; self.keepUnread = keepUnread; self.keepStarred = keepStarred
        }

        enum CodingKeys: String, CodingKey { case cutoff, keepUnread = "keep_unread", keepStarred = "keep_starred" }

        public func encode(to encoder: any Encoder) throws {
            var container = encoder.container(keyedBy: CodingKeys.self)
            try container.encode(NodeBulkMailPayload.timestamp(cutoff), forKey: .cutoff)
            try container.encode(keepUnread, forKey: .keepUnread)
            try container.encode(keepStarred, forKey: .keepStarred)
        }
    }

    public let action: Action
    public let sweep: Sweep

    public init(sweep: Sweep) {
        action = .archive; self.sweep = sweep
    }

    /// The payload's bytes as the job carries them: sorted keys, no escaped slashes.
    public func encoded() throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(self)
    }

    static func timestamp(_ date: Date) -> String {
        let formatter = ISO8601DateFormatter()
        formatter.formatOptions = [.withInternetDateTime]
        formatter.timeZone = TimeZone(identifier: "UTC")
        return formatter.string(from: Date(timeIntervalSince1970: date.timeIntervalSince1970.rounded(.down)))
    }
}
