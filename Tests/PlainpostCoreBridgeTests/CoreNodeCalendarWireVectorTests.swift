import CryptoKit
import Foundation
@testable import PlainpostCoreBridge
import PlainpostProtocolTypes
import Synchronization
import XCTest

/// node-calendar-v1's Swift reader, through the core (phase 7 plan, decision 3; P7-b1): every shared vector of
/// `Protocol/node-calendar-v1/fixtures/protocol-v1.json` goes to the core's codec (`core/calendar/wire`, the Node's
/// and the core's one codec) through `DebugCalendarWireCheck`, on macOS and the iOS simulator. With
/// `PLAINPOST_CALENDAR_BRIDGE_VECTOR_OUTPUT` set it writes the report `test-calendar-contract.sh`'s parity owner compares
/// with the Go reader's (`TestCalendarContractVectors`): a line per case, `name<TAB>accept<TAB>sha256` or
/// `name<TAB>reject`, in fixture order (the Go report's first three columns; the bridge answers no length). Its own
/// variable: the Swift codec's reader (deleted in P7-d) wrote `PLAINPOST_CALENDAR_VECTOR_OUTPUT` in the same run.
///
/// One case can't cross the bridge: `eventRequest.syntax.invalidUTF8`'s wire isn't UTF-8, and a core-api request is
/// JSON text, whose strings are. Such bytes are refused before the core, as node-calendar-v1 refuses them ("Closed
/// codec rules": the wire is UTF-8), and the case must expect a refusal.
final class CoreNodeCalendarWireVectorTests: XCTestCase {
    private struct Expansion: Decodable {
        let token: String
        let unit: String?
        let unitHex: String?
        let count: Int
        let separator: String?
    }

    private struct Case: Decodable {
        let name: String
        let family: String
        let expect: String
        let reason: String
        let wire: String
        let expand: [Expansion]?
        let canonical: Bool?
    }

    private struct Fixture: Decodable { let cases: [Case] }

    private static let fixtureURL = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("Protocol/node-calendar-v1/fixtures/protocol-v1.json")

    private var directory: URL?

    override func tearDown() {
        if let directory { try? FileManager.default.removeItem(at: directory) }
        directory = nil
    }

    private func openCore() throws -> PlainpostCore {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent("calendar-wire-\(UUID().uuidString)", isDirectory: true)
        self.directory = directory
        return try PlainpostCore(configuration: .init(dataDirectory: directory, role: .writer, debugHooks: true))
    }

    /// What the core said of one case, and the expanded bytes' digest (for a canonical case).
    private struct Outcome: Sendable {
        var accepted = false
        var digest: String?
        var inputDigest: String?
        var error: String?
    }

    func testEveryNodeCalendarVectorThroughTheCore() throws {
        let fixture = try JSONDecoder().decode(Fixture.self, from: Data(contentsOf: Self.fixtureURL))
        XCTAssertGreaterThanOrEqual(fixture.cases.count, 1_000, "the node-calendar-v1 corpus is unexpectedly small")
        let core = try openCore()
        defer { core.close() }

        // The cases cross the bridge concurrently (`call` is safe from any thread; each case is its own request),
        // a core for the run; the checks and the report then go in fixture order.
        let outcomes = Mutex([Outcome?](repeating: nil, count: fixture.cases.count))
        DispatchQueue.concurrentPerform(iterations: fixture.cases.count) { index in
            let vector = fixture.cases[index]
            var outcome = Outcome()
            let raw: Data
            do {
                raw = try Self.expanded(vector)
            } catch {
                outcome.error = String(describing: error)
                outcomes.withLock { $0[index] = outcome }
                return
            }
            if let text = String(validating: raw, as: UTF8.self) {
                do {
                    let answer = try core.debugCalendarWireCheck(family: vector.family, wire: text)
                    outcome.accepted = answer.accepted
                    outcome.digest = answer.canonicalDigest
                } catch {
                    outcome.error = "the bridge failed: " + String(describing: error)
                }
            }
            if outcome.accepted, vector.canonical == true { outcome.inputDigest = Self.sha256(raw) }
            outcomes.withLock { $0[index] = outcome }
        }

        var report = ""
        var failures = 0
        for (vector, outcome) in zip(fixture.cases, outcomes.withLock { $0 }) {
            guard let outcome else { return XCTFail("\(vector.name): no outcome") }
            if let error = outcome.error { return XCTFail("\(vector.name): \(error)") }
            XCTAssertEqual(outcome.digest != nil, outcome.accepted, "\(vector.name): a digest is present exactly when accepted")
            let decision = outcome.accepted ? "accept" : "reject"
            report += vector.name + "\t" + decision + (outcome.digest.map { "\t" + $0 } ?? "") + "\n"
            if decision != vector.expect {
                failures += 1
                XCTFail("\(vector.name): got \(decision), want \(vector.expect) (\(vector.reason))")
            } else if outcome.accepted, vector.canonical == true, outcome.digest != outcome.inputDigest {
                failures += 1
                XCTFail("\(vector.name): canonical bytes differ (\(vector.reason))")
            }
            if failures > 40 { return XCTFail("too many node-calendar-v1 vector failures") }
        }
        if let path = ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_BRIDGE_VECTOR_OUTPUT"], !path.isEmpty {
            try Data(report.utf8).write(to: URL(fileURLWithPath: path))
        }
    }

    /// Fixture hex that isn't hex, or has an odd length, fails the case by name instead of making a wrong byte.
    func testBadFixtureHexFailsLoudly() throws {
        for hex in ["0g", "abc"] {
            let vector = Case(name: "bad", family: "eventRequest", expect: "reject", reason: "", wire: "{x}",
                              expand: [Expansion(token: "{x}", unit: nil, unitHex: hex, count: 1, separator: nil)], canonical: nil)
            XCTAssertThrowsError(try Self.expanded(vector)) { error in
                XCTAssertTrue(String(describing: error).contains(hex), "\(error)")
            }
        }
        let good = Case(name: "good", family: "eventRequest", expect: "reject", reason: "", wire: "[{x}]",
                        expand: [Expansion(token: "{x}", unit: nil, unitHex: "C3a9", count: 2, separator: ",")], canonical: nil)
        XCTAssertEqual(try Self.expanded(good), Data([0x5B, 0xC3, 0xA9, 0x2C, 0xC3, 0xA9, 0x5D]))
    }

    /// The bridge refuses a family the codec doesn't know as a mistake, not as a vector's refusal.
    func testAnUnknownFamilyIsTheReadersMistake() throws {
        let core = try openCore()
        defer { core.close() }
        XCTAssertThrowsError(try core.debugCalendarWireCheck(family: "no-such-family", wire: "{}")) { error in
            guard case PlainpostCore.CoreError.failed(let code, _) = error else { return XCTFail("\(error)") }
            XCTAssertEqual(code, .invalidRequest)
        }
    }

    private static func sha256(_ data: Data) -> String {
        SHA256.hash(data: data).map { String(format: "%02x", $0) }.joined()
    }

    /// The fixture's ordered byte expansions (as the Go reader's `wiretest.Expand`). The corpus expands to megabytes
    /// (16.8 million units, a million-unit note): built per unit with `Data` slicing and `String(format:)`, that was
    /// most of the test's time in a Debug build. A unit without `{i}` is copied in doubling runs, and the searches are
    /// Foundation's own (`Data.range(of:)`), compiled optimised even when the tests aren't.
    private struct BadFixture: Error, CustomStringConvertible { let description: String }

    private static func expanded(_ vector: Case) throws -> Data {
        var data = Data(vector.wire.utf8)
        let marker = Data("{i}".utf8)
        for expansion in vector.expand ?? [] {
            let unit: Data
            if let hex = expansion.unitHex {
                let digits = try Array(hex.utf8).map { byte in
                    guard let value = hexDigit(byte) else { throw BadFixture(description: "the fixture's unitHex \"\(hex)\" isn't hex") }
                    return value
                }
                guard digits.count.isMultiple(of: 2) else { throw BadFixture(description: "the fixture's unitHex \"\(hex)\" has an odd length") }
                unit = Data(stride(from: 0, to: digits.count, by: 2).map { digits[$0] << 4 | digits[$0 + 1] })
            } else {
                unit = Data((expansion.unit ?? "").utf8)
            }
            let separator = Data((expansion.separator ?? "").utf8)
            let joined: Data
            if unit.range(of: marker) == nil {
                joined = repeated(unit, separator: separator, count: expansion.count)
            } else {
                var parts = Data()
                for index in 0..<expansion.count {
                    if index > 0 { parts.append(separator) }
                    parts.append(replacing(unit, marker, with: Data(String(format: "%05d", index).utf8)))
                }
                joined = parts
            }
            data = replacing(data, Data(expansion.token.utf8), with: joined)
        }
        return data
    }

    private static func hexDigit(_ byte: UInt8) -> UInt8? {
        switch byte {
        case UInt8(ascii: "0")...UInt8(ascii: "9"): byte - UInt8(ascii: "0")
        case UInt8(ascii: "a")...UInt8(ascii: "f"): byte - UInt8(ascii: "a") + 10
        case UInt8(ascii: "A")...UInt8(ascii: "F"): byte - UInt8(ascii: "A") + 10
        default: nil
        }
    }

    /// `count` copies of `unit` with `separator` between them, grown by doubling (a few dozen appends for a million).
    private static func repeated(_ unit: Data, separator: Data, count: Int) -> Data {
        guard count > 0 else { return Data() }
        let length = count * (unit.count + separator.count) - separator.count
        var result = unit + separator
        result.reserveCapacity(length + separator.count)
        while result.count < length {
            result.append(result.prefix(min(result.count, length - result.count)))
        }
        return result.prefix(length)
    }

    private static func replacing(_ data: Data, _ target: Data, with replacement: Data) -> Data {
        guard !target.isEmpty, var found = data.range(of: target) else { return data }
        var result = Data()
        result.reserveCapacity(data.count + replacement.count)
        var searchStart = data.startIndex
        while true {
            result.append(data[searchStart..<found.lowerBound])
            result.append(replacement)
            searchStart = found.upperBound
            guard let next = data.range(of: target, in: searchStart..<data.endIndex) else { break }
            found = next
        }
        result.append(data[searchStart...])
        return result
    }
}
