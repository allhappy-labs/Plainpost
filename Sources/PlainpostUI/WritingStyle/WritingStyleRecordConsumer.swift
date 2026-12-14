import Foundation
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB

/// Syncs the writing style through the Sync Node as the `writing_style.v1` user record
/// `default`: last write wins, a cleared style as a tombstone (spec §4). The store keeps the
/// working copy; `onRemoteChange` tells the app to reload after a pull changed it.
public struct WritingStyleRecordConsumer: NodeUserRecordConsumer {
    public static let recordKind = WritingStyle.recordKind

    private let store: SQLiteMailStore
    private let isEnabled: @Sendable () async -> Bool
    private let onRemoteChange: @Sendable () -> Void

    /// `isEnabled` says whether the Node takes user records (it offers rules or templates).
    public init(
        store: SQLiteMailStore,
        isEnabled: @escaping @Sendable () async -> Bool,
        onRemoteChange: @escaping @Sendable () -> Void
    ) {
        self.store = store
        self.isEnabled = isEnabled
        self.onRemoteChange = onRemoteChange
    }

    public var kind: String { Self.recordKind }

    public var isActive: Bool { get async { await isEnabled() } }

    public func pendingChanges() async throws -> [NodeUserRecordChange] {
        try store.writingStylePendingChange().map { [Self.change($0)] } ?? []
    }

    public func acknowledge(operationIDs: [String]) async throws {
        try store.acknowledgeWritingStyleChanges(operationIDs: operationIDs)
    }

    public func applyRemote(_ records: [NodeUserRecord]) async throws {
        let mine = records.filter { $0.kind == Self.recordKind && $0.recordID == WritingStyle.recordID }
        guard !mine.isEmpty else { return }
        let changed = try store.applyRemoteWritingStyle(mine.map { (revision: $0.revision, payload: $0.payload, deleted: $0.deleted) })
        if changed { onRemoteChange() }
    }

    /// Runs after the first pull: the local style only when the Node has none.
    public func initialUpload() async throws -> [NodeUserRecordChange] {
        let entry = try store.prepareWritingStyleInitialUpload()
        // The first pull is done: the app may now decide whether to learn on its own.
        onRemoteChange()
        return entry.map { [Self.change($0)] } ?? []
    }

    public func resetForNewNode() async throws {
        try store.resetWritingStyleRemoteState()
    }

    private static func change(_ entry: WritingStyleOutboxEntry) -> NodeUserRecordChange {
        NodeUserRecordChange(operationID: entry.operationID, recordID: WritingStyle.recordID, payload: entry.payload)
    }
}
