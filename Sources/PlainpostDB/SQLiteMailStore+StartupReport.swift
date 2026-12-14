import Foundation
import GRDB

/// What the app DB's writer last found when it started (R4 B1, M1, M4, M5): the store split's
/// outcome, the sends in flight the split marked "may have been sent", and whether the writer's
/// core opened. One row in the app DB (`mail_store_startup`), written by the writer (the iPhone
/// app, the Mac's Plainpost Service) and read by both apps, so the Mac app shows what its service
/// found exactly as the iPhone shows its own.
public struct MailStoreStartupReport: Equatable, Sendable {
    /// The last split try was blocked (nil once a split ran).
    public var splitBlock: StoreSplitBlock?
    /// Sends in flight at the split that it marked "may have been sent", until the user has seen
    /// the notice (0 after `acknowledgeSettledSends()`).
    public var settledSends: Int
    /// The writer's core didn't open at its last start (the Mac service's), with the core's fault.
    public var writerCoreFault: String?
    /// The app DB was split but its core file was gone at a writer's start (`markCoreStoreLostIfMissing`): the
    /// core started an empty one, until the user has seen the notice.
    public var coreStoreLost: Bool
    /// The newest core file given up on (`core-mail.sqlite.failed-<ts>`, STO-1) whose notice the user closed: an
    /// older or the same file doesn't show it again, a newer one does.
    public var carryOverGivenUpSeen: String?

    public init(
        splitBlock: StoreSplitBlock? = nil, settledSends: Int = 0, writerCoreFault: String? = nil, coreStoreLost: Bool = false,
        carryOverGivenUpSeen: String? = nil
    ) {
        self.splitBlock = splitBlock
        self.settledSends = settledSends
        self.writerCoreFault = writerCoreFault
        self.coreStoreLost = coreStoreLost
        self.carryOverGivenUpSeen = carryOverGivenUpSeen
    }
}

/// The words for a writer core that didn't open, on both apps ("Mail can't start"; the Mac service records them
/// in its startup report, the iPhone shows them at launch).
public enum MailCantStartFault {
    /// `storeUnusable`: the core's open code for a store it can't use (`PlainpostCore.openStoreUnusable`: another
    /// writer holds it, or it couldn't be moved aside or created), said in words; any other failure as the core
    /// gave it.
    public static func text(_ description: String, storeUnusable: Bool) -> String {
        guard storeUnusable else { return description }
        return "The mail storage (Core/core-mail.sqlite) can't be used: another copy of Plainpost may be using it "
            + "(an older Plainpost still running, for one), or it couldn't be set aside and started again. "
            + "(\(description))"
    }
}

extension SQLiteMailStore {
    static let startupReportTable = "mail_store_startup"

    /// The report's table, made by the first write (a Swift-owned app DB table; never moved).
    static func ensureStartupReportTable(_ database: Database) throws {
        try database.execute(sql: """
            CREATE TABLE IF NOT EXISTS main.\(startupReportTable) (
                id INTEGER PRIMARY KEY CHECK (id = 1),
                split_block_kind TEXT,
                split_block_table TEXT,
                split_block_reason TEXT,
                settled_sends INTEGER NOT NULL DEFAULT 0 CHECK (settled_sends >= 0),
                writer_core_fault TEXT,
                core_store_lost INTEGER NOT NULL DEFAULT 0 CHECK (core_store_lost IN (0, 1)),
                updated_at REAL NOT NULL
            )
            """)
        if !(try Bool.fetchOne(
            database, sql: "SELECT EXISTS(SELECT 1 FROM pragma_table_info('\(startupReportTable)') WHERE name = 'core_store_lost')"
        ) ?? false) {
            try database.execute(sql: """
                ALTER TABLE main.\(startupReportTable)
                ADD COLUMN core_store_lost INTEGER NOT NULL DEFAULT 0 CHECK (core_store_lost IN (0, 1))
                """)
        }
        if !(try Bool.fetchOne(
            database,
            sql: "SELECT EXISTS(SELECT 1 FROM pragma_table_info('\(startupReportTable)') WHERE name = 'carry_over_failed_seen')"
        ) ?? false) {
            try database.execute(sql: "ALTER TABLE main.\(startupReportTable) ADD COLUMN carry_over_failed_seen TEXT")
        }
        try database.execute(
            sql: "INSERT OR IGNORE INTO main.\(startupReportTable) (id, updated_at) VALUES (1, ?)",
            arguments: [Date().timeIntervalSince1970]
        )
    }

    /// Records what a writer's split did. A split clears an earlier block and records the sends it
    /// settled; a block records why; nothing else changes the report.
    func recordStoreSplit(_ outcome: StoreSplitOutcome, settledSends: Int) {
        let kind: String?, table: String?, reason: String?
        switch outcome {
        case .notAttempted, .alreadySplit:
            return
        case .split:
            (kind, table, reason) = (nil, nil, nil)
        case .blocked(.importFailed(let failedTable, let failure)):
            (kind, table, reason) = ("importFailed", failedTable, failure)
        case .blocked(.changedDuringImport(let changed)):
            (kind, table, reason) = ("changedDuringImport", changed, nil)
        case .blocked(.coreAlreadyLive(let live)):
            (kind, table, reason) = ("coreAlreadyLive", live, nil)
        }
        let split: Bool = { if case .split = outcome { return true } else { return false } }()
        try? databasePool.write { database in
            try Self.ensureStartupReportTable(database)
            try database.execute(sql: """
                UPDATE main.\(Self.startupReportTable)
                SET split_block_kind = ?, split_block_table = ?, split_block_reason = ?,
                    settled_sends = CASE WHEN ? THEN ? ELSE settled_sends END, updated_at = ?
                WHERE id = 1
                """, arguments: [kind, table, reason, split, settledSends, Date().timeIntervalSince1970])
        }
    }

    /// Records whether the writer's core opened at this start (the Mac service): its fault, or nil.
    public func recordWriterCoreStart(fault: String?) throws {
        try databasePool.write { database in
            try Self.ensureStartupReportTable(database)
            try database.execute(
                sql: "UPDATE main.\(Self.startupReportTable) SET writer_core_fault = ?, updated_at = ? WHERE id = 1",
                arguments: [fault, Date().timeIntervalSince1970]
            )
        }
    }

    /// The writer's last startup report; nil when no writer has recorded one.
    public func mailStoreStartupReport() throws -> MailStoreStartupReport? {
        try databasePool.read { database in
            guard try Self.tableExists(database, schema: "main", Self.startupReportTable) else { return nil }
            guard let row = try Row.fetchOne(
                database, sql: "SELECT * FROM main.\(Self.startupReportTable) WHERE id = 1"
            ) else { return nil }
            let table: String = row["split_block_table"] ?? ""
            let block: StoreSplitBlock? = switch row["split_block_kind"] as String? {
            case "importFailed": .importFailed(table: table, reason: row["split_block_reason"] ?? "")
            case "changedDuringImport": .changedDuringImport(table: table)
            case "coreAlreadyLive": .coreAlreadyLive(table: table)
            default: nil
            }
            return MailStoreStartupReport(
                splitBlock: block, settledSends: row["settled_sends"], writerCoreFault: row["writer_core_fault"],
                coreStoreLost: row["core_store_lost"],
                // Nil in a report an older build made (the column comes with the first acknowledgement).
                carryOverGivenUpSeen: row["carry_over_failed_seen"]
            )
        }
    }

    /// The user has seen the "may have been sent" notice: it doesn't show again.
    public func acknowledgeSettledSends() throws {
        try databasePool.write { database in
            guard try Self.tableExists(database, schema: "main", Self.startupReportTable) else { return }
            try database.execute(sql: "UPDATE main.\(Self.startupReportTable) SET settled_sends = 0 WHERE id = 1")
        }
    }

    /// The user closed the notice that some drafts, outbox mail or queued changes couldn't be restored (STO-1), for
    /// the core files given up on until `file` (the newest, by name): only a newer one shows it again.
    public func acknowledgeCarryOverGivenUp(through file: String) throws {
        try databasePool.write { database in
            try Self.ensureStartupReportTable(database)
            try database.execute(
                sql: "UPDATE main.\(Self.startupReportTable) SET carry_over_failed_seen = ? WHERE id = 1", arguments: [file]
            )
        }
    }

    /// The user has seen the "mail storage was rebuilt" notice: it doesn't show again.
    public func acknowledgeCoreStoreLost() throws {
        try databasePool.write { database in
            guard try Self.tableExists(database, schema: "main", Self.startupReportTable) else { return }
            try database.execute(sql: "UPDATE main.\(Self.startupReportTable) SET core_store_lost = 0 WHERE id = 1")
        }
    }

    /// Before a writer opens its core (R4 M3): when the app DB beside `databaseURL` was split (v109) and its core
    /// file (`Core/core-mail.sqlite`) is gone (deleted, `Core/` removed, a partial restore), the core is about to
    /// start an empty one. That is a store reset, not a quiet new file: every change-log consumer starts over at
    /// 0 on the new file (its seqs restart at 1, below the old acks, so nothing new would replay otherwise), and the
    /// report says so until the user has seen it (mail syncs again; drafts and unsent mail that were only in the
    /// lost file can't be recovered). Recorded through the app DB alone, before the core creates its file, so a
    /// core that then fails to open doesn't lose it. Returns whether it was lost.
    @discardableResult
    public static func markCoreStoreLostIfMissing(databaseURL: URL) throws -> Bool {
        guard !FileManager.default.fileExists(atPath: coreStoreURL(besideDatabase: databaseURL).path),
              FileManager.default.fileExists(atPath: databaseURL.path) else { return false }
        let queue = try DatabaseQueue(path: databaseURL.path)
        defer { try? queue.close() }
        return try queue.write { database in
            guard try storeSplitApplied(database) else { return false }
            try ensureStartupReportTable(database)
            try database.execute(
                sql: "UPDATE main.\(startupReportTable) SET core_store_lost = 1, updated_at = ? WHERE id = 1",
                arguments: [Date().timeIntervalSince1970]
            )
            if try tableExists(database, schema: "main", "core_change_acks") {
                let hasEpoch = try Bool.fetchOne(
                    database, sql: "SELECT EXISTS(SELECT 1 FROM pragma_table_info('core_change_acks') WHERE name = 'epoch')"
                ) ?? false
                try database.execute(sql: "UPDATE main.core_change_acks SET seq = 0\(hasEpoch ? ", epoch = NULL" : "")")
            }
            return true
        }
    }
}
