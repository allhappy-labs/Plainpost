import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccountProtocol

/// Reads Protocol/account-v1/fixtures/root-set-v1.json, the twin of
/// Services/PlainpostGo/protocol/account/root_set_vectors_test.go: either of two pinned roots signs a Central key
/// manifest, and the `plainpost.offline-root-set.v1` descriptor (design §2, §5).
final class RootSetVectorTests: XCTestCase {
    func testRootSetVectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "account-v1", file: "root-set-v1.json") { vector in
            guard case let .object(input) = vector.input, case let .string(op)? = input["op"] else { throw AccountProtocolError.malformedWire }
            let actual: ProtocolJSON
            switch op {
            case "verify-manifests": actual = try Self.verifyManifests(input)
            case "parse-root-set": actual = try Self.parseRootSet(input)
            default: throw AccountProtocolError.malformedWire
            }
            try vector.expectEqual(actual, vector.expect)
        }
        XCTAssertEqual(run.ran, 23)
        XCTAssertEqual(run.skipped, 0)
    }

    static let rejected = ProtocolJSON.object(["result": .string("rejected")])

    /// Accepted when the set is valid, every manifest verifies under the pinned root it names and one is valid at
    /// `now`; `current` is the highest valid then, `signers` each manifest's root in response order.
    private static func verifyManifests(_ input: [String: ProtocolJSON]) throws -> ProtocolJSON {
        guard case let .string(nowText)? = input["now"], let now = AccountWireCodec.parseTimestamp(nowText),
              let response = input["response"] else { throw AccountProtocolError.malformedWire }
        guard let set = try? rootSet(input["roots"]),
              let decoded = try? AccountWireCodec.decodeManifestResponse(response.data()),
              (try? set.authenticate(decoded)) != nil,
              let current = decoded.current(at: now)
        else { return rejected }
        return .object([
            "result": .string("accepted"),
            "current": .string(current.manifestVersion.wireValue),
            "signers": .array(decoded.all.map { .string($0.rootKeyID) }),
        ])
    }

    private static func parseRootSet(_ input: [String: ProtocolJSON]) throws -> ProtocolJSON {
        guard let descriptor = input["descriptor"], case let .bool(allowPending)? = input["allowPending"] else { throw AccountProtocolError.malformedWire }
        guard let parsed = try? AccountRootSet.parseDescriptor(descriptor.data(), allowPending: allowPending) else { return rejected }
        return .object([
            "result": .string("accepted"),
            "roots": .array(parsed.set.roots.map { .string($0.keyID) }),
            "pending": .integer(Int64(parsed.pending.count)),
        ])
    }

    /// A vector's `roots`: `[{rootKeyID, suite, publicKey}]`.
    static func rootSet(_ value: ProtocolJSON?) throws -> AccountRootSet {
        guard case let .array(items)? = value else { throw AccountProtocolError.malformedWire }
        return try AccountRootSet(items.map { item in
            guard case let .object(root) = item, case let .string(keyID)? = root["rootKeyID"], case let .string(suite)? = root["suite"],
                  case let .string(key)? = root["publicKey"] else { throw AccountProtocolError.malformedWire }
            return AccountPinnedRoot(keyID: keyID, suite: suite, publicKey: try AccountWireCodec.decodeBase64URL(key))
        })
    }
}
