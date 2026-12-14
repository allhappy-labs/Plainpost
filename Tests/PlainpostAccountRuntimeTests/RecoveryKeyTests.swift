import CryptoKit
import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

final class RecoveryKeyTests: XCTestCase {
    private static let fixture = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/account-v1/fixtures/recovery-key-v1.json")

    private var knownSeed: Data { Data((0 ..< 32).map { UInt8($0) }) }

    private func vectors() throws -> [String: String] {
        try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: Self.fixture)) as? [String: String])
    }

    func testKnownSeedGivesKnownWordsAndKeys() throws {
        // BIP39's published vectors for the word encoding alone.
        XCTAssertEqual(try RecoveryKey(seed: Data(repeating: 0, count: 32)).words.joined(separator: " "), Array(repeating: "abandon", count: 23).joined(separator: " ") + " art")
        XCTAssertEqual(try RecoveryKey(seed: Data(repeating: 0xff, count: 32)).words.joined(separator: " "), Array(repeating: "zoo", count: 23).joined(separator: " ") + " vote")
        let key = try RecoveryKey(seed: knownSeed)
        if ProcessInfo.processInfo.environment["PLAINPOST_WRITE_RECOVERY_KEY_VECTORS"] == "1" {
            let scalars = try key.derivedScalarsForVectors()
            let values: [String: String] = [
                "description": "Test-only recovery key: a known seed and what it derives (RecoveryKeyTests); the Go Node checks it too.",
                "seed": AccountWireCodec.encodeBase64URL(knownSeed), "words": key.words.joined(separator: " "),
                "deviceID": key.deviceID.rawValue,
                "signingScalar": AccountWireCodec.encodeBase64URL(scalars.signing), "agreementScalar": AccountWireCodec.encodeBase64URL(scalars.agreement),
                "signingKey": AccountWireCodec.encodeBase64URL(key.identity.publicBundle.signingKey), "agreementKey": AccountWireCodec.encodeBase64URL(key.identity.publicBundle.agreementKey),
            ]
            try (JSONSerialization.data(withJSONObject: values, options: [.prettyPrinted, .sortedKeys, .withoutEscapingSlashes]) + Data([0x0a])).write(to: Self.fixture)
        }
        let vector = try vectors()
        XCTAssertEqual(key.words.joined(separator: " "), vector["words"])
        XCTAssertEqual(key.deviceID.rawValue, vector["deviceID"])
        XCTAssertEqual(AccountWireCodec.encodeBase64URL(key.identity.publicBundle.signingKey), vector["signingKey"])
        XCTAssertEqual(AccountWireCodec.encodeBase64URL(key.identity.publicBundle.agreementKey), vector["agreementKey"])
    }

    func testChecksumCatchesATypo() throws {
        var words = try RecoveryKey(seed: knownSeed).words
        words[3] = words[3] == "abandon" ? "ability" : "abandon"
        XCTAssertThrowsError(try RecoveryKey(words: words.joined(separator: " "))) { error in
            XCTAssertEqual(error as? RecoveryKey.Failure, .wrongWords)
        }
        var unknown = try RecoveryKey(seed: knownSeed).words
        unknown[0] = "plainpost"
        XCTAssertThrowsError(try RecoveryKey(words: unknown.joined(separator: " ")))
        XCTAssertThrowsError(try RecoveryKey(words: "abandon abandon"))
    }

    /// One byte of checksum can't catch every swap, so a swap that passes
    /// must give another key, which no Node knows.
    func testAnyWordOrderChangeFails() throws {
        let key = try RecoveryKey(seed: knownSeed)
        for first in 0 ..< 24 {
            for second in (first + 1) ..< 24 where key.words[first] != key.words[second] {
                var words = key.words
                words.swapAt(first, second)
                if let other = try? RecoveryKey(words: words.joined(separator: " ")) {
                    XCTAssertNotEqual(other.deviceID, key.deviceID)
                    XCTAssertNotEqual(other.identity.publicBundle, key.identity.publicBundle)
                }
            }
        }
        var swapped = key.words
        swapped.swapAt(0, 1)
        XCTAssertThrowsError(try RecoveryKey(words: swapped.joined(separator: " ")))
    }

    func testWordsNormalizeCaseAndSpace() throws {
        let key = try RecoveryKey(seed: knownSeed)
        let messy = "  " + key.words.map { $0.uppercased() }.joined(separator: " \n\t ") + "\n"
        XCTAssertEqual(try RecoveryKey(words: messy).deviceID, key.deviceID)
    }

    func testDerivedKeysDiffer() throws {
        let key = try RecoveryKey(seed: knownSeed)
        XCTAssertNotEqual(key.identity.publicBundle.signingKey, key.identity.publicBundle.agreementKey)
        XCTAssertNotEqual(key.deviceID, try RecoveryKey(seed: Data(repeating: 9, count: 32)).deviceID)
        XCTAssertTrue(UUID(uuidString: key.deviceID.rawValue) != nil)
        XCTAssertThrowsError(try RecoveryKey(seed: Data(repeating: 1, count: 31)))
    }

    func testQRRoundTripsSeedAndOrigin() throws {
        let key = try RecoveryKey(seed: knownSeed)
        let origin = try NodeEndpointURL("https://node.example.ts.net:8443")
        let parsed = try RecoveryKey.parseCode(key.code(origin: origin))
        XCTAssertEqual(parsed.key.deviceID, key.deviceID)
        XCTAssertEqual(parsed.origin, origin)
        let hosted = try RecoveryKey.parseCode(key.code(origin: nil))
        XCTAssertEqual(hosted.key.deviceID, key.deviceID)
        XCTAssertNil(hosted.origin)
        XCTAssertTrue(key.code(origin: nil).hasPrefix("plainpost-recovery:"))
        XCTAssertThrowsError(try RecoveryKey.parseCode("plainpost-recovery:short"))
        XCTAssertThrowsError(try RecoveryKey.parseCode("https://example.com"))
        XCTAssertThrowsError(try RecoveryKey.parseCode(key.code(origin: nil) + "?other=1"))
        XCTAssertThrowsError(try RecoveryKey.parseCode(key.code(origin: nil) + "?origin=http%3A%2F%2Fexample.com"))
    }

    func testSeedNeverShowsInDescriptionsOrFailures() throws {
        let key = try RecoveryKey(seed: knownSeed)
        var dumped = ""
        dump(key, to: &dumped)
        let secret = AccountWireCodec.encodeBase64URL(knownSeed)
        let scalars = try key.derivedScalarsForVectors()
        var identityDump = ""
        dump(key.identity, to: &identityDump)
        XCTAssertEqual(identityDump.contains("signingPrivateKey"), false)
        XCTAssertFalse(String(reflecting: key.identity).contains(scalars.signing.base64EncodedString()))
        for text in [String(describing: key), String(reflecting: key), dumped, "\(Mirror(reflecting: key).children.map(\.label))"] {
            XCTAssertFalse(text.contains(secret), text)
            XCTAssertFalse(text.contains(key.words[0]), text)
            XCTAssertFalse(text.contains("seed"), text)
        }
        let wrong = "abandon " + key.words.dropFirst().joined(separator: " ")
        do {
            _ = try RecoveryKey(words: wrong)
        } catch {
            XCTAssertFalse(String(reflecting: error).contains(key.words[5]))
        }
    }

    /// Deriving, signing an add and a use writes nothing of the seed or of the
    /// key's private halves to the store that holds everything a device keeps.
    func testSeedIsNotPersisted() async throws {
        let key = try RecoveryKey(seed: knownSeed)
        let scalars = try key.derivedScalarsForVectors()
        let owner = try NodeAccountTestDevice(node: FakeAccountNode(), platform: .macos)
        _ = try await owner.genesis()
        let store = owner.secrets
        let trust = try owner.trust()
        let add = try await trust.makeRecoveryMemberAdmission(recoveryDeviceID: key.deviceID, recovery: key.identity, authenticationConfirmed: true)
        try await trust.acceptHistory([add])
        let wire = add.wire
        for secret in [knownSeed, scalars.signing, scalars.agreement] {
            XCTAssertNil(wire.range(of: secret))
            XCTAssertNil(wire.range(of: Data(AccountWireCodec.encodeBase64URL(secret).utf8)))
            for record in store.records.values {
                XCTAssertNil(record.value.range(of: secret))
                XCTAssertNil(record.value.range(of: Data(AccountWireCodec.encodeBase64URL(secret).utf8)))
            }
        }
    }
}
