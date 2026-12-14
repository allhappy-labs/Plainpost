import CryptoKit
import Foundation
import PlainpostAccountProtocol
@testable import PlainpostRootAuthorityCore
import XCTest

final class SessionManifestResigningTests: XCTestCase {
    func testResignsVerifiedManifestWithOnlyTheFixedSessionRootFieldsChanged() throws {
        let sessionRoot = try key(22)
        let oldData = try productionManifestData()

        let artifacts = try RootAuthoritySessionManifestResigning.build(
            currentManifestData: oldData,
            accountRootPublicKey: try productionRootPublicKey(),
            sessionRootPublicKey: sessionRoot.publicKey.x963Representation,
            sign: { try Self.appCompatibleSignature(sessionRoot, for: $0) }
        )

        XCTAssertEqual(artifacts.privateFiles, [:])
        XCTAssertEqual(Set(artifacts.publicFiles.keys), ["session-offline-root.pub", "session-manifest.json"])
        XCTAssertEqual(
            artifacts.publicFiles["session-offline-root.pub"],
            Data((AccountWireCodec.encodeBase64URL(sessionRoot.publicKey.x963Representation) + "\n").utf8)
        )
        let old = try AccountSessionManifestCodec.decodeResponse(oldData).current
        let resigned = try AccountSessionManifestCodec.decodeResponse(try XCTUnwrap(artifacts.publicFiles["session-manifest.json"])).current
        XCTAssertEqual(resigned.rootKeyID, RootAuthorityKeyIdentity.session.rootKeyID)
        XCTAssertEqual(resigned.manifestVersion, old.manifestVersion)
        XCTAssertEqual(resigned.notBefore, old.notBefore)
        XCTAssertEqual(resigned.expiresAt, old.expiresAt)
        XCTAssertEqual(resigned.keys, old.keys)
        XCTAssertNotEqual(resigned.rootSignature, old.rootSignature)
        XCTAssertTrue(try sessionRoot.publicKey.isValidSignature(
            P256.Signing.ECDSASignature(rawRepresentation: resigned.rootSignature),
            for: AccountSessionManifestCodec.transcript(resigned)
        ))
    }

    func testRejectsBadOldSignatureAndWrongOldAccountRoot() throws {
        let wrongRoot = try key(23)
        let sessionRoot = try key(22)
        let current = try AccountSessionManifestCodec.decodeResponse(productionManifestData()).current
        let wrongSignature = try Self.appCompatibleSignature(wrongRoot, for: AccountSessionManifestCodec.transcript(current))
        let signedByWrongRoot = try replacingSignature(in: current, with: wrongSignature)

        XCTAssertThrowsError(try RootAuthoritySessionManifestResigning.build(
            currentManifestData: signedByWrongRoot,
            accountRootPublicKey: try productionRootPublicKey(),
            sessionRootPublicKey: sessionRoot.publicKey.x963Representation,
            sign: { try Self.appCompatibleSignature(sessionRoot, for: $0) }
        )) { XCTAssertEqual($0 as? RootAuthorityError, .invalidRootSignature) }

        let valid = try productionManifestData()
        XCTAssertThrowsError(try RootAuthoritySessionManifestResigning.build(
            currentManifestData: valid,
            accountRootPublicKey: wrongRoot.publicKey.x963Representation,
            sessionRootPublicKey: sessionRoot.publicKey.x963Representation,
            sign: { try Self.appCompatibleSignature(sessionRoot, for: $0) }
        )) { XCTAssertEqual($0 as? RootAuthorityError, .invalidConfiguration) }
    }

    func testRejectsChangedOrDuplicateLeafMetadataBeforeSigning() throws {
        let sessionRoot = try key(22)
        let valid = String(decoding: try productionManifestData(), as: UTF8.self)
        let changed = Data(valid.replacingOccurrences(of: "offline_lease", with: "access").utf8)
        let duplicate = Data(valid.replacingOccurrences(
            of: "plainpost-offline-lease-prod-2026-09",
            with: "plainpost-access-prod-2026-09"
        ).utf8)
        let signingCalls = LockedCounter()
        let signer: RootAuthoritySessionManifestResigning.Signer = { _ in
            signingCalls.increment()
            return Data(repeating: 1, count: 64)
        }

        XCTAssertThrowsError(try RootAuthoritySessionManifestResigning.build(
            currentManifestData: changed,
            accountRootPublicKey: try productionRootPublicKey(),
            sessionRootPublicKey: sessionRoot.publicKey.x963Representation,
            sign: signer
        )) { XCTAssertEqual($0 as? RootAuthorityError, .invalidRootSignature) }
        XCTAssertThrowsError(try RootAuthoritySessionManifestResigning.build(
            currentManifestData: duplicate,
            accountRootPublicKey: try productionRootPublicKey(),
            sessionRootPublicKey: sessionRoot.publicKey.x963Representation,
            sign: signer
        ))
        XCTAssertEqual(signingCalls.value, 0)
    }

    func testRejectsEqualAccountAndSessionRootsBeforeSigning() throws {
        let signingCalls = LockedCounter()
        let accountRoot = try productionRootPublicKey()

        XCTAssertThrowsError(try RootAuthoritySessionManifestResigning.build(
            currentManifestData: productionManifestData(),
            accountRootPublicKey: accountRoot,
            sessionRootPublicKey: accountRoot,
            sign: { _ in signingCalls.increment(); return Data(repeating: 1, count: 64) }
        )) { XCTAssertEqual($0 as? RootAuthorityError, .invalidConfiguration) }
        XCTAssertEqual(signingCalls.value, 0)
    }

    func testPublicOnlyWriterRejectsCollisionsWithoutChangingExistingOutput() throws {
        let sessionRoot = try key(22)
        let artifacts = try RootAuthoritySessionManifestResigning.build(
            currentManifestData: productionManifestData(),
            accountRootPublicKey: try productionRootPublicKey(),
            sessionRootPublicKey: sessionRoot.publicKey.x963Representation,
            sign: { try Self.appCompatibleSignature(sessionRoot, for: $0) }
        )
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }

        try RootAuthorityArtifactWriter.writePublicOnly(artifacts, directory: directory)
        let existingManifest = try Data(contentsOf: directory.appendingPathComponent("session-manifest.json"))
        XCTAssertThrowsError(try RootAuthorityArtifactWriter.writePublicOnly(artifacts, directory: directory))
        XCTAssertEqual(try Data(contentsOf: directory.appendingPathComponent("session-manifest.json")), existingManifest)
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: directory.path).sorted(), ["session-manifest.json", "session-offline-root.pub"])
        XCTAssertEqual(try permissions(directory.appendingPathComponent("session-manifest.json")), 0o644)
    }

    func testPublicOnlyWriterRemovesFirstOutputWhenSecondWriteFails() throws {
        let sessionRoot = try key(22)
        let artifacts = try RootAuthoritySessionManifestResigning.build(
            currentManifestData: productionManifestData(),
            accountRootPublicKey: try productionRootPublicKey(),
            sessionRootPublicKey: sessionRoot.publicKey.x963Representation,
            sign: { try Self.appCompatibleSignature(sessionRoot, for: $0) }
        )
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        var writes = 0

        XCTAssertThrowsError(try RootAuthorityArtifactWriter.writePublicOnly(
            artifacts,
            directory: directory,
            writeFile: { data, url, permissions in
                writes += 1
                if writes == 2 { throw RootAuthorityError.fileWriteFailed(url.path) }
                try RootAuthorityArtifactWriter.writeExclusive(data, to: url, permissions: permissions)
            }
        ))
        XCTAssertEqual(writes, 2)
        XCTAssertEqual(try FileManager.default.contentsOfDirectory(atPath: directory.path), [])
        XCTAssertEqual(try permissions(directory), 0o700)
    }

    private func replacingSignature(in current: AccountSessionManifest, with signature: Data) throws -> Data {
        let manifest = try AccountSessionManifest(
            rootKeyID: current.rootKeyID, manifestVersion: current.manifestVersion,
            notBefore: current.notBefore, expiresAt: current.expiresAt,
            keys: current.keys, rootSignature: signature
        )
        return try AccountSessionManifestCodec.encodeResponse(AccountSessionManifestResponse(current: manifest))
    }

    private func productionManifestData() throws -> Data {
        try Data(contentsOf: repositoryRoot.appendingPathComponent("Protocol/account-v1/fixtures/account-root-signed-production-session-key-manifest-test-v1.json"))
    }

    private func productionRootPublicKey() throws -> Data {
        try AccountWireCodec.decodeBase64URL(
            "BAGKDH9iX2uWkJO2wyfNZQruI9NN0cF47L_o8uhW1gqN8x1XFpTPv3NtB6Z9YtrLB2Xc9zIDh4WC8gju1HO_Gpc",
            exactBytes: 65
        )
    }

    private var repositoryRoot: URL {
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
    }

    private func key(_ scalar: UInt8) throws -> P256.Signing.PrivateKey {
        try P256.Signing.PrivateKey(rawRepresentation: Data(repeating: 0, count: 31) + Data([scalar]))
    }

    private static func appCompatibleSignature(_ key: P256.Signing.PrivateKey, for message: Data) throws -> Data {
        for _ in 0 ..< 128 {
            let raw = try AccountWireCodec.normalizedLowSSignature(key.signature(for: message).rawRepresentation)
            if key.publicKey.isValidSignature(try P256.Signing.ECDSASignature(rawRepresentation: raw), for: message) { return raw }
        }
        throw RootAuthorityError.invalidRootSignature
    }

    private func permissions(_ url: URL) throws -> Int {
        try XCTUnwrap((FileManager.default.attributesOfItem(atPath: url.path)[.posixPermissions] as? NSNumber)?.intValue)
    }
}

private final class LockedCounter: @unchecked Sendable {
    private let lock = NSLock()
    private var storage = 0

    var value: Int { lock.withLock { storage } }
    func increment() { lock.withLock { storage += 1 } }
}
