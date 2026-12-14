import CryptoKit
import Foundation
import PlainpostProtocolTypes

/// One offline root a verifier pins: the scope a manifest names in its signed `rootKeyID`, how it signs, and its
/// public key (docs/plans/2026-11-22-backup-root-design.md §2).
public struct AccountPinnedRoot: Hashable, Sendable {
    public let keyID: String
    public let suite: String
    public let publicKey: Data

    public init(keyID: String, suite: String, publicKey: Data) {
        self.keyID = keyID
        self.suite = suite
        self.publicKey = publicKey
    }
}

/// One or two pinned offline roots with equal authority (design D1): either signs a Central key manifest. Go's
/// `account.RootSet`; vectors `Protocol/account-v1/fixtures/root-set-v1.json` (`RootSetVectorTests`).
public struct AccountRootSet: Hashable, Sendable {
    public static let maxRoots = 2
    public static let descriptorKind = "plainpost.offline-root-set.v1"
    public static let suiteP256V1 = "p256-v1"

    public let roots: [AccountPinnedRoot]

    /// Refuses an empty set, more than two roots, an unknown suite, an invalid key ID or P-256 key, and two roots
    /// sharing an ID or a key: a root is authority, so an unknown one refuses the whole configuration.
    public init(_ roots: [AccountPinnedRoot]) throws {
        guard !roots.isEmpty, roots.count <= Self.maxRoots else { throw AccountProtocolError.invalidPublicKey }
        for (index, root) in roots.enumerated() {
            guard root.suite == Self.suiteP256V1, AccountWireCodec.isKeyID(root.keyID),
                  AccountP256SEC1Validator.isValidUncompressedPoint(root.publicKey),
                  (try? P256.Signing.PublicKey(x963Representation: root.publicKey)) != nil
            else { throw AccountProtocolError.invalidPublicKey }
            for earlier in roots[..<index] where earlier.keyID == root.keyID || earlier.publicKey == root.publicKey {
                throw AccountProtocolError.invalidPublicKey
            }
        }
        self.roots = roots
    }

    public func root(named keyID: String) -> AccountPinnedRoot? { roots.first { $0.keyID == keyID } }

    public func holdsKey(_ publicKey: Data) -> Bool { roots.contains { $0.publicKey == publicKey } }

    /// A parsed `plainpost.offline-root-set.v1` descriptor: the roots it pins and the placeholders still waiting for
    /// the owner's public key.
    public struct Descriptor: Hashable, Sendable {
        public let set: AccountRootSet
        public let pending: [String]
    }

    /// Reads `production-root-set.json`'s format. An entry `{"pending": "…"}` is a marked placeholder: with
    /// `allowPending` (the apps) the real entries are pinned and the placeholders listed, but one real root is still
    /// needed; without it (release verification) any placeholder refuses the document.
    public static func parseDescriptor(_ data: Data, allowPending: Bool) throws -> Descriptor {
        try AccountWireCodec.validateUniqueJSONKeys(data, maximumBytes: 16 * 1024)
        guard let object = try? JSONSerialization.jsonObject(with: data) as? [String: Any],
              Set(object.keys) == ["kind", "version", "roots"],
              object["kind"] as? String == descriptorKind,
              let version = object["version"] as? NSNumber, !Self.isBool(version), version == 1,
              let entries = object["roots"] as? [Any], !entries.isEmpty, entries.count <= maxRoots
        else { throw AccountProtocolError.malformedWire }
        var roots: [AccountPinnedRoot] = []
        var pending: [String] = []
        for entry in entries {
            guard let fields = entry as? [String: Any] else { throw AccountProtocolError.malformedWire }
            if Set(fields.keys) == ["pending"] {
                guard let text = fields["pending"] as? String, !text.isEmpty, text.utf8.count <= 512 else { throw AccountProtocolError.malformedWire }
                pending.append(text)
                continue
            }
            guard Set(fields.keys) == ["rootKeyID", "suite", "publicKey", "publicKeySHA256"],
                  let keyID = fields["rootKeyID"] as? String, let suite = fields["suite"] as? String,
                  let encoded = fields["publicKey"] as? String, let digest = fields["publicKeySHA256"] as? String
            else { throw AccountProtocolError.malformedWire }
            let publicKey = try AccountWireCodec.decodeBase64URL(encoded, exactBytes: 65)
            guard digest == SHA256.hash(data: publicKey).map({ String(format: "%02x", $0) }).joined() else { throw AccountProtocolError.invalidPublicKey }
            roots.append(AccountPinnedRoot(keyID: keyID, suite: suite, publicKey: publicKey))
        }
        guard pending.isEmpty || allowPending else { throw AccountProtocolError.malformedWire }
        return Descriptor(set: try AccountRootSet(roots), pending: pending)
    }

    private static func isBool(_ number: NSNumber) -> Bool { CFGetTypeID(number) == CFBooleanGetTypeID() }

    // MARK: Manifests

    /// Authenticates a `central.bootstrap-key-manifest-response.v1` (Go's `ParseHeldManifests`): every manifest
    /// verifies under the pinned root it names, the versions are unique and `current` is the highest. Time isn't
    /// checked: a held response stays readable after it expires; `AccountBootstrapManifestResponse.current(at:)`
    /// picks what is usable now.
    public func authenticate(_ response: AccountBootstrapManifestResponse) throws {
        try authenticate(response.all)
        guard response.overlap.allSatisfy({ $0.manifestVersion < response.current.manifestVersion }) else { throw AccountProtocolError.malformedWire }
    }

    /// Authenticates a list of manifests (Go's `NewManifestService`): each under the pinned root it names, at most
    /// five, versions unique, no online key equal to a pinned root, no public key used twice.
    public func authenticate(_ manifests: [AccountBootstrapManifest]) throws {
        guard !manifests.isEmpty, manifests.count <= AccountV1Schema.centralBootstrapKeyManifestResponseV1OverlapMaxItems + 1 else { throw AccountProtocolError.oversized }
        var versions = Set<UInt64>()
        var publicKeys = Set<Data>()
        for manifest in manifests {
            try authenticate(manifest)
            for key in manifest.keys {
                guard !holdsKey(key.publicKey), publicKeys.insert(key.publicKey).inserted else { throw AccountProtocolError.invalidPublicKey }
            }
            guard versions.insert(manifest.manifestVersion.value).inserted else { throw AccountProtocolError.equivocation }
        }
    }

    /// One manifest under the pinned root it names (Go's `validateManifest`): a root the set doesn't pin signs
    /// nothing; every key's window lies inside the manifest's; the root signature is low-S and verifies.
    public func authenticate(_ manifest: AccountBootstrapManifest) throws {
        guard let root = root(named: manifest.rootKeyID), root.suite == Self.suiteP256V1,
              let start = AccountWireCodec.parseTimestamp(manifest.notBefore), let end = AccountWireCodec.parseTimestamp(manifest.expiresAt), start < end
        else { throw AccountProtocolError.invalidSignature }
        for key in manifest.keys {
            guard let keyStart = AccountWireCodec.parseTimestamp(key.notBefore), let keyEnd = AccountWireCodec.parseTimestamp(key.expiresAt),
                  keyStart >= start, keyEnd <= end, keyStart < keyEnd,
                  (try? P256.Signing.PublicKey(x963Representation: key.publicKey)) != nil
            else { throw AccountProtocolError.invalidPublicKey }
        }
        do {
            try AccountWireCodec.validateLowSSignature(manifest.rootSignature)
            let key = try P256.Signing.PublicKey(x963Representation: root.publicKey)
            let signature = try P256.Signing.ECDSASignature(rawRepresentation: manifest.rootSignature)
            guard key.isValidSignature(signature, for: manifest.signedTranscript) else { throw AccountProtocolError.invalidSignature }
        } catch { throw AccountProtocolError.invalidSignature }
    }
}

extension AccountBootstrapManifest {
    /// The bytes the offline root signs (`Plainpost.CentralBootstrapKeyManifest.v1`).
    public var signedTranscript: Data {
        AccountTranscript.manifest(rootKeyID: rootKeyID, version: manifestVersion, notBefore: notBefore, expiresAt: expiresAt, previousDigest: previousManifestDigest, keys: keys)
    }

    /// Go's `ManifestDigest`: two signed manifests with one version differ here.
    public var digest: Data { Data(SHA256.hash(data: signedTranscript + AccountTranscript.part(rootSignature))) }

    /// Whether `now` lies in the manifest's window [notBefore, expiresAt).
    public func isValid(at now: Date) -> Bool {
        guard let start = AccountWireCodec.parseTimestamp(notBefore), let end = AccountWireCodec.parseTimestamp(expiresAt) else { return false }
        return now >= start && now < end
    }
}

extension AccountBootstrapManifestResponse {
    /// The highest version valid at `now` (Go's `ManifestService.current`), or nil when none is.
    public func current(at now: Date) -> AccountBootstrapManifest? {
        all.filter { $0.isValid(at: now) }.max { $0.manifestVersion < $1.manifestVersion }
    }
}
