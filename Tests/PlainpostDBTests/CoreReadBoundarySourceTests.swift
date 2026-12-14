import Foundation
import XCTest
@testable import PlainpostDB

/// Decision 7 of the phase 5 plan: every production Swift read of a table the core owns goes through the core
/// (`coreReads()`, decision 5), but for an allow-list of functions that keep the read-only attach until phase 6
/// (the Node mirror and intent journal, the source fences inside app-DB transactions, the app DB's migrations,
/// ImportPending's copy and the DEBUG seeding writers).
///
/// **Enforcing (P5-f; report mode from P5-r0b).** This scans the production sources (`Sources/`, the iPhone app's
/// targets; not the tests nor `PlainpostTestSupport`) for SQL that reads a core table and checks the result against
/// `CoreReadBoundaryList.reads` exactly, by file and function: a new read fails, and so does a listed read that is
/// gone. Every line is an `allow-<reason>` (decision 7); a read without one fails. The list only shrinks (never past
/// `ceiling`).
///
/// A function reads a core table when one of its string literals has `FROM` or `JOIN` naming one (not
/// `DELETE FROM`, a write: `CoreWriteBoundarySourceTests`); when it passes a core table's name to a helper as
/// `in:`, `table:` or `from:` (the ownership helpers, schema checks; not `deleteRows(from:`); or when it builds
/// `FROM \(table)` and names a core table in the same function. Reads in DEBUG-only code count too; they are
/// allowed (`allow-debug`).
final class CoreReadBoundarySourceTests: XCTestCase {
    /// The allowed reads at P5-f. The list may only shrink: a new read is a core request instead.
    static let ceiling = CoreReadBoundaryList.ceiling

    func testTheReadListIsTodaysReadsExactly() throws {
        let found = try Self.currentReads()
        let listed = try CoreReadBoundaryList.parsed()
        let new = found.keys.filter { listed[$0] == nil }.sorted()
        let gone = listed.keys.filter { found[$0] == nil }.sorted()
        XCTAssertEqual(new.map(\.description), [], """
            Production Swift reads a table the core owns outside the list (phase 5 plan, decision 7): read it through \
            the core (`coreReads()`, decision 5). Only a function decision 7 allows may keep the attach. Found:
            \(new.map { "\($0)\t\(found[$0]!.debugOnly ? "allow-debug" : "?")" }.joined(separator: "\n"))
            """)
        XCTAssertEqual(gone.map(\.description), [], "a listed read is gone: delete its line (the list only shrinks)")
        XCTAssertLessThanOrEqual(listed.count, Self.ceiling, "the list only shrinks")
        // A DEBUG-only read is listed as allowed, and only such a read is.
        for (read, owner) in listed where found[read] != nil {
            XCTAssertEqual(owner == "allow-debug", found[read]!.debugOnly, "\(read): owner \(owner)")
        }
        // Enforcing (P5-f): every line is allowed for a reason decision 7 names; no batch owner is left.
        let owners = Set(listed.values)
        XCTAssertEqual(owners.subtracting(CoreReadBoundaryList.owners), [], "unknown reasons")
        let unallowed = listed.filter { !$0.value.hasPrefix("allow-") }.keys.sorted()
        XCTAssertEqual(unallowed.map(\.description), [], """
            A read of a core table without an allowed reason (phase 5 plan, decision 7): read it through the core.
            """)
    }

    /// The scanner finds what it must: reads by FROM and JOIN, behind a schema name or quotes, in a subquery, in
    /// DEBUG-only code; a core table named to a read helper; an interpolated table chosen in the function; and
    /// lets writes, app-DB tables and look-alike names by.
    func testTheScannerFindsReadsAndLetsWritesBy() throws {
        let scanner = CoreTableReadScanner(coreTables: ["messages", "drafts", "mail_search_fts", "mail_labels", "threads"])
        let source = ##"""
            import GRDB
            extension Store {
                func list(_ db: Database) throws {
                    try Row.fetchAll(db, sql: "SELECT id FROM messages WHERE is_deleted = 0")
                }
                func joined(_ db: Database) throws {
                    try Row.fetchAll(db, sql: """
                        SELECT a.id FROM accounts a
                        LEFT JOIN core."drafts" d ON d.account_id = a.id
                        """)
                }
                func search(_ db: Database) throws {
                    try db.execute(sql: "SELECT rowid FROM mail_search_fts WHERE mail_search_fts MATCH ?")
                }
                func appOnly(_ db: Database) throws {
                    try Row.fetchAll(db, sql: "SELECT * FROM accounts WHERE id IN (SELECT account_id FROM messages_archive)")
                    try db.execute(sql: "DELETE FROM messages WHERE id = ?")
                    try deleteRows(from: "drafts", where: "id", matching: ids, database: db)
                    let note = "messages"
                }
                func exists(_ db: Database) throws -> Bool {
                    try Bool.fetchOne(db, sql: "SELECT EXISTS(SELECT 1 FROM main.messages WHERE id = ?)") ?? false
                }
                func owner(_ db: Database) throws {
                    try Self.ownership(in: "drafts", idColumn: "id", database: db)
                }
                func chosen(_ db: Database, label: Bool) throws {
                    let table = label ? "mail_labels" : "mail_rules"
                    try Row.fetchAll(db, sql: "SELECT scope_account_id FROM \(table) WHERE id = ?")
                }
                #if DEBUG
                func seed(_ db: Database) throws {
                    try Row.fetchAll(db, sql: "SELECT COUNT(*) FROM drafts")
                }
                #endif
                static let liveSQL = """
                    SELECT id FROM threads
                    """
                static let status = "A copy couldn't be removed from Drafts or messages."
            }
            """##
        let reads = scanner.reads(in: source)
        XCTAssertEqual(reads.map(\.function), ["list", "joined", "search", "exists", "owner", "chosen", "seed", "liveSQL"])
        XCTAssertEqual(reads.map(\.table), ["messages", "drafts", "mail_search_fts", "messages", "drafts", "mail_labels", "drafts", "threads"])
        XCTAssertEqual(reads.filter(\.debugOnly).map(\.function), ["seed"])
    }

    /// The shapes R5's review slipped past the first scanner: one probe each, every one a read. A constant from
    /// another file (`Names.table`) resolves through `constants(in:)` of that file.
    func testTheScannerFindsEveryShapeOfRead() throws {
        let otherFile = ##"""
            enum Names {
                static let table = "messages"
                static let accounts = "accounts"
            }
            enum CoreTable: String {
                case drafts = "drafts"
            }
            """##
        let probes: [(function: String, table: String, body: String)] = [
            ("lowercase", "messages", ##"try Row.fetchAll(db, sql: "select id from messages where is_deleted = 0")"##),
            ("upperCaseTable", "messages", ##"try Row.fetchAll(db, sql: "SELECT id FROM MESSAGES")"##),
            ("concatenatedLiteral", "messages", ##"try Row.fetchAll(db, sql: "SELECT id FROM " + "messages")"##),
            ("concatenatedVariable", "messages", ##"""
                let t = "messages"
                try Row.fetchAll(db, sql: "SELECT id FROM " + t)
                """##),
            ("concatenatedConstant", "messages", ##"try Row.fetchAll(db, sql: "SELECT id FROM " + Names.table)"##),
            ("concatenatedParameter", "drafts", ##"""
                try count(db, sql: "SELECT COUNT(*) FROM " + tableName)
                try count(db, sql: "SELECT COUNT(*) FROM " + "accounts")
                _ = "drafts"
                """##),
            ("typeConstant", "messages", ##"try Row.fetchAll(db, sql: "SELECT id FROM \(Names.table) WHERE id = ?")"##),
            ("fileConstant", "mail_labels", ##"try Row.fetchAll(db, sql: "SELECT id FROM \(labelsTable)")"##),
            ("rawValue", "drafts", ##"try Row.fetchAll(db, sql: "SELECT id FROM \(CoreTable.drafts.rawValue)")"##),
            ("queryInterface", "messages", ##"_ = try Table("messages").fetchCount(db)"##),
            ("typedQueryInterface", "drafts", ##"_ = try Table<Row>("drafts").fetchAll(db)"##),
            ("stringFormat", "messages", ##"try Row.fetchAll(db, sql: String(format: "SELECT id FROM %@", "messages"))"##),
            ("commaJoin", "messages", ##"try Row.fetchAll(db, sql: "SELECT a.id FROM accounts a, messages m WHERE m.account_id = a.id")"##),
            ("commaJoinLower", "drafts", ##"try Row.fetchAll(db, sql: "select 1 from accounts as a, (select 1) s, main.drafts d")"##),
            ("pragma", "messages", ##"try Row.fetchAll(db, sql: "PRAGMA table_info(messages)")"##),
            ("pragmaLower", "drafts", ##"try Row.fetchAll(db, sql: "pragma core.index_list('drafts')")"##),
            ("pragmaFunction", "messages", ##"try Row.fetchAll(db, sql: "SELECT name FROM pragma_table_info('messages')")"##),
            ("pragmaInterpolated", "messages", ##"""
                let name = flag ? "messages" : "accounts"
                try Row.fetchAll(db, sql: "PRAGMA table_info(\(name))")
                """##),
            ("schemaQualifiedDynamic", "drafts", ##"""
                for table in ["drafts"] { _ = try Bool.fetchOne(db, sql: "SELECT EXISTS(SELECT 1 FROM core.\(quoted(table)))") }
                """##),
            ("schemaHelper", "messages", ##"_ = try db.indexes(on: "messages") + db.tableExists("messages")"##),
        ]
        let functions = probes.map { "    func " + $0.function + "(_ db: Database) throws {\n" + $0.body + "\n    }" }
        let source = """
            let labelsTable = "mail_labels"
            struct Record: TableRecord {
                static let databaseTableName = "messages"
            }
            extension Store {
            \(functions.joined(separator: "\n"))
                func prose() {
                    let status = "Select a message to move from Drafts or messages."
                    let other = "SELECT id FROM accounts WHERE name = 'messages'"
                    let format = String(format: "Moved from %@", "Inbox")
                }
            }
            """
        let scanner = CoreTableReadScanner(
            coreTables: ["messages", "drafts", "mail_labels"], constants: CoreTableReadScanner.constants(in: otherFile)
        )
        let reads = scanner.reads(in: source)
        var tables: [String: Set<String>] = [:]
        for read in reads { tables[read.function, default: []].insert(read.table) }
        for probe in probes {
            XCTAssertEqual(tables[probe.function], [probe.table], "probe \(probe.function) must be flagged")
        }
        XCTAssertEqual(tables["databaseTableName"], ["messages"], "a GRDB record over a core table")
        XCTAssertNil(tables["prose"], "prose, an app table and a format without SQL aren't reads")
        XCTAssertEqual(Set(tables.keys), Set(probes.map(\.function) + ["databaseTableName"]))
    }

    /// Every `SQLiteMailStore(` outside PlainpostDB (r1 review's M6: 46 at P5-r0b's start, 47 after P5-h2), with the reader its core
    /// reads go to. A new site needs a reader before its first core read: add it here with one.
    static let constructionSites: [(file: String, count: Int, reader: String)] = [
        // The iPhone app: its writer core, installed when it opens (`MobileLocalMailLaunchModel.startWriterCore`,
        // at launch, before routing's first read) and by its engine.
        ("Apps/PlainpostiOS/Plainpost/MobileLocalMailLaunchModel.swift", 9,
         "the iPhone's writer core (one opens for writing to keep a Gmail app password the Sync Node took)"),
        ("Apps/PlainpostiOS/Plainpost/PlainpostApp.swift", 1, "the iPhone's writer core (the badge's read-only store)"),
        ("Apps/PlainpostiOS/Plainpost/DebugTwoAccountNodeSender.swift", 4,
         "the iPhone's writer core: each UI fixture opens it first (DebugFixtureCore)"),
        // The iPhone's app-hosted tests: test stores (`<database>.core/`), read through a reader core per
        // directory that the host app installs under XCTest (`IOSCoreMailEngine.installTestReaders`).
        ("Apps/PlainpostiOS/PlainpostTests/MobileNodeMirrorThreadingTests.swift", 2, "the host app's test reader cores"),
        ("Apps/PlainpostiOS/PlainpostTests/MobileNotificationPolicyTests.swift", 1, "the host app's test reader cores"),
        ("Apps/PlainpostiOS/PlainpostTests/MobileSelectionTests.swift", 1, "the host app's test reader cores"),
        ("Apps/PlainpostiOS/PlainpostTests/PlainpostTests.swift", 8, "the host app's test reader cores"),
        // The Mac.
        ("Sources/PlainpostUI/PlainpostAppRuntime.swift", 1,
         "the Mac app's reader core (PlainpostAppCore.start and startSeeded, before any runtime)"),
        ("Sources/PlainpostService/PlainpostServiceComposition.swift", 2,
         "the service's writer core once its mail runs on it (installCoreReader); Reset Mail Storage's store only migrates"),
        ("Sources/PlainpostApp/DebugSeededStore.swift", 5,
         "the seeded app's cores: the seeding writer core, the mail fixture's writer core, then the app's own; "
             + "the hand-check corpus's seed over a kept store, inside the seeding writer core"),
        // Tools.
        ("Sources/PlainpostCLI/PlainpostCLI.swift", 1,
         "the CLI's own reader core, installed by plainpost's hook before an installed store opens (`openStore`, its one site); "
             + "without a core file the reads refuse (P5-cli)"),
        ("Sources/PlainpostSmartInboxBenchmark/main.swift", 1, "none: it writes only the app DB"),
        ("Tools/PlainpostReleaseGate/main.swift", 3,
         "P6-f's Release gate: only the migrations (no reads), then a reader it installs for the core file"),
    ]

    func testEveryStoreConstructionSiteHasAReader() throws {
        let root = CoreWriteBoundarySourceTests.repositoryRoot
        var found: [String: Int] = [:]
        for directory in ["Sources", "Apps/PlainpostiOS", "Tools"] {
            guard let files = FileManager.default.enumerator(at: root.appendingPathComponent(directory), includingPropertiesForKeys: nil)
            else { continue }
            for case let url as URL in files where url.pathExtension == "swift" {
                let relative = CoreWriteBoundarySourceTests.relativePath(of: url, in: root)
                if relative.hasPrefix("Sources/PlainpostDB/") { continue }
                let count = try String(contentsOf: url, encoding: .utf8).split(separator: "\n")
                    .filter { !$0.trimmingCharacters(in: .whitespaces).hasPrefix("//") }
                    .reduce(0) { $0 + $1.components(separatedBy: "SQLiteMailStore(").count - 1 }
                if count > 0 { found[relative] = count }
            }
        }
        let listed = Dictionary(uniqueKeysWithValues: Self.constructionSites.map { ($0.file, $0.count) })
        XCTAssertEqual(found, listed, "a store construction site without a listed reader")
    }

    // MARK: Scan

    struct Read: Hashable, Comparable, CustomStringConvertible {
        var file: String
        var function: String
        var description: String { "\(file)\t\(function)" }
        static func < (lhs: Read, rhs: Read) -> Bool { (lhs.file, lhs.function) < (rhs.file, rhs.function) }
    }

    struct Found {
        var debugOnly: Bool
        var tables: Set<String>
    }

    /// Today's reads of core tables in production Swift, by file and function. A function counts as DEBUG-only
    /// only when every read in it is.
    static func currentReads() throws -> [Read: Found] {
        let root = CoreWriteBoundarySourceTests.repositoryRoot
        let sources = try CoreWriteBoundarySourceTests.productionSources(root: root).map {
            (url: $0, text: try String(contentsOf: $0, encoding: .utf8))
        }
        // Constants resolve across files (`FROM \(Names.table)` with `Names` declared elsewhere).
        let constants = sources.reduce(into: [String: Set<String>]()) {
            $0.merge(CoreTableReadScanner.constants(in: $1.text)) { $0.union($1) }
        }
        let scanner = CoreTableReadScanner(coreTables: try coreTables(root: root), constants: constants)
        var found: [Read: Found] = [:]
        for (file, text) in sources {
            let relative = CoreWriteBoundarySourceTests.relativePath(of: file, in: root)
            for hit in scanner.reads(in: text) {
                let read = Read(file: relative, function: hit.function)
                var entry = found[read] ?? Found(debugOnly: true, tables: [])
                entry.debugOnly = entry.debugOnly && hit.debugOnly
                entry.tables.insert(hit.table)
                found[read] = entry
            }
        }
        return found
    }

    /// Every table of the core's schema (`CoreStoreSchema.sql`, the Go schema's copy): the 39 moved ones and the
    /// core's own (`core_changes`, `core_store_meta`, …).
    static func coreTables(root: URL) throws -> [String] {
        let pattern = try NSRegularExpression(pattern: #"CREATE (?:VIRTUAL )?TABLE (?:IF NOT EXISTS )?["`]?([a-z0-9_]+)"#)
        let sql = CoreStoreSchema.sql
        let names = pattern.matches(in: sql, range: NSRange(sql.startIndex..., in: sql)).compactMap {
            Range($0.range(at: 1), in: sql).map { String(sql[$0]) }
        }
        let moved = try CoreWriteBoundarySourceTests.goMovedTables(root: root)
        XCTAssertEqual(Set(moved).subtracting(names), [], "every moved table is in the core's schema")
        return Array(Set(names)).sorted()
    }
}

/// Finds SQL reads of core tables in Swift source: string literals only (`SwiftLiteralLexer`), each with the
/// function it is in and whether it is in DEBUG-only code.
///
/// A literal is read as the SQL it builds: an interpolation or a `+ name` that names a string constant (declared
/// anywhere: in the function, at type or file level, in another file; `Names.table`, `Table.messages.rawValue`) is
/// replaced by its value, and a literal joined to the next with `+` is read with it. Keywords and table names match
/// in any case; a keyword not in upper case counts only in a literal that reads like SQL (`select`, `pragma`), so
/// prose ("removed from Drafts") isn't SQL. A `FROM` names every table of its list (`FROM accounts a, messages m`).
/// Besides `FROM`/`JOIN`: `PRAGMA table_info(messages)` and `pragma_table_info('messages')`, GRDB's query interface
/// (`Table("messages")`, a record's `databaseTableName`), and the schema helpers (`columns(in:)`, `indexes(on:)`,
/// `tableExists(_:)`). A table the scanner can't resolve (`FROM \(t)`, `FROM %@`, `FROM " + t`) is read when the
/// function names a core table anywhere.
struct CoreTableReadScanner {
    struct Hit: Equatable {
        var function: String
        var table: String
        var line: Int
        var debugOnly: Bool
    }

    let coreTables: Set<String>
    /// String constants of every scanned file, by name (`constants(in:)`).
    let constants: [String: Set<String>]
    private let joinTable: NSRegularExpression
    private let fromKeyword: NSRegularExpression
    private let pragma: NSRegularExpression
    private let dynamicTable: NSRegularExpression
    private let tableAt: NSRegularExpression

    /// Labels a core table's name is passed to a read helper under (`ownership(in: "drafts")`, `columns(in:)`).
    static let readHelperLabels = ["in:", "table:", "from:"]
    /// Code a core table's name follows when GRDB reads it: `Table("messages")`, `indexes(on:`, `tableExists(`,
    /// a record's `databaseTableName`.
    private static let readHelperCode = try! NSRegularExpression(pattern:
        #"(?:(?:^|[^A-Za-z0-9_])(?:try|await|return)?Table(?:<[^<>()]*>)?\(|indexes\(on:|foreignKeys\(on:|primaryKey\(|tableExists\(|databaseTableName(?::String)?(?:=|\{(?:return)?))$"#)
    /// Helpers that take a table's name and write it (`CoreWriteBoundarySourceTests` owns them).
    static let writeHelpers = ["deleteRows(from:"]
    /// Words that end a `FROM` list.
    private static let clauseEnd: Set<String> = [
        "WHERE", "JOIN", "ON", "USING", "GROUP", "ORDER", "LIMIT", "UNION", "EXCEPT", "INTERSECT", "HAVING", "WINDOW",
        "INNER", "LEFT", "RIGHT", "CROSS", "NATURAL", "FULL", "OUTER", "SET", "RETURNING", "VALUES", "INDEXED", "NOT",
    ]

    init(coreTables: [String], constants: [String: Set<String>] = [:]) {
        self.coreTables = Set(coreTables)
        self.constants = constants
        let names = coreTables.map(NSRegularExpression.escapedPattern(for:)).joined(separator: "|")
        // A schema prefix may be interpolated (`\(Self.coreSchemaName).core_mutations`, blanked to `?.`).
        let table = #"(?:(?:core|main|temp|\?)\.)?["`\['\]]?("# + names + #")["`\]']?(?![A-Za-z0-9_])"#
        let options: NSRegularExpression.Options = [.caseInsensitive]
        joinTable = try! NSRegularExpression(pattern: #"\b(JOIN)\s+"# + table, options: options)
        fromKeyword = try! NSRegularExpression(pattern: #"\b(FROM)\b"#, options: options)
        pragma = try! NSRegularExpression(
            pattern: #"\b(PRAGMA)\s+(?:[A-Za-z_?]+\.)?[A-Za-z_]+\s*\(\s*"# + table + #"|\b(pragma)_[A-Za-z_]+\s*\(\s*"# + table,
            options: options
        )
        dynamicTable = try! NSRegularExpression(
            pattern: #"(?:\b(FROM|JOIN)\s+|\b(PRAGMA)\s+(?:[A-Za-z_?]+\.)?[A-Za-z_]+\s*\(\s*|\b(pragma)_[A-Za-z_]+\s*\(\s*)(?:(?:core|main|temp|\?)\.)?["`\['\]]?(?:\?|%@|%s|%\d\$@)"#,
            options: options
        )
        tableAt = try! NSRegularExpression(
            pattern: #"\G\s*(?:(?:core|main|temp|\?)\.)?["`\['\]]?([A-Za-z0-9_]+)["`\]']?"#, options: options
        )
    }

    /// The string constants a source declares (`let name = "messages"`, `static let table = "core.drafts"`,
    /// `case messages = "messages"`): only values that could name a table.
    static func constants(in source: String) -> [String: Set<String>] {
        var lexer = SwiftLiteralLexer(source)
        lexer.run()
        var found: [String: Set<String>] = [:]
        for literal in lexer.literals where literal.interpolations.isEmpty {
            guard literal.text.range(of: #"^[A-Za-z_][A-Za-z0-9_.]*$"#, options: .regularExpression) != nil,
                  !literal.codeAfter.hasPrefix("+"), !literal.codeAfter.hasPrefix(".") else { continue }
            let code = literal.codeBefore
            guard let match = constantName.firstMatch(in: code, range: NSRange(code.startIndex..., in: code)),
                  let name = Range(match.range(at: 1), in: code) ?? Range(match.range(at: 2), in: code) else { continue }
            found[String(code[name]), default: []].insert(literal.text)
        }
        return found
    }

    private static let constantName = try! NSRegularExpression(
        pattern: #"(?:(?:let|var)([A-Za-z_][A-Za-z0-9_]*)(?::String)?|case([A-Za-z_][A-Za-z0-9_]*))=$"#
    )

    func reads(in source: String) -> [Hit] {
        var lexer = SwiftLiteralLexer(source)
        lexer.run()
        let literals = lexer.literals
        let local = Self.constants(in: source)
        let declarations = Self.declarations(in: source)
        func function(of literal: SwiftLiteralLexer.Literal) -> String {
            let name = Self.function(of: literal)
            guard name == "(top level)" else { return name }
            // Outside a named scope the lexer tracks (a computed property, a closure default argument), the
            // declaration the literal follows.
            return declarations.last { $0.line <= literal.line }?.name ?? name
        }
        /// A constant's value, this file's first; a core table when any of its values is one.
        func resolve(_ expression: String) -> String? {
            var parts = expression.split(separator: ".").map(String.init)
            if parts.last == "rawValue" { parts.removeLast() }
            guard let name = parts.last, name.range(of: #"^[A-Za-z_][A-Za-z0-9_]*$"#, options: .regularExpression) != nil,
                  let values = local[name] ?? constants[name] else { return nil }
            return values.first { isCore(Self.bareName($0)) } ?? values.sorted().first
        }
        /// The literal's text with resolvable interpolations replaced.
        func text(of literal: SwiftLiteralLexer.Literal) -> String {
            guard !literal.interpolations.isEmpty else { return literal.text }
            var characters = Array(literal.text)
            for interpolation in literal.interpolations.reversed() {
                guard let value = resolve(interpolation.expression), interpolation.offset < characters.count else { continue }
                characters.replaceSubrange(interpolation.offset...interpolation.offset, with: Array(value))
            }
            return String(characters)
        }
        /// The SQL a literal builds: its text, then what `+` joins to it (the next literal, or a constant).
        func sql(at index: Int) -> String {
            var result = text(of: literals[index])
            var current = index
            while literals[current].codeAfter.hasPrefix("+") {
                let rest = literals[current].codeAfter.dropFirst()
                if rest.isEmpty, current + 1 < literals.count, literals[current + 1].codeBefore == "+" {
                    current += 1
                    result += text(of: literals[current])
                    continue
                }
                if let name = rest.range(of: #"^[A-Za-z_][A-Za-z0-9_.]*"#, options: .regularExpression) {
                    result += resolve(String(rest[name])) ?? "?"
                }
                break
            }
            return result
        }
        var hits: [Hit] = []
        let built = literals.indices.map(sql(at:))
        // Functions that build a table they don't name (`FROM \(table)`, `FROM %@`, `FROM " + t`): a core table
        // named anywhere in them is what they read.
        var dynamic = Set<String>()
        for (index, literal) in literals.enumerated() {
            let text = built[index]
            let isSQL = Self.readsLikeSQL(text)
            if dynamicTable.matches(in: text, range: NSRange(text.startIndex..., in: text)).contains(where: {
                Self.counts(keyword: Self.keyword(of: $0, in: text), isSQL: isSQL)
            }) {
                dynamic.insert(function(of: literal))
            }
        }
        for (index, literal) in literals.enumerated() {
            let function = function(of: literal)
            func hit(_ table: String, line: Int) {
                hits.append(Hit(function: function, table: table.lowercased(), line: line, debugOnly: literal.debugOnly))
            }
            if isCoreLiteral(literal.text) {
                if Self.writeHelpers.contains(where: { literal.codeBefore.hasSuffix($0) }) { continue }
                let code = literal.codeBefore
                if Self.readHelperLabels.contains(where: { code.hasSuffix($0) })
                    || Self.readHelperCode.firstMatch(in: code, range: NSRange(code.startIndex..., in: code)) != nil
                    || dynamic.contains(function) {
                    hit(literal.text, line: literal.line)
                }
                continue
            }
            let text = built[index]
            let isSQL = Self.readsLikeSQL(text)
            func line(at offset: String.Index) -> Int {
                literal.line + text[text.startIndex..<offset].filter { $0 == "\n" }.count
            }
            let whole = NSRange(text.startIndex..., in: text)
            for match in joinTable.matches(in: text, range: whole) + pragma.matches(in: text, range: whole) {
                guard Self.counts(keyword: Self.keyword(of: match, in: text), isSQL: isSQL),
                      let name = (1..<match.numberOfRanges).lazy.compactMap({ i -> Range<String.Index>? in
                          guard let range = Range(match.range(at: i), in: text), self.isCore(String(text[range])) else { return nil }
                          return range
                      }).first
                else { continue }
                hit(String(text[name]), line: line(at: name.lowerBound))
            }
            for match in fromKeyword.matches(in: text, range: whole) {
                guard let keyword = Range(match.range(at: 1), in: text),
                      Self.counts(keyword: String(text[keyword]), isSQL: isSQL),
                      !Self.isDelete(before: keyword.lowerBound, in: text) else { continue }
                for table in fromList(in: text, after: keyword.upperBound) where isCore(String(text[table])) {
                    hit(String(text[table]), line: line(at: keyword.lowerBound))
                }
            }
        }
        return hits.sorted { $0.line < $1.line }
    }

    private func isCore(_ name: String) -> Bool { coreTables.contains(name.lowercased()) }

    /// A literal that is a core table's name: as written, or in upper case.
    private func isCoreLiteral(_ text: String) -> Bool {
        coreTables.contains(text) || (text == text.uppercased() && coreTables.contains(text.lowercased()))
    }

    /// `core.messages` → `messages`.
    private static func bareName(_ value: String) -> String { String(value.split(separator: ".").last ?? "") }

    /// Each table a `FROM` list names (`accounts a, messages AS m`): the first word of each item at depth 0,
    /// until a word that ends the list, a `)` closing its scope or a `;`. A subquery item is skipped (its own
    /// `FROM` is read where it is).
    private func fromList(in text: String, after start: String.Index) -> [Range<String.Index>] {
        var tables: [Range<String.Index>] = []
        var index = start
        item: while index < text.endIndex {
            while index < text.endIndex, text[index].isWhitespace { index = text.index(after: index) }
            guard index < text.endIndex else { break }
            if text[index] != "(" {
                let range = NSRange(index..., in: text)
                if let match = tableAt.firstMatch(in: text, options: .anchored, range: range),
                   let name = Range(match.range(at: 1), in: text) {
                    tables.append(name)
                    index = Range(match.range, in: text)!.upperBound
                }
            }
            var depth = 0
            while index < text.endIndex {
                let c = text[index]
                if c == "(" { depth += 1 } else if c == ")" {
                    if depth == 0 { break item }
                    depth -= 1
                } else if c == ";" { break item } else if c == ",", depth == 0 {
                    index = text.index(after: index)
                    continue item
                } else if depth == 0, c.isLetter, index == text.startIndex || !Self.isWordCharacter(text[text.index(before: index)]) {
                    var end = index
                    while end < text.endIndex, Self.isWordCharacter(text[end]) { end = text.index(after: end) }
                    if Self.clauseEnd.contains(text[index..<end].uppercased()) { break item }
                    index = end
                    continue
                }
                index = text.index(after: index)
            }
            break
        }
        return tables
    }

    private static func isWordCharacter(_ c: Character) -> Bool { c.isLetter || c.isNumber || c == "_" }

    private static func keyword(of match: NSTextCheckingResult, in text: String) -> String {
        for i in 1..<match.numberOfRanges {
            if let range = Range(match.range(at: i), in: text), ["FROM", "JOIN", "PRAGMA"].contains(text[range].uppercased()) {
                return String(text[range])
            }
        }
        return ""
    }

    /// An upper-case keyword is SQL; another only in a literal that reads like SQL: `select` or `pragma` in lower or
    /// upper case (not "Select a message", prose).
    private static func counts(keyword: String, isSQL: Bool) -> Bool {
        keyword.uppercased() == keyword || isSQL
    }

    private static func readsLikeSQL(_ text: String) -> Bool {
        text.range(of: #"\b(select|pragma|SELECT|PRAGMA)\b|\bpragma_"#, options: .regularExpression) != nil
    }

    /// The innermost named scope (a function, `init`, `registerMigration`); outside one, the property the
    /// literal is assigned to (`static let selectSQL = """…`), else `(top level)`.
    static func function(of literal: SwiftLiteralLexer.Literal) -> String {
        if let scope = literal.scopes.last { return scope }
        let code = literal.codeBefore
        guard let match = propertyName.firstMatch(in: code, range: NSRange(code.startIndex..., in: code)),
              let name = Range(match.range(at: 1), in: code) else { return "(top level)" }
        return String(code[name])
    }

    /// Each `func`, `init` and `var` declaration's line and name, in order.
    static func declarations(in source: String) -> [(line: Int, name: String)] {
        var found: [(line: Int, name: String)] = []
        for (index, line) in source.split(separator: "\n", omittingEmptySubsequences: false).enumerated() {
            let text = String(line)
            guard let match = declaration.firstMatch(in: text, range: NSRange(text.startIndex..., in: text)) else { continue }
            let name = Range(match.range(at: 2), in: text).map { String(text[$0]) } ?? "init"
            found.append((index + 1, name))
        }
        return found
    }

    private static let declaration = try! NSRegularExpression(
        pattern: #"^\s*(?:@[A-Za-z]+\s+)*(?:(?:public|private|fileprivate|internal|package|static|class|override|final|nonisolated|mutating|lazy)\s+)*(func|var|init)\b\s*([A-Za-z_][A-Za-z0-9_]*)?"#
    )

    /// `let name =` / `var name: Type =` at the end of the code before a literal (whitespace removed).
    private static let propertyName = try! NSRegularExpression(pattern: #"(?:let|var)([A-Za-z_][A-Za-z0-9_]*)(?::[^=]*)?=$"#)

    /// `DELETE FROM`: the word before `FROM` is DELETE.
    private static func isDelete(before index: String.Index, in text: String) -> Bool {
        let before = text[text.startIndex..<index].split(whereSeparator: \.isWhitespace).last
        return before.map { $0.uppercased() == "DELETE" } ?? false
    }
}
