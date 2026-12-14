import Foundation
import PlainpostAccountRuntime
import PlainpostDB

/// Syncs templates through the Sync Node as `template.v1` user records: one per template,
/// last write wins, deletes as tombstones (spec §6). The SQLite table stays the working copy;
/// `onRemoteChange` tells the library to reload after a pull or a merge changed it.
public struct SnippetRecordConsumer: NodeUserRecordConsumer {
    public static let recordKind = "template.v1"

    private let store: SQLiteMailStore
    private let onRemoteChange: @Sendable () -> Void
    private let isEnabled: @Sendable () async -> Bool

    /// `isEnabled` says whether the Node supports snippets for a connected account (the
    /// `.snippets` capability); it backs `isActive`.
    public init(
        store: SQLiteMailStore,
        isEnabled: @escaping @Sendable () async -> Bool = { true },
        onRemoteChange: @escaping @Sendable () -> Void
    ) {
        self.store = store
        self.isEnabled = isEnabled
        self.onRemoteChange = onRemoteChange
    }

    public var kind: String { Self.recordKind }

    /// False while no Node-backed account offers snippets. The sync then leaves this kind out
    /// entirely, and starts it over for the Node on the first pass after it turns on.
    public var isActive: Bool { get async { await isEnabled() } }

    public func pendingChanges() async throws -> [NodeUserRecordChange] {
        try store.mailTemplatePendingChanges().map(Self.change)
    }

    public func acknowledge(operationIDs: [String]) async throws {
        try store.acknowledgeMailTemplateChanges(operationIDs: operationIDs)
    }

    /// A record that doesn't decode is kept by the store and changes nothing; it is not an
    /// error, so the rest of the pull goes on.
    public func applyRemote(_ records: [NodeUserRecord]) async throws {
        let result = try store.applyRemoteMailTemplates(records.filter { $0.kind == Self.recordKind }.map {
            MailTemplateRemoteRecord(recordID: $0.recordID, revision: $0.revision, payload: $0.payload, deleted: $0.deleted)
        })
        if result.changed { onRemoteChange() }
    }

    /// Runs after the first pull: only snippets the Node doesn't have. Snippets the pull
    /// brought down are not uploaded again, and a local copy identical to one of them is
    /// merged into it.
    public func initialUpload() async throws -> [NodeUserRecordChange] {
        let entries = try store.prepareMailTemplateInitialUpload()
        // Merging duplicates may have removed local snippets.
        onRemoteChange()
        return entries.map(Self.change)
    }

    /// A different Node, or one restored from a backup: its revisions and the set of snippets
    /// it has are not the last Node's. The local snippets and their waiting changes stay.
    public func resetForNewNode() async throws {
        try store.resetMailTemplateRemoteState()
    }

    private static func change(_ entry: MailTemplateOutboxEntry) -> NodeUserRecordChange {
        NodeUserRecordChange(operationID: entry.operationID, recordID: entry.recordID, payload: entry.payload)
    }
}
