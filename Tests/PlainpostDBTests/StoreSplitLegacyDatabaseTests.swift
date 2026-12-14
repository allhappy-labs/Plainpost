import Foundation
import GRDB
@testable import PlainpostDB
import XCTest

/// ImportPending over app DBs as older releases left them (R4 M6). The core's DDL was checked only against a
/// freshly migrated v108 DB; a DB that went through older migration paths with rows in it (conditional rebuilds,
/// the v46/v47 ownership reconcile, columns added by `ALTER TABLE` and left NULL on old rows) may differ, and a row
/// the core can't take would block the split on every launch.
///
/// Each case migrates a fresh DB only as far as an older release did (`migrateForTesting(stoppingAfter:)`), puts
/// rows in every moved table that exists by then, shaped by that release's schema (one with every nullable column
/// NULL and every default left to the table, one with every column set), then upgrades and splits it as the
/// writer does. Every row the upgrade kept must arrive in the core.
final class StoreSplitLegacyDatabaseTests: XCTestCase {
    private var directories: [URL] = []

    override func tearDown() {
        for directory in directories { try? FileManager.default.removeItem(at: directory) }
        directories = []
    }

    /// Releases' last migrations: before and after the ownership reconcile (v46/v47), the end of the first
    /// migrator, the HTML search backfill, Inbox splits, and the release just before the split.
    static let releases = [
        "v46-account-owned-local-data",
        "v47-account-ownership-foundations",
        "v59-mac-new-mail-notifications",
        "v72-search-html-body-backfill",
        "v90-inbox-splits",
        "v107-mail-queued-changes",
    ]

    func testAppDatabasesFromOlderReleasesSplitWithEveryRow() throws {
        for release in Self.releases {
            try checkRelease(release)
        }
    }

    private func checkRelease(_ release: String) throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("store-split-legacy-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        directories.append(directory)
        let path = directory.appendingPathComponent("Plainpost.sqlite").path

        let old = try SQLiteMailStore(path: path, coreStore: .none)
        try old.migrateForTesting(stoppingAfter: release)
        let applied = try old.databasePool.read {
            try String.fetchOne($0, sql: "SELECT identifier FROM grdb_migrations ORDER BY rowid DESC LIMIT 1")
        }
        XCTAssertEqual(applied, release, "stopped where \(release) left it")
        let seeded = try old.databasePool.writeWithoutTransaction { try LegacyRowSeeder.seed($0) }
        XCTAssertEqual(seeded.failures, [:], "\(release): rows the old schema took")
        XCTAssertGreaterThan(seeded.tables.count, 20, release)
        try old.databasePool.close()
        // P6-f's Release gate (`Tools/PlainpostReleaseGate`) upgrades and splits this DB as release code: keep it as
        // the old release left it.
        let gateFixtures = ProcessInfo.processInfo.environment["PLAINPOST_RELEASE_GATE_FIXTURES"]
        let legacyCopy = directory.appendingPathComponent("legacy.sqlite").path
        if gateFixtures != nil {
            let queue = try DatabaseQueue(path: path)
            try queue.writeWithoutTransaction { try $0.execute(sql: "VACUUM INTO ?", arguments: [legacyCopy]) }
            try queue.close()
        }

        // The upgrade, then the split (two steps, so the rows the upgrade kept can be counted before the copy).
        let upgraded = try SQLiteMailStore(path: path, coreStore: .none)
        try upgraded.migrate()
        let expected = try upgraded.databasePool.read { database in
            try SQLiteMailStore.movedToCore.filter { $0 != "mail_search_fts" }.reduce(into: [String: Int]()) { counts, table in
                counts[table] = try Int.fetchOne(database, sql: "SELECT count(*) FROM main.\(table)") ?? 0
            }
        }
        XCTAssertGreaterThan(expected.values.reduce(0, +), 40, "\(release): rows to bring across")
        try upgraded.databasePool.close()
        if let gateFixtures {
            let fixture = URL(fileURLWithPath: gateFixtures).appendingPathComponent(release, isDirectory: true)
            try? FileManager.default.removeItem(at: fixture)
            try FileManager.default.createDirectory(at: fixture, withIntermediateDirectories: true)
            try FileManager.default.copyItem(atPath: legacyCopy, toPath: fixture.appendingPathComponent("Plainpost.sqlite").path)
            try TestCoreStoreTemplate.ensure(at: fixture.appendingPathComponent("core-mail.sqlite").path)
            try JSONEncoder().encode(expected).write(to: fixture.appendingPathComponent("expected.json"))
        }

        let writer = try SQLiteMailStore(path: path)
        try writer.migrate(splitsStore: true)
        guard case .split(let imported) = writer.storeSplitOutcome else {
            return XCTFail("\(release): \(writer.storeSplitOutcome)")
        }
        XCTAssertEqual(imported, expected.values.reduce(0, +), release)
        try writer.databasePool.read { database in
            for (table, count) in expected {
                XCTAssertEqual(try Int.fetchOne(database, sql: "SELECT count(*) FROM core.\(table)"), count, "\(release): \(table)")
            }
        }
    }
}

/// Puts two rows in each moved table that exists (and in the tables they key to, first), from the table's own
/// schema: the first with each nullable column NULL and each default left out, the second with every column set
/// (when a table's checks refuse one shape, the row takes the other). Keys point at the parents' row of the same
/// number. A column a check limits (`IN (…)`, `= n`, `length(c) = n`) takes a value it allows; a row a unique key
/// already holds (a row a trigger or migration made) counts as there.
enum LegacyRowSeeder {
    struct Result {
        var tables: [String] = []
        var failures: [String: String] = [:]
    }

    /// Columns whose checks tie them to other columns, set as one consistent row (`NULL` leaves one out).
    static let consistentRows: [String: [String: DatabaseValue]] = [
        // A Node send: a draft, no message, a content hash and revision.
        "mail_intent_journal": [
            "kind": "send".databaseValue, "route": "node".databaseValue, "state": "pending".databaseValue,
            "message_id": .null, "archive_mailbox": .null, "deferral_reason": .null,
            "draft_id": "drf_legacy".databaseValue, "send_revision": "1".databaseValue,
        ],
    ]

    static func seed(_ database: Database) throws -> Result {
        try database.execute(sql: "PRAGMA foreign_keys = ON")
        var seeder = Seeder(database: database)
        for table in ["accounts"] + SQLiteMailStore.movedToCore where table != "mail_search_fts" {
            try seeder.ensure(table)
        }
        return seeder.result
    }

    private struct Column {
        let name: String
        let type: String
        let notNull: Bool
        let hasDefault: Bool
        let primaryKey: Int
    }

    private struct Seeder {
        let database: Database
        var result = Result()
        var rows: [String: [[String: DatabaseValue]]] = [:]
        var visiting: Set<String> = []

        init(database: Database) { self.database = database }

        mutating func ensure(_ table: String) throws {
            guard rows[table] == nil, !visiting.contains(table),
                  try SQLiteMailStore.tableExists(database, schema: "main", table) else { return }
            visiting.insert(table)
            defer { visiting.remove(table) }
            let parents = try String.fetchAll(
                database, sql: "SELECT DISTINCT \"table\" FROM pragma_foreign_key_list(?, 'main')", arguments: [table]
            )
            for parent in parents where parent != table { try ensure(parent) }
            var inserted: [[String: DatabaseValue]] = []
            for row in 0..<2 {
                var lastError: (any Error)?
                for full in row == 0 ? [false, true] : [true, false] {
                    do {
                        inserted.append(try insert(table: table, row: row, full: full))
                        lastError = nil
                        break
                    } catch let error as DatabaseError where error.resultCode == .SQLITE_CONSTRAINT
                        && (error.message ?? "").contains("UNIQUE") {
                        // The key's row is there already (a migration's or a trigger's, or a singleton's).
                        lastError = nil
                        break
                    } catch {
                        lastError = error
                    }
                }
                if let lastError { result.failures["\(table)#\(row)"] = String(describing: lastError) }
            }
            rows[table] = inserted
            result.tables.append(table)
        }

        func insert(table: String, row: Int, full: Bool) throws -> [String: DatabaseValue] {
            let columns = try Row.fetchAll(
                database,
                sql: "SELECT name, type, \"notnull\", dflt_value, pk FROM pragma_table_xinfo(?, 'main') WHERE hidden = 0",
                arguments: [table]
            ).map {
                Column(
                    name: $0["name"], type: ($0["type"] as String).uppercased(), notNull: $0["notnull"],
                    hasDefault: !($0["dflt_value"] as DatabaseValue).isNull, primaryKey: $0["pk"]
                )
            }
            let keys = try Row.fetchAll(
                database,
                sql: "SELECT \"table\" AS parent, \"from\" AS source, \"to\" AS target FROM pragma_foreign_key_list(?, 'main')",
                arguments: [table]
            )
            let create = try String.fetchOne(
                database, sql: "SELECT sql FROM main.sqlite_master WHERE type = 'table' AND name = ?", arguments: [table]
            ) ?? ""
            var values: [String: DatabaseValue] = [:]
            let consistent = LegacyRowSeeder.consistentRows[table] ?? [:]
            for column in columns {
                if let fixed = consistent[column.name] {
                    if !fixed.isNull { values[column.name] = fixed }
                    continue
                }
                if let key = keys.first(where: { ($0["source"] as String) == column.name }) {
                    let parent: String = key["parent"]
                    let target: String? = key["target"]
                    let parentRows = rows[parent] ?? []
                    if let parentRow = parentRows.indices.contains(row) ? parentRows[row] : parentRows.first,
                       let value = parentRow[target ?? "id"] ?? parentRow["id"] {
                        values[column.name] = value
                        continue
                    }
                    if !column.notNull { continue }
                }
                if !full, column.primaryKey == 0, !column.notNull || column.hasDefault { continue }
                values[column.name] = value(for: column, table: table, row: row, create: create)
            }
            if values.isEmpty {
                try database.execute(sql: "INSERT INTO main.\(SQLiteMailStore.quoted(table)) DEFAULT VALUES")
            } else {
                let names = values.keys.sorted()
                try database.execute(
                    sql: "INSERT INTO main.\(SQLiteMailStore.quoted(table)) (\(names.map(SQLiteMailStore.quoted).joined(separator: ", "))) "
                        + "VALUES (\(names.map { _ in "?" }.joined(separator: ", ")))",
                    arguments: StatementArguments(names.map { values[$0]! })
                )
            }
            // What the row ended up with (defaults included), for its children's keys.
            guard let stored = try Row.fetchOne(
                database, sql: "SELECT * FROM main.\(SQLiteMailStore.quoted(table)) WHERE rowid = ?",
                arguments: [database.lastInsertedRowID]
            ) else { return values }
            var result: [String: DatabaseValue] = [:]
            for name in stored.columnNames { result[name] = stored[name] }
            return result
        }

        func value(for column: Column, table: String, row: Int, create: String) -> DatabaseValue {
            if let allowed = Self.allowedValue(column, row: row, in: create) { return allowed }
            // The ownership triggers: an account-owned row names its account.
            if column.name == "ownership_kind" { return "account".databaseValue }
            if column.name.hasSuffix("account_id"), table != "accounts",
               let accounts = rows["accounts"], let account = (accounts.indices.contains(row) ? accounts[row] : accounts.first)?["id"] {
                return account
            }
            let suffix = row == 0 ? "" : "_\(row + 1)"
            let name = column.name.lowercased()
            if column.type.contains("INT") { return (column.primaryKey > 0 ? row + 1 : 1).databaseValue }
            if column.type.contains("REAL") || column.type.contains("DOUB") || column.type.contains("FLOA") {
                return Double(1_700_000_000 + row).databaseValue
            }
            if column.type.contains("BLOB") { return Data([0x01, UInt8(row)]).databaseValue }
            if name.hasSuffix("json") || name.hasSuffix("_ids") || name == "ids" || name.hasSuffix("_keys") {
                return (name.hasSuffix("json") && !name.contains("ids") && !name.contains("keys") ? "{}" : "[]").databaseValue
            }
            if name.contains("email") || name == "address" { return "user\(suffix)@example.com".databaseValue }
            return "\(table).\(column.name)\(suffix)".databaseValue
        }

        /// A value the table's checks on `column` allow: the first of `IN (…)`, the `= n` of a singleton, or a
        /// value of the `length(…) = n` it needs (a lower-case UUID for 36).
        static func allowedValue(_ column: Column, row: Int, in create: String) -> DatabaseValue? {
            let name = #""?"# + NSRegularExpression.escapedPattern(for: column.name) + #""?"#
            func match(_ pattern: String) -> [String]? {
                guard let expression = try? NSRegularExpression(pattern: pattern, options: [.caseInsensitive]),
                      let found = expression.firstMatch(in: create, range: NSRange(create.startIndex..., in: create))
                else { return nil }
                return (1..<found.numberOfRanges).map { index in
                    Range(found.range(at: index), in: create).map { String(create[$0]) } ?? ""
                }
            }
            if let groups = match(#"CHECK\s*\(\s*"# + name + #"\s+IN\s*\(\s*(?:'([^']*)'|(-?\d+))"#) {
                if !groups[0].isEmpty || groups[1].isEmpty { return groups[0].databaseValue }
                return Int(groups[1])?.databaseValue
            }
            if let groups = match(#"CHECK\s*\(\s*"# + name + #"\s*=\s*(-?\d+)\s*\)"#), let value = Int(groups[0]) {
                return value.databaseValue
            }
            if let groups = match(#"length\(\s*"# + name + #"\s*\)\s*=\s*(\d+)"#), let length = Int(groups[0]) {
                if column.type.contains("BLOB") { return Data(repeating: UInt8(row + 1), count: length).databaseValue }
                if length == 36 {
                    return String(format: "00000000-0000-4000-8000-%012d", row + 1).databaseValue
                }
                return String(repeating: row == 0 ? "a" : "b", count: length).databaseValue
            }
            return nil
        }
    }
}
