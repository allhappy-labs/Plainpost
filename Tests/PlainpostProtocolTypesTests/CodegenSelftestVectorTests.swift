import Foundation
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// Decodes each case of `Protocol/codegen-selftest-v1/fixtures/roundtrip.json` into the generated type it names,
/// re-encodes it and compares the JSON values. The Go twin is
/// `Services/PlainpostGo/protocol/gen/codegenselftest/roundtrip_test.go` (`TestVectorCodegenSelftest`).
final class CodegenSelftestVectorTests: XCTestCase {
    private struct Input: Decodable { let type: String; let json: ProtocolJSON }
    private struct Expect: Decodable { let json: ProtocolJSON?; let rejected: Bool? }

    func testRoundTripVectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "codegen-selftest-v1", file: "roundtrip.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            let encoded: ProtocolJSON
            do {
                encoded = try Self.roundTrip(input.type, input.json)
            } catch {
                if expect.rejected == true { return }
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "decode failed: \(error)")
            }
            guard let want = expect.json else {
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "decoded, want an error; re-encoded \(encoded)")
            }
            try vector.expectEqual(encoded, want, "re-encoded JSON")
        }
        XCTAssertGreaterThan(run.ran, 0)
    }

    private static func roundTrip(_ type: String, _ json: ProtocolJSON) throws -> ProtocolJSON {
        switch type {
        case "Envelope": return try roundTrip(CodegenSelftest.Envelope.self, json)
        case "Shape": return try roundTrip(CodegenSelftest.Shape.self, json)
        case "Priority": return try roundTrip(CodegenSelftest.Priority.self, json)
        case "Status": return try roundTrip(CodegenSelftest.Status.self, json)
        case "Address": return try roundTrip(CodegenSelftest.Address.self, json)
        case "Keywords": return try roundTrip(CodegenSelftest.Keywords.self, json)
        case "Notice": return try roundTrip(CodegenSelftest.Notice.self, json)
        case "Perform": return try roundTrip(CodegenSelftest.Perform.self, json)
        default: throw ProtocolVectorError.failed(caseID: "-", underlying: "roundtrip.json names a type this test doesn't map: \(type)")
        }
    }

    /// Decode, re-encode, and check the value survives a second decode unchanged (Equatable).
    private static func roundTrip<T: Codable & Equatable>(_ type: T.Type, _ json: ProtocolJSON) throws -> ProtocolJSON {
        let value = try JSONDecoder().decode(T.self, from: json.data())
        let encoded = try JSONEncoder().encode(value)
        let again = try JSONDecoder().decode(T.self, from: encoded)
        guard again == value else { throw ProtocolVectorError.failed(caseID: "-", underlying: "\(T.self) changed on a second decode") }
        return try JSONDecoder().decode(ProtocolJSON.self, from: encoded)
    }

    /// `catalog.json`: the action catalogue generated from `actions.schema.json`'s `x-plainpost-action` annotations.
    /// The Go twin is `TestVectorCodegenSelftestCatalog`.
    func testCatalogVectors() throws {
        struct Expect: Decodable { let entries: ProtocolJSON }
        let run = try ProtocolVectors.forEachCase(family: "codegen-selftest-v1", file: "catalog.json") { vector in
            let expect = try vector.decodeExpect(Expect.self)
            let encoded = try JSONDecoder().decode(ProtocolJSON.self, from: JSONEncoder().encode(CodegenSelftestActions.catalog))
            try vector.expectEqual(encoded, expect.entries, "encoded catalog")
            let decoded = try JSONDecoder().decode([CodegenSelftestActions.ActionCatalogEntry].self, from: expect.entries.data())
            try vector.expectEqual(decoded, CodegenSelftestActions.catalog, "decoded entries")
        }
        XCTAssertGreaterThan(run.ran, 0)
    }

    func testForwardCompatibleUnionKeepsUnknownKind() throws {
        let notice = try JSONDecoder().decode(CodegenSelftest.Notice.self, from: Data(#"{"kind": "poll", "question": "Lunch?", "n": 2}"#.utf8))
        XCTAssertEqual(notice, .unknown(kind: "poll", raw: .object(["kind": .string("poll"), "question": .string("Lunch?"), "n": .integer(2)])))
        let known = try JSONDecoder().decode(CodegenSelftest.Notice.self, from: Data(#"{"kind": "mention", "by": {"mailbox": "ann@example.com"}}"#.utf8))
        XCTAssertEqual(known, .mention(CodegenSelftest.Mention(by: CodegenSelftest.Address(mailbox: "ann@example.com"))))
    }

    func testCrossFamilyReferenceUsesTheOtherFamilysType() {
        let perform = CodegenSelftest.Perform(action: .mailArchive(CodegenSelftestActions.Archive(messageIDs: ["m1"])))
        XCTAssertEqual(perform.action, .mailArchive(CodegenSelftestActions.Archive(messageIDs: ["m1"])))
        XCTAssertEqual(CodegenSelftestActions.catalog.map(\.id), ["mail.archive", "read.message", "draft.send", "draft.create", "mail.erase", "ui.search"])
    }

    func testForwardCompatibleEnumKeepsUnknownValues() {
        XCTAssertEqual(CodegenSelftest.Priority(rawValue: "high"), .high)
        XCTAssertEqual(CodegenSelftest.Priority(rawValue: "urgent"), .unknown("urgent"))
        XCTAssertEqual(CodegenSelftest.Priority.unknown("urgent").rawValue, "urgent")
        XCTAssertEqual(CodegenSelftest.Priority.knownCases.map(\.rawValue), CodegenSelftest.priorityValues)
    }

    func testClosedEnumsAndBoundsMatchTheSchema() {
        XCTAssertEqual(CodegenSelftest.Status.allCases.map(\.rawValue), CodegenSelftest.statusValues)
        XCTAssertEqual(CodegenSelftest.EnvelopeMode.ifNoReply.rawValue, "if_no_reply")
        XCTAssertEqual(CodegenSelftest.envelopeRetryAttemptsMaximum, 10)
        XCTAssertEqual(CodegenSelftest.labelMaxUTF8Bytes, 128)
        XCTAssertEqual(CodegenSelftest.Envelope.kind, "codegen_selftest.envelope")
    }

    /// `x-plainpost-admission` becomes the channel's table, keyed by the request's wire kind.
    func testAdmissionAnnotationsBecomeTheChannelTable() {
        XCTAssertEqual(CodegenSelftest.appAdmission, ["circle": .call, "rectangle": .submit, "triangle": .call])
        XCTAssertEqual(CodegenSelftest.cliAdmission, ["circle": .call], "the CLI's opt-in, in the app's mode")
    }
}
