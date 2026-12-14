import Foundation
import OSLog
import PlainpostAccountRuntime
import PlainpostDB
import PlainpostProtocolTypes

/// Swift's record kinds through the core's user-record sync, on both apps (phase 6 plan, decision 14; P6-u4). The core
/// runs the passes with the Node (`UserRecordSync`, the Node client's tick); Swift's consumers keep their data. One run:
///
/// 1. once, Swift's own sync state (UserDefaults, `LegacyNodeUserRecordSyncState`) is merged into the core's, so the
///    switch neither uploads a kind again nor forgets one Swift had found inactive; until it is merged nothing else
///    runs (a kind registered first would start over as new);
/// 2. every consumer's kind is registered with its activity (`SetUserRecordKinds`), sent when it changed, with a
///    restart when a consumer asks for one;
/// 3. the core's inbox is read (`UserRecordChanges`) and handed to each consumer in order: pulled records
///    (`applyRemote`), resets, the first upload (the consumer's `initialUpload`, queued with `PutUserRecord`), the
///    Node's acknowledgements; each kind's handled entries are acknowledged (`AckUserRecords`). A kind whose consumer
///    fails stops there, and its entries from that one on are offered again next run;
/// 4. the active consumers' pending changes are queued in the core under their own operation IDs (sending one again
///    changes nothing). The inbox goes first, so a change the core already sent and the Node took is acknowledged
///    before it could be queued again.
///
/// A change the core refuses for good (`invalid_request`: over the Node's bounds) is dropped and logged, as the Node's
/// refusals were. One run at a time: a run asked for while one runs makes it go around once more.
actor CoreUserRecordPump {
    private static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "node-user-records")
    static let pageSize = 200

    private final class Consumers: @unchecked Sendable {
        private let lock = NSLock()
        private var values: [String: any NodeUserRecordConsumer] = [:]
        func add(_ consumer: any NodeUserRecordConsumer) { lock.withLock { values[consumer.kind] = consumer } }
        func all() -> [any NodeUserRecordConsumer] { lock.withLock { values.keys.sorted().compactMap { values[$0] } } }
    }

    /// What one run did, for tests and logs.
    struct Report: Equatable, Sendable {
        var applied = 0
        var queued = 0
        var dropped: [String] = []
        var failedKinds: [String] = []
        /// The state import couldn't be merged yet (a pass ran, or the core wasn't reachable): nothing else ran.
        var waitingForImport = false
    }

    private let store: SQLiteMailStore
    private let legacy: LegacyNodeUserRecordSyncState?
    private let consumers = Consumers()
    private var imported = false
    private var sentKinds: [CoreAPIV1.UserRecordKindSetting]?
    private var running = false
    private var again = false

    init(store: SQLiteMailStore, legacy: LegacyNodeUserRecordSyncState?) {
        self.store = store
        self.legacy = legacy
    }

    /// One consumer per kind; a later one replaces it.
    nonisolated func register(_ consumer: any NodeUserRecordConsumer) {
        consumers.add(consumer)
    }

    /// One run (see the type). A call made while one runs returns at once and makes the running one go around again.
    @discardableResult
    func run() async -> Report {
        if running {
            again = true
            return Report()
        }
        running = true
        defer { running = false }
        var total = Report()
        repeat {
            again = false
            let report = await pass()
            total.applied += report.applied
            total.queued += report.queued
            total.dropped += report.dropped
            total.failedKinds += report.failedKinds
            total.waitingForImport = report.waitingForImport
        } while again
        return total
    }

    private func pass() async -> Report {
        var report = Report()
        let all = consumers.all()
        guard !all.isEmpty, store.hasHostUserRecordWriter else { return report }
        guard importLegacyState() else {
            report.waitingForImport = true
            return report
        }
        var active: [String: Bool] = [:]
        var restarts: [any NodeUserRecordConsumer] = []
        for consumer in all {
            let on = await consumer.isActive
            active[consumer.kind] = on
            if on, await consumer.restartIsDue { restarts.append(consumer) }
        }
        let settings = all.map { CoreAPIV1.UserRecordKindSetting(recordKind: $0.kind, active: active[$0.kind] ?? false) }
        if settings != sentKinds || !restarts.isEmpty {
            let restarting = Set(restarts.map(\.kind))
            do {
                try store.setHostUserRecordKinds(settings.map {
                    restarting.contains($0.recordKind) ? .init(recordKind: $0.recordKind, active: $0.active, restart: true) : $0
                })
            } catch {
                Self.logger.error("user_record_kinds_not_set error=\(String(describing: type(of: error)), privacy: .public)")
                return report
            }
            sentKinds = settings
            for consumer in restarts { await consumer.restartSent() }
        }
        let byKind = Dictionary(uniqueKeysWithValues: all.map { ($0.kind, $0) })
        var failed = Set<String>()
        await drainInbox(byKind, failed: &failed, report: &report)
        for consumer in all where active[consumer.kind] == true && !failed.contains(consumer.kind) {
            do {
                try await queue(try await consumer.pendingChanges(), for: consumer, report: &report)
            } catch {
                failed.insert(consumer.kind)
            }
        }
        report.failedKinds = failed.sorted()
        return report
    }

    /// Swift's own sync state, merged once. False while it waits (the core ran a pass, or couldn't be reached).
    private func importLegacyState() -> Bool {
        if imported { return true }
        if let legacy, let request = legacy.importRequest() {
            do {
                guard try store.importUserRecordSyncState(request) else { return false }
            } catch {
                Self.logger.error("user_record_state_import_failed error=\(String(describing: type(of: error)), privacy: .public)")
                return false
            }
            legacy.removeAll()
        }
        imported = true
        return true
    }

    private func drainInbox(_ byKind: [String: any NodeUserRecordConsumer], failed: inout Set<String>, report: inout Report) async {
        while true {
            let kinds = byKind.keys.filter { !failed.contains($0) }.sorted()
            guard !kinds.isEmpty else { return }
            let page: CoreAPIV1.UserRecordChangesResult
            do {
                page = try store.hostUserRecordChanges(kinds: kinds, limit: Self.pageSize)
            } catch {
                failed.formUnion(kinds)
                return
            }
            var order: [String] = []
            var grouped: [String: [CoreAPIV1.UserRecordEntry]] = [:]
            for entry in page.entries {
                if grouped[entry.recordKind] == nil { order.append(entry.recordKind) }
                grouped[entry.recordKind, default: []].append(entry)
            }
            var acks: [CoreAPIV1.UserRecordAck] = []
            for kind in order {
                guard let consumer = byKind[kind], let entries = grouped[kind] else { continue }
                let (through, ok) = await hand(entries, to: consumer, report: &report)
                if let through {
                    do {
                        // Queue merged edits before releasing their unread copies. The snapshot also removes core
                        // changes the consumer dropped (e.g. a use superseded by a tombstone). A failed queue keeps
                        // the inbox unread; retrying after a crash is safe.
                        let pending = try await consumer.pendingChanges()
                        try await queue(pending, for: consumer, report: &report)
                        acks.append(.init(recordKind: kind, through: through,
                                          retainedOperationIDs: pending.map(\.operationID)))
                    } catch {
                        failed.insert(kind)
                    }
                }
                if !ok { failed.insert(kind) }
            }
            do {
                try store.acknowledgeHostUserRecords(acks)
            } catch {
                // Handled entries come again next run: applying, resetting and acknowledging again is harmless.
                failed.formUnion(acks.map(\.recordKind))
                return
            }
            if !page.more || acks.isEmpty { return }
        }
    }

    /// Hands one kind's entries to its consumer in order; the last seq handled, and whether all were.
    private func hand(
        _ entries: [CoreAPIV1.UserRecordEntry], to consumer: any NodeUserRecordConsumer, report: inout Report
    ) async -> (through: Int?, ok: Bool) {
        var through: Int?
        var index = 0
        do {
            while index < entries.count {
                let entry = entries[index]
                switch entry.entry {
                case .record:
                    var end = index
                    while end < entries.count, entries[end].entry == .record { end += 1 }
                    let records = try entries[index..<end].map(Self.record).sorted { $0.revision < $1.revision }
                    try await consumer.applyRemote(records)
                    report.applied += records.count
                    through = entries[end - 1].seq
                    index = end
                    continue
                case .reset:
                    try await consumer.resetForNewNode()
                case .initialUpload:
                    try await queue(try await consumer.initialUpload(), for: consumer, report: &report)
                case .acknowledged:
                    try await consumer.acknowledge(operationIDs: entry.operationIDs ?? [])
                }
                through = entry.seq
                index += 1
            }
        } catch {
            return (through, false)
        }
        return (through, true)
    }

    private static func record(_ entry: CoreAPIV1.UserRecordEntry) throws -> NodeUserRecord {
        guard let recordID = entry.recordID, let revision = entry.revision else { throw CoreReadClient.ReadError.unexpectedResult }
        let deleted = entry.deleted ?? false
        return NodeUserRecord(
            kind: entry.recordKind, recordID: recordID, revision: Int64(revision),
            payload: deleted ? nil : entry.payloadJSON.map { Data($0.utf8) }, deleted: deleted
        )
    }

    /// Queues each change in the core. A change it refuses for good is dropped (acknowledged here) and logged.
    private func queue(_ changes: [NodeUserRecordChange], for consumer: any NodeUserRecordConsumer, report: inout Report) async throws {
        var dropped: [String] = []
        for change in changes {
            do {
                try store.queueHostUserRecordChange(
                    kind: consumer.kind, recordID: change.recordID, operationID: change.operationID, payload: change.payload,
                    // #76: a record about an account goes to the membership owning it.
                    accountID: store.hostUserRecordAccountID(kind: consumer.kind, payload: change.payload)
                )
                report.queued += 1
            } catch CoreReadClient.ReadError.failed(code: "invalid_request", _) {
                Self.logger.error(
                    "refused_change_dropped kind=\(consumer.kind, privacy: .public) operation=\(change.operationID, privacy: .public)"
                )
                dropped.append(change.operationID)
            }
        }
        if !dropped.isEmpty {
            try await consumer.acknowledge(operationIDs: dropped)
            report.dropped += dropped
        }
    }
}
