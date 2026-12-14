import Foundation
import PlainpostAccountRuntime
import PlainpostDB

/// One store-backed record kind Swift keeps, through the Sync Node: Smart Inbox label definitions (`mail_label.v1`),
/// the writer profile, signatures and the calendar's records. Last write wins per record; the SQLite tables stay the
/// working copy (`SQLiteMailStore+UserRecordSync`). The splits, sender overrides and reminder returns are the core's
/// definitions and sync (P6-u3); a label merge's split rewrite goes to the core (`DefinitionWrite`).
/// `onRemoteChange` says a pull, a parked record applied late, or a first-upload merge
/// changed local data.
public struct StoreUserRecordConsumer: NodeUserRecordConsumer {
    public let kind: String
    private let store: SQLiteMailStore
    private let isEnabled: @Sendable () async -> Bool
    private let onRemoteChange: @Sendable () -> Void

    public init(
        kind: String,
        store: SQLiteMailStore,
        isEnabled: @escaping @Sendable () async -> Bool,
        onRemoteChange: @escaping @Sendable () -> Void
    ) {
        self.kind = kind
        self.store = store
        self.isEnabled = isEnabled
        self.onRemoteChange = onRemoteChange
    }

    /// These kinds have no capability of their own: they sync whenever there is a Node.
    public var isActive: Bool { get async { await isEnabled() } }

    /// Once after an account comes back whose labels were deleted here: the core starts the kind over (it reads as
    /// inactive for one pass) and pulls everything again.
    public var restartIsDue: Bool { get async { (try? store.userRecordRepullIsDue(kind: kind)) ?? false } }

    public func restartSent() async {
        _ = try? store.takeUserRecordRepullIfAccountAdded(kind: kind)
    }

    /// First applies the records that were waiting for an account this device now has: a
    /// pass asks for this even when the Node has nothing new to send.
    public func pendingChanges() async throws -> [NodeUserRecordChange] {
        if try store.retryParkedUserRecords(kind: kind) { onRemoteChange() }
        return try store.userRecordPendingChanges(kind: kind).map(Self.change)
    }

    public func acknowledge(operationIDs: [String]) async throws {
        try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: operationIDs)
    }

    /// Revisions already applied are skipped; a record this version can't read is kept by
    /// the store, not thrown.
    public func applyRemote(_ records: [NodeUserRecord]) async throws {
        let changed = try store.applyRemoteUserRecords(kind: kind, records.filter { $0.kind == kind }.map {
            UserRecordRemote(recordID: $0.recordID, revision: $0.revision, payload: $0.payload, deleted: $0.deleted)
        })
        if changed { onRemoteChange() }
    }

    /// After the first pull: only the records the Node doesn't have.
    public func initialUpload() async throws -> [NodeUserRecordChange] {
        let entries = try store.prepareUserRecordInitialUpload(kind: kind)
        // A label merge may have changed labels and splits.
        onRemoteChange()
        return entries.map(Self.change)
    }

    /// Forgets the last Node's revisions and which records it has; local records and waiting
    /// changes stay.
    public func resetForNewNode() async throws {
        try store.resetUserRecordRemoteState(kind: kind)
    }

    private static func change(_ entry: UserRecordOutboxEntry) -> NodeUserRecordChange {
        NodeUserRecordChange(operationID: entry.operationID, recordID: entry.recordID, payload: entry.payload)
    }
}
