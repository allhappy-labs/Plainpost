import Foundation
import CryptoKit
import XCTest
@testable import PlainpostAccountProtocol

final class AccountCodecTests: XCTestCase {

    func testPositiveUInt64AcceptsMaximumAndRejectsNonCanonicalValues() throws {
        XCTAssertEqual(try PositiveUInt64(wire: "18446744073709551615").value, UInt64.max)
        for invalid in ["0", "01", "+1", " 1", "18446744073709551616", "1.0", ""] {
            XCTAssertThrowsError(try PositiveUInt64(wire: invalid), invalid)
        }
    }

    func testAccountTrustEpochIsAComparableSingleValueWireWrapper() throws {
        let epoch = AccountTrustEpoch(rawValue: try PositiveUInt64(7))
        XCTAssertLessThan(try AccountTrustEpoch(rawValue: PositiveUInt64(6)), epoch)

        let wire = try JSONEncoder().encode(epoch)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self), "\"7\"")
        XCTAssertEqual(try JSONDecoder().decode(AccountTrustEpoch.self, from: wire), epoch)
    }

    func testNominalIdentifiersCannotBypassCanonicalValidationThroughRawRepresentable() throws {
        XCTAssertNil(PlainpostAccountID(rawValue: "not-a-uuid"))
        XCTAssertNil(AccountDeviceID(rawValue: "00112233-4455-6677-8899-AABBCCDDEEFF"))
        XCTAssertEqual(PlainpostAccountID(rawValue: "00112233-4455-6677-8899-aabbccddeeff")?.rawValue, "00112233-4455-6677-8899-aabbccddeeff")
    }

    func testCanonicalBase64URLRejectsPaddingAndNonCanonicalEncodings() throws {
        XCTAssertEqual(try AccountWireCodec.decodeBase64URL("AA", exactBytes: 1), Data([0]))
        for invalid in ["AA=", "AA\n", "AB", "A"] {
            XCTAssertThrowsError(try AccountWireCodec.decodeBase64URL(invalid, exactBytes: 1), invalid)
        }
    }

    func testManifestAllowsOmittedOptionalPredecessorButRejectsUnknownFields() throws {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/account-v1/fixtures/central-bootstrap-manifest-v1.json")
        var manifest = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any])
        manifest.removeValue(forKey: "previousManifestDigest")
        XCTAssertNoThrow(try AccountWireCodec.decodeManifest(JSONSerialization.data(withJSONObject: manifest)))
        manifest["attacker"] = true
        XCTAssertThrowsError(try AccountWireCodec.decodeManifest(JSONSerialization.data(withJSONObject: manifest)))
    }

    func testManifestEncoderPreservesNullPredecessorForCrossLanguageCanonicalization() throws {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/account-v1/fixtures/central-bootstrap-manifest-test-v1.json")
        let manifest = try AccountWireCodec.decodeManifest(Data(contentsOf: url))

        let encoded = try AccountWireCodec.encodeManifest(manifest)
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: encoded) as? [String: Any])

        XCTAssertTrue(object["previousManifestDigest"] is NSNull)
    }

    func testManifestResponseIsClosedAndLimitsOverlapToFour() throws {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/account-v1/fixtures/central-bootstrap-manifest-v1.json")
        let manifest = try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any])
        let response: [String: Any] = [
            "kind": "central.bootstrap-key-manifest-response.v1",
            "current": manifest,
            "overlap": [],
        ]
        XCTAssertEqual(try AccountWireCodec.decodeManifestResponse(try JSONSerialization.data(withJSONObject: response)).all.count, 1)

        var oversized = response
        oversized["overlap"] = Array(repeating: manifest, count: 5)
        XCTAssertThrowsError(try AccountWireCodec.decodeManifestResponse(try JSONSerialization.data(withJSONObject: oversized)))

        var extra = response
        extra["unexpected"] = true
        XCTAssertThrowsError(try AccountWireCodec.decodeManifestResponse(try JSONSerialization.data(withJSONObject: extra)))
    }

    func testPublicKeyModelsRejectOffCurveAndFieldOutOfRangeSEC1Points() throws {
        let validSigning = P256.Signing.PrivateKey().publicKey.x963Representation
        let validAgreement = P256.KeyAgreement.PrivateKey().publicKey.x963Representation
        let offCurve = Data([0x04]) + Data(repeating: 0, count: 64)
        let fieldPrime = try XCTUnwrap(Data(hexPoint: "FFFFFFFF00000001000000000000000000000000FFFFFFFFFFFFFFFFFFFFFFFF"))
        let fieldOutOfRange = Data([0x04]) + fieldPrime + Data(repeating: 0, count: 31) + Data([1])

        XCTAssertThrowsError(try AccountPublicKeyBundle(signingKey: offCurve, agreementKey: validAgreement))
        XCTAssertThrowsError(try AccountPublicKeyBundle(signingKey: validSigning, agreementKey: fieldOutOfRange))
    }

    func testBootstrapManifestKeysRejectOffCurveAndFieldOutOfRangeSEC1Points() throws {
        let validKey = P256.Signing.PrivateKey().publicKey.x963Representation
        let offCurve = Data([0x04]) + Data(repeating: 0, count: 64)
        let fieldPrime = try XCTUnwrap(Data(hexPoint: "FFFFFFFF00000001000000000000000000000000FFFFFFFFFFFFFFFFFFFFFFFF"))
        let fieldOutOfRange = Data([0x04]) + fieldPrime + Data(repeating: 0, count: 31) + Data([1])

        XCTAssertNoThrow(try AccountBootstrapKey(keyID: "bootstrap-2026-08", purpose: .bootstrapChallenge, publicKey: validKey, notBefore: "2026-08-04T00:00:00Z", expiresAt: "2027-08-04T00:00:00Z", status: .active))
        XCTAssertThrowsError(try AccountBootstrapKey(keyID: "bootstrap-2026-08", purpose: .bootstrapChallenge, publicKey: offCurve, notBefore: "2026-08-04T00:00:00Z", expiresAt: "2027-08-04T00:00:00Z", status: .active))
        XCTAssertThrowsError(try AccountBootstrapKey(keyID: "bootstrap-2026-08", purpose: .bootstrapChallenge, publicKey: fieldOutOfRange, notBefore: "2026-08-04T00:00:00Z", expiresAt: "2027-08-04T00:00:00Z", status: .active))
    }

    func testAccountProtocolTargetUsesOnlyApprovedSystemImports() throws {
        let sourceDirectory = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Sources/PlainpostAccountProtocol")
        let files = try FileManager.default.contentsOfDirectory(at: sourceDirectory, includingPropertiesForKeys: nil).filter { $0.pathExtension == "swift" }
        let imports = try files.flatMap { url in
            try String(contentsOf: url, encoding: .utf8).split(separator: "\n").map(String.init).filter { $0.hasPrefix("import ") }
        }
        // The rules classifier and the generated schema constants are Foundation-only (checked below): the
        // extension sorts pushes with the one and checks wire bounds with the other.
        XCTAssertEqual(Set(imports), ["import CryptoKit", "import Foundation", "import Security", "import PlainpostMailClassifier", "import PlainpostProtocolTypes"])
    }

    func testProtocolTypesTargetUsesOnlyFoundation() throws {
        let sourceDirectory = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Sources/PlainpostProtocolTypes")
        guard let enumerator = FileManager.default.enumerator(at: sourceDirectory, includingPropertiesForKeys: nil) else { return XCTFail("no Sources/PlainpostProtocolTypes") }
        let files = enumerator.compactMap { $0 as? URL }.filter { $0.pathExtension == "swift" }
        XCTAssertFalse(files.isEmpty)
        let imports = try files.flatMap { url in
            try String(contentsOf: url, encoding: .utf8).split(separator: "\n").map(String.init).filter { $0.hasPrefix("import ") }
        }
        XCTAssertTrue(Set(imports).isSubset(of: ["import Foundation"]), "\(Set(imports))")
    }

    func testMailClassifierTargetUsesOnlyFoundation() throws {
        let sourceDirectory = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Sources/PlainpostMailClassifier")
        let files = try FileManager.default.contentsOfDirectory(at: sourceDirectory, includingPropertiesForKeys: nil).filter { $0.pathExtension == "swift" }
        let imports = try files.flatMap { url in
            try String(contentsOf: url, encoding: .utf8).split(separator: "\n").map(String.init).filter { $0.hasPrefix("import ") }
        }
        XCTAssertEqual(Set(imports), ["import Foundation"])
    }

    private func hex(_ value: Data) -> String { value.map { String(format: "%02x", $0) }.joined() }

    private func syntheticBundle(_ signing: UInt8, _ agreement: UInt8) throws -> AccountPublicKeyBundle {
        try AccountPublicKeyBundle(signingKey: P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([signing])).publicKey.x963Representation, agreementKey: P256.KeyAgreement.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([agreement])).publicKey.x963Representation)
    }

    /// Remembering a good point must not change any answer: the near miss is still refused after
    /// the real point has passed, and passing twice gives the same answer.
    func testRememberingAValidPointChangesNoAnswer() {
        let point = Data([0x04]) + Data(hexPoint: "6B17D1F2E12C4247F8BCE6E563A440F277037D812DEB33A0F4A13945D898C2964FE342E2FE1A7F9B8EE7EB4A7C0F9E162BCE33576B315ECECBB6406837BF51F5")!
        var nearMiss = point
        nearMiss[64] ^= 1
        XCTAssertFalse(AccountP256SEC1Validator.isValidUncompressedPoint(nearMiss))
        XCTAssertTrue(AccountP256SEC1Validator.isValidUncompressedPoint(point))
        XCTAssertTrue(AccountP256SEC1Validator.isValidUncompressedPoint(point))
        XCTAssertFalse(AccountP256SEC1Validator.isValidUncompressedPoint(nearMiss))
        XCTAssertFalse(AccountP256SEC1Validator.isValidUncompressedPoint(point.dropLast()))
        var wrongPrefix = point
        wrongPrefix[0] = 0x03
        XCTAssertFalse(AccountP256SEC1Validator.isValidUncompressedPoint(wrongPrefix))
    }
}

private extension Data {
    init?(hexPoint: String) { guard hexPoint.count.isMultiple(of: 2) else { return nil }; self = Data(stride(from: 0, to: hexPoint.count, by: 2).compactMap { UInt8(hexPoint.dropFirst($0).prefix(2), radix: 16) }); guard count == hexPoint.count / 2 else { return nil } }
}
