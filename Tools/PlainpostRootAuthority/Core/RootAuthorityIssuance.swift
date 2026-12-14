import CryptoKit
import Darwin
import Foundation
import PlainpostAccountProtocol

public enum RootAuthorityError: Error, Equatable {
    case invalidConfiguration
    case incompleteLeafSet
    case invalidRootSignature
    case artifactAlreadyExists(String)
    case fileWriteFailed(String)
}

public enum RootAuthorityLeafPurpose: String, CaseIterable, Hashable, Sendable {
    case bootstrapChallenge
    case trustPagination
    case recoveryAuthorization
    case access
    case offlineLease
}

public struct RootAuthorityLeafKey: Sendable {
    public let purpose: RootAuthorityLeafPurpose
    public let privateScalar: Data
    public let publicKey: Data

    public init(purpose: RootAuthorityLeafPurpose, privateScalar: Data) throws {
        guard privateScalar.count == 32,
              let key = try? P256.Signing.PrivateKey(rawRepresentation: privateScalar)
        else { throw RootAuthorityError.invalidConfiguration }
        self.purpose = purpose
        self.privateScalar = privateScalar
        publicKey = key.publicKey.x963Representation
    }

    public static func generate(purpose: RootAuthorityLeafPurpose) -> RootAuthorityLeafKey {
        let key = P256.Signing.PrivateKey()
        return try! RootAuthorityLeafKey(purpose: purpose, privateScalar: key.rawRepresentation)
    }
}

public struct RootAuthorityIssuanceConfiguration: Sendable {
    public let rootKeyID: String
    public let rootPublicKey: Data
    public let manifestVersion: UInt64
    public let notBefore: String
    public let expiresAt: String
    public let bootstrapKeyID: String
    public let paginationKeyID: String
    public let recoveryKeyID: String
    public let accessKeyID: String
    public let offlineLeaseKeyID: String

    public init(rootKeyID: String, rootPublicKey: Data, manifestVersion: UInt64, notBefore: String, expiresAt: String, bootstrapKeyID: String, paginationKeyID: String, recoveryKeyID: String, accessKeyID: String, offlineLeaseKeyID: String) {
        self.rootKeyID = rootKeyID
        self.rootPublicKey = rootPublicKey
        self.manifestVersion = manifestVersion
        self.notBefore = notBefore
        self.expiresAt = expiresAt
        self.bootstrapKeyID = bootstrapKeyID
        self.paginationKeyID = paginationKeyID
        self.recoveryKeyID = recoveryKeyID
        self.accessKeyID = accessKeyID
        self.offlineLeaseKeyID = offlineLeaseKeyID
    }
}

public struct RootAuthorityArtifactSet: Sendable {
    public let privateFiles: [String: Data]
    public let publicFiles: [String: Data]
}

public enum RootAuthoritySessionManifestResigning {
    public typealias Signer = @Sendable (Data) throws -> Data

    private static let accountRootPublicKeySHA256 = "6dbbc1742af735a411f8121ce75572166ef9adc4c3b6727a1ceefc1a6a575ea6"

    public static func build(
        currentManifestData: Data,
        accountRootPublicKey: Data,
        sessionRootPublicKey: Data,
        sign: Signer
    ) throws -> RootAuthorityArtifactSet {
        guard accountRootPublicKey != sessionRootPublicKey,
              digest(accountRootPublicKey) == accountRootPublicKeySHA256,
              let accountRoot = try? P256.Signing.PublicKey(x963Representation: accountRootPublicKey),
              let sessionRoot = try? P256.Signing.PublicKey(x963Representation: sessionRootPublicKey)
        else { throw RootAuthorityError.invalidConfiguration }

        let current = try AccountSessionManifestCodec.decodeResponse(currentManifestData).current
        guard current.rootKeyID == RootAuthorityKeyIdentity.account.rootKeyID,
              accountRoot.isValidSignature(
                  try P256.Signing.ECDSASignature(rawRepresentation: current.rootSignature),
                  for: AccountSessionManifestCodec.transcript(current)
              )
        else { throw RootAuthorityError.invalidRootSignature }

        let unsigned = try AccountSessionManifest(
            rootKeyID: RootAuthorityKeyIdentity.session.rootKeyID,
            manifestVersion: current.manifestVersion,
            notBefore: current.notBefore,
            expiresAt: current.expiresAt,
            keys: current.keys,
            rootSignature: Data(repeating: 1, count: 64)
        )
        let signature = try AccountWireCodec.normalizedLowSSignature(sign(AccountSessionManifestCodec.transcript(unsigned)))
        let resigned = try AccountSessionManifest(
            rootKeyID: unsigned.rootKeyID,
            manifestVersion: unsigned.manifestVersion,
            notBefore: unsigned.notBefore,
            expiresAt: unsigned.expiresAt,
            keys: unsigned.keys,
            rootSignature: signature
        )
        guard sessionRoot.isValidSignature(
            try P256.Signing.ECDSASignature(rawRepresentation: signature),
            for: AccountSessionManifestCodec.transcript(resigned)
        ) else { throw RootAuthorityError.invalidRootSignature }

        return RootAuthorityArtifactSet(
            privateFiles: [:],
            publicFiles: [
                "session-offline-root.pub": Data((AccountWireCodec.encodeBase64URL(sessionRootPublicKey) + "\n").utf8),
                "session-manifest.json": try AccountSessionManifestCodec.encodeResponse(AccountSessionManifestResponse(current: resigned)),
            ]
        )
    }

    private static func digest(_ data: Data) -> String {
        Data(SHA256.hash(data: data)).map { String(format: "%02x", $0) }.joined()
    }
}

public enum RootAuthorityIssuance {
    public typealias Signer = @Sendable (Data) throws -> Data

    public static func generateLeaves() throws -> [RootAuthorityLeafPurpose: RootAuthorityLeafKey] {
        try Dictionary(uniqueKeysWithValues: RootAuthorityLeafPurpose.allCases.map { purpose in
            let key = P256.Signing.PrivateKey()
            return (purpose, try RootAuthorityLeafKey(purpose: purpose, privateScalar: key.rawRepresentation))
        })
    }

    public static func build(configuration: RootAuthorityIssuanceConfiguration, leaves: [RootAuthorityLeafPurpose: RootAuthorityLeafKey], sign: Signer) throws -> RootAuthorityArtifactSet {
        guard configuration.manifestVersion > 0,
              AccountWireCodec.isKeyID(configuration.rootKeyID),
              let rootPublicKey = try? P256.Signing.PublicKey(x963Representation: configuration.rootPublicKey),
              AccountWireCodec.parseTimestamp(configuration.notBefore) != nil,
              let expiresAt = AccountWireCodec.parseTimestamp(configuration.expiresAt),
              let notBefore = AccountWireCodec.parseTimestamp(configuration.notBefore), notBefore < expiresAt,
              Set([configuration.bootstrapKeyID, configuration.paginationKeyID, configuration.recoveryKeyID, configuration.accessKeyID, configuration.offlineLeaseKeyID]).count == 5,
              [configuration.bootstrapKeyID, configuration.paginationKeyID, configuration.recoveryKeyID, configuration.accessKeyID, configuration.offlineLeaseKeyID].allSatisfy(AccountWireCodec.isKeyID)
        else { throw RootAuthorityError.invalidConfiguration }
        guard Set(leaves.keys) == Set(RootAuthorityLeafPurpose.allCases),
              leaves.allSatisfy({ $0.key == $0.value.purpose }),
              Set(leaves.values.map(\.publicKey)).count == RootAuthorityLeafPurpose.allCases.count,
              !leaves.values.contains(where: { $0.publicKey == configuration.rootPublicKey })
        else { throw RootAuthorityError.incompleteLeafSet }

        let version = try PositiveUInt64(configuration.manifestVersion)
        let accountKeys = try [
            AccountBootstrapKey(keyID: configuration.bootstrapKeyID, purpose: .bootstrapChallenge, publicKey: leaves[.bootstrapChallenge]!.publicKey, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, status: .active),
            AccountBootstrapKey(keyID: configuration.paginationKeyID, purpose: .trustPagination, publicKey: leaves[.trustPagination]!.publicKey, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, status: .active),
            AccountBootstrapKey(keyID: configuration.recoveryKeyID, purpose: .recoveryAuthorization, publicKey: leaves[.recoveryAuthorization]!.publicKey, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, status: .active),
        ].sorted { $0.keyID < $1.keyID }
        let unsignedAccount = try AccountBootstrapManifest(rootKeyID: configuration.rootKeyID, manifestVersion: version, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, previousManifestDigest: nil, keys: accountKeys, rootSignature: Data(repeating: 1, count: 64))
        let accountSignature = try AccountWireCodec.normalizedLowSSignature(sign(AccountTranscript.manifest(rootKeyID: unsignedAccount.rootKeyID, version: unsignedAccount.manifestVersion, notBefore: unsignedAccount.notBefore, expiresAt: unsignedAccount.expiresAt, previousDigest: nil, keys: unsignedAccount.keys)))
        let accountManifest = try AccountBootstrapManifest(rootKeyID: configuration.rootKeyID, manifestVersion: version, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, previousManifestDigest: nil, keys: accountKeys, rootSignature: accountSignature)
        guard rootPublicKey.isValidSignature(try P256.Signing.ECDSASignature(rawRepresentation: accountSignature), for: AccountTranscript.manifest(rootKeyID: accountManifest.rootKeyID, version: accountManifest.manifestVersion, notBefore: accountManifest.notBefore, expiresAt: accountManifest.expiresAt, previousDigest: nil, keys: accountManifest.keys))
        else { throw RootAuthorityError.invalidRootSignature }

        let sessionKeys = try [
            AccountSessionManifestKey(keyID: configuration.accessKeyID, purpose: .access, publicKey: leaves[.access]!.publicKey, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, status: .active),
            AccountSessionManifestKey(keyID: configuration.offlineLeaseKeyID, purpose: .offlineLease, publicKey: leaves[.offlineLease]!.publicKey, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, status: .active),
        ].sorted { $0.keyID < $1.keyID }
        let unsignedSession = try AccountSessionManifest(rootKeyID: configuration.rootKeyID, manifestVersion: version, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, keys: sessionKeys, rootSignature: Data(repeating: 1, count: 64))
        let sessionSignature = try AccountWireCodec.normalizedLowSSignature(sign(AccountSessionManifestCodec.transcript(unsignedSession)))
        let sessionManifest = try AccountSessionManifest(rootKeyID: configuration.rootKeyID, manifestVersion: version, notBefore: configuration.notBefore, expiresAt: configuration.expiresAt, keys: sessionKeys, rootSignature: sessionSignature)
        guard rootPublicKey.isValidSignature(try P256.Signing.ECDSASignature(rawRepresentation: sessionSignature), for: AccountSessionManifestCodec.transcript(sessionManifest))
        else { throw RootAuthorityError.invalidRootSignature }

        let accountResponse = try AccountBootstrapManifestResponse(current: accountManifest, overlap: [])
        let rootText = Data((AccountWireCodec.encodeBase64URL(configuration.rootPublicKey) + "\n").utf8)
        let privateFiles = try [
            "account-online-keys.json": accountPrivateRing(configuration.bootstrapKeyID, leaves[.bootstrapChallenge]!),
            "account-pagination-keys.json": accountPrivateRing(configuration.paginationKeyID, leaves[.trustPagination]!),
            "account-recovery-keys.json": accountPrivateRing(configuration.recoveryKeyID, leaves[.recoveryAuthorization]!),
            "session-access-keys.json": sessionPrivateRing(configuration.accessKeyID, leaves[.access]!),
            "session-offline-keys.json": sessionPrivateRing(configuration.offlineLeaseKeyID, leaves[.offlineLease]!),
        ]
        let publicFiles = try [
            "account-offline-root.pub": rootText,
            "session-offline-root.pub": rootText,
            "account-manifest.json": AccountWireCodec.encodeManifestResponse(accountResponse),
            "session-manifest.json": AccountSessionManifestCodec.encodeResponse(AccountSessionManifestResponse(current: sessionManifest)),
        ]
        return RootAuthorityArtifactSet(privateFiles: privateFiles, publicFiles: publicFiles)
    }

    private static func accountPrivateRing(_ keyID: String, _ key: RootAuthorityLeafKey) throws -> Data {
        try JSONSerialization.data(withJSONObject: [keyID: AccountWireCodec.encodeBase64URL(key.privateScalar)], options: [.sortedKeys, .withoutEscapingSlashes])
    }

    private static func sessionPrivateRing(_ keyID: String, _ key: RootAuthorityLeafKey) throws -> Data {
        try JSONSerialization.data(withJSONObject: ["kind": "account.session-private-key-ring.v1", "keys": [keyID: AccountWireCodec.encodeBase64URL(key.privateScalar)]], options: [.sortedKeys, .withoutEscapingSlashes])
    }

}

public enum RootAuthorityArtifactWriter {
    public static func write(_ artifacts: RootAuthorityArtifactSet, privateDirectory: URL, publicDirectory: URL) throws {
        let manager = FileManager.default
        try createDirectory(privateDirectory, manager: manager)
        try createDirectory(publicDirectory, manager: manager)
        let entries = artifacts.privateFiles.map { (privateDirectory.appendingPathComponent($0.key), $0.value, mode_t(0o600)) }
            + artifacts.publicFiles.map { (publicDirectory.appendingPathComponent($0.key), $0.value, mode_t(0o644)) }
        for (url, _, _) in entries where manager.fileExists(atPath: url.path) {
            throw RootAuthorityError.artifactAlreadyExists(url.path)
        }
        var created: [URL] = []
        do {
            for (url, data, permissions) in entries {
                try writeExclusive(data, to: url, permissions: permissions)
                created.append(url)
            }
        } catch {
            for url in created { try? manager.removeItem(at: url) }
            throw error
        }
    }

    public static func writePublicOnly(_ artifacts: RootAuthorityArtifactSet, directory: URL) throws {
        try writePublicOnly(artifacts, directory: directory) { data, url, permissions in
            try writeExclusive(data, to: url, permissions: permissions)
        }
    }

    static func writePublicOnly(
        _ artifacts: RootAuthorityArtifactSet,
        directory: URL,
        writeFile: (Data, URL, mode_t) throws -> Void
    ) throws {
        let expectedNames = Set(["session-offline-root.pub", "session-manifest.json"])
        guard artifacts.privateFiles.isEmpty,
              Set(artifacts.publicFiles.keys) == expectedNames
        else { throw RootAuthorityError.invalidConfiguration }
        let manager = FileManager.default
        try createDirectory(directory, manager: manager)
        let existingNames = try manager.contentsOfDirectory(atPath: directory.path)
        guard existingNames.isEmpty else {
            throw RootAuthorityError.artifactAlreadyExists(directory.appendingPathComponent(existingNames.sorted()[0]).path)
        }
        var created: [URL] = []
        do {
            for name in expectedNames.sorted() {
                let url = directory.appendingPathComponent(name)
                try writeFile(artifacts.publicFiles[name]!, url, 0o644)
                created.append(url)
            }
        } catch {
            for url in created { try? manager.removeItem(at: url) }
            throw error
        }
    }

    private static func createDirectory(_ url: URL, manager: FileManager) throws {
        var isDirectory: ObjCBool = false
        if manager.fileExists(atPath: url.path, isDirectory: &isDirectory) {
            guard isDirectory.boolValue else { throw RootAuthorityError.fileWriteFailed(url.path) }
        } else {
            try manager.createDirectory(at: url, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
            try manager.setAttributes([.posixPermissions: 0o700], ofItemAtPath: url.path)
        }
        var status = stat()
        guard Darwin.lstat(url.path, &status) == 0,
              (status.st_mode & S_IFMT) == S_IFDIR,
              status.st_uid == getuid(),
              (status.st_mode & 0o777) == 0o700,
              Darwin.access(url.path, W_OK) == 0
        else { throw RootAuthorityError.fileWriteFailed(url.path) }
    }

    static func writeExclusive(
        _ data: Data,
        to url: URL,
        permissions: mode_t,
        writeBytes: (Int32, UnsafeRawPointer, Int) -> Int = { Darwin.write($0, $1, $2) },
        synchronize: (Int32) -> Int32 = Darwin.fsync
    ) throws {
        var descriptor = Darwin.open(url.path, O_WRONLY | O_CREAT | O_EXCL | O_CLOEXEC, permissions)
        guard descriptor >= 0 else {
            if errno == EEXIST { throw RootAuthorityError.artifactAlreadyExists(url.path) }
            throw RootAuthorityError.fileWriteFailed(url.path)
        }
        var removeCreatedFile = true
        defer {
            if descriptor >= 0 { Darwin.close(descriptor) }
            if removeCreatedFile { Darwin.unlink(url.path) }
        }
        guard Darwin.fchmod(descriptor, permissions) == 0 else { throw RootAuthorityError.fileWriteFailed(url.path) }
        let succeeded = data.withUnsafeBytes { buffer -> Bool in
            guard let base = buffer.baseAddress else { return data.isEmpty }
            var offset = 0
            while offset < buffer.count {
                let count = writeBytes(descriptor, base.advanced(by: offset), buffer.count - offset)
                if count <= 0 { return false }
                offset += count
            }
            return true
        }
        guard succeeded else { throw RootAuthorityError.fileWriteFailed(url.path) }
        guard synchronize(descriptor) == 0 else { throw RootAuthorityError.fileWriteFailed(url.path) }
        guard Darwin.close(descriptor) == 0 else {
            descriptor = -1
            throw RootAuthorityError.fileWriteFailed(url.path)
        }
        descriptor = -1
        removeCreatedFile = false
    }
}
