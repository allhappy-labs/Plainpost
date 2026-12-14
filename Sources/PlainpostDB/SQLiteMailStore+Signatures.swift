import Foundation
import GRDB
import PlainpostCore
import PlainpostProtocolTypes

/// The signature library and each account's default signatures. Every write queues its user
/// record (`signature.v1`, `signature_defaults.v1`) in the same transaction, through the shared
/// outbox (`SQLiteMailStore+UserRecordSync`).
extension SQLiteMailStore {
    package func migrateSignatures() throws {
        var migrator = DatabaseMigrator()
        migrator.registerMigration("v100-signatures", foreignKeyChecks: .immediate) { database in
            try database.execute(sql: """
                CREATE TABLE IF NOT EXISTS mail_signatures (
                    id TEXT PRIMARY KEY,
                    payload_json TEXT NOT NULL,
                    updated_at REAL NOT NULL
                );
                CREATE TABLE IF NOT EXISTS signature_defaults (
                    account_address TEXT PRIMARY KEY COLLATE NOCASE,
                    record_id TEXT NOT NULL UNIQUE,
                    new_signature_id TEXT,
                    reply_signature_id TEXT,
                    updated_at REAL NOT NULL
                );
                """)
        }
        try migrator.migrate(databasePool)
    }

    /// Sorted by name, then id.
    public func mailSignatures() throws -> [MailSignature] {
        try databasePool.read { try Self.storedMailSignatures(in: $0) }
    }

    public func saveMailSignature(_ signature: MailSignature) throws {
        let validated = try MailSignature.validated(
            id: signature.id, name: signature.name, bodyMarkdown: signature.bodyMarkdown, updatedAt: signature.updatedAt
        )
        let payload = try MailSignatureRecordV1.encode(validated)
        try databasePool.write { database in
            try Self.writeMailSignature(id: validated.id, payload: payload, updatedAt: validated.updatedAt, in: database)
            try Self.queueUserRecordChange(kind: MailSignatureRecordV1.kind, recordID: validated.id, payload: payload, database: database)
        }
    }

    /// Deletes the signature and clears the defaults that name it; those changes sync too.
    public func deleteMailSignature(id: String, now: Date) throws {
        try databasePool.write { database in
            try database.execute(sql: "DELETE FROM mail_signatures WHERE id = ?", arguments: [id])
            guard database.changesCount > 0 else { return }
            try Self.queueUserRecordChange(kind: MailSignatureRecordV1.kind, recordID: id, payload: nil, database: database)
            for var defaults in try Self.storedSignatureDefaults(in: database)
            where defaults.newMailSignatureID == id || defaults.replySignatureID == id {
                if defaults.newMailSignatureID == id { defaults.newMailSignatureID = nil }
                if defaults.replySignatureID == id { defaults.replySignatureID = nil }
                defaults.updatedAt = now
                try Self.saveSignatureDefaults(defaults, in: database)
            }
        }
    }

    public func signatureDefaults() throws -> [SignatureDefaults] {
        try databasePool.read { try Self.storedSignatureDefaults(in: $0) }
    }

    public func signatureDefaults(accountAddress: String) throws -> SignatureDefaults? {
        let address = EmailAddress.normalized(accountAddress)
        return try databasePool.read { try Self.storedSignatureDefaults(in: $0).first { $0.accountAddress == address } }
    }

    public func setSignatureDefaults(accountAddress: String, newMail: String?, reply: String?, now: Date) throws {
        let defaults = SignatureDefaults(accountAddress: accountAddress, newMailSignatureID: newMail, replySignatureID: reply, updatedAt: now)
        try databasePool.write { try Self.saveSignatureDefaults(defaults, in: $0) }
    }

    // MARK: - Used by the user-record sync

    /// Applies a pulled `signature.v1` payload. Nil when it can't be used; else whether it changed anything.
    static func applyRemoteMailSignature(recordID: String, payload: Data, database: Database) throws -> Bool? {
        guard let signature = try? MailSignatureRecordV1.decode(payload), signature.id == recordID else { return nil }
        let canonical = try MailSignatureRecordV1.encode(signature)
        let current = try String.fetchOne(database, sql: "SELECT payload_json FROM mail_signatures WHERE id = ?", arguments: [recordID])
        guard current != String(decoding: canonical, as: UTF8.self) else { return false }
        try writeMailSignature(id: recordID, payload: canonical, updatedAt: signature.updatedAt, in: database)
        return true
    }

    /// Applies a pulled `signature_defaults.v1` payload. Nil when it can't be used; else whether
    /// it changed anything. A signature it names that isn't here yet is stored as named.
    static func applyRemoteSignatureDefaults(recordID: String, payload: Data, database: Database) throws -> Bool? {
        guard let defaults = try? SignatureDefaultsRecordV1.decode(payload), defaults.recordID == recordID else { return nil }
        guard try storedSignatureDefaults(in: database).first(where: { $0.recordID == recordID }) != defaults else { return false }
        try writeSignatureDefaults(defaults, in: database)
        return true
    }

    static func localMailSignatureRecords(in database: Database) throws -> [(String, Data)] {
        try storedMailSignatures(in: database).map { ($0.id, try MailSignatureRecordV1.encode($0)) }
    }

    static func localSignatureDefaultsRecords(in database: Database) throws -> [(String, Data)] {
        try storedSignatureDefaults(in: database).map { ($0.recordID, try SignatureDefaultsRecordV1.encode($0)) }
    }

    /// Account deletion: forgets the account's defaults and what waits to tell the Node about
    /// them, unless another account has the same address. True when there was anything: the Node
    /// keeps its copy, to pull again if the account comes back. `email` is the account's address, read while the
    /// registry had it; the other accounts are the registry's.
    static func forgetSignatureDefaults(accountID: String, email: String, database: Database) throws -> Bool {
        let address = EmailAddress.normalized(email)
        let others = try registryAccounts(in: database).filter { $0.accountID != accountID }.map(\.email)
        guard !others.contains(where: { EmailAddress.normalized($0) == address }) else { return false }
        let recordID = SignatureDefaults(accountAddress: address, newMailSignatureID: nil, replySignatureID: nil, updatedAt: Date()).recordID
        var existed = false
        try database.execute(sql: "DELETE FROM signature_defaults WHERE record_id = ?", arguments: [recordID])
        existed = database.changesCount > 0
        for table in ["user_record_outbox", "user_record_remote"] {
            try database.execute(
                sql: "DELETE FROM \(table) WHERE kind = ? AND record_id = ?",
                arguments: [SignatureDefaultsRecordV1.kind, recordID]
            )
            existed = existed || database.changesCount > 0
        }
        return existed
    }

    // MARK: - Internals

    private static func storedMailSignatures(in database: Database) throws -> [MailSignature] {
        try String.fetchAll(database, sql: "SELECT payload_json FROM mail_signatures")
            .compactMap { try? MailSignatureRecordV1.decode(Data($0.utf8)) }
            .sorted { lhs, rhs in
                let order = lhs.name.localizedCaseInsensitiveCompare(rhs.name)
                return order == .orderedSame ? lhs.id < rhs.id : order == .orderedAscending
            }
    }

    private static func writeMailSignature(id: String, payload: Data, updatedAt: Date, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO mail_signatures (id, payload_json, updated_at) VALUES (?, ?, ?)
                ON CONFLICT(id) DO UPDATE SET payload_json = excluded.payload_json, updated_at = excluded.updated_at
                """,
            arguments: [id, String(decoding: payload, as: UTF8.self), updatedAt.timeIntervalSince1970]
        )
    }

    private static func storedSignatureDefaults(in database: Database) throws -> [SignatureDefaults] {
        try Row.fetchAll(
            database,
            sql: """
                SELECT account_address, new_signature_id, reply_signature_id, updated_at
                FROM signature_defaults ORDER BY account_address
                """
        ).map { row in
            SignatureDefaults(
                accountAddress: row["account_address"], newMailSignatureID: row["new_signature_id"],
                replySignatureID: row["reply_signature_id"], updatedAt: Date(timeIntervalSince1970: row["updated_at"])
            )
        }
    }

    private static func saveSignatureDefaults(_ defaults: SignatureDefaults, in database: Database) throws {
        try writeSignatureDefaults(defaults, in: database)
        try queueUserRecordChange(
            kind: SignatureDefaultsRecordV1.kind, recordID: defaults.recordID,
            payload: try SignatureDefaultsRecordV1.encode(defaults), database: database
        )
    }

    private static func writeSignatureDefaults(_ defaults: SignatureDefaults, in database: Database) throws {
        try database.execute(
            sql: """
                INSERT INTO signature_defaults (account_address, record_id, new_signature_id, reply_signature_id, updated_at)
                VALUES (?, ?, ?, ?, ?)
                ON CONFLICT(account_address) DO UPDATE SET
                    record_id = excluded.record_id,
                    new_signature_id = excluded.new_signature_id,
                    reply_signature_id = excluded.reply_signature_id,
                    updated_at = excluded.updated_at
                """,
            arguments: [
                defaults.accountAddress, defaults.recordID, defaults.newMailSignatureID, defaults.replySignatureID,
                defaults.updatedAt.timeIntervalSince1970,
            ]
        )
    }
}
