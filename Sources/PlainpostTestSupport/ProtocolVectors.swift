import Foundation

// Reader for the shared behaviour vectors under `Protocol/<family>/fixtures/` (Spec E, E1):
//
//   { "kind": "<family>.vectors", "schemaVersion": 1, "description": "…", "source": "go | swift | spec",
//     "cases": [ { "id": "stable-kebab-id", "doc": "…", "input": {…}, "expect": {…}, "pending": "A-5"? } ] }
//
// `pending` is a string (both sides skip the case) or `{"go": "…", "swift": "…"}` naming at least one side (only those
// sides skip it). Loading refuses an empty pending, an unknown envelope or case key, and an integer outside the Int64
// range anywhere in a case (rather than let it round through Double), exactly as the Go reader does.
//
// The Go twin is `Services/PlainpostGo/internal/contracttest`; `Protocol/validate-vectors.mjs` checks the
// files against `Protocol/<family>/vectors.schema.json`. This target is linked by app executables too, so it
// never imports XCTest or Testing: failures are thrown errors that name the case id, which an XCTest
// `throws` test (or a Swift Testing test) reports as the failure.
//
//     func testVectors() throws {
//         let run = try ProtocolVectors.forEachCase(family: "snooze-v1", file: "payload-v1.json") { vector in
//             let input = try vector.decodeInput(SnoozeInput.self)
//             try vector.expectEqual(decide(input), try vector.decodeExpect(SnoozeExpect.self))
//         }
//         XCTAssertGreaterThan(run.ran, 0)
//     }

/// Any JSON value, as read from a vector file. Integers stay integers so they re-encode unchanged.
public enum ProtocolJSON: Codable, Hashable, Sendable {
    case null
    case bool(Bool)
    case integer(Int64)
    case number(Double)
    case string(String)
    case array([ProtocolJSON])
    case object([String: ProtocolJSON])

    public init(from decoder: Decoder) throws {
        let container = try decoder.singleValueContainer()
        if container.decodeNil() { self = .null }
        else if let value = try? container.decode(Bool.self) { self = .bool(value) }
        else if let value = try? container.decode(Int64.self) { self = .integer(value) }
        else if let value = try? container.decode(Double.self) {
            // A whole number that didn't decode as Int64 and is too big for a Double to hold exactly (2^53 or more) has
            // been rounded, or is outside Int64; refuse it (the Go reader does too).
            if value == value.rounded(.towardZero), abs(value) >= 0x1p53 {
                throw DecodingError.dataCorruptedError(in: container, debugDescription: "integer \(value) is outside the Int64 range")
            }
            self = .number(value)
        }
        else if let value = try? container.decode(String.self) { self = .string(value) }
        else {
            // Not `try?`: an element's own error (an out-of-range integer) must surface, not read as "not an array".
            do { self = .array(try container.decode([ProtocolJSON].self)) } catch DecodingError.typeMismatch {
                self = .object(try container.decode([String: ProtocolJSON].self))
            }
        }
    }

    public func encode(to encoder: Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .null: try container.encodeNil()
        case .bool(let value): try container.encode(value)
        case .integer(let value): try container.encode(value)
        case .number(let value): try container.encode(value)
        case .string(let value): try container.encode(value)
        case .array(let value): try container.encode(value)
        case .object(let value): try container.encode(value)
        }
    }

    /// The value as JSON bytes with sorted keys, for a decoder that takes `Data`.
    public func data() throws -> Data {
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(self)
    }

    /// Decodes the value as `type` through a plain `JSONDecoder`.
    public func decode<T: Decodable>(_ type: T.Type, using decoder: JSONDecoder = JSONDecoder()) throws -> T {
        try decoder.decode(type, from: data())
    }
}

/// One vector file: the E1 envelope.
public struct ProtocolVectorFile: Decodable, Sendable {
    public let kind: String
    public let schemaVersion: Int
    public let description: String
    public let source: String
    public let cases: [ProtocolVectorCase]
    /// `<family>/fixtures/<file>`, set by `ProtocolVectors.load`.
    public internal(set) var location: String = ""

    private enum CodingKeys: String, CodingKey, CaseIterable { case kind, schemaVersion, description, source, cases }

    public init(from decoder: Decoder) throws {
        try ProtocolVectorKeys.rejectUnknown(in: decoder, allowed: CodingKeys.allCases.map(\.rawValue), what: "envelope")
        let container = try decoder.container(keyedBy: CodingKeys.self)
        kind = try container.decode(String.self, forKey: .kind)
        schemaVersion = try container.decode(Int.self, forKey: .schemaVersion)
        description = try container.decode(String.self, forKey: .description)
        source = try container.decode(String.self, forKey: .source)
        cases = try container.decode([ProtocolVectorCase].self, forKey: .cases)
    }
}

/// A case's `pending`: what each side waits on before it meets the case (`nil`: that side meets it).
public struct ProtocolVectorPending: Decodable, Sendable, Equatable {
    public let go: String?
    public let swift: String?

    public init(go: String?, swift: String?) {
        self.go = go
        self.swift = swift
    }

    private enum CodingKeys: String, CodingKey, CaseIterable { case go, swift }

    /// `"A-5"` (both sides) or `{"go": "A-5"}` / `{"swift": "A-5"}` / both. An empty string, null, an empty object,
    /// an unknown side or an empty side's reason is refused.
    public init(from decoder: Decoder) throws {
        if let both = try? decoder.singleValueContainer().decode(String.self) {
            guard !both.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else {
                throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath, debugDescription: "pending is empty"))
            }
            go = both
            swift = both
            return
        }
        try ProtocolVectorKeys.rejectUnknown(in: decoder, allowed: CodingKeys.allCases.map(\.rawValue), what: "pending")
        let container = try decoder.container(keyedBy: CodingKeys.self)
        go = try container.decodeIfPresent(String.self, forKey: .go)
        swift = try container.decodeIfPresent(String.self, forKey: .swift)
        guard go != nil || swift != nil else {
            throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath, debugDescription: "pending names no side"))
        }
        for (side, reason) in [("go", go), ("swift", swift)] where reason?.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty == true {
            throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath, debugDescription: "pending.\(side) is empty"))
        }
    }
}

/// Refuses keys a vector file doesn't define, as Go's `DisallowUnknownFields` does, so a typo can't hide a field.
enum ProtocolVectorKeys {
    private struct Key: CodingKey {
        let stringValue: String
        var intValue: Int? { nil }
        init(stringValue: String) { self.stringValue = stringValue }
        init?(intValue: Int) { nil }
    }

    static func rejectUnknown(in decoder: Decoder, allowed: [String], what: String) throws {
        let unknown = try decoder.container(keyedBy: Key.self).allKeys.map(\.stringValue).filter { !allowed.contains($0) }.sorted()
        guard unknown.isEmpty else {
            throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath, debugDescription: "\(what) has unknown key(s) \(unknown.joined(separator: ", "))"))
        }
    }
}

/// One case of a vector file.
public struct ProtocolVectorCase: Decodable, Sendable, CustomStringConvertible {
    public let id: String
    public let doc: String
    public let input: ProtocolJSON
    public let expect: ProtocolJSON
    /// Set when a side doesn't meet the case yet (for example `"A-5"`, the Spec A phase that fixes it), per side.
    public let pending: ProtocolVectorPending?

    /// What this side, Swift, waits on; `forEachCase` skips the case when it's set. A case pending on Go only runs.
    public var pendingOnSwift: String? { pending?.swift }

    public var description: String { id }

    public init(id: String, doc: String, input: ProtocolJSON, expect: ProtocolJSON, pending: ProtocolVectorPending? = nil) {
        self.id = id
        self.doc = doc
        self.input = input
        self.expect = expect
        self.pending = pending
    }

    private enum CodingKeys: String, CodingKey, CaseIterable { case id, doc, input, expect, pending }

    public init(from decoder: Decoder) throws {
        try ProtocolVectorKeys.rejectUnknown(in: decoder, allowed: CodingKeys.allCases.map(\.rawValue), what: "case")
        let container = try decoder.container(keyedBy: CodingKeys.self)
        id = try container.decode(String.self, forKey: .id)
        doc = try container.decode(String.self, forKey: .doc)
        input = try container.decode(ProtocolJSON.self, forKey: .input)
        expect = try container.decode(ProtocolJSON.self, forKey: .expect)
        // `decode`, not `decodeIfPresent`: a present `"pending": null` is refused, not read as "not pending".
        pending = try container.contains(.pending) ? container.decode(ProtocolVectorPending.self, forKey: .pending) : nil
    }

    public func decodeInput<T: Decodable>(_ type: T.Type, using decoder: JSONDecoder = JSONDecoder()) throws -> T {
        do { return try input.decode(type, using: decoder) } catch { throw ProtocolVectorError.decode(caseID: id, part: "input", underlying: "\(error)") }
    }

    public func decodeExpect<T: Decodable>(_ type: T.Type, using decoder: JSONDecoder = JSONDecoder()) throws -> T {
        do { return try expect.decode(type, using: decoder) } catch { throw ProtocolVectorError.decode(caseID: id, part: "expect", underlying: "\(error)") }
    }

    /// Throws a mismatch naming this case when `actual != expected`.
    public func expectEqual<T: Equatable>(_ actual: T, _ expected: T, _ what: String = "result") throws {
        guard actual != expected else { return }
        throw ProtocolVectorError.mismatch(caseID: id, what: what, actual: String(describing: actual), expected: String(describing: expected))
    }
}

/// What a reader ran: cases checked, and cases skipped because they're `pending`.
public struct ProtocolVectorRun: Sendable, Equatable {
    public let ran: Int
    public let skipped: Int
    public let pendingIDs: [String]

    public init(ran: Int, skipped: Int, pendingIDs: [String]) {
        self.ran = ran
        self.skipped = skipped
        self.pendingIDs = pendingIDs
    }
}

public enum ProtocolVectorError: Error, CustomStringConvertible, Equatable {
    case envelope(location: String, problem: String)
    case decode(caseID: String, part: String, underlying: String)
    case mismatch(caseID: String, what: String, actual: String, expected: String)
    case failed(caseID: String, underlying: String)
    /// Every failing case of one `forEachCase` run, so one bad case doesn't hide the rest.
    case cases(location: String, failures: [ProtocolVectorError])

    public var description: String {
        switch self {
        case let .envelope(location, problem): return "\(location): \(problem)"
        case let .decode(id, part, underlying): return "[\(id)] can't decode \(part): \(underlying)"
        case let .mismatch(id, what, actual, expected): return "[\(id)] \(what): got \(actual), want \(expected)"
        case let .failed(id, underlying): return "[\(id)] \(underlying)"
        case let .cases(location, failures):
            return "\(location): \(failures.count) case(s) failed\n" + failures.map { "  \($0)" }.joined(separator: "\n")
        }
    }

    /// The case id this error names, if any.
    public var caseID: String? {
        switch self {
        case .envelope, .cases: return nil
        case let .decode(id, _, _), let .mismatch(id, _, _, _), let .failed(id, _): return id
        }
    }
}

public enum ProtocolVectors {
    /// The repository's `Protocol/` directory, found from this file's path (also on the iOS simulator, where
    /// `Scripts/test-shared-ios.sh` builds from a staged copy of the tree).
    public static var protocolDirectory: URL {
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent() // PlainpostTestSupport
            .deletingLastPathComponent() // Sources
            .deletingLastPathComponent() // repo root
            .appendingPathComponent("Protocol", isDirectory: true)
    }

    public static func url(family: String, file: String) -> URL {
        protocolDirectory.appendingPathComponent(family, isDirectory: true)
            .appendingPathComponent("fixtures", isDirectory: true)
            .appendingPathComponent(file)
    }

    /// Reads and checks one vector file: its kind is `<family>.vectors`, schemaVersion 1, and every case id is
    /// non-empty and unique.
    public static func load(family: String, file: String) throws -> ProtocolVectorFile {
        let location = "\(family)/fixtures/\(file)"
        let data: Data
        do { data = try Data(contentsOf: url(family: family, file: file)) } catch {
            throw ProtocolVectorError.envelope(location: location, problem: "can't read: \(error)")
        }
        return try parse(data, family: family, location: location)
    }

    /// Checks one vector file's bytes as `load` does; `location` names it in errors. The harness self-test
    /// (contract-harness-v1/fixtures/loader-v1.json) feeds it documents directly.
    public static func parse(_ data: Data, family: String, location: String) throws -> ProtocolVectorFile {
        var vectors: ProtocolVectorFile
        do { vectors = try JSONDecoder().decode(ProtocolVectorFile.self, from: data) } catch {
            throw ProtocolVectorError.envelope(location: location, problem: "not an E1 vector envelope: \(error)")
        }
        vectors.location = location
        guard vectors.kind == "\(family).vectors" else {
            throw ProtocolVectorError.envelope(location: location, problem: "kind is \"\(vectors.kind)\", want \"\(family).vectors\"")
        }
        guard vectors.schemaVersion == 1 else {
            throw ProtocolVectorError.envelope(location: location, problem: "schemaVersion \(vectors.schemaVersion) is not 1")
        }
        guard ["go", "swift", "spec"].contains(vectors.source) else {
            throw ProtocolVectorError.envelope(location: location, problem: "source \"\(vectors.source)\" is not go, swift or spec")
        }
        guard !vectors.cases.isEmpty else {
            throw ProtocolVectorError.envelope(location: location, problem: "no cases")
        }
        var seen = Set<String>()
        for vector in vectors.cases {
            guard !vector.id.isEmpty else { throw ProtocolVectorError.envelope(location: location, problem: "a case has an empty id") }
            guard seen.insert(vector.id).inserted else {
                throw ProtocolVectorError.envelope(location: location, problem: "duplicate case id \"\(vector.id)\"")
            }
        }
        return vectors
    }

    /// The cases a Swift reader should run (those pending on Swift left out), e.g. for a Swift Testing `arguments:` list.
    public static func runnableCases(family: String, file: String) throws -> [ProtocolVectorCase] {
        try load(family: family, file: file).cases.filter { $0.pendingOnSwift == nil }
    }

    /// Runs `body` for every case that isn't pending on Swift. A case fails by throwing; every failure is collected and
    /// thrown at the end as one `ProtocolVectorError.cases` naming each failing case id.
    @discardableResult
    public static func forEachCase(
        family: String,
        file: String,
        _ body: (ProtocolVectorCase) throws -> Void
    ) throws -> ProtocolVectorRun {
        let vectors = try load(family: family, file: file)
        var failures: [ProtocolVectorError] = []
        var ran = 0
        var pendingIDs: [String] = []
        for vector in vectors.cases {
            if vector.pendingOnSwift != nil {
                pendingIDs.append(vector.id)
                continue
            }
            ran += 1
            do {
                try body(vector)
            } catch let error as ProtocolVectorError where error.caseID == vector.id {
                failures.append(error)
            } catch {
                failures.append(.failed(caseID: vector.id, underlying: "\(error)"))
            }
        }
        if !failures.isEmpty {
            throw ProtocolVectorError.cases(location: vectors.location, failures: failures)
        }
        return ProtocolVectorRun(ran: ran, skipped: pendingIDs.count, pendingIDs: pendingIDs)
    }
}
