import Foundation
import XCTest

/// R4-F4 (R4 M6), P6-f: Node mail mode's host writer (`NodeHostMailWriting`) is required in production. The production
/// sources (`Sources/`, the iPhone app's targets; not the tests nor `PlainpostTestSupport`) never take an optional
/// Node host writer that falls back to the store (`writer ?? store`), never pass the store as one, and the store
/// conforms only in the DEBUG seeding module (`PlainpostNodeSeeding`, wholly `#if DEBUG`), so a release build can't
/// pass the store as the writer at all. A composition without a writer core passes `RefusingNodeHostMailWriter`.
final class NodeMailWriterRequiredSourceTests: XCTestCase {
    static let writerProtocols = ["NodeHostMailWriting"]

    /// The one optional writer production keeps: the lookup of the process's installed channel
    /// writer (`CoreNodeHostMailWriters`), nil when none is installed; its caller falls back to the
    /// refusing writer.
    static let allowedOptionalWriters = ["public var coreNodeHostMailWriter: (any NodeHostMailWriting)?"]

    /// The DEBUG seeding module, the only place the store may be a Node host writer.
    static let seedingModule = "Sources/PlainpostNodeSeeding/"

    func testNoProductionNodeMailWriterFallsBackToTheStore() throws {
        let root = CoreWriteBoundarySourceTests.repositoryRoot
        let storeFallback = try NSRegularExpression(pattern: #"[wW]riter\)?\s*\?\?\s*store\b"#)
        let storeAsWriter = try NSRegularExpression(pattern: #"[wW]riter:\s*(self\.)?store\s*[,)]"#)
        let optionalWriter = try NSRegularExpression(
            pattern: #"\(any (\#(Self.writerProtocols.joined(separator: "|")))\)\?"#
        )
        var violations: [String] = []
        for file in try CoreWriteBoundarySourceTests.productionSources(root: root) {
            let relative = CoreWriteBoundarySourceTests.relativePath(of: file, in: root)
            let source = try String(contentsOf: file, encoding: .utf8)
            for (index, line) in source.components(separatedBy: "\n").enumerated() {
                let code = line.components(separatedBy: "//").first ?? line
                let range = NSRange(code.startIndex..., in: code)
                if storeFallback.firstMatch(in: code, range: range) != nil {
                    violations.append("\(relative):\(index + 1): a writer falls back to the store: \(line)")
                }
                if storeAsWriter.firstMatch(in: code, range: range) != nil, !relative.hasPrefix(Self.seedingModule) {
                    violations.append("\(relative):\(index + 1): the store passed as the Node host writer: \(line)")
                }
                if optionalWriter.firstMatch(in: code, range: range) != nil,
                   !Self.allowedOptionalWriters.contains(where: { line.contains($0) }) {
                    violations.append("\(relative):\(index + 1): an optional Node mail writer: \(line)")
                }
            }
        }
        XCTAssertEqual(violations, [], "Node mail mode's writer is required; pass RefusingNodeHostMailWriter without a core")
    }

    func testTheStoreIsANodeHostWriterOnlyInTheDebugSeedingModule() throws {
        let root = CoreWriteBoundarySourceTests.repositoryRoot
        var conformances: [String] = []
        var violations: [String] = []
        for file in try CoreWriteBoundarySourceTests.productionSources(root: root) {
            let relative = CoreWriteBoundarySourceTests.relativePath(of: file, in: root)
            let lines = try String(contentsOf: file, encoding: .utf8).components(separatedBy: "\n")
            for (index, line) in lines.enumerated() {
                let trimmed = line.trimmingCharacters(in: .whitespaces)
                guard trimmed.hasPrefix("extension SQLiteMailStore:") || trimmed.hasPrefix("public extension SQLiteMailStore:"),
                      Self.writerProtocols.contains(where: { trimmed.contains($0) }) else { continue }
                conformances.append(relative)
                // The seeding module's files are DEBUG-only as a whole: the first line after the header comment.
                let firstCode = lines.first { !$0.hasPrefix("//") && !$0.trimmingCharacters(in: .whitespaces).isEmpty }
                if !relative.hasPrefix(Self.seedingModule) || firstCode != "#if DEBUG" {
                    violations.append("\(relative):\(index + 1): not in the DEBUG seeding module: \(line)")
                }
            }
        }
        XCTAssertEqual(conformances.count, 1, "the scan found the store's one host writer conformance: \(conformances)")
        XCTAssertEqual(violations, [])
    }
}
