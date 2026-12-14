import CryptoKit
import Foundation
import PlainpostAccountProtocol
#if canImport(Security)
import Security
import OSLog

private let accountKeychainLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "account-session")
#endif

public enum AccountRuntimeError: Error, Equatable, Sendable { case secretUnavailable, corruptSecret, cryptographicFailure, untrustedResponse, transportFailure, cancelled }

public enum PlainpostAccountSharedKeychain {
    public static let accessGroup = "9XN7WN8JN2.com.marynavdovenko.Plainpost.AccountShared"
}

/// The iOS app's own Keychain access group: its application identifier, which
/// is always an entitled group. Secret-bearing Sync Node setup material uses it
/// so the Notification Service extension, which shares the app's first
/// `keychain-access-groups` entry (`…com.marynavdovenko.Plainpost.notifications`),
/// can never read it.
public enum PlainpostIOSAppKeychain {
    public static let accessGroup = "9XN7WN8JN2.com.marynavdovenko.Plainpost.iOS"
    /// The group shared with the Notification Service extension, which is
    /// also the iOS app's default group for items written without one. It is
    /// named only to move earlier Sync Node records out of it.
    public static let notificationsAccessGroup = "9XN7WN8JN2.com.marynavdovenko.Plainpost.notifications"
}

/// The Mac app's own Keychain access group: its application identifier, which is always an
/// entitled group. The hosted session (its session and refresh tokens) lives here, so the
/// PlainpostService process, which shares only `PlainpostAccountSharedKeychain.accessGroup` (the
/// app's default group for items written without one), can never read it.
public enum PlainpostMacAppKeychain {
    public static let accessGroup = "9XN7WN8JN2.com.marynavdovenko.Plainpost"
}

public struct AccountSecretKey: Hashable, Sendable {
    public let service: String
    public let account: String
    public let accessGroup: String?
    public init(service: String, account: String, accessGroup: String? = nil) {
        self.service = service
        self.account = account
        self.accessGroup = accessGroup
    }
}
public enum AccountSecretAccessibility: Sendable, Equatable { case afterFirstUnlockThisDeviceOnly }
public struct AccountSecretAttributes: Sendable, Equatable { public let accessibility: AccountSecretAccessibility; public let synchronizable: Bool; public static let deviceOnly = AccountSecretAttributes(accessibility: .afterFirstUnlockThisDeviceOnly, synchronizable: false); public init(accessibility: AccountSecretAccessibility, synchronizable: Bool) { self.accessibility = accessibility; self.synchronizable = synchronizable } }
public struct AccountSecretRecord: Sendable, Equatable { public let value: Data; public let attributes: AccountSecretAttributes; public init(value: Data, attributes: AccountSecretAttributes) { self.value = value; self.attributes = attributes } }

public protocol AccountSecretStoring: Sendable {
    func load(_ key: AccountSecretKey) throws -> AccountSecretRecord?
    func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws
    /// Atomically changes a record only when its complete previous value still
    /// matches. This is the cross-instance primitive for versioned account
    /// records; callers must not emulate it with load followed by replace.
    func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool
    func delete(_ key: AccountSecretKey) throws
}

/// A store that can list the item names it holds under one service: how a device finds the
/// verified chains it keeps when the membership naming them is gone (`NodeAccountReconnect`).
public protocol AccountSecretListing: Sendable {
    func accounts(service: String, accessGroup: String?) throws -> [String]
}

extension InMemoryAccountSecretStore: AccountSecretListing {
    public func accounts(service: String, accessGroup: String?) throws -> [String] {
        lock.lock(); defer { lock.unlock() }
        return records.keys.filter { $0.service == service && (accessGroup == nil || $0.accessGroup == accessGroup) }.map(\.account).sorted()
    }
}

public final class InMemoryAccountSecretStore: AccountSecretStoring, @unchecked Sendable {
    private let lock = NSLock(); public private(set) var records: [AccountSecretKey: AccountSecretRecord] = [:]
    public init() {}
    public func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? { lock.lock(); defer { lock.unlock() }; return records[key] }
    public func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws { lock.lock(); defer { lock.unlock() }; records[key] = AccountSecretRecord(value: value, attributes: attributes) }
    public func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool {
        lock.lock(); defer { lock.unlock() }
        guard records[key]?.value == expected else { return false }
        records[key] = AccountSecretRecord(value: replacement, attributes: attributes)
        return true
    }
    public func delete(_ key: AccountSecretKey) throws { lock.lock(); defer { lock.unlock() }; records.removeValue(forKey: key) }
}

#if canImport(Security)
public final class KeychainAccountSecretStore: AccountSecretStoring, AccountSecretListing, @unchecked Sendable {
    public init() {}
    public func load(_ key: AccountSecretKey) throws -> AccountSecretRecord? {
        var query = baseQuery(for: key)
        query[kSecReturnAttributes as String] = true
        query[kSecReturnData as String] = true
        query[kSecMatchLimit as String] = kSecMatchLimitOne
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return nil }
        guard status == errSecSuccess, let item = result as? [String: Any], let data = item[kSecValueData as String] as? Data else {
            Self.logFailure("read", status: status, key: key)
            throw AccountRuntimeError.secretUnavailable
        }
        guard item[kSecAttrAccessible as String] as? String == (kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly as String), item[kSecAttrSynchronizable as String] as? Bool != true else { throw AccountRuntimeError.corruptSecret }
        return AccountSecretRecord(value: data, attributes: .deviceOnly)
    }
    public func replace(_ value: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws {
        guard attributes == .deviceOnly else { throw AccountRuntimeError.secretUnavailable }
        let query = baseQuery(for: key)
        let replacement: [String: Any] = [kSecValueData as String: value, kSecAttrGeneric as String: Self.recordDigest(value), kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly]
        let status = SecItemUpdate(query as CFDictionary, replacement as CFDictionary)
        if status == errSecSuccess { return }
        guard status == errSecItemNotFound else { Self.logFailure("update", status: status, key: key); throw AccountRuntimeError.secretUnavailable }
        var add = query; add[kSecValueData as String] = value; add[kSecAttrGeneric as String] = Self.recordDigest(value); add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        let addStatus = SecItemAdd(add as CFDictionary, nil)
        guard addStatus == errSecSuccess else { Self.logFailure("add", status: addStatus, key: key); throw AccountRuntimeError.secretUnavailable }
    }
    public func compareAndSwap(expected: Data?, replacement: Data, key: AccountSecretKey, attributes: AccountSecretAttributes) throws -> Bool {
        guard attributes == .deviceOnly else { throw AccountRuntimeError.secretUnavailable }
        let base = baseQuery(for: key)
        if let expected {
            var query = base
            query[kSecAttrGeneric as String] = Self.recordDigest(expected)
            let replacementAttributes: [String: Any] = [kSecValueData as String: replacement, kSecAttrGeneric as String: Self.recordDigest(replacement), kSecAttrAccessible as String: kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly]
            let status = SecItemUpdate(query as CFDictionary, replacementAttributes as CFDictionary)
            if status == errSecSuccess { return true }
            if status == errSecItemNotFound { return false }
            Self.logFailure("swap", status: status, key: key)
            throw AccountRuntimeError.secretUnavailable
        }
        var add = base
        add[kSecValueData as String] = replacement
        add[kSecAttrGeneric as String] = Self.recordDigest(replacement)
        add[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly
        let status = SecItemAdd(add as CFDictionary, nil)
        if status == errSecSuccess { return true }
        if status == errSecDuplicateItem { return false }
        Self.logFailure("add", status: status, key: key)
        throw AccountRuntimeError.secretUnavailable
    }
    public func delete(_ key: AccountSecretKey) throws {
        let query = baseQuery(for: key)
        let status = SecItemDelete(query as CFDictionary)
        guard status == errSecSuccess || status == errSecItemNotFound else { Self.logFailure("delete", status: status, key: key); throw AccountRuntimeError.secretUnavailable }
    }
    /// The item names under `service` (attributes only: no secret is read).
    public func accounts(service: String, accessGroup: String?) throws -> [String] {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: service,
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
            kSecMatchLimit as String: kSecMatchLimitAll,
            kSecReturnAttributes as String: true,
        ]
        if let accessGroup { query[kSecAttrAccessGroup as String] = accessGroup }
        var result: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        if status == errSecItemNotFound { return [] }
        guard status == errSecSuccess, let items = result as? [[String: Any]] else {
            Self.logFailure("list", status: status, key: AccountSecretKey(service: service, account: "*", accessGroup: accessGroup))
            throw AccountRuntimeError.secretUnavailable
        }
        return items.compactMap { $0[kSecAttrAccount as String] as? String }.sorted()
    }
    /// The OSStatus, so a locked device (-25308, errSecInteractionNotAllowed) can be told from a
    /// missing entitlement or a damaged item. The item's name keeps only its non-identifying parts.
    private static func logFailure(_ operation: String, status: OSStatus, key: AccountSecretKey) {
        let name = key.account.split(separator: ".").map { $0.count >= 16 ? "*" : String($0) }.joined(separator: ".")
        accountKeychainLogger.error("keychain_failed op=\(operation, privacy: .public) status=\(status, privacy: .public) item=\(name, privacy: .public)")
    }
    private func baseQuery(for key: AccountSecretKey) -> [String: Any] {
        var query: [String: Any] = [
            kSecClass as String: kSecClassGenericPassword,
            kSecAttrService as String: key.service,
            kSecAttrAccount as String: key.account,
            kSecAttrSynchronizable as String: false,
            kSecUseDataProtectionKeychain as String: true,
        ]
        if let accessGroup = key.accessGroup {
            query[kSecAttrAccessGroup as String] = accessGroup
        }
        return query
    }

    private static func recordDigest(_ value: Data) -> Data { Data(SHA256.hash(data: value)) }
}
#endif

struct AccountOpaqueSigningIdentity: @unchecked Sendable {
    let publicKey: Data
    let persistentReference: Data
    let sign: @Sendable (Data) throws -> Data
    init(publicKey: Data, persistentReference: Data, sign: @escaping @Sendable (Data) throws -> Data) throws {
        guard !persistentReference.isEmpty else { throw AccountRuntimeError.corruptSecret }
        do { _ = try P256.Signing.PublicKey(x963Representation: publicKey) } catch { throw AccountRuntimeError.corruptSecret }
        self.publicKey = publicKey
        self.persistentReference = persistentReference
        self.sign = sign
    }
}

struct AccountOpaqueAgreementIdentity: @unchecked Sendable {
    let publicKey: Data
    let persistentReference: Data
    let sharedSecret: @Sendable (Data) throws -> AccountSharedSecret
    init(publicKey: Data, persistentReference: Data, sharedSecret: @escaping @Sendable (Data) throws -> AccountSharedSecret) throws {
        guard !persistentReference.isEmpty else { throw AccountRuntimeError.corruptSecret }
        do { _ = try P256.KeyAgreement.PublicKey(x963Representation: publicKey) } catch { throw AccountRuntimeError.corruptSecret }
        self.publicKey = publicKey; self.persistentReference = persistentReference; self.sharedSecret = sharedSecret
    }
}

/// CryptoKit intentionally does not expose a public initializer for
/// `SharedSecret`.  Security.framework therefore returns the ECDH bytes for
/// Secure Enclave keys, and this small internal value preserves the same KDF
/// seam used by CryptoKit's `SharedSecret` without exporting private material.
struct AccountSharedSecret: @unchecked Sendable {
    private let bytes: Data

    init(_ bytes: Data) { self.bytes = bytes }
    init(_ shared: SharedSecret) {
        self.bytes = shared.withUnsafeBytes { Data($0) }
    }

    func hkdfDerivedSymmetricKey<H: HashFunction>(
        using hashFunction: H.Type,
        salt: Data,
        sharedInfo: Data,
        outputByteCount: Int
    ) -> SymmetricKey {
        HKDF<H>.deriveKey(
            inputKeyMaterial: SymmetricKey(data: bytes),
            salt: salt,
            info: sharedInfo,
            outputByteCount: outputByteCount
        )
    }
}

public struct AccountDeviceIdentity: @unchecked Sendable, Equatable, CustomStringConvertible, CustomDebugStringConvertible, CustomReflectable {
    // Private keys never show in a log, a crash report's description or a dump.
    public var description: String { "AccountDeviceIdentity" }
    public var debugDescription: String { "AccountDeviceIdentity" }
    public var customMirror: Mirror { Mirror(self, children: []) }
    public let publicBundle: AccountPublicKeyBundle
    private let signingPrivateKey: Data?
    private let opaqueSigning: AccountOpaqueSigningIdentity?
    private let agreementPrivateKey: Data?
    private let opaqueAgreement: AccountOpaqueAgreementIdentity?
    init(signingPrivateKey: Data, agreementPrivateKey: Data) throws {
        guard signingPrivateKey.count == 32, agreementPrivateKey.count == 32 else { throw AccountRuntimeError.corruptSecret }
        do {
            let signing = try P256.Signing.PrivateKey(rawRepresentation: signingPrivateKey)
            let agreement = try P256.KeyAgreement.PrivateKey(rawRepresentation: agreementPrivateKey)
            self.signingPrivateKey = signingPrivateKey; self.opaqueSigning = nil; self.agreementPrivateKey = agreementPrivateKey; self.opaqueAgreement = nil
            self.publicBundle = try AccountPublicKeyBundle(signingKey: signing.publicKey.x963Representation, agreementKey: agreement.publicKey.x963Representation)
        } catch { throw AccountRuntimeError.corruptSecret }
    }
    init(opaqueSigning: AccountOpaqueSigningIdentity, opaqueAgreement: AccountOpaqueAgreementIdentity) throws {
        do {
            signingPrivateKey = nil; self.opaqueSigning = opaqueSigning; agreementPrivateKey = nil; self.opaqueAgreement = opaqueAgreement
            publicBundle = try AccountPublicKeyBundle(signingKey: opaqueSigning.publicKey, agreementKey: opaqueAgreement.publicKey)
        } catch { throw AccountRuntimeError.corruptSecret }
    }
    public static func generate() throws -> AccountDeviceIdentity { try AccountDeviceIdentity(signingPrivateKey: P256.Signing.PrivateKey().rawRepresentation, agreementPrivateKey: P256.KeyAgreement.PrivateKey().rawRepresentation) }
    public func signature(for transcript: Data) throws -> Data {
        do {
            let raw: Data
            if let opaqueSigning { raw = try opaqueSigning.sign(transcript) }
            else if let signingPrivateKey { raw = try P256.Signing.PrivateKey(rawRepresentation: signingPrivateKey).signature(for: transcript).rawRepresentation }
            else { throw AccountRuntimeError.corruptSecret }
            let normalized = Self.normalizedLowS(raw)
            try AccountWireCodec.validateLowSSignature(normalized)
            return normalized
        } catch { throw AccountRuntimeError.cryptographicFailure }
    }
    func sharedSecret(with peerPublicKey: Data) throws -> AccountSharedSecret {
        do {
            if let opaqueAgreement { return try opaqueAgreement.sharedSecret(peerPublicKey) }
            guard let agreementPrivateKey else { throw AccountRuntimeError.corruptSecret }
            return AccountSharedSecret(try P256.KeyAgreement.PrivateKey(rawRepresentation: agreementPrivateKey).sharedSecretFromKeyAgreement(with: P256.KeyAgreement.PublicKey(x963Representation: peerPublicKey)))
        }
        catch { throw AccountRuntimeError.cryptographicFailure }
    }
    func privateKeyMaterialForStorage() -> (signing: Data?, opaqueSigningReference: Data?, agreement: Data?, opaqueAgreementReference: Data?) { (signingPrivateKey, opaqueSigning?.persistentReference, agreementPrivateKey, opaqueAgreement?.persistentReference) }
    public static func == (lhs: AccountDeviceIdentity, rhs: AccountDeviceIdentity) -> Bool { lhs.publicBundle == rhs.publicBundle }
    static let p256Order = Data(hexIdentity: "FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551")!
    private static let p256HalfOrder = Data(hexIdentity: "7FFFFFFF800000007FFFFFFFFFFFFFFFDE737D56D38BCF4279DCE5617E3192A8")!
    static func normalizedLowS(_ signature: Data) -> Data {
        guard signature.count == 64 else { return signature }
        let r = Data(signature.prefix(32)), s = Data(signature.suffix(32))
        guard p256HalfOrder.lexicographicallyPrecedes(s), s != p256HalfOrder else { return signature }
        var result = Array(p256Order); let source = Array(s); var borrow = 0
        for index in stride(from: 31, through: 0, by: -1) { let difference = Int(result[index]) - Int(source[index]) - borrow; if difference < 0 { result[index] = UInt8(difference + 256); borrow = 1 } else { result[index] = UInt8(difference); borrow = 0 } }
        return r + Data(result)
    }
}

/// This device's account Keychain: its device identity (the keys a Node account knows it
/// by), its trust state (`AccountTrustStore`) and its Node-account membership
/// (`NodeAccountStore`). The item names stay as they are, so existing devices keep their
/// identity.
public final class AccountCredentialStore: @unchecked Sendable {
    private let secretStore: any AccountSecretStoring; private let service: String; private let accessGroup: String?; private let lock = NSRecursiveLock()
    private let secureEnclaveIdentityProvider: (@Sendable () throws -> AccountOpaqueSigningIdentity?)?
    private let secureEnclaveIdentityResolver: (@Sendable (Data) throws -> AccountOpaqueSigningIdentity)?
    private let secureEnclaveAgreementProvider: (@Sendable () throws -> AccountOpaqueAgreementIdentity?)?
    private let secureEnclaveAgreementResolver: (@Sendable (Data) throws -> AccountOpaqueAgreementIdentity)?
    private let trustStore: AccountTrustStore
    private func key(_ account: String) -> AccountSecretKey {
        AccountSecretKey(service: service, account: account, accessGroup: accessGroup)
    }
    private var signingKey: AccountSecretKey { key("identity.signing.v1") }
    private var agreementKey: AccountSecretKey { key("identity.agreement.v1") }
    public convenience init(secretStore: any AccountSecretStoring = KeychainAccountSecretStore(), service: String = "com.marynavdovenko.Plainpost.Account", accessGroup: String? = nil) {
        self.init(secretStore: secretStore, service: service, accessGroup: accessGroup, secureEnclaveIdentityProvider: nil, secureEnclaveIdentityResolver: nil, secureEnclaveAgreementProvider: nil, secureEnclaveAgreementResolver: nil, trustStore: nil)
    }
    init(secretStore: any AccountSecretStoring, service: String, accessGroup: String? = nil, secureEnclaveIdentityProvider: (@Sendable () throws -> AccountOpaqueSigningIdentity?)?, secureEnclaveIdentityResolver: (@Sendable (Data) throws -> AccountOpaqueSigningIdentity)?, secureEnclaveAgreementProvider: (@Sendable () throws -> AccountOpaqueAgreementIdentity?)?, secureEnclaveAgreementResolver: (@Sendable (Data) throws -> AccountOpaqueAgreementIdentity)?, trustStore: AccountTrustStore? = nil) {
        self.secretStore = secretStore; self.service = service
        self.accessGroup = accessGroup
        self.trustStore = trustStore ?? AccountTrustStore(secretStore: secretStore, accessGroup: accessGroup)
        #if canImport(Security)
        let isProductionKeychain = secretStore is KeychainAccountSecretStore
        self.secureEnclaveIdentityProvider = secureEnclaveIdentityProvider ?? (isProductionKeychain ? { @Sendable in try Self.createSecureEnclaveSigningIdentity(accessGroup: accessGroup) } : nil)
        self.secureEnclaveIdentityResolver = secureEnclaveIdentityResolver ?? (isProductionKeychain ? { @Sendable reference in try Self.resolveSecureEnclaveSigningIdentity(reference) } : nil)
        self.secureEnclaveAgreementProvider = secureEnclaveAgreementProvider ?? (isProductionKeychain ? { @Sendable in try Self.createSecureEnclaveAgreementIdentity(accessGroup: accessGroup) } : nil)
        self.secureEnclaveAgreementResolver = secureEnclaveAgreementResolver ?? (isProductionKeychain ? { @Sendable reference in try Self.resolveSecureEnclaveAgreementIdentity(reference) } : nil)
        #else
        self.secureEnclaveIdentityProvider = secureEnclaveIdentityProvider
        self.secureEnclaveIdentityResolver = secureEnclaveIdentityResolver
        self.secureEnclaveAgreementProvider = secureEnclaveAgreementProvider
        self.secureEnclaveAgreementResolver = secureEnclaveAgreementResolver
        #endif
    }
    var secretStoreForNodeAccount: any AccountSecretStoring { secretStore }
    var accessGroupForNodeAccount: String? { accessGroup }
    /// Loads an already persisted device identity without creating new key
    /// material. The service and the broker use this to fail closed on a device
    /// that never set up or joined a Node account.
    public func loadExistingDeviceIdentity() throws -> AccountDeviceIdentity? {
        lock.lock(); defer { lock.unlock() }
        let signing = try secretStore.load(signingKey)
        let agreement = try secretStore.load(agreementKey)
        switch (signing, agreement) {
        case (nil, nil): return nil
        case let (.some(left), .some(right)):
            guard left.attributes == .deviceOnly, right.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            if let reference = Self.opaqueReference(from: left.value) {
                guard let resolver = secureEnclaveIdentityResolver,
                      let agreementReference = Self.opaqueAgreementReference(from: right.value),
                      let agreementResolver = secureEnclaveAgreementResolver else { throw AccountRuntimeError.corruptSecret }
                return try AccountDeviceIdentity(opaqueSigning: resolver(reference), opaqueAgreement: agreementResolver(agreementReference))
            }
            return try AccountDeviceIdentity(signingPrivateKey: left.value, agreementPrivateKey: right.value)
        default: throw AccountRuntimeError.corruptSecret
        }
    }
    public func loadOrCreateDeviceIdentity() throws -> AccountDeviceIdentity {
        lock.lock(); defer { lock.unlock() }
        let signing = try secretStore.load(signingKey); let agreement = try secretStore.load(agreementKey)
        switch (signing, agreement) {
        case let (.some(left), .some(right)):
            guard left.attributes == .deviceOnly, right.attributes == .deviceOnly else { throw AccountRuntimeError.corruptSecret }
            if let reference = Self.opaqueReference(from: left.value) {
                guard let resolver = secureEnclaveIdentityResolver else { throw AccountRuntimeError.corruptSecret }
                guard let agreementReference = Self.opaqueAgreementReference(from: right.value), let agreementResolver = secureEnclaveAgreementResolver else { throw AccountRuntimeError.corruptSecret }
                return try AccountDeviceIdentity(opaqueSigning: resolver(reference), opaqueAgreement: agreementResolver(agreementReference))
            }
            return try AccountDeviceIdentity(signingPrivateKey: left.value, agreementPrivateKey: right.value)
        case (nil, nil):
            let identity: AccountDeviceIdentity
            if let opaque = try secureEnclaveIdentityProvider?() {
                do {
                    guard let agreement = try secureEnclaveAgreementProvider?() else { throw AccountRuntimeError.cryptographicFailure }
                    identity = try AccountDeviceIdentity(opaqueSigning: opaque, opaqueAgreement: agreement)
                } catch {
                    #if canImport(Security)
                    SecItemDelete([kSecValuePersistentRef as String: opaque.persistentReference] as CFDictionary)
                    #endif
                    throw AccountRuntimeError.cryptographicFailure
                }
            } else {
                identity = try AccountDeviceIdentity.generate()
            }
            let material = identity.privateKeyMaterialForStorage()
            let signingMaterial: Data
            if let reference = material.opaqueSigningReference { signingMaterial = Self.opaqueReferencePrefix + reference }
            else if let raw = material.signing { signingMaterial = raw }
            else { throw AccountRuntimeError.corruptSecret }
            let agreementMaterial: Data
            if let reference = material.opaqueAgreementReference { agreementMaterial = Self.opaqueAgreementPrefix + reference }
            else if let raw = material.agreement { agreementMaterial = raw }
            else { throw AccountRuntimeError.corruptSecret }
            do { try secretStore.replace(signingMaterial, key: signingKey, attributes: .deviceOnly); try secretStore.replace(agreementMaterial, key: agreementKey, attributes: .deviceOnly) } catch { try? secretStore.delete(signingKey); try? secretStore.delete(agreementKey); throw error }
            return identity
        default: throw AccountRuntimeError.corruptSecret
        }
    }

    /// The accounts this device keeps a verified chain for, read from the Keychain item names.
    public func trustAccountIDs() throws -> [PlainpostAccountID] {
        try trustStore.accountIDs()
    }

    /// The verified head selected by this account's CAS-protected trust head.
    public func loadCurrentTrustHead(for accountID: PlainpostAccountID) throws -> AccountTrustStateV2? {
        lock.lock()
        defer { lock.unlock() }
        return try trustStore.loadState(for: accountID)?.head.state
    }
    /// A person's recovery key in the head: which it is, and whether the device that added it has been removed
    /// since. That key may be a thief's, kept after their device went.
    public struct RecoveryKeyStatus: Equatable, Sendable {
        public let deviceID: AccountDeviceID
        public let madeByRemovedDevice: Bool
    }

    /// The recovery key of `deviceID`'s person, none when the head doesn't hold `deviceID`; when `deviceID` is nil, of
    /// the only person (none when the account has several). Never another person's key.
    public func loadRecoveryKeyStatus(for accountID: PlainpostAccountID, deviceID: AccountDeviceID? = nil) throws -> RecoveryKeyStatus? {
        guard let head = try trustStore.loadState(for: accountID)?.head.state else { return nil }
        let person: AccountPersonID
        if let deviceID {
            guard let own = head.member(deviceID), own.kind != AccountTrustV2.kindNode else { return nil }
            person = own.personID
        } else {
            let people = Set(head.members.filter { $0.kind != AccountTrustV2.kindNode }.map(\.personID))
            guard people.count == 1, let only = people.first else { return nil }
            person = only
        }
        guard let member = head.members.first(where: { $0.kind == AccountTrustV2.kindRecovery && $0.personID == person }) else { return nil }
        return RecoveryKeyStatus(deviceID: member.deviceID, madeByRemovedDevice: head.member(member.signerDeviceID) == nil)
    }

    /// Deletes this Keychain group's trust v1 items (the clean break: a v1 chain is never read again).
    func dropTrustV1(knownAccountIDs: [PlainpostAccountID]) throws {
        try trustStore.dropTrustV1(knownAccountIDs: knownAccountIDs)
    }

    /// Forgets an account's verified chain on this device.
    public func removeTrust(for accountID: PlainpostAccountID) throws {
        try trustStore.remove(accountID: accountID)
    }

    public func makeTrustCoordinator(accountID: PlainpostAccountID, deviceID: AccountDeviceID, platform: AccountPlatform, identity: AccountDeviceIdentity) throws -> AccountTrustCoordinator {
        try AccountTrustCoordinator(accountID: accountID, deviceID: deviceID, platform: platform, deviceIdentity: identity, trustStore: trustStore)
    }
    private static let opaqueReferencePrefix = Data("plainpost-secure-enclave-reference.v1:".utf8)
    private static let opaqueAgreementPrefix = Data("plainpost-secure-enclave-agreement.v1:".utf8)
    private static func opaqueReference(from stored: Data) -> Data? {
        guard stored.starts(with: opaqueReferencePrefix) else { return nil }
        let reference = Data(stored.dropFirst(opaqueReferencePrefix.count))
        return reference.isEmpty ? nil : reference
    }
    private static func opaqueAgreementReference(from stored: Data) -> Data? {
        guard stored.starts(with: opaqueAgreementPrefix) else { return nil }
        let reference = Data(stored.dropFirst(opaqueAgreementPrefix.count))
        return reference.isEmpty ? nil : reference
    }
}
#if canImport(Security)
private final class SendableSecKey: @unchecked Sendable {
    let key: SecKey
    init(_ key: SecKey) { self.key = key }
}

extension AccountCredentialStore {
    static func createSecureEnclaveAgreementIdentity(accessGroup: String? = nil) throws -> AccountOpaqueAgreementIdentity? {
        var error: Unmanaged<CFError>?
        guard let access = SecAccessControlCreateWithFlags(nil, kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly, .privateKeyUsage, &error) else {
            throw AccountRuntimeError.secretUnavailable
        }
        var privateAttributes: [String: Any] = [
            kSecAttrIsPermanent as String: true,
            kSecAttrAccessControl as String: access,
        ]
        if let accessGroup {
            privateAttributes[kSecAttrAccessGroup as String] = accessGroup
        }
        var attributes: [String: Any] = [
            kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrKeySizeInBits as String: 256,
            kSecAttrTokenID as String: kSecAttrTokenIDSecureEnclave,
            kSecPrivateKeyAttrs as String: privateAttributes,
        ]
        if let accessGroup {
            attributes[kSecAttrAccessGroup as String] = accessGroup
        }
        guard let key = SecKeyCreateRandomKey(attributes as CFDictionary, &error) else {
            let code = (error?.takeRetainedValue() as Error?) as NSError?
            if code?.domain == NSOSStatusErrorDomain,
               [errSecUnimplemented, errSecNotAvailable].contains(OSStatus(code!.code)) {
                return nil
            }
            throw AccountRuntimeError.cryptographicFailure
        }
        let reference = try persistentReference(for: key)
        return try opaqueAgreementIdentity(key: key, reference: reference)
    }

    /// A persistent reference names exactly one Keychain item, whatever its
    /// access group. Adding `kSecAttrAccessGroup` to this lookup makes it fail
    /// with errSecParam (-50) (Task 1 spike), so the query never names a group;
    /// the item's group was fixed when the key was created.
    static func secureEnclaveKeyQuery(persistentReference reference: Data) -> [String: Any] {
        [
            kSecClass as String: kSecClassKey,
            kSecValuePersistentRef as String: reference,
            kSecReturnRef as String: true,
        ]
    }

    static func resolveSecureEnclaveAgreementIdentity(_ reference: Data) throws -> AccountOpaqueAgreementIdentity {
        let query = secureEnclaveKeyQuery(persistentReference: reference)
        var result: CFTypeRef?
        guard SecItemCopyMatching(query as CFDictionary, &result) == errSecSuccess,
              let key = result as! SecKey? else {
            throw AccountRuntimeError.corruptSecret
        }
        return try opaqueAgreementIdentity(key: key, reference: reference)
    }

    private static func opaqueAgreementIdentity(key: SecKey, reference: Data) throws -> AccountOpaqueAgreementIdentity {
        guard let publicKey = SecKeyCopyPublicKey(key),
              let external = SecKeyCopyExternalRepresentation(publicKey, nil) as Data? else {
            throw AccountRuntimeError.corruptSecret
        }
        let agreementKey = SendableSecKey(key)
        return try AccountOpaqueAgreementIdentity(publicKey: external, persistentReference: reference) { peer in
            let peerKeyAttributes: [String: Any] = [
                kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
                kSecAttrKeyClass as String: kSecAttrKeyClassPublic,
            ]
            guard let peerKey = SecKeyCreateWithData(peer as CFData, peerKeyAttributes as CFDictionary, nil) else {
                throw AccountRuntimeError.cryptographicFailure
            }
            var error: Unmanaged<CFError>?
            guard let shared = SecKeyCopyKeyExchangeResult(
                agreementKey.key,
                SecKeyAlgorithm.ecdhKeyExchangeStandard,
                peerKey,
                [:] as CFDictionary,
                &error
            ) as Data? else {
                throw AccountRuntimeError.cryptographicFailure
            }
            return AccountSharedSecret(shared)
        }
    }

    static func createSecureEnclaveSigningIdentity(accessGroup: String? = nil) throws -> AccountOpaqueSigningIdentity? {
        var error: Unmanaged<CFError>?
        guard let access = SecAccessControlCreateWithFlags(nil, kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly, .privateKeyUsage, &error) else { throw AccountRuntimeError.secretUnavailable }
        var privateAttributes: [String: Any] = [
            kSecAttrIsPermanent as String: true,
            kSecAttrAccessControl as String: access,
        ]
        if let accessGroup {
            privateAttributes[kSecAttrAccessGroup as String] = accessGroup
        }
        var attributes: [String: Any] = [
            kSecAttrKeyType as String: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrKeySizeInBits as String: 256,
            kSecAttrTokenID as String: kSecAttrTokenIDSecureEnclave,
            kSecPrivateKeyAttrs as String: privateAttributes,
        ]
        if let accessGroup {
            attributes[kSecAttrAccessGroup as String] = accessGroup
        }
        guard let key = SecKeyCreateRandomKey(attributes as CFDictionary, &error) else {
            let code = (error?.takeRetainedValue() as Error?) as NSError?
            // A parameter error means our requested key policy is malformed,
            // not that the device lacks a Secure Enclave. Only explicit
            // unavailability/unimplemented responses may select fallback.
            if code?.domain == NSOSStatusErrorDomain, [errSecUnimplemented, errSecNotAvailable].contains(OSStatus(code!.code)) { return nil }
            throw AccountRuntimeError.secretUnavailable
        }
        do {
            let reference = try persistentReference(for: key)
            return try opaqueIdentity(key: key, reference: reference)
        } catch {
            SecItemDelete([kSecValuePersistentRef as String: try? persistentReference(for: key)] as CFDictionary)
            throw error
        }
    }

    static func resolveSecureEnclaveSigningIdentity(_ reference: Data) throws -> AccountOpaqueSigningIdentity {
        var result: CFTypeRef?
        let query = secureEnclaveKeyQuery(persistentReference: reference)
        let status = SecItemCopyMatching(query as CFDictionary, &result)
        guard status == errSecSuccess, let key = result as! SecKey? else { throw AccountRuntimeError.corruptSecret }
        return try opaqueIdentity(key: key, reference: reference)
    }

    private static func persistentReference(for key: SecKey) throws -> Data {
        var result: CFTypeRef?
        let status = SecItemCopyMatching([kSecValueRef as String: key, kSecReturnPersistentRef as String: true] as CFDictionary, &result)
        guard status == errSecSuccess, let reference = result as? Data else { throw AccountRuntimeError.secretUnavailable }
        return reference
    }

    private static func opaqueIdentity(key: SecKey, reference: Data) throws -> AccountOpaqueSigningIdentity {
        guard let publicKey = SecKeyCopyPublicKey(key), let external = SecKeyCopyExternalRepresentation(publicKey, nil) as Data? else { throw AccountRuntimeError.corruptSecret }
        let signingKey = SendableSecKey(key)
        return try AccountOpaqueSigningIdentity(publicKey: external, persistentReference: reference) { transcript in
            let digest = Data(SHA256.hash(data: transcript))
            var error: Unmanaged<CFError>?
            guard let der = SecKeyCreateSignature(signingKey.key, .ecdsaSignatureDigestX962SHA256, digest as CFData, &error) as Data? else { throw AccountRuntimeError.cryptographicFailure }
            return try Self.rawP256Signature(fromDER: der)
        }
    }

    static func rawP256Signature(fromDER der: Data) throws -> Data {
        var index = 0
        func byte() throws -> UInt8 { guard index < der.count else { throw AccountRuntimeError.cryptographicFailure }; defer { index += 1 }; return der[index] }
        func length() throws -> Int { let value = try byte(); guard value < 128 else { throw AccountRuntimeError.cryptographicFailure }; return Int(value) }
        func scalar() throws -> Data {
            guard try byte() == 0x02 else { throw AccountRuntimeError.cryptographicFailure }
            let count = try length()
            guard count > 0, count <= 33, index + count <= der.count else { throw AccountRuntimeError.cryptographicFailure }
            let encoded = Data(der[index..<index + count]); index += count
            guard encoded[0] & 0x80 == 0 else { throw AccountRuntimeError.cryptographicFailure }
            let magnitude: Data
            if encoded.count > 1, encoded[0] == 0 {
                guard encoded[1] & 0x80 != 0 else { throw AccountRuntimeError.cryptographicFailure }
                magnitude = Data(encoded.dropFirst())
            } else { magnitude = encoded }
            guard magnitude.count <= 32 else { throw AccountRuntimeError.cryptographicFailure }
            return Data(repeating: 0, count: 32 - magnitude.count) + magnitude
        }
        guard try byte() == 0x30, try length() == der.count - index else { throw AccountRuntimeError.cryptographicFailure }
        let r = try scalar(), s = try scalar()
        guard index == der.count, !r.allSatisfy({ $0 == 0 }), !s.allSatisfy({ $0 == 0 }), r.lexicographicallyPrecedes(AccountDeviceIdentity.p256Order), s.lexicographicallyPrecedes(AccountDeviceIdentity.p256Order) else { throw AccountRuntimeError.cryptographicFailure }
        let normalized = AccountDeviceIdentity.normalizedLowS(r + s)
        do { try AccountWireCodec.validateLowSSignature(normalized) } catch { throw AccountRuntimeError.cryptographicFailure }
        return normalized
    }
}
#endif

private extension Data {
    init?(hexIdentity: String) { guard hexIdentity.count.isMultiple(of: 2) else { return nil }; self = Data(stride(from: 0, to: hexIdentity.count, by: 2).compactMap { UInt8(hexIdentity.dropFirst($0).prefix(2), radix: 16) }); guard count == hexIdentity.count / 2 else { return nil } }
}
