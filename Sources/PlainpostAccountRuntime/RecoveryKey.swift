import CryptoKit
import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport

/// A printed recovery key: 256 random bits, shown once as 24 words and a code.
/// Only the seed's holder can use it; it is never stored or sent. Only the
/// public halves and signatures it derives leave this type's callers.
///
/// ```
/// words         = BIP39 English, 24 words (256 bits + 8-bit SHA-256 checksum)
/// deviceID      = UUID v4 shape of HKDF-SHA256(seed, salt: "", info: "Plainpost.RecoveryKey.v1.device")
/// signing key   = P-256 scalar of HKDF(seed, info: "Plainpost.RecoveryKey.v1.signing" || counter)
/// agreement key = P-256 scalar of HKDF(seed, info: "Plainpost.RecoveryKey.v1.agreement" || counter)
/// ```
/// No wallet semantics and no passphrase. A counter moves on only for a value
/// outside the curve's range.
public struct RecoveryKey: Sendable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    public enum Failure: Error, Equatable, Sendable {
        /// Not 24 words of the list, or their checksum fails. Says nothing of which.
        case wrongWords
        /// Not a recovery code.
        case wrongCode
    }

    private let seed: Data
    public let deviceID: AccountDeviceID
    /// The key's member identity. It lives as long as this value.
    public let identity: AccountDeviceIdentity

    public static let codeScheme = "plainpost-recovery:"

    public init(seed: Data) throws {
        guard seed.count == 32 else { throw AccountRuntimeError.cryptographicFailure }
        self.seed = seed
        let idBytes = Self.derive(seed, info: "Plainpost.RecoveryKey.v1.device", count: 16)
        deviceID = try AccountDeviceID(NodeAccountCrypto.uuidV4(idBytes))
        identity = try AccountDeviceIdentity(signingPrivateKey: Self.scalar(seed, info: "Plainpost.RecoveryKey.v1.signing"), agreementPrivateKey: Self.scalar(seed, info: "Plainpost.RecoveryKey.v1.agreement"))
    }

    /// A new key from the system's random source.
    public static func generate(random: @Sendable (Int) throws -> Data = AccountRandom.secure) throws -> RecoveryKey {
        let seed = try random(32)
        guard seed.count == 32, !seed.allSatisfy({ $0 == 0 }) else { throw AccountRuntimeError.cryptographicFailure }
        return try RecoveryKey(seed: seed)
    }

    /// Reads typed words. Case and spacing don't matter; the checksum catches a
    /// typo before any request is made.
    public init(words text: String) throws {
        let list = try Self.wordList()
        let typed = text.lowercased().split(whereSeparator: \.isWhitespace).map(String.init)
        guard typed.count == 24 else { throw Failure.wrongWords }
        var bits: [UInt8] = []
        bits.reserveCapacity(264)
        for word in typed {
            guard let index = list.index[word] else { throw Failure.wrongWords }
            for shift in stride(from: 10, through: 0, by: -1) { bits.append(UInt8((index >> shift) & 1)) }
        }
        var bytes = [UInt8](repeating: 0, count: 33)
        for (index, bit) in bits.enumerated() where bit == 1 { bytes[index / 8] |= 0x80 >> UInt8(index % 8) }
        let seed = Data(bytes.prefix(32))
        guard Data(SHA256.hash(data: seed)).first == bytes[32] else { throw Failure.wrongWords }
        try self.init(seed: seed)
    }

    /// The 24 words, for the page. Keep only while the page is on screen.
    public var words: [String] {
        guard let list = try? Self.wordList() else { return [] }
        let checksum = Data(SHA256.hash(data: seed)).first ?? 0
        let bytes = Array(seed) + [checksum]
        return (0 ..< 24).map { position in
            var value = 0
            for bit in 0 ..< 11 {
                let index = position * 11 + bit
                value = value << 1 | Int((bytes[index / 8] >> UInt8(7 - index % 8)) & 1)
            }
            return list.words[value]
        }
    }

    /// The code on the page: `plainpost-recovery:<base64url seed>[?origin=]`.
    public func code(origin: NodeEndpointURL?) -> String {
        var text = Self.codeScheme + AccountWireCodec.encodeBase64URL(seed)
        if let origin { text += "?origin=" + NodeJoinCode.queryEscape(origin.url.absoluteString) }
        return text
    }

    /// Reads a scanned code. Anything that isn't exactly a code is refused.
    public static func parseCode(_ text: String) throws -> (key: RecoveryKey, origin: NodeEndpointURL?) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard trimmed.hasPrefix(codeScheme), trimmed.utf8.count <= 2048 else { throw Failure.wrongCode }
        let parts = trimmed.dropFirst(codeScheme.count).split(separator: "?", maxSplits: 1, omittingEmptySubsequences: false)
        do {
            let key = try RecoveryKey(seed: AccountWireCodec.decodeBase64URL(String(parts[0]), exactBytes: 32))
            guard parts.count == 2 else { return (key, nil) }
            guard parts[1].hasPrefix("origin="), let value = String(parts[1].dropFirst("origin=".count)).removingPercentEncoding else { throw Failure.wrongCode }
            let origin = try NodeEndpointURL(value)
            guard key.code(origin: origin) == trimmed else { throw Failure.wrongCode }
            return (key, origin)
        } catch { throw Failure.wrongCode }
    }

    /// What a new key is bound to: the account, the head's Node, and the person (with their role) it recovers.
    public struct Binding: Equatable, Sendable, Codable {
        public let accountID: String
        public let personID: String
        public let role: String
        public let nodeID: String
        public let nodeSigningKeyDigest: Data
        public init(accountID: String, personID: String, role: String, nodeID: String, nodeSigningKeyDigest: Data) {
            self.accountID = accountID; self.personID = personID; self.role = role; self.nodeID = nodeID; self.nodeSigningKeyDigest = nodeSigningKeyDigest
        }
    }

    /// The key's own signed evidence for adding it (`account.recovery-member-evidence.v2`). Only its public half and
    /// signature are in it.
    public func memberEvidence(binding: Binding, issuedAt: Date) throws -> RecoveryMemberEvidenceV2 {
        let draft = try RecoveryMemberEvidenceV2(
            accountID: PlainpostAccountID(binding.accountID), deviceID: deviceID, personID: AccountPersonID(binding.personID), role: binding.role,
            nodeID: AccountDeviceID(binding.nodeID), nodeSigningKeyDigest: binding.nodeSigningKeyDigest, publicBundle: identity.publicBundle,
            issuedAt: issuedAt, selfSignature: Data(repeating: 1, count: 64)
        )
        return try draft.signed(identity.signature(for: draft.transcript))
    }

    // Nothing of the key in logs, crash reports' descriptions or dumps.
    public var description: String { "RecoveryKey" }
    public var debugDescription: String { "RecoveryKey" }
    public var customMirror: Mirror { Mirror(self, children: []) }

    #if DEBUG
    /// For tests that check these never reach a store or a command.
    public func derivedScalarsForTests() throws -> (signing: Data, agreement: Data) { try derivedScalarsForVectors() }
    #endif

    func derivedScalarsForVectors() throws -> (signing: Data, agreement: Data) {
        (try Self.scalar(seed, info: "Plainpost.RecoveryKey.v1.signing"), try Self.scalar(seed, info: "Plainpost.RecoveryKey.v1.agreement"))
    }

    private static func derive(_ seed: Data, info: String, counter: UInt8? = nil, count: Int) -> Data {
        var infoBytes = Data(info.utf8)
        if let counter { infoBytes.append(counter) }
        return HKDF<SHA256>.deriveKey(inputKeyMaterial: SymmetricKey(data: seed), salt: Data(), info: infoBytes, outputByteCount: count).withUnsafeBytes { Data($0) }
    }

    private static func scalar(_ seed: Data, info: String) throws -> Data {
        for counter in UInt8(0) ... UInt8.max {
            let candidate = derive(seed, info: info, counter: counter, count: 32)
            if (try? P256.Signing.PrivateKey(rawRepresentation: candidate)) != nil { return candidate }
        }
        throw AccountRuntimeError.cryptographicFailure
    }

    private struct WordList: Sendable {
        let words: [String]
        let index: [String: Int]
    }

    private static let loadedList: WordList? = {
        guard let url = Bundle.module.url(forResource: "bip39-english", withExtension: "txt"),
              let text = try? String(contentsOf: url, encoding: .utf8)
        else { return nil }
        let words = text.split(whereSeparator: \.isNewline).map(String.init)
        guard words.count == 2048 else { return nil }
        return WordList(words: words, index: Dictionary(uniqueKeysWithValues: words.enumerated().map { ($1, $0) }))
    }()

    private static func wordList() throws -> WordList {
        guard let list = loadedList else { throw AccountRuntimeError.cryptographicFailure }
        return list
    }
}
