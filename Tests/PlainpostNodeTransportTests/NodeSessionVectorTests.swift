import CryptoKit
import Foundation
import XCTest
@testable import PlainpostNodeTransport

final class NodeSessionVectorTests: XCTestCase {
    // This catches transcript field reordering or a platform-specific integer
    // encoding before a request can be signed on a client.
    func testSessionV1VectorMatchesGo() throws {
        let fixture = try NodeSessionFixture.load()
        XCTAssertEqual(try NodeSessionTranscript.request(fixture.request), fixture.requestTranscript)
        XCTAssertEqual(Data(SHA256.hash(data: fixture.requestTranscript)), fixture.requestDigest)
        XCTAssertEqual(Data(SHA256.hash(data: fixture.requestBody)), fixture.request.bodySHA256)
    }

    func testSessionV1RejectsOutOfContractValues() throws {
        let fixture = try NodeSessionFixture.load()
        XCTAssertThrowsError(try SignedRequestV1(accountID: fixture.request.accountID, clientID: fixture.request.clientID, nodeID: fixture.request.nodeID, trustEpoch: fixture.request.trustEpoch, audience: fixture.request.audience, sequence: 0, method: fixture.request.method, path: fixture.request.path, bodySHA256: fixture.request.bodySHA256, issuedAt: fixture.request.issuedAt, signature: fixture.request.signature))
        XCTAssertEqual(NodeSessionLimits.maximumRequestBodyBytes, 1_048_576)
    }

    func testSessionV1RequestTranscriptExcludesEnvelopeSignature() throws {
        let fixture = try NodeSessionFixture.load()
        var signature = fixture.request.signature
        signature[signature.startIndex] ^= 0xff
        let altered = try SignedRequestV1(accountID: fixture.request.accountID, clientID: fixture.request.clientID, nodeID: fixture.request.nodeID, trustEpoch: fixture.request.trustEpoch, audience: fixture.request.audience, sequence: fixture.request.sequence, method: fixture.request.method, path: fixture.request.path, bodySHA256: fixture.request.bodySHA256, issuedAt: fixture.request.issuedAt, signature: signature)
        XCTAssertEqual(try NodeSessionTranscript.request(fixture.request), try NodeSessionTranscript.request(altered))
    }

    func testSessionV1AcceptanceCorpus() throws {
        let fixture = try NodeSessionFixture.load(), corpus = try acceptanceCorpus()
        for item in try XCTUnwrap(corpus["requestCases"] as? [[String: Any]]) {
            let field: String = try fixtureValue(item, "field"), raw: String = try fixtureValue(item, "value"), accepted: Bool = try fixtureValue(item, "accepted")
            let name: String = try fixtureValue(item, "name")
            var accountID = fixture.request.accountID, sequence = fixture.request.sequence, method = fixture.request.method, audience = fixture.request.audience, path = fixture.request.path, issuedAt = fixture.request.issuedAt
            switch field { case "accountID": accountID = raw; case "sequence": sequence = UInt64(raw) ?? 0; case "method": method = raw; case "audience": audience = raw; case "path": path = raw; case "issuedAt": issuedAt = raw; default: XCTFail("unknown field \(field)"); continue }
            let outcome = Result { try SignedRequestV1(accountID: accountID, clientID: fixture.request.clientID, nodeID: fixture.request.nodeID, trustEpoch: fixture.request.trustEpoch, audience: audience, sequence: sequence, method: method, path: path, bodySHA256: fixture.request.bodySHA256, issuedAt: issuedAt, signature: fixture.request.signature) }
            XCTAssertEqual(didSucceed(outcome), accepted, name)
        }
        for item in try XCTUnwrap(corpus["bodyCases"] as? [[String: Any]]) {
            let unit: String = try fixtureValue(item, "unit"), repeatCount: Int = try fixtureValue(item, "repeat"), accepted: Bool = try fixtureValue(item, "accepted")
            let name: String = try fixtureValue(item, "name")
            XCTAssertEqual(didSucceed(Result { try NodeSessionWire.validateRequestBody(Data(String(repeating: unit, count: repeatCount).utf8)) }), accepted, name)
        }
    }

}

private func acceptanceCorpus() throws -> [String: Any] {
    let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/node-session-v1/fixtures/acceptance-v1.json")
    return try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(contentsOf: root)) as? [String: Any])
}

private func fixtureValue<T>(_ object: [String: Any], _ key: String) throws -> T { guard let result = object[key] as? T else { throw AcceptanceError.invalid }; return result }
private func didSucceed<Success>(_ result: Result<Success, Error>) -> Bool { if case .success = result { return true }; return false }
private enum AcceptanceError: Error { case invalid }

private struct NodeSessionFixture {
    let request: SignedRequestV1
    let requestBody: Data
    let requestTranscript, requestDigest: Data

    static func load() throws -> Self {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/node-session-v1/fixtures/session-v1.json")
        let object = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(contentsOf: root)) as? [String: Any])
        // The Node writes this fixture; its Central activation parts are no longer read here.
        guard Set(["kind", "schemaVersion", "request", "requestBodyUTF8", "requestBodyLimit", "requestTranscript", "requestDigest"]).isSubset(of: object.keys) else { throw FixtureError.invalid }
        guard object["kind"] as? String == "node-session-v1.fixture", object["schemaVersion"] as? Int == 1, object["requestBodyLimit"] as? Int == NodeSessionLimits.maximumRequestBodyBytes else { throw FixtureError.invalid }
        let requestObject = try XCTUnwrap(object["request"] as? [String: Any]); try exact(requestObject, ["kind", "accountID", "clientID", "nodeID", "trustEpoch", "audience", "sequence", "method", "path", "bodySHA256", "issuedAt", "signature"])
        let requestBody = Data((try value(object, "requestBodyUTF8") as String).utf8)
        guard requestBody.count <= NodeSessionLimits.maximumRequestBodyBytes else { throw FixtureError.invalid }
        return try Self(request: SignedRequestV1(accountID: try value(requestObject, "accountID"), clientID: try value(requestObject, "clientID"), nodeID: try value(requestObject, "nodeID"), trustEpoch: try positive(requestObject, "trustEpoch"), audience: try value(requestObject, "audience"), sequence: try positive(requestObject, "sequence"), method: try value(requestObject, "method"), path: try value(requestObject, "path"), bodySHA256: decode(requestObject, "bodySHA256"), issuedAt: try value(requestObject, "issuedAt"), signature: decode(requestObject, "signature")), requestBody: requestBody, requestTranscript: decode(object, "requestTranscript"), requestDigest: decode(object, "requestDigest"))
    }
    private static func exact(_ value: [String: Any], _ wanted: [String]) throws { guard Set(value.keys) == Set(wanted) else { throw FixtureError.invalid } }
    private static func value<T>(_ value: [String: Any], _ key: String) throws -> T { guard let result = value[key] as? T else { throw FixtureError.invalid }; return result }
    private static func positive(_ value: [String: Any], _ key: String) throws -> UInt64 { guard let raw: String = try self.value(value, key), let result = UInt64(raw), result > 0, String(result) == raw else { throw FixtureError.invalid }; return result }
    private static func decode(_ value: [String: Any], _ key: String) -> Data { try! NodeSessionWire.decodeBase64URL(try! self.value(value, key) as String) }
    private enum FixtureError: Error { case invalid }
}
