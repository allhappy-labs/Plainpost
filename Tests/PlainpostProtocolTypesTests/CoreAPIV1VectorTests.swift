import Foundation
import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest

/// Decodes each case of `Protocol/core-api-v1/fixtures/messages.json` into the generated core-api-v1 type it
/// names, re-encodes it and compares the JSON values. The Go twin is
/// `Services/PlainpostGo/core/api/vectors_test.go` (`TestVectorCoreAPIMessages`).
final class CoreAPIV1VectorTests: XCTestCase {
    private struct Input: Decodable { let type: String; let json: ProtocolJSON }
    private struct Expect: Decodable { let json: ProtocolJSON?; let rejected: Bool? }

    func testMessageVectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "core-api-v1", file: "messages.json") { vector in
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

    func testAPIVersionIsTheSchemasOnly() {
        XCTAssertEqual(CoreAPIV1.configApiVersionMinimum, 1)
        XCTAssertEqual(CoreAPIV1.configApiVersionMaximum, 1)
    }

    private static func roundTrip(_ type: String, _ json: ProtocolJSON) throws -> ProtocolJSON {
        switch type {
        case "Config": try roundTrip(CoreAPIV1.Config.self, json)
        case "RequestEnvelope": try roundTrip(CoreAPIV1.RequestEnvelope.self, json)
        case "ResponseEnvelope": try roundTrip(CoreAPIV1.ResponseEnvelope.self, json)
        case "EventEnvelope": try roundTrip(CoreAPIV1.EventEnvelope.self, json)
        case "HostRequest": try roundTrip(CoreAPIV1.HostRequest.self, json)
        case "HostResponse": try roundTrip(CoreAPIV1.HostResponse.self, json)
        case "MailRuleRecord": try roundTrip(CoreAPIV1.MailRuleRecord.self, json)
        default: throw ProtocolVectorError.failed(caseID: "-", underlying: "messages.json names a type this test doesn't map: \(type)")
        }
    }

    private static func roundTrip<T: Codable & Equatable>(_ type: T.Type, _ json: ProtocolJSON) throws -> ProtocolJSON {
        let value = try JSONDecoder().decode(T.self, from: json.data())
        let encoded = try JSONEncoder().encode(value)
        let again = try JSONDecoder().decode(T.self, from: encoded)
        guard again == value else { throw ProtocolVectorError.failed(caseID: "-", underlying: "\(T.self) changed on a second decode") }
        return try JSONDecoder().decode(ProtocolJSON.self, from: encoded)
    }
}
