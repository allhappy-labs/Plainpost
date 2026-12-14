#if DEBUG
import Foundation
import GRDB
import PlainpostDB

extension SQLiteMailStore {
    /// The core's waiting changes of `kind` for the Sync Node (`core_user_record_outbox`, P6-u1), oldest first, read
    /// through the store's attach of the core's file: what `DefinitionWrite` and the import queued (P6-u3).
    /// The core's registered user-record kinds (`core_user_record_kinds`): Swift's host kinds and any core kind's
    /// activity, by kind (P6-u4).
    public func coreUserRecordKinds() throws -> [String: (active: Bool, host: Bool)] {
        try databasePool.read { database in
            var out: [String: (active: Bool, host: Bool)] = [:]
            for row in try Row.fetchAll(database, sql: "SELECT kind, active, host FROM core.core_user_record_kinds") {
                out[row["kind"]] = (row["active"], row["host"])
            }
            return out
        }
    }

    public func coreUserRecordOutbox(kind: String) throws -> [(recordID: String, operationID: String, payload: Data?)] {
        try databasePool.read { database in
            try Row.fetchAll(
                database,
                sql: "SELECT record_id, operation_id, payload FROM core.core_user_record_outbox WHERE kind = ? ORDER BY queued_seq",
                arguments: [kind]
            ).map { ($0["record_id"], $0["operation_id"], $0["payload"] as Data?) }
        }
    }
}
#endif

#if DEBUG
import PlainpostCore
import PlainpostProtocolTypes

extension SQLiteMailStore {
    /// A `mail_rule.v1` record stored as the core's user-record sync stores one it pulled (P6-u3): `PutMailRule` with
    /// the record's bytes, then the store change a pull posts. Queues it for the Node too (the core's outbox), which
    /// a test of what the Node sent reads past.
    public func storeCoreMailRuleRecord(_ payload: Data) throws {
        try writeDefinitions([.putMailRule(.init(rule: JSONDecoder().decode(CoreAPIV1.MailRuleRecord.self, from: payload)))])
        MailStoreChangeSignal.post(scope: .all)
    }

    /// A rule stored as the core stores a pulled one (`storeCoreMailRuleRecord`).
    public func storeCoreMailRule(_ rule: MailRule) throws {
        try storeCoreMailRuleRecord(MailRuleRecordV1.encode(rule))
    }

    /// The Node's status of a rule (`mail_rule_status.v1`) as the core's sync stores it; nil removes it.
    public func storeCoreMailRuleStatus(ruleID: String, payload: Data?) throws {
        let revision = TestRuleStatusRevisions.next()
        try writeDefinitions([.putMailRuleStatus(.init(
            ruleID: ruleID, revision: revision, payloadJSON: payload.map { String(decoding: $0, as: UTF8.self) }
        ))])
        MailStoreChangeSignal.post(scope: .all)
    }
}

/// Rising status revisions for the test helper, so each call is newer than the last.
private enum TestRuleStatusRevisions {
    private static let lock = NSLock()
    nonisolated(unsafe) private static var value = 0
    static func next() -> Int { lock.withLock { value += 1; return value } }
}
#endif
