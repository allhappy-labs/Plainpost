#if DEBUG
import Foundation
import PlainpostDB
import PlainpostProtocolTypes

/// A store's core reader that records each message read as a line before passing it on, for tests that a read is
/// bounded: `MessagesQuery <filter kind> bodies|no-bodies`, `Messages <id count>`, `SmartInboxInputs limit <n|none>`.
/// With `refuseBatchesOver`, a `Messages` batch over that many ids answers reply_too_large instead (recorded as
/// `refused`), as a reply over the core's bound would. Each reply's size in bytes is kept too, the largest per request
/// (`largestReplies`), for tests that a platform's reply bound holds the readers (#91).
public final class CoreRequestRecorder: CoreMailStoreReading, @unchecked Sendable {
    private let inner: any CoreMailStoreReading
    private let refuseBatchesOver: Int?
    private let lock = NSLock()
    private var recorded: [String] = []
    private var largest: [String: Int] = [:]
    private var failures: [String: String] = [:]

    private init(inner: any CoreMailStoreReading, refuseBatchesOver: Int?) {
        self.inner = inner
        self.refuseBatchesOver = refuseBatchesOver
    }

    /// Installs a recorder over `store`'s current reader; `uninstall()` puts the store back on it.
    public static func install(on store: SQLiteMailStore, refuseBatchesOver: Int? = nil) throws -> CoreRequestRecorder {
        guard let path = store.coreStorePath, let inner = try CoreMailStoreReaders.reader(forCoreFile: path) else {
            throw CoreReadBoundaryError.noCoreReader(function: #function)
        }
        let recorder = CoreRequestRecorder(inner: inner, refuseBatchesOver: refuseBatchesOver)
        recorder.coreFile = URL(fileURLWithPath: path)
        CoreMailStoreReaders.install(recorder, forCoreFile: URL(fileURLWithPath: path))
        return recorder
    }

    private var coreFile: URL?

    public func uninstall() {
        if let coreFile { CoreMailStoreReaders.uninstall(forCoreFile: coreFile) }
    }

    public var lines: [String] { lock.withLock { recorded } }
    public func reset() { lock.withLock { recorded = [] } }

    /// The `MessagesQuery` lines that read bodies: a read of every body of what the filter picks in one reply.
    public var bodyQueries: [String] { lines.filter { $0.hasPrefix("MessagesQuery") && !$0.hasSuffix("no-bodies") } }

    /// The id counts of the `Messages` batches.
    public var batchSizes: [Int] { lines.filter { $0.hasPrefix("Messages ") }.compactMap { Int($0.dropFirst("Messages ".count)) } }

    /// The largest reply in bytes per request (`MessagesQuery <filter kind> bodies|no-bodies`, else the kind), as the
    /// core encoded it for a call; a submit's is its response re-encoded, within a few bytes of the core's.
    public var largestReplies: [String: Int] { lock.withLock { largest } }
    /// The error code each request failed with, by request as `largestReplies` names it (e.g. reply_too_large).
    public var failedReplies: [String: String] { lock.withLock { failures } }
    public func resetReplies() { lock.withLock { largest = [:]; failures = [:] } }

    public func callRaw(_ request: Data) throws -> Data {
        if let refused = note(request) { return refused }
        let reply = try inner.callRaw(request)
        measure(request, bytes: reply.count, error: Self.errorCode(reply))
        return reply
    }

    public func submitRaw(_ request: Data) async throws -> CoreAPIV1.ResponseEnvelope {
        if let refused = note(request) { return try JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: refused) }
        let response = try await inner.submitRaw(request)
        measure(request, bytes: (try? JSONEncoder().encode(response).count) ?? 0, error: response.error?.code.rawValue)
        return response
    }

    private static func errorCode(_ reply: Data) -> String? {
        guard reply.count < 4_096, let object = try? JSONSerialization.jsonObject(with: reply) as? [String: Any],
              let error = object["error"] as? [String: Any] else { return nil }
        return error["code"] as? String
    }

    private func measure(_ envelope: Data, bytes: Int, error: String?) {
        guard let object = try? JSONSerialization.jsonObject(with: envelope) as? [String: Any],
              let request = object["request"] as? [String: Any], let kind = request["kind"] as? String else { return }
        let name = kind == "MessagesQuery"
            ? "MessagesQuery \((request["filter"] as? [String: Any])?["kind"] as? String ?? "?") \(request["bodies"] as? Bool == false ? "no-bodies" : "bodies")"
            : kind
        lock.withLock {
            largest[name] = max(largest[name] ?? 0, bytes)
            if let error { failures[name] = error }
        }
    }

    private func record(_ line: String) { lock.withLock { recorded.append(line) } }

    private func note(_ envelope: Data) -> Data? {
        guard let object = try? JSONSerialization.jsonObject(with: envelope) as? [String: Any],
              let request = object["request"] as? [String: Any], let kind = request["kind"] as? String else { return nil }
        switch kind {
        case "MessagesQuery":
            let filter = (request["filter"] as? [String: Any])?["kind"] as? String ?? "?"
            record("MessagesQuery \(filter) \(request["bodies"] as? Bool == false ? "no-bodies" : "bodies")")
        case "Messages":
            let count = (request["ids"] as? [Any])?.count ?? 0
            if let limit = refuseBatchesOver, count > limit {
                record("refused")
                return try? JSONEncoder().encode(CoreAPIV1.ResponseEnvelope(
                    ok: false, error: .init(code: .replyTooLarge, message: "Messages answered too many bytes")))
            }
            record("Messages \(count)")
        case "SmartInboxInputs":
            record("SmartInboxInputs limit \(request["limit"].map { "\($0)" } ?? "none")")
        default:
            break
        }
        return nil
    }
}
#endif
