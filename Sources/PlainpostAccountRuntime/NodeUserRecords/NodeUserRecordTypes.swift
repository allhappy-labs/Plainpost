import Foundation

public struct NodeUserRecord: Equatable, Sendable {
    public let kind: String
    public let recordID: String
    public let revision: Int64
    public let payload: Data?          // nil when deleted
    public let deleted: Bool

    public init(kind: String, recordID: String, revision: Int64, payload: Data?, deleted: Bool) {
        self.kind = kind; self.recordID = recordID; self.revision = revision; self.payload = payload; self.deleted = deleted
    }
}

public struct NodeUserRecordChange: Codable, Equatable, Sendable {
    public let operationID: String     // idempotency key, UUID string
    public let recordID: String
    public let payload: Data?          // nil = delete

    public init(operationID: String, recordID: String, payload: Data?) {
        self.operationID = operationID; self.recordID = recordID; self.payload = payload
    }
}

/// A feature's local store of one record kind Swift keeps (templates: `template.v1`, the writing style, labels …). The
/// core's user-record sync runs the pass (phase 6 plan, decision 14; P6-u4); `CoreUserRecordPump` hands the consumer
/// what the core's inbox says, in order, and the consumer's pending changes to the core.
///
/// - `applyRemote`: last write wins per record (spec D4). Never overwrite a record that still has an
///   unacknowledged local change: that change is pushed next and, arriving last, wins. A record the
///   feature's strict decoder can't read is kept as-is and reported by the feature; do not throw for
///   it. Throwing means the local store failed, and the pull is retried next time.
/// - `initialUpload`: runs once per Node, after the first pull, so records whose content equals a
///   pulled record can be merged instead of uploaded twice. It returns only local-only records:
///   anything the pull brought down is already on the Node and is not uploaded again.
/// - `isActive`: false while the feature can't sync with this Node (e.g. the Node doesn't offer it).
///   The sync skips an inactive consumer entirely and doesn't mark its initial upload done. The first
///   pass where it is active again starts it over for that Node: `resetForNewNode()`, the shared
///   cursor rewound to 0 so its records are pulled again, and its initial upload run again.
///   Consumers must therefore skip a record whose revision they already applied.
/// - `resetForNewNode`: forget what is known about the Node's side (its revisions, which records it
///   has). Keep the local records and their unacknowledged changes.
public protocol NodeUserRecordConsumer: Sendable {
    var kind: String { get }
    /// Local edits not yet acknowledged by the Node.
    func pendingChanges() async throws -> [NodeUserRecordChange]
    /// The Node accepted these operation IDs.
    func acknowledge(operationIDs: [String]) async throws
    /// Records pulled from the Node (last write wins; apply in revision order).
    func applyRemote(_ records: [NodeUserRecord]) async throws
    /// One-time upload on first connection: the local-only records as changes.
    func initialUpload() async throws -> [NodeUserRecordChange]
    /// Called whenever the sync resets its state for a Node: the first connection to it, a
    /// different Node than last time, or a stale cursor (the Node came back from a backup).
    /// Revisions and "the Node has this record" knowledge belong to one Node's history, so they
    /// must not carry over.
    func resetForNewNode() async throws
    /// Whether the feature currently syncs. Default true.
    var isActive: Bool { get async }
    /// Whether the kind should start over for the Node now, as after being inactive for one pass (a re-pull once an
    /// account comes back whose records of the kind were deleted here). Asking takes nothing; `restartSent()` says
    /// the core was told. Default false.
    var restartIsDue: Bool { get async }
    /// The core was told to restart the kind (`SetUserRecordKinds` restart): take the re-pull.
    func restartSent() async
}

public extension NodeUserRecordConsumer {
    var isActive: Bool { get async { true } }
    func resetForNewNode() async throws {}
    var restartIsDue: Bool { get async { false } }
    func restartSent() async {}
}
