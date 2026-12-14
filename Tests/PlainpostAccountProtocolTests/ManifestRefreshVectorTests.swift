import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccountProtocol

/// Reads Protocol/account-v1/fixtures/manifest-refresh-v1.json, the twin of
/// Services/PlainpostGo/protocol/account/manifest_refresh_vectors_test.go, from the apps' side (design §6, R1): the
/// Go core fetches, keeps and decides (`kept`, `outcome`, `reason`, `needsUpdate`); Swift reads the response the core
/// holds afterwards and authenticates it again under the roots it pins (`BootstrapKeyManifestStore.fromCore`). For
/// each case: the bundled manifest authenticates (else `rejected`), the held response (bundled, kept or fetched, per
/// the case's `source` and `outcome`) authenticates with the expected `current`, `expiresAt` and `valid`, and a body
/// the core refused as `invalid` doesn't authenticate here either.
final class ManifestRefreshVectorTests: XCTestCase {
    func testManifestRefreshVectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "account-v1", file: "manifest-refresh-v1.json") { vector in
            guard case let .object(input) = vector.input, case .string("refresh")? = input["op"],
                  case let .object(expect) = vector.expect else { throw AccountProtocolError.malformedWire }
            let checked: Set<String> = ["result", "current", "expiresAt", "valid"]
            try vector.expectEqual(try Self.held(input, expect: expect), .object(expect.filter { checked.contains($0.key) }))
            if case .string("invalid")? = expect["reason"] {
                let set = try RootSetVectorTests.rootSet(input["roots"])
                let body = try Self.body(try XCTUnwrap(input["fetched"]))
                let refused = (try? set.authenticate(try AccountWireCodec.decodeManifestResponse(body))) == nil
                try vector.expectEqual(refused, true, "fetched body refused")
            }
        }
        XCTAssertEqual(run.ran, 27)
        XCTAssertEqual(run.skipped, 0)
    }

    private static func held(_ input: [String: ProtocolJSON], expect: [String: ProtocolJSON]) throws -> ProtocolJSON {
        guard case let .string(nowText)? = input["now"], let now = AccountWireCodec.parseTimestamp(nowText),
              let bundledJSON = input["bundled"] else { throw AccountProtocolError.malformedWire }
        let set = try RootSetVectorTests.rootSet(input["roots"])
        guard let bundled = try? AccountWireCodec.decodeManifest(bundledJSON.data()), (try? set.authenticate(bundled)) != nil else {
            return RootSetVectorTests.rejected
        }
        let response: AccountBootstrapManifestResponse
        switch (expect["source"], expect["outcome"]) {
        case (.string("bundled")?, _):
            response = try AccountBootstrapManifestResponse(current: bundled, overlap: [])
        case (.string("central")?, .string("adopted")?):
            response = try AccountWireCodec.decodeManifestResponse(try body(try XCTUnwrap(input["fetched"])))
        case (.string("central")?, _):
            response = try AccountWireCodec.decodeManifestResponse(try XCTUnwrap(input["kept"]).data())
        default:
            throw AccountProtocolError.malformedWire
        }
        try set.authenticate(response)
        return .object([
            "result": .string("ok"),
            "current": .string(response.current.manifestVersion.wireValue),
            "expiresAt": .string(response.current.expiresAt),
            "valid": .bool(response.current.isValid(at: now)),
        ])
    }

    /// A fetched body: a response object, or (a string) the body's exact text.
    private static func body(_ value: ProtocolJSON) throws -> Data {
        if case let .string(text) = value { return Data(text.utf8) }
        return try value.data()
    }
}
