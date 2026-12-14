import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
import XCTest

/// Reads Protocol/search-query-v1/fixtures/parse-v1.json through the bridge (P5-S2a): each case's query parsed by
/// the core's `ParseSearchQuery` on a test store's reader core, as the apps' search field asks it
/// (`CoreMailSearchService.parse`), with the case's now and zone. The expression, canonical query and tokens, or the
/// error, must equal what the Swift parser answered when the family was captured (deleted in P5-f; this is its only Swift reader).
final class CoreSearchQueryVectorTests: XCTestCase {
    private static let family = "search-query-v1"

    private struct Input: Decodable {
        let query: String
        let now: String
        let timeZone: String
    }

    func testVectorSearchQueryParseThroughTheCore() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent("core-search-query-\(UUID().uuidString)", isDirectory: true)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try SQLiteMailStore(path: directory.appendingPathComponent("mail.sqlite").path)
        try store.migrate()
        let file = "parse-v1.json"
        let run = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            let input = try vector.decodeInput(Input.self)
            let now = try SwiftCapturedVectors.date(input.now)
            let zone = try SwiftCapturedVectors.timeZone(input.timeZone)
            let service = CoreMailSearchService(store: store, now: { now }, timeZone: { zone })
            let actual: ProtocolJSON
            do {
                let parsed = try service.parse(input.query)
                actual = .object([
                    "expression": try Self.json(parsed.expression),
                    "canonicalQuery": .string(parsed.canonicalQuery),
                    "tokens": .array(parsed.tokens.map(Self.json)),
                ])
            } catch let error as MailSearchError {
                actual = .object(["error": Self.json(error)])
            }
            try SwiftCapturedVectors.check(actual, vector, family: Self.family, file: file)
        }
        XCTAssertEqual(run.ran, 133)
    }

    // MARK: - Output (the family's shape, as the Swift capture reader writes it)

    static func json(_ expression: MailSearchQueryExpression) throws -> ProtocolJSON {
        switch expression {
        case .matchAll:
            return .object(["matchAll": .bool(true)])
        case .term(let value, let prefix):
            return .object(["term": .string(value), "prefix": .bool(prefix)])
        case .phrase(let value):
            return .object(["phrase": .string(value)])
        case .field(let field, let value):
            return .object(["field": .string(field.rawValue), "expression": try json(value)])
        case .content(let filter):
            return .object(["content": .string(filter.rawValue)])
        case .state(let filter):
            return .object(["state": .string(filter.rawValue)])
        case .location(let filter):
            return .object(["location": .string(filter.rawValue)])
        case .date(let interval):
            return .object(["date": .object([
                "start": try interval.lowerBound.map { .string(try wholeSecond($0)) } ?? .null,
                "end": try interval.upperBound.map { .string(try wholeSecond($0)) } ?? .null,
            ])])
        case .all(let values):
            return .object(["all": .array(try values.map(json))])
        case .any(let values):
            return .object(["any": .array(try values.map(json))])
        case .not(let value):
            return .object(["not": try json(value)])
        }
    }

    private static func wholeSecond(_ date: Date) throws -> String {
        guard date.timeIntervalSince1970.rounded() == date.timeIntervalSince1970 else {
            throw SwiftCapturedVectors.Unreadable(description: "date bound \(date) has a fraction of a second")
        }
        return SwiftCapturedVectors.utc(date)
    }

    static func json(_ token: MailSearchPresentationToken) -> ProtocolJSON {
        .object(["kind": .string(token.kind.rawValue), "text": .string(token.text), "range": json(token.sourceRange)])
    }

    static func json(_ range: MailSearchTextRange) -> ProtocolJSON {
        .object(["start": .integer(Int64(range.location)), "length": .integer(Int64(range.length))])
    }

    static func json(_ error: MailSearchError) -> ProtocolJSON {
        var fields: [String: ProtocolJSON] = ["code": .string(error.code)]
        switch error {
        case .invalidQuery(let reason, let range):
            fields["reason"] = .string(reason)
            fields["range"] = range.map(json) ?? .null
        case .unsupportedField(let name, let range):
            fields["name"] = .string(name)
            fields["range"] = json(range)
        case .unsupportedValue(let field, let range):
            fields["field"] = .string(field)
            fields["range"] = json(range)
        case .requestTooLarge(let maximum):
            fields["maximum"] = .integer(Int64(maximum))
        case .invalidCursor, .staleCursor, .rebuilding, .unavailable, .cancelled:
            break
        }
        return .object(fields)
    }
}
