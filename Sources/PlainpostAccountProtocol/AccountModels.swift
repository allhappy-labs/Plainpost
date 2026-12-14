import Foundation
import PlainpostProtocolTypes

public enum AccountProtocolError: Error, Equatable, Sendable {
    case malformedWire
    case nonCanonicalValue
    case invalidIdentifier
    case invalidTimestamp
    case invalidSignature
    case invalidPublicKey
    case invalidTransition
    case invalidTrustHandshake
    case invalidRecord
    case rollback
    case equivocation
    case oversized
}

public struct PositiveUInt64: RawRepresentable, Codable, Hashable, Sendable, Comparable {
    public let value: UInt64
    public init(wire: String) throws {
        guard wire.count >= AccountV1Schema.positiveUInt64MinLength, wire.count <= AccountV1Schema.positiveUInt64MaxLength, wire.first != "0" else { throw AccountProtocolError.nonCanonicalValue }
        var result: UInt64 = 0
        for byte in wire.utf8 {
            guard byte >= 48 && byte <= 57 else { throw AccountProtocolError.nonCanonicalValue }
            let digit = UInt64(byte - 48)
            let (multiplied, overflowOne) = result.multipliedReportingOverflow(by: 10)
            let (next, overflowTwo) = multiplied.addingReportingOverflow(digit)
            guard !overflowOne, !overflowTwo else { throw AccountProtocolError.nonCanonicalValue }
            result = next
        }
        guard result > 0 else { throw AccountProtocolError.nonCanonicalValue }
        value = result
    }
    public init(_ value: UInt64) throws { guard value > 0 else { throw AccountProtocolError.nonCanonicalValue }; self.value = value }
    public init?(rawValue: UInt64) { guard rawValue > 0 else { return nil }; value = rawValue }
    public var rawValue: UInt64 { value }
    public var wireValue: String { String(value) }
    public static func < (lhs: Self, rhs: Self) -> Bool { lhs.value < rhs.value }
    public init(from decoder: Decoder) throws { try self.init(wire: try decoder.singleValueContainer().decode(String.self)) }
    public func encode(to encoder: Encoder) throws { var box = encoder.singleValueContainer(); try box.encode(wireValue) }
}

private func canonicalUUID(_ wire: String) throws -> String {
    guard wire.count == 36, UUID(uuidString: wire)?.uuidString.lowercased() == wire else { throw AccountProtocolError.invalidIdentifier }
    return wire
}
public struct PlainpostAccountID: RawRepresentable, Codable, Hashable, Sendable { public let rawValue: String; public init?(rawValue: String) { guard let value = try? canonicalUUID(rawValue) else { return nil }; self.rawValue = value }; public init(_ wire: String) throws { rawValue = try canonicalUUID(wire) }; public init(from decoder: Decoder) throws { try self.init(try decoder.singleValueContainer().decode(String.self)) }; public func encode(to encoder: Encoder) throws { var box = encoder.singleValueContainer(); try box.encode(rawValue) } }
public struct AccountDeviceID: RawRepresentable, Codable, Hashable, Sendable { public let rawValue: String; public init?(rawValue: String) { guard let value = try? canonicalUUID(rawValue) else { return nil }; self.rawValue = value }; public init(_ wire: String) throws { rawValue = try canonicalUUID(wire) }; public init(from decoder: Decoder) throws { try self.init(try decoder.singleValueContainer().decode(String.self)) }; public func encode(to encoder: Encoder) throws { var box = encoder.singleValueContainer(); try box.encode(rawValue) } }
/// A join code's offer on a Sync Node that is the account. A join request is addressed by its offer.
public struct NodeJoinOfferID: RawRepresentable, Codable, Hashable, Sendable { public let rawValue: String; public init?(rawValue: String) { guard let value = try? canonicalUUID(rawValue) else { return nil }; self.rawValue = value }; public init(_ wire: String) throws { rawValue = try canonicalUUID(wire) }; public init(from decoder: Decoder) throws { try self.init(try decoder.singleValueContainer().decode(String.self)) }; public func encode(to encoder: Encoder) throws { var box = encoder.singleValueContainer(); try box.encode(rawValue) } }
/// Opaque 32-byte HMAC output. It deliberately has no UUID/text representation.
public struct LogicalMailboxID: RawRepresentable, Codable, Hashable, Sendable {
    public let rawValue: Data
    public init?(rawValue: Data) { guard rawValue.count == 32 else { return nil }; self.rawValue = rawValue }
    public init(from decoder: Decoder) throws {
        let value = try AccountWireCodec.decodeBase64URL(try decoder.singleValueContainer().decode(String.self), exactBytes: 32)
        guard let result = Self(rawValue: value) else { throw AccountProtocolError.malformedWire }
        self = result
    }
    public func encode(to encoder: Encoder) throws { var box = encoder.singleValueContainer(); try box.encode(AccountWireCodec.encodeBase64URL(rawValue)) }
}
/// A positive, monotonically increasing account-trust epoch. It preserves the
/// `PositiveUInt64` single-string wire representation while preventing it from
/// being confused with revisions, key generations, or provider counters.
public struct AccountTrustEpoch: RawRepresentable, Codable, Hashable, Sendable, Comparable {
    public let rawValue: PositiveUInt64
    public init(rawValue: PositiveUInt64) { self.rawValue = rawValue }
    public init(wire: String) throws { try self.init(rawValue: PositiveUInt64(wire: wire)) }
    public var value: UInt64 { rawValue.value }
    public var wireValue: String { rawValue.wireValue }
    public static func < (lhs: Self, rhs: Self) -> Bool { lhs.rawValue < rhs.rawValue }
    public init(from decoder: Decoder) throws { try self.init(rawValue: PositiveUInt64(from: decoder)) }
    public func encode(to encoder: Encoder) throws { try rawValue.encode(to: encoder) }
}

public enum AccountPlatform: String, Codable, Sendable, CaseIterable {
    case macos, ios, syncNode = "sync_node"
    /// A recovery key: a member that can sign one
    /// thing, its own use. It never authenticates and is no device.
    case recovery

    /// A Mac, iPhone or iPad: what can hold a session, join or sign a change.
    public var isDevice: Bool { self == .macos || self == .ios }
}

public enum AccountKeyPurpose: String, Codable, Sendable, CaseIterable { case bootstrapChallenge = "bootstrap_challenge", trustPagination = "trust_pagination", recoveryAuthorization = "recovery_authorization" }
public enum AccountKeyStatus: String, Codable, Sendable, CaseIterable { case active, revoked }

public struct AccountPublicKeyBundle: Codable, Hashable, Sendable {
    public let signingKey: Data
    public let agreementKey: Data
    public init(signingKey: Data, agreementKey: Data) throws {
        guard signingKey != agreementKey, AccountP256SEC1Validator.isValidUncompressedPoint(signingKey), AccountP256SEC1Validator.isValidUncompressedPoint(agreementKey) else { throw AccountProtocolError.invalidPublicKey }
        self.signingKey = signingKey; self.agreementKey = agreementKey
    }
    private enum CodingKeys: String, CodingKey { case signingKey, agreementKey }
    public init(from decoder: Decoder) throws {
        let box = try decoder.container(keyedBy: CodingKeys.self)
        try self.init(signingKey: AccountWireCodec.decodeBase64URL(try box.decode(String.self, forKey: .signingKey), exactBytes: 65), agreementKey: AccountWireCodec.decodeBase64URL(try box.decode(String.self, forKey: .agreementKey), exactBytes: 65))
    }
    public func encode(to encoder: Encoder) throws { var box = encoder.container(keyedBy: CodingKeys.self); try box.encode(AccountWireCodec.encodeBase64URL(signingKey), forKey: .signingKey); try box.encode(AccountWireCodec.encodeBase64URL(agreementKey), forKey: .agreementKey) }
}

public struct AccountPriorRecordDigest: Codable, Hashable, Sendable { public let deviceID: AccountDeviceID; public let recordDigest: Data; public init(deviceID: AccountDeviceID, recordDigest: Data) throws { guard recordDigest.count == 32 else { throw AccountProtocolError.malformedWire }; self.deviceID = deviceID; self.recordDigest = recordDigest } }

public enum AccountTranscript {
    public static func part(_ value: Data) -> Data { var count = UInt32(value.count).bigEndian; return Data(bytes: &count, count: 4) + value }
    public static func parts(_ values: [Data]) -> Data { values.reduce(into: Data()) { $0 += part($1) } }
    public static func u16(_ value: UInt16) -> Data { var item = value.bigEndian; return Data(bytes: &item, count: 2) }
    public static func u64(_ value: UInt64) -> Data { var item = value.bigEndian; return Data(bytes: &item, count: 8) }
    public static func uuid(_ value: String) -> Data { var uuid = UUID(uuidString: value)!.uuid; return withUnsafeBytes(of: &uuid) { Data($0) } }
    public static func manifest(rootKeyID: String, version: PositiveUInt64, notBefore: String, expiresAt: String, previousDigest: Data?, keys: [AccountBootstrapKey]) -> Data { var values = [Data("Plainpost.CentralBootstrapKeyManifest.v1".utf8), u16(1), Data(rootKeyID.utf8), u64(version.value), Data(notBefore.utf8), Data(expiresAt.utf8), previousDigest ?? Data(), u16(UInt16(keys.count))]; for key in keys { values += [Data(key.keyID.utf8), Data(key.purpose.rawValue.utf8), key.publicKey, Data(key.notBefore.utf8), Data(key.expiresAt.utf8), Data(key.status.rawValue.utf8)] }; return parts(values) }
}

public struct AccountBootstrapKey: Codable, Hashable, Sendable { public let keyID: String; public let purpose: AccountKeyPurpose; public let publicKey: Data; public let notBefore: String; public let expiresAt: String; public let status: AccountKeyStatus; public init(keyID: String, purpose: AccountKeyPurpose, publicKey: Data, notBefore: String, expiresAt: String, status: AccountKeyStatus) throws { guard AccountWireCodec.isKeyID(keyID), AccountP256SEC1Validator.isValidUncompressedPoint(publicKey), let start = AccountWireCodec.parseTimestamp(notBefore), let end = AccountWireCodec.parseTimestamp(expiresAt), start < end else { throw AccountProtocolError.malformedWire }; self.keyID = keyID; self.purpose = purpose; self.publicKey = publicKey; self.notBefore = notBefore; self.expiresAt = expiresAt; self.status = status } }
public struct AccountBootstrapManifest: Codable, Hashable, Sendable { public let rootKeyID: String; public let manifestVersion: PositiveUInt64; public let notBefore: String; public let expiresAt: String; public let previousManifestDigest: Data?; public let keys: [AccountBootstrapKey]; public let rootSignature: Data; public init(rootKeyID: String, manifestVersion: PositiveUInt64, notBefore: String, expiresAt: String, previousManifestDigest: Data?, keys: [AccountBootstrapKey], rootSignature: Data) throws { guard AccountWireCodec.isKeyID(rootKeyID), rootSignature.count == 64, keys.count >= AccountV1Schema.centralBootstrapKeyManifestV1KeysMinItems, keys.count <= AccountV1Schema.centralBootstrapKeyManifestV1KeysMaxItems, keys.map(\.keyID) == keys.map(\.keyID).sorted(), Set(keys.map(\.keyID)).count == keys.count, let start = AccountWireCodec.parseTimestamp(notBefore), let end = AccountWireCodec.parseTimestamp(expiresAt), start < end else { throw AccountProtocolError.malformedWire }; self.rootKeyID = rootKeyID; self.manifestVersion = manifestVersion; self.notBefore = notBefore; self.expiresAt = expiresAt; self.previousManifestDigest = previousManifestDigest; self.keys = keys; self.rootSignature = rootSignature } }
public struct AccountBootstrapManifestResponse: Hashable, Sendable {
    public let current: AccountBootstrapManifest
    public let overlap: [AccountBootstrapManifest]
    public init(current: AccountBootstrapManifest, overlap: [AccountBootstrapManifest]) throws {
        guard overlap.count <= AccountV1Schema.centralBootstrapKeyManifestResponseV1OverlapMaxItems else { throw AccountProtocolError.oversized }
        self.current = current
        self.overlap = overlap
    }
    public var all: [AccountBootstrapManifest] { [current] + overlap }
}
