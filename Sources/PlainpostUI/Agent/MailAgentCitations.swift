import Foundation
import ParleyCore
import PlainpostAgent
import PlainpostCore

/// Ask Mail's citations: a message the reply mentions shows as its number in a small grey
/// disc that opens it, and the reply's cited messages are listed under it as its sources.
/// The chat draws every link with this scheme as such a disc (`parleyCitationLinks`).
enum MailAgentCitations {
    static let scheme = "plainpost-source"
    private static let asciiAlphanumerics = CharacterSet(charactersIn: "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789")

    static func make(backend: any MailAgentBackend) -> AgentCitations {
        AgentCitations(cite: citation, sources: { ids in await sources(ids, backend: backend) })
    }

    /// Citation `number` as a markdown link to the message `id`: its text is the bare number,
    /// which the chat shows in a disc.
    static func citation(_ number: Int, id: String) -> String {
        "[\(number)](\(url(for: id).absoluteString))"
    }

    static func url(for id: String) -> URL {
        // Every character but ASCII letters and digits is escaped, so any ID stays one opaque value.
        let encoded = id.addingPercentEncoding(withAllowedCharacters: asciiAlphanumerics) ?? id
        return URL(string: "\(scheme):\(encoded)")!
    }

    /// The message a citation link opens; nil for any other link.
    static func messageID(in url: URL) -> String? {
        guard url.scheme == scheme else { return nil }
        let encoded = url.absoluteString.dropFirst(scheme.count + 1)
        guard let id = String(encoded).removingPercentEncoding, !id.isEmpty else { return nil }
        return id
    }

    /// The cited messages, numbered as in the reply. One that is gone keeps its number.
    @MainActor
    static func sources(_ ids: [String], backend: any MailAgentBackend) async -> ParleyBlock? {
        guard !ids.isEmpty else { return nil }
        var rows: [MailMessagesBlock.Row] = []
        for id in ids {
            if let message = try? await backend.message(MessageID(id)) {
                rows.append(.init(message, id: id))
            } else {
                rows.append(.init(id: id, sender: "Message", subject: "No longer available", date: nil, unread: false))
            }
        }
        return MailMessagesBlock(title: "Sources", rows: rows, numbered: true)
            .parleyBlock(id: "sources-\(UUID().uuidString.prefix(8))")
    }
}
