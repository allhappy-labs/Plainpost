import CryptoKit
import Foundation
import os
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostProtocolTypes

/// The account bootstrap manifests an app verifies Central link documents (Batch 7) with: only public online keys,
/// each manifest authenticated under the offline root it names in the pinned root set
/// (docs/plans/2026-11-22-backup-root-design.md §2, §5, §6).
///
/// The Go core keeps the manifest current (#87: fetched from Central, verified, kept in the store's carried meta) and
/// is the only cache; the app reads it with `fromCore()`, which authenticates the core's response again under the
/// roots the app pins. The manifests the app bundles are the fallback (no core, a core that can't answer, a response
/// that doesn't authenticate). Design D6: the bundle may hold the current manifest and the next one, whose window
/// hasn't started yet, so a renewal ships before the current one expires.
public final class BootstrapKeyManifestStore: Sendable {
    /// Where the manifests in use came from.
    public enum Source: String, Sendable, Equatable {
        /// Only the manifests the app bundles.
        case bundled
        /// The core's response, with the bundled manifests it doesn't already hold.
        case core
    }

    public let rootSet: AccountRootSet
    public let source: Source
    /// Every authenticated manifest, the highest version first.
    public let manifests: [AccountBootstrapManifest]
    private let clock: @Sendable () -> Date

    private static let logger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "BootstrapKeyManifest")

    // MARK: Bundled public artifacts

    /// `Protocol/account-v1/fixtures/production-root-set.json`: the roots the apps pin. Read leniently: the backup's
    /// placeholder pins the primary alone until the owner hands over its public key (design D3).
    public static let bundledRootSetDescriptor: Data = resource("production-root-set")
    /// The primary's own descriptor, kept as the guard that the set's primary is the production root.
    public static let bundledRootDescriptor: Data = resource("production-root-descriptor")
    /// The manifests the app bundles, one document each (`central-bootstrap-manifest-v<N>.json`). Design D6: add the
    /// next version's document here (and its fixture) once it is signed; it is used from its `notBefore`.
    public static let bundledManifestResourceNames = ["central-bootstrap-manifest-v1"]
    public static let bundledManifests: [Data] = bundledManifestResourceNames.map(resource)

    /// The production root set. A set that doesn't parse, or whose primary isn't the descriptor's root, is a
    /// build defect.
    public static let bundledRootSet: AccountRootSet = {
        guard let parsed = try? AccountRootSet.parseDescriptor(bundledRootSetDescriptor, allowPending: true),
              let primary = parsed.set.roots.first,
              primary.keyID == bundledPrimaryRoot.keyID, primary.publicKey == bundledPrimaryRoot.publicKey
        else { fatalError("Invalid bundled production root set") }
        return parsed.set
    }()

    private static let bundledPrimaryRoot: (keyID: String, publicKey: Data) = {
        guard
            let object = try? JSONSerialization.jsonObject(with: bundledRootDescriptor) as? [String: Any],
            Set(object.keys) == Set(["applicationTag", "keyType", "publicKey", "publicKeySHA256", "rootKeyID", "version"]),
            object["applicationTag"] as? String == "com.marynavdovenko.Plainpost.account.offline-root.prod-2026-09",
            object["keyType"] as? String == "P-256 Secure Enclave signing key",
            object["version"] as? Int == 1,
            let keyID = object["rootKeyID"] as? String,
            AccountWireCodec.isKeyID(keyID),
            let encodedKey = object["publicKey"] as? String,
            let publicKey = try? AccountWireCodec.decodeBase64URL(encodedKey, exactBytes: 65),
            let expectedDigest = object["publicKeySHA256"] as? String,
            expectedDigest == SHA256.hash(data: publicKey).map({ String(format: "%02x", $0) }).joined()
        else { fatalError("Invalid bundled production root descriptor") }
        return (keyID, publicKey)
    }()
    public static var bundledOfflineRootKeyID: String { bundledPrimaryRoot.keyID }
    public static var bundledOfflineRootPublicKey: Data { bundledPrimaryRoot.publicKey }

    private static func resource(_ name: String) -> Data {
        guard let url = Bundle.module.url(forResource: name, withExtension: "json"), let data = try? Data(contentsOf: url) else {
            fatalError("Missing bundled resource \(name).json")
        }
        return data
    }

    // MARK: Building

    /// The store every app call site uses: the process core's manifest (`BootstrapManifestStatusRuntime`, installed
    /// with the core) over the bundled ones. With no core, or one that can't answer, the bundled manifests only.
    public static func fromCore(
        status: () -> CoreAPIV1.BootstrapManifestStatusResult? = BootstrapManifestStatusRuntime.read,
        clock: @escaping @Sendable () -> Date = Date.init
    ) throws -> BootstrapKeyManifestStore {
        try BootstrapKeyManifestStore(coreResponse: status().map { Data($0.response.utf8) }, clock: clock)
    }

    /// Authenticates the bundled manifests under `rootSet`; a bundle that doesn't is a build defect and throws. An
    /// expired bundle doesn't throw: the store then verifies nothing until the core holds a newer manifest.
    /// `coreResponse` (a `central.bootstrap-key-manifest-response.v1`) adds the manifests the bundle doesn't hold;
    /// one that doesn't authenticate, or carries a bundled version with other contents, is ignored.
    public init(
        rootSet: AccountRootSet = BootstrapKeyManifestStore.bundledRootSet,
        bundledManifests: [Data] = BootstrapKeyManifestStore.bundledManifests,
        coreResponse: Data? = nil,
        clock: @escaping @Sendable () -> Date = Date.init
    ) throws {
        let bundled = try bundledManifests.map { data -> AccountBootstrapManifest in
            do { return try AccountWireCodec.decodeManifest(data) } catch { throw AccountRuntimeError.untrustedResponse }
        }
        do { try rootSet.authenticate(bundled) } catch { throw AccountRuntimeError.untrustedResponse }
        var manifests = bundled
        var source = Source.bundled
        if let coreResponse {
            if let merged = Self.merge(coreResponse, into: bundled, rootSet: rootSet) {
                manifests = merged
                source = .core
            } else {
                Self.logger.error("The core's bootstrap manifest didn't authenticate under the pinned roots; using the bundled manifests")
            }
        }
        self.rootSet = rootSet
        self.source = source
        self.manifests = manifests.sorted { $0.manifestVersion > $1.manifestVersion }
        self.clock = clock
    }

    private static func merge(_ response: Data, into bundled: [AccountBootstrapManifest], rootSet: AccountRootSet) -> [AccountBootstrapManifest]? {
        guard let decoded = try? AccountWireCodec.decodeManifestResponse(response), (try? rootSet.authenticate(decoded)) != nil else { return nil }
        var merged = decoded.all
        for manifest in bundled {
            if let held = merged.first(where: { $0.manifestVersion == manifest.manifestVersion }) {
                guard held.digest == manifest.digest else { return nil }
            } else {
                merged.append(manifest)
            }
        }
        // Old bundled versions beyond the response's bound add nothing a link needs: keep the newest.
        merged.sort { $0.manifestVersion > $1.manifestVersion }
        merged = Array(merged.prefix(AccountV1Schema.centralBootstrapKeyManifestResponseV1OverlapMaxItems + 1))
        guard (try? rootSet.authenticate(merged)) != nil else { return nil }
        return merged
    }

    // MARK: Reading

    /// The manifests valid at `now`, the highest version first: the ones a link document may verify with.
    public func manifests(validAt now: Date? = nil) -> [AccountBootstrapManifest] {
        let now = now ?? clock()
        return manifests.filter { $0.isValid(at: now) }
    }

    /// Checks a Central link document (Batch 7, operation `central.document.verify`): an active `trust_pagination` key
    /// of a manifest valid now, valid at the issue time, revoked by none, issued at most five minutes after `now`.
    /// Returns the key it verified with, which the device hands its Node to pin.
    public func verifyCentralDocument(_ document: CentralDocumentV1, now: Date? = nil) throws -> CentralLinkVerifiedKey {
        let now = now ?? clock()
        let usable = manifests(validAt: now)
        guard !usable.isEmpty else { throw AccountRuntimeError.untrustedResponse }
        return try Self.verifyCentralDocument(document, manifests: usable, now: now)
    }

    static func verifyCentralDocument(_ document: CentralDocumentV1, manifests: [AccountBootstrapManifest], now: Date) throws -> CentralLinkVerifiedKey {
        guard document.issuedAt <= now.addingTimeInterval(300) else { throw AccountRuntimeError.untrustedResponse }
        var selected: Data?
        for candidate in manifests {
            for key in candidate.keys where key.keyID == document.serverKeyID {
                guard key.status == .active else { throw AccountRuntimeError.untrustedResponse }
                if selected == nil, key.purpose == .trustPagination,
                   let start = AccountWireCodec.parseTimestamp(key.notBefore), let end = AccountWireCodec.parseTimestamp(key.expiresAt),
                   document.issuedAt >= start, document.issuedAt < end {
                    selected = key.publicKey
                }
            }
        }
        guard let selected else { throw AccountRuntimeError.untrustedResponse }
        do {
            try AccountWireCodec.validateLowSSignature(document.signature)
            let key = try P256.Signing.PublicKey(x963Representation: selected)
            let raw = try P256.Signing.ECDSASignature(rawRepresentation: document.signature)
            guard key.isValidSignature(raw, for: document.transcript) else { throw AccountRuntimeError.untrustedResponse }
        } catch { throw AccountRuntimeError.untrustedResponse }
        return CentralLinkVerifiedKey(serverKeyID: document.serverKeyID, publicKey: selected)
    }
}

/// The Central key a Central link document verified with (Batch 7).
public struct CentralLinkVerifiedKey: Hashable, Sendable {
    public let serverKeyID: String
    public let publicKey: Data
}
