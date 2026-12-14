import CryptoKit
import Foundation
import PlainpostAccountProtocol
@testable import PlainpostRootAuthorityCore
import XCTest

final class RootAuthorityIssuanceTests: XCTestCase {
    func testBuildsCanonicalRootSignedManifestsAndFivePurposeSeparatedRings() throws {
        let root = try key(9)
        let leaves = try Dictionary(uniqueKeysWithValues: zip(RootAuthorityLeafPurpose.allCases, UInt8(1) ... UInt8(5)).map { purpose, scalar in
            (purpose, try RootAuthorityLeafKey(purpose: purpose, privateScalar: key(scalar).rawRepresentation))
        })
        let artifacts = try RootAuthorityIssuance.build(
            configuration: configuration(rootPublicKey: root.publicKey.x963Representation),
            leaves: leaves,
            sign: { try Self.appCompatibleSignature(root, for: $0) }
        )

        let accountResponse = try AccountWireCodec.decodeManifestResponse(artifacts.publicFiles["account-manifest.json"]!)
        XCTAssertEqual(accountResponse.current.rootKeyID, "plainpost-root-prod-2026-09")
        XCTAssertEqual(accountResponse.current.manifestVersion.value, 1)
        XCTAssertEqual(accountResponse.overlap, [])
        XCTAssertEqual(Set(accountResponse.current.keys.map(\.purpose)), Set(AccountKeyPurpose.allCasesForRootAuthorityTest))
        XCTAssertTrue(try root.publicKey.isValidSignature(P256.Signing.ECDSASignature(rawRepresentation: accountResponse.current.rootSignature), for: AccountTranscript.manifest(rootKeyID: accountResponse.current.rootKeyID, version: accountResponse.current.manifestVersion, notBefore: accountResponse.current.notBefore, expiresAt: accountResponse.current.expiresAt, previousDigest: accountResponse.current.previousManifestDigest, keys: accountResponse.current.keys)))

        let sessionResponse = try AccountSessionManifestCodec.decodeResponse(artifacts.publicFiles["session-manifest.json"]!)
        XCTAssertEqual(Set(sessionResponse.current.keys.map(\.purpose)), Set([.access, .offlineLease]))
        XCTAssertTrue(try root.publicKey.isValidSignature(P256.Signing.ECDSASignature(rawRepresentation: sessionResponse.current.rootSignature), for: AccountSessionManifestCodec.transcript(sessionResponse.current)))

        XCTAssertEqual(artifacts.publicFiles["account-offline-root.pub"], artifacts.publicFiles["session-offline-root.pub"])
        XCTAssertEqual(artifacts.privateFiles.count, 5)
        let accountRing = try XCTUnwrap(try JSONSerialization.jsonObject(with: artifacts.privateFiles["account-online-keys.json"]!) as? [String: String])
        XCTAssertEqual(accountRing, ["plainpost-bootstrap-challenge-prod-2026-09": AccountWireCodec.encodeBase64URL(try key(1).rawRepresentation)])
        let sessionRing = try XCTUnwrap(try JSONSerialization.jsonObject(with: artifacts.privateFiles["session-access-keys.json"]!) as? [String: Any])
        XCTAssertEqual(sessionRing["kind"] as? String, "account.session-private-key-ring.v1")
        XCTAssertEqual(try XCTUnwrap(sessionRing["keys"] as? [String: String]).keys.sorted(), ["plainpost-access-prod-2026-09"])

        let allPublicKeys = accountResponse.current.keys.map(\.publicKey) + sessionResponse.current.keys.map(\.publicKey)
        XCTAssertEqual(Set(allPublicKeys).count, 5)
        XCTAssertFalse(allPublicKeys.contains(root.publicKey.x963Representation))
        for signature in [accountResponse.current.rootSignature, sessionResponse.current.rootSignature] {
            XCTAssertNoThrow(try AccountWireCodec.validateLowSSignature(signature))
        }
    }

    func testExclusiveWriterPreservesExistingArtifactsOnCollision() throws {
        let root = try key(9)
        let leaves = try Dictionary(uniqueKeysWithValues: zip(RootAuthorityLeafPurpose.allCases, UInt8(1) ... UInt8(5)).map { purpose, scalar in
            (purpose, try RootAuthorityLeafKey(purpose: purpose, privateScalar: key(scalar).rawRepresentation))
        })
        let artifacts = try RootAuthorityIssuance.build(configuration: configuration(rootPublicKey: root.publicKey.x963Representation), leaves: leaves, sign: { try Self.appCompatibleSignature(root, for: $0) })
        let rootDirectory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let privateDirectory = rootDirectory.appendingPathComponent("private")
        let publicDirectory = rootDirectory.appendingPathComponent("public")
        defer { try? FileManager.default.removeItem(at: rootDirectory) }

        try RootAuthorityArtifactWriter.write(artifacts, privateDirectory: privateDirectory, publicDirectory: publicDirectory)
        let existing = try Data(contentsOf: privateDirectory.appendingPathComponent("account-online-keys.json"))
        XCTAssertThrowsError(try RootAuthorityArtifactWriter.write(artifacts, privateDirectory: privateDirectory, publicDirectory: publicDirectory))
        XCTAssertEqual(try Data(contentsOf: privateDirectory.appendingPathComponent("account-online-keys.json")), existing)
        XCTAssertEqual(try permissions(privateDirectory.appendingPathComponent("account-online-keys.json")), 0o600)
        XCTAssertEqual(try permissions(publicDirectory.appendingPathComponent("account-manifest.json")), 0o644)
    }

    func testExclusiveWriteRemovesOnlyTheFileItCreatedWhenWritingFails() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o700])
        defer { try? FileManager.default.removeItem(at: directory) }
        let target = directory.appendingPathComponent("partial")

        XCTAssertThrowsError(try RootAuthorityArtifactWriter.writeExclusive(Data("secret".utf8), to: target, permissions: 0o600, writeBytes: { _, _, _ in -1 }))
        XCTAssertFalse(FileManager.default.fileExists(atPath: target.path))

        try Data("existing".utf8).write(to: target)
        XCTAssertThrowsError(try RootAuthorityArtifactWriter.writeExclusive(Data("replacement".utf8), to: target, permissions: 0o600))
        XCTAssertEqual(try Data(contentsOf: target), Data("existing".utf8))
    }

    func testWriterRejectsPermissivePrivateDirectoryAndOutOfRangeSignature() throws {
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false, attributes: [.posixPermissions: 0o755])
        try FileManager.default.setAttributes([.posixPermissions: 0o755], ofItemAtPath: directory.path)
        defer { try? FileManager.default.removeItem(at: directory) }
        XCTAssertThrowsError(try RootAuthorityArtifactWriter.write(RootAuthorityArtifactSet(privateFiles: ["secret": Data([1])], publicFiles: [:]), privateDirectory: directory, publicDirectory: directory.appendingPathComponent("public")))
        XCTAssertFalse(FileManager.default.fileExists(atPath: directory.appendingPathComponent("secret").path))

        let order = Data(hexRootTest: "FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551")!
        XCTAssertThrowsError(try AccountWireCodec.normalizedLowSSignature(Data(repeating: 0, count: 31) + Data([1]) + order))
    }

    private func configuration(rootPublicKey: Data) -> RootAuthorityIssuanceConfiguration {
        RootAuthorityIssuanceConfiguration(
            rootKeyID: "plainpost-root-prod-2026-09", rootPublicKey: rootPublicKey,
            manifestVersion: 1, notBefore: "2026-09-07T00:00:00Z", expiresAt: "2027-09-07T00:00:00Z",
            bootstrapKeyID: "plainpost-bootstrap-challenge-prod-2026-09",
            paginationKeyID: "plainpost-trust-pagination-prod-2026-09",
            recoveryKeyID: "plainpost-recovery-authorization-prod-2026-09",
            accessKeyID: "plainpost-access-prod-2026-09",
            offlineLeaseKeyID: "plainpost-offline-lease-prod-2026-09"
        )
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

private extension AccountKeyPurpose {
    static var allCasesForRootAuthorityTest: [AccountKeyPurpose] { [.bootstrapChallenge, .trustPagination, .recoveryAuthorization] }
}

private extension Data {
    init?(hexRootTest value: String) {
        guard value.count.isMultiple(of: 2) else { return nil }
        self.init(stride(from: 0, to: value.count, by: 2).compactMap { UInt8(value.dropFirst($0).prefix(2), radix: 16) })
        guard count == value.count / 2 else { return nil }
    }
}
