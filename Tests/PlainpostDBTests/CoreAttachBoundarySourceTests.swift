import Foundation
import XCTest
@testable import PlainpostDB

/// Decision 8 of the phase 6 plan (P6-f): release app-DB connections don't attach the core's `core-mail.sqlite`.
/// Every read of a table the core owns goes through the core (`coreReads()`, `coreReads(attachedTo:)`), and the only
/// release attach is the scoped one of the migration steps that need the file: ImportPending and v109
/// (`withImportAttach`, the writer's connection, for the copy only). This scans the production Swift sources
/// (`Sources/`, the iPhone app's targets; not the tests nor `PlainpostTestSupport`) for SQL that attaches a database
/// (`ATTACH [DATABASE] <file> AS <name>`) and fails on any outside DEBUG-only code (`#if DEBUG`, its `#else`
/// excluded) and outside the scoped migration connections below. DEBUG seeding keeps its attach
/// (`CoreStoreSeeding`, `SeedingTransactionReader`).
final class CoreAttachBoundarySourceTests: XCTestCase {
    /// The scoped migration connections: the only release code that attaches the core's file.
    static let scopedMigrationAttaches: [AllowedWrite] = [
        AllowedWrite(file: "Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift", scope: "withImportAttach",
                     why: "ImportPending and v109 (decision 7): the core's file attached read-write on the writer for the copy only"),
    ]

    func testReleaseCodeAttachesTheCoreOnlyOnTheScopedMigrationConnections() throws {
        let root = CoreWriteBoundarySourceTests.repositoryRoot
        var violations: [String] = []
        var allowedSeen = Set<Int>()
        for file in try CoreWriteBoundarySourceTests.productionSources(root: root) {
            let relative = CoreWriteBoundarySourceTests.relativePath(of: file, in: root)
            let source = try String(contentsOf: file, encoding: .utf8)
            for hit in CoreAttachScanner.attaches(in: source) where !hit.debugOnly {
                if let index = Self.scopedMigrationAttaches.firstIndex(where: { $0.allows(file: relative, scopes: hit.scopes) }) {
                    allowedSeen.insert(index)
                } else {
                    violations.append("\(relative):\(hit.line) [\(hit.scopes.joined(separator: "."))] \(hit.statement)")
                }
            }
        }
        XCTAssertEqual(violations, [], """
            Release code attaches a database outside the scoped migration connections (phase 6 plan, decision 8): read \
            the core through `coreReads()`, or attach only inside a migration step's own scoped connection, listed here \
            with its classification in the plan's "P6-f attach removal as built".
            """)
        let unused = Self.scopedMigrationAttaches.indices.filter { !allowedSeen.contains($0) }
        XCTAssertEqual(unused.map { Self.scopedMigrationAttaches[$0].scope }, [], "an allowed attach is gone: delete its entry")
    }

    /// The store's attach helper is DEBUG-only: release code can't call it.
    func testTheConnectionAttachHelperIsDebugOnly() throws {
        let root = CoreWriteBoundarySourceTests.repositoryRoot
        let source = try String(
            contentsOf: root.appendingPathComponent("Sources/PlainpostDB/SQLiteMailStore+StoreSplit.swift"), encoding: .utf8
        )
        let hits = CoreAttachScanner.attaches(in: source)
        XCTAssertEqual(hits.filter { $0.scopes.contains("attachCore") }.map(\.debugOnly), [true])
        XCTAssertEqual(hits.filter { $0.scopes.contains("withImportAttach") }.map(\.debugOnly), [false])
    }

    /// The scanner finds attaches in literals, raw strings and `sqlite3_exec` calls, with their DEBUG-ness and scopes,
    /// and lets other text by.
    func testTheScannerFindsAttaches() {
        let source = ##"""
            import GRDB
            extension Store {
                func plain(_ db: Database) throws {
                    try db.execute(sql: "ATTACH DATABASE ? AS core", arguments: [path])
                }
                func lower(_ db: Database) throws {
                    try db.execute(sql: "attach '\(path)' as other")
                }
                func raw(_ db: OpaquePointer) {
                    sqlite3_exec(db, #"ATTACH "\#(path)" AS core"#, nil, nil, nil)
                }
                func multiline(_ db: Database) throws {
                    try db.execute(sql: """
                        PRAGMA foreign_keys = ON;
                        ATTACH DATABASE ? AS core;
                        """)
                }
                #if DEBUG
                func seeding(_ db: Database) throws {
                    try db.execute(sql: "ATTACH DATABASE ? AS core")
                }
                #else
                func releaseTwin(_ db: Database) throws {
                    try db.execute(sql: "ATTACH DATABASE ? AS core")
                }
                #endif
                func notAttaches(_ db: Database) throws {
                    try db.execute(sql: "DETACH DATABASE core")
                    let copy = "Couldn't attach the file."
                    let other = "attachments as sent"
                    try db.execute(sql: "SELECT * FROM incoming_message_attachments")
                }
            }
            """##
        let hits = CoreAttachScanner.attaches(in: source)
        XCTAssertEqual(hits.map { $0.scopes.last ?? "" }, ["plain", "lower", "raw", "multiline", "seeding", "releaseTwin"])
        XCTAssertEqual(hits.filter(\.debugOnly).map { $0.scopes.last ?? "" }, ["seeding"])
        XCTAssertEqual(hits.first { $0.scopes.last == "multiline" }?.line, 15)
    }
}

/// Finds SQL that attaches a database (`ATTACH [DATABASE] <file> AS <name>`) in Swift string literals (comments and
/// code skipped; interpolations blanked), with whether each is in DEBUG-only code and its named scopes.
enum CoreAttachScanner {
    struct Hit: Equatable {
        var line: Int
        var statement: String
        var debugOnly: Bool
        var scopes: [String]
    }

    static let pattern = try! NSRegularExpression(
        pattern: #"\bATTACH\s+(?:DATABASE\s+)?(?:\?|'[^']*'|"[^"]*"|[A-Za-z0-9_:/.]+)\s+AS\b"#,
        options: [.caseInsensitive]
    )

    static func attaches(in source: String) -> [Hit] {
        var lexer = SwiftLiteralLexer(source)
        lexer.run()
        var hits: [Hit] = []
        for literal in lexer.literals {
            let text = literal.text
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
