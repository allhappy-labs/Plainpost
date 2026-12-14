import Foundation
import XCTest
@testable import PlainpostDB

/// Decision 6 of the phase 4 plan (P4-f3): only the core writes the moved tables. This scans the
/// production Swift sources (`Sources/`, the iPhone app's targets; not the tests nor
/// `PlainpostTestSupport`) for SQL that writes a moved table (`INSERT`, `UPDATE`, `DELETE`,
/// `REPLACE`, `CREATE TRIGGER … ON`) and fails on any outside the allow-list below and outside
/// DEBUG-only code (`#if DEBUG`, its `#else` excluded): the seeding helpers' SQL, which runs only on
/// a DEBUG test seeding store (`CoreStoreSeeding`) and is compiled out of every release build.
final class CoreWriteBoundarySourceTests: XCTestCase {
    /// Every allowed write outside DEBUG-only code: a file and the function (or migration) it is
    /// in. Each is justified; nothing else may write a moved table.
    static let allowList: [AllowedWrite] = [
        // (a) ImportPending (decision 7): the one Swift write into the core's file, once, at the
        // switch, through a read-write attach only the copy uses (`withImportAttach`); it rebuilds
        // the FTS index from the rows it copied.
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift", scope: "importPending",
                     why: "ImportPending's copy into the core's file (decision 7)"),
        // (c) The app DB's own migrations, v1–v108 and the guarded steps beside them: `migrate()`
        // runs them with the core's file detached (`detachCoreStoreForMigration`), so they create
        // and fill the moved tables of the app DB itself (a fresh install, or one not split yet),
        // never the core's; v109 then drops them from the app DB.
        AllowedWrite(file: "Sources/PlainpostDB/", scope: "registerMigration",
                     why: "an app-DB migration step; the core's file is detached while migrate() runs"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailStore.swift", scope: "reconcileOwnershipV46",
                     why: "called only by the v46 migration, with the core's file detached"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailStore.swift", scope: "backfillLegacyMailLabels",
                     why: "called only by a label migration, with the core's file detached"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailSearchSchema.swift", scope: "migrateV22",
                     why: "the search schema's v22 migration, with the core's file detached"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailSearchSchema.swift", scope: "migrateV23",
                     why: "the search schema's v23 migration, with the core's file detached"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailSearchSchema.swift", scope: "createTablesAndIndexes",
                     why: "the search schema's migration DDL, with the core's file detached"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailSearchSchema.swift", scope: "createSynchronizationTriggers",
                     why: "the search schema's migration triggers (app DB); its runtime caller (rebuildMarked) is DEBUG-only"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailSearchSchema.swift", scope: "scheduleHTMLOnlyBodiesBackfill",
                     why: "called only by the v72 migration, with the core's file detached"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailSearchSchema.swift", scope: "runFTSIntegrityCheck",
                     why: "FTS5 'integrity-check' (changes no row); release callers: migrateV22 and the benchmark's own DB"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailSearchProjectionWriter.swift", scope: "upsert",
                     why: "the private row writer; in release only migrateV22's backfill reaches it (the public entry points are DEBUG-only)"),
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailStore+UserRecordSync.swift", scope: "upsertMailLabel",
                     why: "the v102 built-in labels migration; its runtime caller (writeMailLabelRow) is DEBUG-only"),
        // (d) The search benchmark's synthetic dataset is SQL in PlainpostTestSupport (P5-S2b), which this scan
        // leaves out: the benchmark loads it into a core file of its own, outside any app's store.
    ]

    func testNoProductionSwiftWritesAMovedTable() throws {
        let root = Self.repositoryRoot
        let moved = try Self.goMovedTables(root: root)
        let scanner = MovedTableWriteScanner(movedTables: moved)
        var violations: [String] = []
        var allowedSeen = Set<Int>()
        for file in try Self.productionSources(root: root) {
            let relative = Self.relativePath(of: file, in: root)
            let source = try String(contentsOf: file, encoding: .utf8)
            for hit in scanner.writes(in: source) where !hit.debugOnly {
                if let index = Self.allowList.firstIndex(where: { $0.allows(file: relative, scopes: hit.scopes) }) {
                    allowedSeen.insert(index)
                    continue
                }
                violations.append("\(relative):\(hit.line): \(hit.statement) (in \(hit.scopes.last ?? "top level"))")
            }
        }
        XCTAssertEqual(violations, [], """
            Production Swift writes a table the core owns (phase 4 plan, decision 6): route the write \
            through a core command (`CoreMailStoreWriting`, `NodeHostMailWriting`), or, for a test-only \
            seeding helper, put its SQL in `#if DEBUG` behind `requireSwiftCoreTableWrites()`.
            """)
        let stale = Self.allowList.indices.filter { !allowedSeen.contains($0) }.map { Self.allowList[$0] }
        XCTAssertEqual(stale.map { "\($0.file) \($0.scope)" }, [], "an allow-list entry no write needs any more")
    }

    /// The Swift copy of the moved tables is the core's list.
    func testTheSwiftMovedTableListIsTheCores() throws {
        XCTAssertEqual(SQLiteMailStore.movedToCore, try Self.goMovedTables(root: Self.repositoryRoot))
    }

    /// The scanner finds what it must: a write outside DEBUG code, in a `#else` of DEBUG, in a
    /// trigger, behind a schema name or an interpolation; and lets DEBUG-only code and reads by.
    func testTheScannerFlagsAWriteAndLetsDebugSeedingBy() {
        let scanner = MovedTableWriteScanner(movedTables: ["messages", "drafts", "mail_search_fts"])
        let source = ##"""
            import GRDB
            extension Store {
                func production(_ db: Database) throws {
                    try db.execute(sql: "UPDATE messages SET is_read = 1 WHERE id = ?")
                    let label = "\(flag ? "a" : "b")"
                    try db.execute(sql: """
                        INSERT OR REPLACE INTO core.drafts (id) VALUES (?)
                        """)
                    try db.execute(sql: "SELECT * FROM messages") // a read
                    // UPDATE messages SET x = 1 (a comment)
                    try db.execute(sql: #"DELETE FROM "messages" WHERE id = \#(id)"#)
                }
                #if DEBUG
                func seed(_ db: Database) throws {
                    try db.execute(sql: "DELETE FROM drafts")
                    #if os(iOS)
                    try db.execute(sql: "UPDATE drafts SET x = 1")
                    #endif
                }
                #else
                func seed(_ db: Database) throws {
                    try db.execute(sql: "REPLACE INTO drafts (id) VALUES (1)")
                }
                #endif
                func trigger(_ db: Database) throws {
                    try db.execute(sql: "CREATE TEMP TRIGGER t AFTER DELETE ON core.messages BEGIN SELECT 1; END")
                    try db.execute(sql: "INSERT INTO mail_search_fts(mail_search_fts) VALUES('rebuild')")
                    try db.execute(sql: "INSERT INTO messages_archive (id) VALUES (1)")
                    try deleteRows(from: "drafts", where: "id", matching: ids, database: db)
                    try deleteRows(from: "mail_rules", where: "id", matching: ids, database: db)
                }
            }
            """##
        let hits = scanner.writes(in: source)
        XCTAssertEqual(hits.filter { !$0.debugOnly }.map(\.line), [4, 7, 11, 22, 26, 27, 29])
        XCTAssertEqual(hits.filter(\.debugOnly).map(\.line), [15, 17])
        XCTAssertEqual(hits.first { $0.line == 22 }?.scopes, ["seed"])
        XCTAssertEqual(hits.first { $0.line == 4 }?.scopes, ["production"])
    }

    // MARK: Sources

    static var repositoryRoot: URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
    }

    /// `file`'s path from `root`, as the allow-lists name it ("Sources/…"). Both sides resolve symlinks first: on the
    /// iOS simulator the enumerator answers under `/private/var/…` while `#filePath` names `/var/…` (the staged copy
    /// of `Scripts/test-shared-ios.sh`), so counting characters off the unresolved root read "ios/src/Sources/…".
    static func relativePath(of file: URL, in root: URL) -> String {
        let base = root.resolvingSymlinksInPath().path
        let path = file.resolvingSymlinksInPath().path
        guard path.hasPrefix(base + "/") else { return path }
        return String(path.dropFirst(base.count + 1))
    }

    /// `Sources/` without `PlainpostTestSupport`, and the iPhone app's targets without its tests.
    static func productionSources(root: URL) throws -> [URL] {
        let roots = ["Sources", "Apps/PlainpostiOS"]
        let excluded = ["Sources/PlainpostTestSupport/", "Apps/PlainpostiOS/PlainpostTests/", "Apps/PlainpostiOS/PlainpostUITests/"]
        var files: [URL] = []
        for directory in roots {
            let base = root.appendingPathComponent(directory)
            guard let enumerator = FileManager.default.enumerator(at: base, includingPropertiesForKeys: nil) else {
                XCTFail("missing \(directory)")
                continue
            }
            for case let url as URL in enumerator where url.pathExtension == "swift" {
                let relative = Self.relativePath(of: url, in: root)
                if excluded.contains(where: relative.hasPrefix) { continue }
                files.append(url)
            }
        }
        XCTAssertGreaterThan(files.count, 500, "the scan found the sources")
        return files.sorted { $0.path < $1.path }
    }

    /// `movedTables()` in core/store/sqlite/schema.go.
    static func goMovedTables(root: URL) throws -> [String] {
        let go = try String(
            contentsOf: root.appendingPathComponent("Services/PlainpostGo/core/store/sqlite/schema.go"), encoding: .utf8
        )
        guard let start = go.range(of: "func movedTables() []string {"),
              let end = go.range(of: "\n}", range: start.upperBound..<go.endIndex) else {
            XCTFail("movedTables() not found in schema.go")
            return []
        }
        let body = go[start.upperBound..<end.lowerBound]
        let quoted = try NSRegularExpression(pattern: #""([a-z0-9_]+)""#)
        let text = String(body)
        return quoted.matches(in: text, range: NSRange(text.startIndex..., in: text)).compactMap {
            Range($0.range(at: 1), in: text).map { String(text[$0]) }
        }
    }
}

struct AllowedWrite {
    /// A file, or a directory prefix ending in `/`.
    let file: String
    /// The enclosing function's name, or `registerMigration` for any migration closure.
    let scope: String
    let why: String

    func allows(file relative: String, scopes: [String]) -> Bool {
        let fileMatches = file.hasSuffix("/") ? relative.hasPrefix(file) : relative == file
        return fileMatches && scopes.contains(scope)
    }
}

/// Finds SQL writes to moved tables in Swift source: string literals only (comments and code are
/// skipped), with whether each is in DEBUG-only code and the named scopes it is in.
struct MovedTableWriteScanner {
    struct Hit: Equatable {
        var line: Int
        var statement: String
        var debugOnly: Bool
        /// Enclosing named scopes, outermost first: function names, `registerMigration`.
        var scopes: [String]
    }

    let pattern: NSRegularExpression
    let movedTables: Set<String>
    /// Write helpers that take a table's name as a string (`deleteRows(from: "drafts", …)`).
    static let tableNameWriteHelpers = ["deleteRows(from:"]

    init(movedTables: [String]) {
        self.movedTables = Set(movedTables)
        let names = movedTables.map(NSRegularExpression.escapedPattern(for:)).joined(separator: "|")
        let table = #"(?:(?:core|main|temp)\.)?["`\[]?(?:"# + names + #")["`\]]?(?![A-Za-z0-9_])"#
        let write = #"\b(?:INSERT(?:\s+OR\s+[A-Z]+)?\s+INTO|REPLACE\s+INTO|UPDATE(?:\s+OR\s+[A-Z]+)?|DELETE\s+FROM)\s+"# + table
        let trigger = #"\bCREATE\s+(?:TEMP\s+|TEMPORARY\s+)?TRIGGER\b[^;]*?\bON\s+"# + table
        pattern = try! NSRegularExpression(pattern: "(?:\(write))|(?:\(trigger))")
    }

    func writes(in source: String) -> [Hit] {
        var lexer = SwiftLiteralLexer(source)
        lexer.run()
        var hits: [Hit] = []
        for literal in lexer.literals {
            let text = literal.text
            if movedTables.contains(text),
               let helper = Self.tableNameWriteHelpers.first(where: { literal.codeBefore.hasSuffix($0) }) {
                hits.append(Hit(
                    line: literal.line, statement: "\(helper) \(text)", debugOnly: literal.debugOnly, scopes: literal.scopes
                ))
                continue
            }
            for match in pattern.matches(in: text, range: NSRange(text.startIndex..., in: text)) {
                guard let range = Range(match.range, in: text) else { continue }
                let line = literal.line + text[text.startIndex..<range.lowerBound].filter { $0 == "\n" }.count
                let statement = text[range].split(whereSeparator: \.isWhitespace).joined(separator: " ")
                hits.append(Hit(line: line, statement: statement, debugOnly: literal.debugOnly, scopes: literal.scopes))
            }
        }
        return hits
    }
}

/// A small Swift lexer: string literal contents (interpolations blanked) with their line, whether
/// they are in DEBUG-only code, and the named scopes around them.
struct SwiftLiteralLexer {
    struct Literal {
        var text: String
        var line: Int
        var debugOnly: Bool
        var scopes: [String]
        /// The code just before the literal, whitespace removed (`deleteRows(from:`).
        var codeBefore: String
        /// Each interpolation's expression (`Names.table`), at the offset of the `?` it is blanked to in `text`.
        var interpolations: [(offset: Int, expression: String)] = []
        /// The code just after the literal, whitespace removed, up to the next literal (`+t)`; at most 64 characters).
        var codeAfter = ""
    }

    private struct Condition { var isDebug: Bool; var inElse: Bool }
    private struct Scope { var name: String?; var depth: Int }

    private let chars: [Character]
    private var index = 0
    private var line = 1
    private var atLineStart = true
    private var conditions: [Condition] = []
    private var depth = 0
    private var scopes: [Scope] = []
    private var pendingName: String?
    private var lastIdentifier = ""
    private var expectsFunctionName = false
    private var recentCode = ""
    /// The literal whose `codeAfter` the code being read extends.
    private var afterLiteral: Int?
    private(set) var literals: [Literal] = []

    init(_ source: String) { chars = Array(source) }

    private var debugOnly: Bool { conditions.contains { $0.isDebug && !$0.inElse } }
    private var scopeNames: [String] { scopes.compactMap(\.name) }

    private func peek(_ offset: Int = 0) -> Character? {
        index + offset < chars.count ? chars[index + offset] : nil
    }

    private mutating func advance() {
        if chars[index] == "\n" {
            line += 1
            atLineStart = true
        }
        index += 1
    }

    mutating func run() {
        code(untilParen: false)
    }

    /// Code until the end, or until the `)` closing an interpolation when `untilParen`.
    private mutating func code(untilParen: Bool) {
        var parens = 0
        while let c = peek() {
            if c == "\n" { advance(); continue }
            if c == " " || c == "\t" { advance(); continue }
            if atLineStart, c == "#", !untilParen, startsDirective() {
                atLineStart = false
                directive()
                continue
            }
            atLineStart = false
            if c == "/", peek(1) == "/" { skipLineComment(); continue }
            if c == "/", peek(1) == "*" { skipBlockComment(); continue }
            if c == "\"" || (c == "#" && rawStringStarts()) { stringLiteral(); continue }
            if c == "(" { parens += 1 }
            if c == ")" {
                if untilParen && parens == 0 { advance(); return }
                parens -= 1
            }
            if c == "{" {
                depth += 1
                scopes.append(Scope(name: pendingName, depth: depth))
                pendingName = nil
            }
            if c == "}" {
                if let last = scopes.last, last.depth == depth { scopes.removeLast() }
                depth -= 1
            }
            if c.isLetter || c == "_" {
                let word = identifier()
                remember(word)
                if expectsFunctionName {
                    pendingName = word
                    expectsFunctionName = false
                } else if word == "func" {
                    expectsFunctionName = true
                } else if word == "init" || word == "deinit" {
                    pendingName = word
                } else if word == "registerMigration" {
                    pendingName = "registerMigration"
                }
                lastIdentifier = word
                continue
            }
            remember(String(c))
            advance()
        }
    }

    private mutating func remember(_ code: String) {
        if let literal = afterLiteral, literals[literal].codeAfter.count < 64 { literals[literal].codeAfter.append(code) }
        recentCode.append(code)
        if recentCode.count > 64 { recentCode.removeFirst(recentCode.count - 64) }
    }

    private mutating func identifier() -> String {
        var word = ""
        while let c = peek(), c.isLetter || c.isNumber || c == "_" {
            word.append(c)
            advance()
        }
        return word
    }

    /// `#if`, `#elseif`, `#else`, `#endif` (others, like `#warning`, are skipped as code).
    private mutating func directive() {
        var text = ""
        while let c = peek(), c != "\n" {
            text.append(c)
            advance()
        }
        let trimmed = text.trimmingCharacters(in: .whitespaces)
        let words = trimmed.split(separator: " ", maxSplits: 1).map(String.init)
        let condition = words.count > 1 ? words[1].components(separatedBy: "//")[0].trimmingCharacters(in: .whitespaces) : ""
        switch words.first {
        case "#if":
            conditions.append(Condition(isDebug: condition == "DEBUG", inElse: false))
        case "#elseif":
            if !conditions.isEmpty {
                let wasDebug = conditions[conditions.count - 1].isDebug
                // Code after `#if DEBUG … #elseif X` is not DEBUG-only.
                conditions[conditions.count - 1] = Condition(isDebug: !wasDebug && condition == "DEBUG", inElse: wasDebug)
            }
        case "#else":
            if !conditions.isEmpty { conditions[conditions.count - 1].inElse = true }
        case "#endif":
            if !conditions.isEmpty { conditions.removeLast() }
        default:
            break
        }
    }

    /// `#if`, `#elseif`, `#else`, `#endif` at `index` (not a raw string or `#selector`).
    private func startsDirective() -> Bool {
        var word = ""
        var offset = 1
        while let c = peek(offset), c.isLetter {
            word.append(c)
            offset += 1
        }
        return ["if", "elseif", "else", "endif"].contains(word)
    }

    private mutating func skipLineComment() {
        while let c = peek(), c != "\n" { advance() }
    }

    private mutating func skipBlockComment() {
        var nesting = 0
        while peek() != nil {
            if peek() == "/", peek(1) == "*" {
                nesting += 1
                advance(); advance()
            } else if peek() == "*", peek(1) == "/" {
                nesting -= 1
                advance(); advance()
                if nesting == 0 { return }
            } else {
                advance()
            }
        }
    }

    private func rawStringStarts() -> Bool {
        var offset = 0
        while peek(offset) == "#" { offset += 1 }
        return peek(offset) == "\""
    }

    /// A string literal at `index` (`"`, `"""`, raw `#"…"#`), recorded with interpolations blanked.
    private mutating func stringLiteral() {
        var hashes = 0
        while peek() == "#" {
            hashes += 1
            advance()
        }
        let multiline = peek() == "\"" && peek(1) == "\"" && peek(2) == "\""
        let quotes = multiline ? 3 : 1
        for _ in 0..<quotes { advance() }
        let startLine = line
        let startsDebugOnly = debugOnly
        let startScopes = scopeNames
        let codeBefore = recentCode
        recentCode = ""
        afterLiteral = nil
        var text = ""
        var interpolations: [(offset: Int, expression: String)] = []
        let delimiter = String(repeating: "\"", count: quotes) + String(repeating: "#", count: hashes)
        let interpolation = "\\" + String(repeating: "#", count: hashes) + "("
        while peek() != nil {
            if matches(delimiter) {
                for _ in 0..<delimiter.count { advance() }
                break
            }
            if matches(interpolation) {
                for _ in 0..<interpolation.count { advance() }
                let start = index
                code(untilParen: true)
                let expression = String(chars[start..<max(start, index - 1)]).trimmingCharacters(in: .whitespacesAndNewlines)
                interpolations.append((text.count, expression))
                afterLiteral = nil
                text.append("?")
                continue
            }
            if hashes == 0, peek() == "\\" {
                advance()
                if peek() != nil {
                    text.append(" ")
                    advance()
                }
                continue
            }
            if let c = peek() { text.append(c) }
            advance()
        }
        literals.append(Literal(
            text: text, line: startLine, debugOnly: startsDebugOnly, scopes: startScopes, codeBefore: codeBefore,
            interpolations: interpolations
        ))
        afterLiteral = literals.count - 1
        recentCode = ""
        atLineStart = false
    }

    private func matches(_ string: String) -> Bool {
        for (offset, c) in string.enumerated() where peek(offset) != c { return false }
        return true
    }
}
