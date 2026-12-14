import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostAccountRuntime
import PlainpostCore
import PlainpostDB

/// Uploads this iPhone's new-mail alert filter to its Sync Node as a `notification_filter.v1`
/// user record under its own device ID, so the Node doesn't push mail the phone wouldn't alert
/// on (iOS can't hide a push it has been handed). The record holds the Node's accounts only:
/// Direct accounts never come from the Node.
///
/// Upload only: records of this kind other devices wrote are theirs, and this device reads
/// nothing back. It uploads when the payload differs from the one the Node last took (the
/// first pass after a launch that changed nothing sends nothing), and nothing while the device
/// has no Node push context (it isn't a Node push recipient). A new device ID (the device
/// joined again) also deletes the record under the old one.
public final class NotificationFilterRecordConsumer: NodeUserRecordConsumer, @unchecked Sendable {
    public static let recordKind = NotificationFilterNodeRecord.kind

    /// What the Node last took, kept across launches.
    public struct Uploaded: Codable, Equatable, Sendable {
        public let recordID: String
        public let digest: String
    }

    public struct Storage: Sendable {
        public let load: @Sendable () -> Uploaded?
        public let save: @Sendable (Uploaded?) -> Void

        public let loadPending: @Sendable () -> Data?
        public let savePending: @Sendable (Data?) -> Void

        public init(load: @escaping @Sendable () -> Uploaded?, save: @escaping @Sendable (Uploaded?) -> Void,
                    loadPending: @escaping @Sendable () -> Data? = { nil },
                    savePending: @escaping @Sendable (Data?) -> Void = { _ in }) {
            self.loadPending = loadPending
            self.savePending = savePending
            self.load = load
            self.save = save
        }

        /// Under the prefix Swift's own record sync used (P6-u4 merged that sync's state into the core's and
        /// removed it; this key is the consumer's and stays).
        public static func userDefaults(_ defaults: UserDefaults = .standard) -> Storage {
            let key = "PlainpostNodeUserRecords.notificationFilter.uploaded"
            let box = UncheckedDefaults(defaults)
            return Storage(
                load: { box.defaults.data(forKey: key).flatMap { try? JSONDecoder().decode(Uploaded.self, from: $0) } },
                save: { value in
                    if let value, let data = try? JSONEncoder().encode(value) {
                        box.defaults.set(data, forKey: key)
                    } else {
                        box.defaults.removeObject(forKey: key)
                    }
                },
                loadPending: { box.defaults.data(forKey: key + ".pending") },
                savePending: { data in
                    if let data { box.defaults.set(data, forKey: key + ".pending") }
                    else { box.defaults.removeObject(forKey: key + ".pending") }
                }
            )
        }
    }

    private struct UncheckedDefaults: @unchecked Sendable {
        let defaults: UserDefaults
        init(_ defaults: UserDefaults) { self.defaults = defaults }
    }

    private let isEnabled: @Sendable () async -> Bool
    private let recipientDeviceID: @Sendable () -> String?
    private let payload: @Sendable () throws -> Data
    private let storage: Storage
    private let lock = NSLock()
    /// Changes handed out and not yet acknowledged, by operation ID: what each leaves uploaded.
    private var inFlight: [String: Uploaded?] = [:]  // nil: a delete, which leaves nothing uploaded

    private struct Prepared: Codable {
        let value: Uploaded
        let changes: [NodeUserRecordChange]
    }
    private var prepared: Prepared?

    /// - Parameters:
    ///   - recipientDeviceID: the device ID the Node pushes to (the Node push context's), nil
    ///     while the device gets no Node pushes.
    ///   - payload: the current filter's payload (`NotificationFilterRecordConsumer.payload(store:)`).
    public init(
        isEnabled: @escaping @Sendable () async -> Bool,
        recipientDeviceID: @escaping @Sendable () -> String?,
        payload: @escaping @Sendable () throws -> Data,
        storage: Storage = .userDefaults()
    ) {
        self.isEnabled = isEnabled
        self.recipientDeviceID = recipientDeviceID
        self.payload = payload
        self.storage = storage
        prepared = storage.loadPending().flatMap { try? JSONDecoder().decode(Prepared.self, from: $0) }
        if let prepared {
            for change in prepared.changes {
                inFlight.updateValue(change.payload == nil ? nil : prepared.value, forKey: change.operationID)
            }
        }
    }

    public var kind: String { Self.recordKind }

    public var isActive: Bool { get async { await isEnabled() } }

    public func pendingChanges() async throws -> [NodeUserRecordChange] {
        guard let recordID = recipientDeviceID().flatMap({ AccountDeviceID(rawValue: $0.lowercased())?.rawValue }) else { return [] }
        let payload = try payload()
        let current = Uploaded(recordID: recordID, digest: Self.digest(payload))
        let uploaded = storage.load()
        // The pump may ask again before the asynchronous core pass acknowledges the upload. Reuse the operation
        // IDs and their acknowledgement mapping until the payload changes.
        let cached = lock.withLock { prepared }
        if let cached, cached.value == current { return cached.changes }
        // Even a return to the last uploaded value needs a new operation when a different payload is in flight.
        guard uploaded != current || cached != nil else { return [] }
        lock.withLock { inFlight.removeAll() }
        var changes: [NodeUserRecordChange] = []
        if let uploaded, uploaded.recordID != recordID {
            let delete = NodeUserRecordChange(operationID: UUID().uuidString.lowercased(), recordID: uploaded.recordID, payload: nil)
            changes.append(delete)
            remember(delete.operationID, leaves: nil)
        }
        let put = NodeUserRecordChange(operationID: UUID().uuidString.lowercased(), recordID: recordID, payload: payload)
        changes.append(put)
        remember(put.operationID, leaves: current)
        let next = Prepared(value: current, changes: changes)
        storage.savePending(try JSONEncoder().encode(next))
        lock.withLock { prepared = next }
        return changes
    }

    public func acknowledge(operationIDs: [String]) async throws {
        // In the order handed out: the put comes after any delete, and leaves what it uploaded.
        let outcomes: [Uploaded?] = lock.withLock { operationIDs.compactMap { inFlight.removeValue(forKey: $0) } }
        for outcome in outcomes {
            storage.save(outcome)
        }
        let finished = lock.withLock { () -> Bool in
            guard let last = prepared?.changes.last, operationIDs.contains(last.operationID) else { return false }
            prepared = nil
            return true
        }
        if finished { storage.savePending(nil) }
    }

    /// Records of this kind are each device's own; nothing comes back to this one.
    public func applyRemote(_ records: [NodeUserRecord]) async throws {}

    /// Runs once per Node: what it doesn't have is everything, so the filter goes now.
    public func initialUpload() async throws -> [NodeUserRecordChange] {
        try await pendingChanges()
    }

    /// Another Node, or one restored from a backup, doesn't have the filter.
    public func resetForNewNode() async throws {
        lock.withLock { inFlight.removeAll(); prepared = nil }
        storage.save(nil)
        storage.savePending(nil)
    }

    private func remember(_ operationID: String, leaves value: Uploaded?) {
        lock.withLock { inFlight.updateValue(value, forKey: operationID) }
    }

    private static func digest(_ payload: Data) -> String {
        SHA256.hash(data: payload).map { String(format: "%02x", $0) }.joined()
    }

    /// The filter of this store's Sync Node accounts, as the iPhone saves it for its
    /// notification extension (the core's `NotificationFilterRecord`, `NotificationMailFilterRecord.current`),
    /// trimmed to the Node's record cap.
    public static func payload(store: SQLiteMailStore) throws -> Data {
        let nodeAccounts = Set(try store.mailSources().filter { $0.kind == .nodeBacked }.map(\.accountID))
        let policies = store.accounts.filter { nodeAccounts.contains($0.id) }.map { account in
            // As the Inbox settings read it: unreadable is the default.
            (address: account.email.rawValue, policy: (try? store.inboxNotificationPolicy(accountID: account.id)) ?? .default)
        }
        return try NotificationFilterNodeRecord.payload(
            NotificationMailFilterRecord.current(store: store, policies: policies),
            overrides: try store.senderSplitOverrides()
        )
    }
}
