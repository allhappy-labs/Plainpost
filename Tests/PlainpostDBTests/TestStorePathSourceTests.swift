import Foundation
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
import XCTest

/// No test makes a SQLite file straight in the temp directory: each store goes in a fresh directory of its own
/// (`SQLiteTestFiles.databaseURL(_:)`). A store keeps its audit log in `<its directory>/Audit/`
/// (`RotatingAuditLog`), so stores made straight in `$TMPDIR` shared `$TMPDIR/Audit`: it grew to 177,909 files that
/// every store's audit recovery listed, and concurrent runs in other worktrees deleted each other's files there.
///
/// This scans the test targets (`Tests/`) and `Sources/PlainpostTestSupport` for a temp-root path
/// (`FileManager.default.temporaryDirectory`, `NSTemporaryDirectory()`) given a file name ending in `.sqlite`
/// (or `.sqlite3`, `.db`) in the same expression.
final class TestStorePathSourceTests: XCTestCase {
    func testNoTestMakesASQLiteFileStraightInTheTempDirectory() throws {
        let root = Self.repositoryRoot
        var violations: [String] = []
        for file in try Self.testSources(root: root) {
            let source = try String(contentsOf: file, encoding: .utf8)
            for line in Self.tempRootDatabaseLines(in: source) {
                violations.append("\(CoreWriteBoundarySourceTests.relativePath(of: file, in: root)):\(line)")
            }
        }
        XCTAssertEqual(
            violations, [],
            "A test makes a SQLite file straight in the temp directory; use SQLiteTestFiles.databaseURL(_:) "
                + "(a fresh directory of its own, removed with the store):\n" + violations.joined(separator: "\n")
        )
    }

    /// The scan finds the shapes it guards against, and not the helper's own.
    func testScannerFindsTempRootDatabases() {
        let bad = [
            #"let url = FileManager.default.temporaryDirectory.appendingPathComponent("x-\(UUID().uuidString).sqlite")"#,
            "let url = FileManager.default.temporaryDirectory\n    .appendingPathComponent(\"plainpost-\\(UUID().uuidString).sqlite\")",
            #"URL(fileURLWithPath: NSTemporaryDirectory()).appendingPathComponent("a.sqlite", isDirectory: false)"#,
            #"let path = "\(NSTemporaryDirectory())/b-\(UUID()).sqlite""#,
            #"NSTemporaryDirectory().appending("c.db")"#,
        ]
        for sample in bad {
            XCTAssertEqual(Self.tempRootDatabaseLines(in: sample).count, 1, sample)
        }
        let good = [
            #"let url = SQLiteTestFiles.databaseURL("plainpost")"#,
            #"let dir = FileManager.default.temporaryDirectory.appendingPathComponent("x-\(UUID())", isDirectory: true)"#,
            "let dir = FileManager.default.temporaryDirectory\n    .appendingPathComponent(\"y\")\n    .appendingPathComponent(\"mail.sqlite\")",
        ]
        for sample in good {
            XCTAssertEqual(Self.tempRootDatabaseLines(in: sample), [], sample)
        }
    }

    /// The test stores' core-schema template (`TestCoreStoreTemplate`, made at a test store's first migration) sits in
    /// the test process's folder, which goes when the process exits, not straight in the temp directory: it was
    /// `plainpost-core-template-<pid>-<uuid>.sqlite` there, ~632 KB per test process, never removed.
    func testTheTestCoreTemplateGoesInTheProcessFolder() throws {
        let url = SQLiteTestFiles.databaseURL("template-path")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()

        let folder = TestProcessFolder.directory
        XCTAssertEqual(SQLiteTestFiles.processDirectory.standardizedFileURL, folder.standardizedFileURL)
        let names = try FileManager.default.contentsOfDirectory(atPath: folder.path)
        XCTAssertTrue(names.contains { $0.hasPrefix("core-template-") && $0.hasSuffix(".sqlite") }, "\(names)")
        let pid = ProcessInfo.processInfo.processIdentifier
        let strays = try FileManager.default.contentsOfDirectory(atPath: FileManager.default.temporaryDirectory.path)
            .filter { $0.hasPrefix("plainpost-core-template-\(pid)-") || $0 == "plainpost-core-\(pid)" }
        XCTAssertEqual(strays, [])
    }

    /// The folder of a test process that is gone (crashed, killed, an iOS test host torn down) goes with the next
    /// test process's first use; one whose process still runs stays.
    func testFoldersOfExitedTestProcessesAreSwept() throws {
        let parent = SQLiteTestFiles.directory("sweep")
        defer { try? FileManager.default.removeItem(at: parent) }
        // Above macOS's and iOS's highest pid (99,998), so no process has it.
        let gone = parent.appendingPathComponent("99999999-dead", isDirectory: true)
        let running = parent.appendingPathComponent("\(getpid())-live", isDirectory: true)
        let other = parent.appendingPathComponent("not-a-test-folder", isDirectory: true)
        for url in [gone, running, other] {
            try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        }
        TestProcessFolder.removeFoldersOfExitedProcesses(in: parent)
        XCTAssertFalse(FileManager.default.fileExists(atPath: gone.path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: running.path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: other.path))
    }

    /// 1-based lines of each temp-root database path in `source`.
    static func tempRootDatabaseLines(in source: String) -> [Int] {
        let text = source as NSString
        var lines: [Int] = []
        for pattern in patterns {
            for match in pattern.matches(in: source, range: NSRange(location: 0, length: text.length)) {
                let prefix = text.substring(to: match.range.location)
                lines.append(prefix.reduce(1) { $1 == "\n" ? $0 + 1 : $0 })
            }
        }
        return lines.sorted()
    }

    private static let patterns: [NSRegularExpression] = {
        let base = #"(?:FileManager\.default\.temporaryDirectory|NSTemporaryDirectory\(\)\)?)"#
        // A string literal, interpolations (one level of nested parentheses) included.
        let literal = #""(?:[^"\\\n]|\\\((?:[^()]|\([^()]*\))*\)|\\.)*\.(?:sqlite3?|db)""#
        return [
            // `<temp root>.appendingPathComponent("….sqlite")` / `.appending(path:)` / `.appending("…")`.
            base + #"\s*\.(?:appendingPathComponent|appending)\(\s*(?:path:\s*|component:\s*)?"# + literal,
            // `"\(NSTemporaryDirectory())/….sqlite"`.
            #""\\\(\s*"# + base + #"(?:\.path)?\s*\)/?(?:[^"\\\n/]|\\\((?:[^()]|\([^()]*\))*\))*\.(?:sqlite3?|db)""#,
        ].map { try! NSRegularExpression(pattern: $0) }
    }()

    static var repositoryRoot: URL {
        URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
    }

    /// Every Swift file under `Tests/` and `Sources/PlainpostTestSupport`, without this one (its samples).
    static func testSources(root: URL) throws -> [URL] {
        let this = URL(fileURLWithPath: #filePath).standardizedFileURL.path
        var files: [URL] = []
        for directory in ["Tests", "Sources/PlainpostTestSupport"] {
            let url = root.appendingPathComponent(directory, isDirectory: true)
            guard let enumerator = FileManager.default.enumerator(at: url, includingPropertiesForKeys: nil) else {
                continue
            }
            for case let file as URL in enumerator where file.pathExtension == "swift" {
                if file.standardizedFileURL.path != this { files.append(file) }
            }
        }
        XCTAssertFalse(files.isEmpty, "no test sources found under \(root.path)")
        return files
    }
}
