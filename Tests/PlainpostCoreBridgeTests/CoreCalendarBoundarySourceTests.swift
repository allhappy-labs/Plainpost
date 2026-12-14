import Foundation
import XCTest

/// Phase 7's end (P7-d): the calendar is the core's. The Swift Node calendar client, its codec and its schema copy are
/// gone, and no app code talks node-calendar-v1 to the Node: every calendar request is a core-api request through the
/// bridge (`PlainpostCore+Calendar.swift`), and the core's calendar engine alone sends `/v1/calendar/…` over its lane
/// (`NodeProxyRequest` refuses it, `core/ffi/submit_node_proxy.go`).
///
/// Scans the production sources (`Sources/`, the iPhone app's targets) for a node-calendar-v1 path outside the bridge
/// (`calendarRouteLines`: the literal, a split literal, or a `calendar` path component beside a `/v1` base; R7), and
/// every Swift file (tests included) for a symbol of the deleted client.
final class CoreCalendarBoundarySourceTests: XCTestCase {
    private static let root = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

    /// Where a node-calendar-v1 path may still be named: the bridge.
    private static let bridge = ["Sources/PlainpostCoreBridge/"]
    /// Production Swift: the packages' sources and the iPhone app's own targets.
    private static let production = ["Sources", "Apps/PlainpostiOS/Plainpost", "Apps/PlainpostiOS/PlainpostNotificationService"]
    /// Built from parts so this file doesn't name them itself.
    private static let calendarPath = "v1/" + "calendar"
    private static let calendarWord = "calen" + "dar"
    /// How many lines either side of a `calendar` path component a `/v1` base counts as its base.
    private static let baseDistance = 8
    private static let deletedSymbols = ["Client", "Codec", "Schema", "Contract"].map { "NodeCalendar" + $0 }

    func testNoProductionSwiftOutsideTheBridgeReachesTheCalendarRoutes() throws {
        var found: [String] = []
        for directory in Self.production {
            for (path, text) in try Self.swiftFiles(under: directory) where !Self.bridge.contains(where: path.hasPrefix) {
                found += Self.calendarRouteLines(in: text).map { "\(path):\($0)" }
            }
        }
        XCTAssertEqual(found, [], """
            Swift outside the bridge names a node-calendar-v1 route (phase 7, P7-d): ask the core \
            (`PlainpostCore.calendarCall`/`calendarSubmit`, `CoreCalendarService`) instead.
            """)
    }

    func testNoSymbolOfTheDeletedNodeCalendarClientIsLeft() throws {
        var found: [String] = []
        for directory in ["Sources", "Tests", "Apps"] {
            for (path, text) in try Self.swiftFiles(under: directory) where !path.hasSuffix("/CoreCalendarBoundarySourceTests.swift") {
                // The symbols are ASCII, so they match only where their bytes are: a byte search (Foundation's own,
                // fast in a Debug build) rules out the many files that can't name one before the word check.
                let bytes = Data(text.utf8)
                for symbol in Self.deletedSymbols where bytes.range(of: Data(symbol.utf8)) != nil && Self.containsWord(symbol, in: text) {
                    found.append("\(path): \(symbol)")
                }
            }
        }
        XCTAssertEqual(found, [], "a symbol of the Swift Node calendar client P7-d deleted is back")
    }

    /// The scanner sees a symbol as a word (not inside a longer name) and the route in any string.
    func testTheScannerMatchesWholeWords() {
        let symbol = Self.deletedSymbols[0]
        XCTAssertTrue(Self.containsWord(symbol, in: "let client = \(symbol)(sender: s)"))
        XCTAssertTrue(Self.containsWord(symbol, in: "// \(symbol)."))
        XCTAssertFalse(Self.containsWord(symbol, in: "\(symbol)Tests"))
        XCTAssertFalse(Self.containsWord(symbol, in: "Mobile\(symbol)"))
    }

    /// The route however it is spelled (R7: the literal alone missed a split), and nothing else that says calendar.
    func testTheRouteScanCatchesSplitsAndPathComponents() {
        let v1 = "v1", word = Self.calendarWord, quote = "\""
        let hits = [
            "let path = \(quote)/\(v1)/\(word)/window\(quote)",
            "let path = \(quote)\(v1)/\(word)\(quote)",
            "let path = \(quote)/\(v1)/\(quote) + \(quote)\(word)/window\(quote)",
            "let path = \(quote)/\(v1)\(quote) + \(quote)/\(word)\(quote)",
            "let parts = [\(quote)\(v1)\(quote), \(quote)\(word)\(quote), \(quote)window\(quote)]",
            "let url = base.appendingPathComponent(\(quote)\(v1)\(quote)).appendingPathComponent(\(quote)\(word)\(quote))",
            "let base = URL(string: \(quote)https://node.example/\(v1)\(quote))!\nlet other = 1\nlet url = base.appendingPathComponent(\(quote)\(word)\(quote))",
            "let base = node.url.appending(path: \(quote)/\(v1)\(quote))\nlet url = base.appending(component: \(quote)\(word)\(quote))",
            // R7 round 3: a component with more path, interpolation onto a /v1 base, three-part splits.
            "let base = URL(string: \(quote)https://node.example/\(v1)\(quote))!\nlet url = base.appendingPathComponent(\(quote)\(word)/window\(quote))",
            "let base = \(quote)https://node.example/\(v1)\(quote)\nlet url = \(quote)\\(base)/\(word)\(quote)",
            "let base = \(quote)https://node.example/\(v1)\(quote)\nlet url = \(quote)\\(base)/\(word)/window\(quote)",
            "let path = \(quote)\(v1)\(quote) + \(quote)/\(quote) + \(quote)\(word)\(quote)",
            "let path = \(quote)/\(v1)\(quote) + \(quote)/\(quote) + \(quote)\(word)/window\(quote)",
            "let parts = [\(quote)\(v1)\(quote), \(quote)/\(quote), \(quote)\(word)\(quote)]",
        ]
        for text in hits { XCTAssertFalse(Self.calendarRouteLines(in: text).isEmpty, text) }
        let misses = [
            "Image(systemName: \(quote)\(word)\(quote))",
            "case .\(word): \(quote)\(word)\(quote)",
            "let url = documents.appendingPathComponent(\(quote)\(word)\(quote))",
            "let path = \(quote)/v2/\(word)\(quote)",
            "let path = \(quote)/\(v1)/mail\(quote)",
            "let ids = [\(quote)\(v1)\(quote), \(quote)\(word)s\(quote)]",
            "let path = \(quote)\(v1)\(quote) + \(quote)/\(quote) + \(quote)\(word)s\(quote)",
            // Interpolation with no /v1 base near: a file's path.
            "let url = \(quote)\\(documents)/\(word)/view-settings.json\(quote)",
            "let base = \(quote)https://node.example/\(v1)\(quote)\nlet url = \(quote)\\(base)/\(word)s\(quote)",
            // A /v1 base too far off is another URL's.
            "let base = \(quote)/\(v1)\(quote)" + String(repeating: "\nlet x = 1", count: Self.baseDistance + 1)
                + "\nlet url = files.appendingPathComponent(\(quote)\(word)\(quote))",
        ]
        for text in misses { XCTAssertEqual(Self.calendarRouteLines(in: text), [], text) }
    }

    /// The 1-based lines of `text` that build a node-calendar-v1 path: the literal (`/v1/calendar`, `v1/calendar`), a
    /// literal split around `+` (`"/v1/" + "calendar"`, `"v1" + "/" + "calendar"`) or as path parts (`["v1",
    /// "calendar"]`), or a `calendar` path component (`appendingPathComponent`, `appending(path:)`,
    /// `appending(component:)`, more path after it included) or one after an interpolated base (`"\(base)/calendar"`)
    /// within `baseDistance` lines of a string naming `v1` (its base).
    static func calendarRouteLines(in text: String) -> [Int] {
        // Every pattern below names `calendar`: a line without the word can't match, and a file without it has none
        // (a byte search, fast in a Debug build, where the regular expressions over every line of every file weren't).
        let word = Data(calendarWord.utf8)
        guard Data(text.utf8).range(of: word) != nil else { return [] }
        let lines = text.split(separator: "\n", omittingEmptySubsequences: false).map(String.init)
        func matches(_ regex: NSRegularExpression, _ line: String) -> Bool {
            regex.firstMatch(in: line, range: NSRange(line.startIndex..., in: line)) != nil
        }
        var bases: [Int]?
        return lines.indices.filter { index in
            let line = lines[index]
            guard Data(line.utf8).range(of: word) != nil else { return false }
            if matches(RoutePatterns.literal, line) || matches(RoutePatterns.split, line) { return true }
            guard matches(RoutePatterns.component, line) else { return false }
            if bases == nil { bases = lines.indices.filter { matches(RoutePatterns.base, lines[$0]) } }
            return bases!.contains { abs($0 - index) <= baseDistance }
        }.map { $0 + 1 }
    }

    /// `calendarRouteLines`' expressions, compiled once.
    private enum RoutePatterns {
        static let word = calendarWord
        static let literal = try! NSRegularExpression(pattern: NSRegularExpression.escapedPattern(for: calendarPath))
        // Two parts or more: `"v1" + "/" + "calendar"` too.
        static let split = try! NSRegularExpression(pattern: #""[^"\n]*\bv1/?"(\s*(\+|,)\s*"/*")*\s*(\+|,)\s*"/?"# + word + #"(/|")"#)
        // A path component (`"calendar"`, `"calendar/window"`), or `calendar` after an interpolated base (`"\(base)/calendar"`).
        static let component = try! NSRegularExpression(
            pattern: #"appending(PathComponent\(|\(path:\s*|\(component:\s*)"/?"# + word + #"(/|")|\\\([^)"\n]*\)/"# + word + #"(/|")"#)
        static let base = try! NSRegularExpression(pattern: #""[^"\n]*\bv1\b[^"\n]*""#)
    }

    private static func containsWord(_ word: String, in text: String) -> Bool {
        var searchRange = text.startIndex..<text.endIndex
        while let range = text.range(of: word, range: searchRange) {
            let before = range.lowerBound == text.startIndex ? nil : text[text.index(before: range.lowerBound)]
            let after = range.upperBound == text.endIndex ? nil : text[range.upperBound]
            let isIdentifier: (Character?) -> Bool = { $0.map { $0.isLetter || $0.isNumber || $0 == "_" } ?? false }
            if !isIdentifier(before), !isIdentifier(after) { return true }
            searchRange = range.upperBound..<text.endIndex
        }
        return false
    }

    private static func swiftFiles(under directory: String) throws -> [(String, String)] {
        let base = root.appendingPathComponent(directory)
        guard let enumerator = FileManager.default.enumerator(at: base, includingPropertiesForKeys: [.isRegularFileKey]) else {
            XCTFail("no \(directory) under \(root.path)")
            return []
        }
        var files: [(String, String)] = []
        for case let url as URL in enumerator where url.pathExtension == "swift" {
            let path = String(url.path.dropFirst(root.path.count + 1))
            files.append((path, try String(contentsOf: url, encoding: .utf8)))
        }
        XCTAssertFalse(files.isEmpty, "found no Swift under \(directory)")
        return files.sorted { $0.0 < $1.0 }
    }
}
