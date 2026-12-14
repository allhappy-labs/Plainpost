import Foundation
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

/// The apps' manifest store (design §5, §6): the pinned root set, the core's response over the bundled manifests, no
/// Keychain cache, and D6's next manifest. Uses manifest-refresh-v1.json's signed test manifests.
final class BootstrapKeyManifestStoreTests: XCTestCase {
    // MARK: Bundled production artifacts

    func testBundledProductionArtifactsAreByteIdenticalToCommittedPublicFixtures() throws {
        XCTAssertEqual(BootstrapKeyManifestStore.bundledManifestResourceNames, ["central-bootstrap-manifest-v1"])
        XCTAssertEqual(BootstrapKeyManifestStore.bundledManifests, [try Data(contentsOf: publicFixture("central-bootstrap-manifest-v1.json"))])
        XCTAssertEqual(BootstrapKeyManifestStore.bundledRootDescriptor, try Data(contentsOf: publicFixture("production-root-descriptor.json")))
        XCTAssertEqual(BootstrapKeyManifestStore.bundledRootSetDescriptor, try Data(contentsOf: publicFixture("production-root-set.json")))
    }

    func testTheBundledRootSetPinsTheProductionPrimaryAndOnlyItWhileTheBackupIsAPlaceholder() throws {
        let set = BootstrapKeyManifestStore.bundledRootSet
        XCTAssertEqual(set.roots.first?.keyID, "plainpost-root-prod-2026-09")
        XCTAssertEqual(set.roots.first?.publicKey, BootstrapKeyManifestStore.bundledOfflineRootPublicKey)
        let parsed = try AccountRootSet.parseDescriptor(BootstrapKeyManifestStore.bundledRootSetDescriptor, allowPending: true)
        XCTAssertEqual(set.roots.count, 2 - parsed.pending.count)
        if !parsed.pending.isEmpty {
            XCTAssertThrowsError(try AccountRootSet.parseDescriptor(BootstrapKeyManifestStore.bundledRootSetDescriptor, allowPending: false))
        }
    }

    func testBundledProductionManifestVerifiesUnderTheRootSetAndContainsAllRequiredRoles() throws {
        let manifest = try AccountWireCodec.decodeManifest(try XCTUnwrap(BootstrapKeyManifestStore.bundledManifests.first))
        XCTAssertEqual(manifest.rootKeyID, "plainpost-root-prod-2026-09")
        XCTAssertEqual(Set(manifest.keys.map(\.purpose)), Set<AccountKeyPurpose>([.bootstrapChallenge, .trustPagination, .recoveryAuthorization]))
        let store = try BootstrapKeyManifestStore(clock: { Date(timeIntervalSince1970: 1_788_696_000) })
        XCTAssertEqual(store.source, .bundled)
        XCTAssertEqual(store.manifests(validAt: nil).map(\.manifestVersion.value), [1])
    }

    // MARK: Expiry, the core's response, D6

    func testAnExpiredBundleDoesNotThrowButVerifiesNothing() throws {
        let fixture = try Self.case("bundled-expired")
        let store = try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled], clock: { [now = fixture.now] in now })
        XCTAssertEqual(store.manifests.map(\.manifestVersion.value), [1])
        XCTAssertTrue(store.manifests(validAt: nil).isEmpty)
        // The production bundle after 2027-09-06: no throw either.
        XCTAssertNoThrow(try BootstrapKeyManifestStore(clock: { Date(timeIntervalSince1970: 1_830_000_000) }))
    }

    func testTheCoresNewerResponseIsUsedWithTheBundledManifests() throws {
        let fixture = try Self.case("kept-newer-used")
        let store = try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled], coreResponse: try XCTUnwrap(fixture.kept), clock: { [now = fixture.now] in now })
        XCTAssertEqual(store.source, .core)
        XCTAssertEqual(store.manifests(validAt: nil).map(\.manifestVersion.value), [2, 1])
    }

    func testABackupSignedResponseFromTheCoreIsUsed() throws {
        let fixture = try Self.case("fetch-backup-promotion-adopted")
        let store = try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled], coreResponse: try XCTUnwrap(fixture.fetched), clock: { [now = fixture.now] in now })
        XCTAssertEqual(store.source, .core)
        XCTAssertEqual(store.manifests.map(\.rootKeyID), ["root-backup", "root-primary"])
    }

    func testAResponseNamingAnUnpinnedRootFallsBackToTheBundle() throws {
        let fixture = try Self.case("fetch-retired-root-refused")
        let store = try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled], coreResponse: try XCTUnwrap(fixture.fetched), clock: { [now = fixture.now] in now })
        XCTAssertEqual(store.source, .bundled)
        XCTAssertEqual(store.manifests.map(\.manifestVersion.value), [2])
    }

    func testAResponseCarryingABundledVersionWithOtherContentsFallsBackToTheBundle() throws {
        let fixture = try Self.case("fetch-same-version-conflict")
        let keptV2 = try Self.manifestDocument(try XCTUnwrap(fixture.keptObject?["current"]))
        let store = try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled, keptV2], coreResponse: try XCTUnwrap(fixture.fetched), clock: { [now = fixture.now] in now })
        XCTAssertEqual(store.source, .bundled)
        XCTAssertEqual(store.manifests.first?.digest, try AccountWireCodec.decodeManifest(keptV2).digest)
    }

    func testGarbageFromTheCoreFallsBackToTheBundle() throws {
        let fixture = try Self.case("bundled-only")
        let store = try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled], coreResponse: Data("not json".utf8), clock: { [now = fixture.now] in now })
        XCTAssertEqual(store.source, .bundled)
        XCTAssertEqual(store.manifests(validAt: nil).count, 1)
    }

    /// D6: the bundle holds the current manifest and the signed next one; the next is used from its notBefore.
    func testABundledNextManifestIsAcceptedBeforeItsWindowAndUsedFromIt() throws {
        let fixture = try Self.case("fetch-not-yet-valid-refused")
        let next = try Self.manifestDocument(try XCTUnwrap(fixture.fetchedObject?["current"]))
        let store = try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled, next], clock: { [now = fixture.now] in now })
        XCTAssertEqual(store.manifests.map(\.manifestVersion.value), [2, 1])
        XCTAssertEqual(store.manifests(validAt: fixture.now).map(\.manifestVersion.value), [1])
        let start = try XCTUnwrap(AccountWireCodec.parseTimestamp("2027-09-06T00:00:00Z"))
        XCTAssertEqual(store.manifests(validAt: start).map(\.manifestVersion.value), [2])
    }

    func testABundleThatDoesNotAuthenticateThrows() throws {
        let fixture = try Self.case("bundled-unpinned-refused")
        XCTAssertThrowsError(try BootstrapKeyManifestStore(rootSet: fixture.roots, bundledManifests: [fixture.bundled], clock: { [now = fixture.now] in now }))
    }

    func testFromCoreReadsTheInstalledStatusOrTheBundleWithoutOne() throws {
        let now = Date(timeIntervalSince1970: 1_788_696_000)
        XCTAssertEqual(try BootstrapKeyManifestStore.fromCore(status: { nil }, clock: { now }).source, .bundled)
        // The core's bundled answer is the same manifest: deduplicated, from the core.
        let response = try AccountWireCodec.encodeManifestResponse(try AccountBootstrapManifestResponse(
            current: try AccountWireCodec.decodeManifest(try XCTUnwrap(BootstrapKeyManifestStore.bundledManifests.first)), overlap: []))
        let status = CoreAPIV1.BootstrapManifestStatusResult(
            source: .bundled, manifestVersion: "1", notBefore: 0, expiresAt: 0, valid: true, needsUpdate: false,
            response: String(decoding: response, as: UTF8.self))
        let store = try BootstrapKeyManifestStore.fromCore(status: { status }, clock: { now })
        XCTAssertEqual(store.source, .core)
        XCTAssertEqual(store.manifests.map(\.manifestVersion.value), [1])
    }

    // MARK: Fixtures

    private struct RefreshCase {
        let roots: AccountRootSet
        let bundled: Data
        let kept: Data?
        let keptObject: [String: Any]?
        let fetched: Data?
        let fetchedObject: [String: Any]?
        let now: Date
    }

    private static func `case`(_ id: String) throws -> RefreshCase {
        let file = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: publicFixture("manifest-refresh-v1.json"))) as? [String: Any])
        let cases = try XCTUnwrap(file["cases"] as? [[String: Any]])
        let input = try XCTUnwrap(cases.first { $0["id"] as? String == id }?["input"] as? [String: Any])
        let roots = try AccountRootSet(try XCTUnwrap(input["roots"] as? [[String: String]]).map {
            AccountPinnedRoot(keyID: try XCTUnwrap($0["rootKeyID"]), suite: try XCTUnwrap($0["suite"]), publicKey: try AccountWireCodec.decodeBase64URL(try XCTUnwrap($0["publicKey"])))
        })
        func document(_ value: Any?) throws -> Data? {
            guard let value, !(value is NSNull) else { return nil }
            if let text = value as? String { return Data(text.utf8) }
            return try JSONSerialization.data(withJSONObject: value, options: [.sortedKeys, .withoutEscapingSlashes])
        }
        return RefreshCase(
            roots: roots, bundled: try XCTUnwrap(document(input["bundled"])),
            kept: try document(input["kept"]), keptObject: input["kept"] as? [String: Any],
            fetched: try document(input["fetched"]), fetchedObject: input["fetched"] as? [String: Any],
            now: try XCTUnwrap(AccountWireCodec.parseTimestamp(try XCTUnwrap(input["now"] as? String))))
    }

    private static func manifestDocument(_ object: Any) throws -> Data {
        try JSONSerialization.data(withJSONObject: object, options: [.sortedKeys, .withoutEscapingSlashes])
    }

    private static func publicFixture(_ name: String) -> URL { URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().appendingPathComponent("Protocol/account-v1/fixtures/\(name)") }
    private func publicFixture(_ name: String) -> URL { Self.publicFixture(name) }
}
