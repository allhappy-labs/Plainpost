import CryptoKit
import Foundation
import LocalAuthentication
import PlainpostAccountProtocol
@preconcurrency import Security

public enum RootAuthorityKeyIdentity: Sendable {
    case account
    case session

    public var rootKeyID: String {
        switch self {
        case .account: "plainpost-root-prod-2026-09"
        case .session: "plainpost-session-root-prod-2026-09"
        }
    }

    public var applicationTag: String {
        switch self {
        case .account: "com.marynavdovenko.Plainpost.account.offline-root.prod-2026-09"
        case .session: "com.marynavdovenko.Plainpost.session.offline-root.prod-2026-09"
        }
    }

    public var label: String {
        switch self {
        case .account: "Plainpost - Production trust root - 2026-09 - Secure Enclave"
        case .session: "Plainpost - Production session trust root - 2026-09 - Secure Enclave"
        }
    }

    public var accessGroup: String { "9XN7WN8JN2.com.marynavdovenko.Plainpost.RootAuthority" }
    public static let bundleIdentifier = "com.marynavdovenko.Plainpost"
    public static let teamIdentifier = "9XN7WN8JN2"
}

public enum RootAuthorityKeyOperation: Equatable, Sendable {
    case diagnose
    case inspect
    case create
    case selfTest
}

public struct RootAuthorityKeyCommand: Equatable, Sendable {
    public let operation: RootAuthorityKeyOperation
    public let identity: RootAuthorityKeyIdentity

    public init(operation: RootAuthorityKeyOperation, identity: RootAuthorityKeyIdentity) {
        self.operation = operation
        self.identity = identity
    }
}

public enum RootAuthorityCommandRouting {
    public static func keyCommand(_ command: String) -> RootAuthorityKeyCommand? {
        switch command {
        case "diagnose": .init(operation: .diagnose, identity: .account)
        case "inspect": .init(operation: .inspect, identity: .account)
        case "create": .init(operation: .create, identity: .account)
        case "self-test": .init(operation: .selfTest, identity: .account)
        case "diagnose-session": .init(operation: .diagnose, identity: .session)
        case "inspect-session": .init(operation: .inspect, identity: .session)
        case "create-session": .init(operation: .create, identity: .session)
        case "self-test-session": .init(operation: .selfTest, identity: .session)
        default: nil
        }
    }
}

public struct RootAuthorityPublicMetadata: Codable, Equatable, Sendable {
    public let version: Int
    public let rootKeyID: String
    public let applicationTag: String
    public let label: String
    public let accessGroup: String
    public let keychainContext: String
    public let keyType: String
    public let publicKey: String
    public let publicKeySHA256: String
}

public struct RootAuthoritySelfTestReceipt: Codable, Equatable, Sendable {
    public let root: RootAuthorityPublicMetadata
    public let challengeVerified: Bool
}

public struct RootAuthorityAttributeFieldEvidence: Codable, Equatable, Sendable {
    public let present: Bool
    public let type: String
    public let matches: Bool
}

public struct RootAuthorityItemAttributeEvidence: Codable, Equatable, Sendable {
    public let applicationTag: RootAuthorityAttributeFieldEvidence
    public let label: RootAuthorityAttributeFieldEvidence
    public let accessGroup: RootAuthorityAttributeFieldEvidence

    public var matches: Bool { applicationTag.matches && label.matches && accessGroup.matches }
}

public struct RootAuthorityKeyAttributeEvidence: Codable, Equatable, Sendable {
    public let applicationTag: RootAuthorityAttributeFieldEvidence
    public let label: RootAuthorityAttributeFieldEvidence
    public let accessGroup: RootAuthorityAttributeFieldEvidence
    public let keyType: RootAuthorityAttributeFieldEvidence
    public let keySizeInBits: RootAuthorityAttributeFieldEvidence
    public let tokenID: RootAuthorityAttributeFieldEvidence

    public var matches: Bool { keyType.matches && keySizeInBits.matches && tokenID.matches }
}

public struct RootAuthorityInspectionDiagnostic: Codable, Equatable, Sendable {
    public let kind: String
    public let combinedQueryReferencePresent: Bool
    public let itemIdentityMatches: Bool
    public let keyCapabilitiesMatch: Bool
    public let itemAttributes: RootAuthorityItemAttributeEvidence
    public let keyAttributes: RootAuthorityKeyAttributeEvidence
    public let publicKeySHA256: String

    init(
        combinedQueryReferencePresent: Bool,
        itemIdentityMatches: Bool,
        keyCapabilitiesMatch: Bool,
        itemAttributes: RootAuthorityItemAttributeEvidence,
        keyAttributes: RootAuthorityKeyAttributeEvidence,
        publicKeySHA256: String
    ) {
        kind = "plainpost-root-authority-inspection-diagnostic.v1"
        self.combinedQueryReferencePresent = combinedQueryReferencePresent
        self.itemIdentityMatches = itemIdentityMatches
        self.keyCapabilitiesMatch = keyCapabilitiesMatch
        self.itemAttributes = itemAttributes
        self.keyAttributes = keyAttributes
        self.publicKeySHA256 = publicKeySHA256
    }
}

enum RootAuthorityAttributeValidator {
    static func itemEvidence(_ attributes: [CFString: Any], identity: RootAuthorityKeyIdentity) -> RootAuthorityItemAttributeEvidence {
        RootAuthorityItemAttributeEvidence(
            applicationTag: field(attributes[kSecAttrApplicationTag]) {
                $0 as? Data == Data(identity.applicationTag.utf8)
            },
            label: field(attributes[kSecAttrLabel]) {
                $0 as? String == identity.label
            },
            accessGroup: field(attributes[kSecAttrAccessGroup]) {
                $0 as? String == identity.accessGroup
            }
        )
    }

    static func keyEvidence(_ attributes: [CFString: Any], identity: RootAuthorityKeyIdentity) -> RootAuthorityKeyAttributeEvidence {
        RootAuthorityKeyAttributeEvidence(
            applicationTag: field(attributes[kSecAttrApplicationTag]) {
                $0 as? Data == Data(identity.applicationTag.utf8)
            },
            label: field(attributes[kSecAttrLabel]) {
                $0 as? String == identity.label
            },
            accessGroup: field(attributes[kSecAttrAccessGroup]) {
                $0 as? String == identity.accessGroup
            },
            keyType: field(attributes[kSecAttrKeyType]) {
                $0 as? String == (kSecAttrKeyTypeECSECPrimeRandom as String)
            },
            keySizeInBits: field(attributes[kSecAttrKeySizeInBits]) {
                ($0 as? NSNumber)?.intValue == 256
            },
            tokenID: field(attributes[kSecAttrTokenID]) {
                $0 as? String == (kSecAttrTokenIDSecureEnclave as String)
            }
        )
    }

    private static func field(_ value: Any?, matches: (Any) -> Bool) -> RootAuthorityAttributeFieldEvidence {
        guard let value else {
            return RootAuthorityAttributeFieldEvidence(present: false, type: "absent", matches: false)
        }
        let type: String
        if value is Data { type = "data" }
        else if value is String { type = "string" }
        else if value is NSNumber { type = "number" }
        else { type = "other" }
        return RootAuthorityAttributeFieldEvidence(present: true, type: type, matches: matches(value))
    }
}

public final class SecureEnclaveRootKey: @unchecked Sendable {
    private let identity: RootAuthorityKeyIdentity

    public init(identity: RootAuthorityKeyIdentity = .account) {
        self.identity = identity
    }

    public func create() throws -> RootAuthorityPublicMetadata {
        do {
            _ = try lookup(interactionAllowed: false)
            throw RootAuthorityError.artifactAlreadyExists(identity.applicationTag)
        } catch RootKeyStoreError.notFound {
            // The only permitted creation path is an absent exact tag in the
            // dedicated Data Protection Keychain access group.
        }
        do {
            _ = try lookup(label: identity.label, interactionAllowed: false)
            throw RootAuthorityError.artifactAlreadyExists(identity.label)
        } catch RootKeyStoreError.notFound {
            // A reused human-readable label is also an explicit collision.
        }

        var accessError: Unmanaged<CFError>?
        guard let access = SecAccessControlCreateWithFlags(
            nil,
            kSecAttrAccessibleWhenUnlockedThisDeviceOnly,
            [.privateKeyUsage, .userPresence],
            &accessError
        ) else { throw RootKeyStoreError.securityFailure(accessError?.takeRetainedValue().localizedDescription ?? "access-control creation failed") }
        let privateAttributes: [CFString: Any] = [
            kSecAttrIsPermanent: true,
            kSecAttrApplicationTag: Data(identity.applicationTag.utf8),
            kSecAttrLabel: identity.label,
            kSecAttrAccessGroup: identity.accessGroup,
            kSecAttrAccessControl: access,
        ]
        let attributes: [CFString: Any] = [
            kSecAttrKeyType: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrKeySizeInBits: 256,
            kSecAttrTokenID: kSecAttrTokenIDSecureEnclave,
            kSecUseDataProtectionKeychain: true,
            kSecPrivateKeyAttrs: privateAttributes,
        ]
        var createError: Unmanaged<CFError>?
        guard SecKeyCreateRandomKey(attributes as CFDictionary, &createError) != nil else {
            throw RootKeyStoreError.securityFailure(createError?.takeRetainedValue().localizedDescription ?? "Secure Enclave key creation failed")
        }
        // Requery through the exact DPK access group before reporting success.
        return try inspect()
    }

    public func inspect() throws -> RootAuthorityPublicMetadata {
        try metadata(for: lookup(interactionAllowed: false))
    }

    public func diagnose() throws -> RootAuthorityInspectionDiagnostic {
        let item = try lookup(interactionAllowed: false)
        let itemEvidence = RootAuthorityAttributeValidator.itemEvidence(item.attributes, identity: identity)
        let keyAttributes = SecKeyCopyAttributes(item.key) as? [CFString: Any] ?? [:]
        let keyEvidence = RootAuthorityAttributeValidator.keyEvidence(keyAttributes, identity: identity)
        let publicBytes = try publicKeyBytes(for: item.key)
        return RootAuthorityInspectionDiagnostic(
            combinedQueryReferencePresent: true,
            itemIdentityMatches: itemEvidence.matches,
            keyCapabilitiesMatch: keyEvidence.matches,
            itemAttributes: itemEvidence,
            keyAttributes: keyEvidence,
            publicKeySHA256: Data(SHA256.hash(data: publicBytes)).map { String(format: "%02x", $0) }.joined()
        )
    }

    public func sign(_ message: Data, reason: String) throws -> Data {
        let context = LAContext()
        context.localizedReason = reason
        let key = try lookup(context: context, interactionAllowed: true)
        let metadata = try metadata(for: key)
        let publicBytes = try AccountWireCodec.decodeBase64URL(metadata.publicKey, exactBytes: 65)
        let publicKey = try P256.Signing.PublicKey(x963Representation: publicBytes)
        for _ in 0 ..< 16 {
            var signingError: Unmanaged<CFError>?
            guard let der = SecKeyCreateSignature(key.key, .ecdsaSignatureMessageX962SHA256, message as CFData, &signingError) as Data? else {
                throw RootKeyStoreError.securityFailure(signingError?.takeRetainedValue().localizedDescription ?? "Secure Enclave signing failed")
            }
            guard let signature = try? P256.Signing.ECDSASignature(derRepresentation: der) else { continue }
            let normalized = try AccountWireCodec.normalizedLowSSignature(signature.rawRepresentation)
            guard let normalizedSignature = try? P256.Signing.ECDSASignature(rawRepresentation: normalized) else { continue }
            if publicKey.isValidSignature(normalizedSignature, for: message) { return normalized }
        }
        throw RootKeyStoreError.securityFailure("Secure Enclave did not produce an app-compatible low-S signature")
    }

    public func selfTest() throws -> RootAuthoritySelfTestReceipt {
        var nonce = Data(repeating: 0, count: 32)
        guard nonce.withUnsafeMutableBytes({ SecRandomCopyBytes(kSecRandomDefault, $0.count, $0.baseAddress!) }) == errSecSuccess else {
            throw RootKeyStoreError.securityFailure("random challenge generation failed")
        }
        let challenge = AccountTranscript.parts([Data("Plainpost.RootAuthority.SelfTest.v1".utf8), nonce])
        let reason = identity == .account
            ? "Verify the Plainpost production trust root"
            : "Verify the Plainpost production session trust root"
        let signature = try sign(challenge, reason: reason)
        let metadata = try inspect()
        let publicBytes = try AccountWireCodec.decodeBase64URL(metadata.publicKey, exactBytes: 65)
        let publicKey = try P256.Signing.PublicKey(x963Representation: publicBytes)
        guard publicKey.isValidSignature(try P256.Signing.ECDSASignature(rawRepresentation: signature), for: challenge) else {
            throw RootKeyStoreError.securityFailure("public challenge verification failed")
        }
        return RootAuthoritySelfTestReceipt(root: metadata, challengeVerified: true)
    }

    private struct KeychainItem {
        let key: SecKey
        let attributes: [CFString: Any]
    }

    private func lookup(interactionAllowed: Bool) throws -> KeychainItem {
        let context = LAContext()
        context.interactionNotAllowed = !interactionAllowed
        return try lookup(context: context, interactionAllowed: interactionAllowed)
    }

    private func lookup(label: String, interactionAllowed: Bool) throws -> KeychainItem {
        let context = LAContext()
        context.interactionNotAllowed = !interactionAllowed
        var query = baseQuery(context: context)
        query[kSecAttrLabel] = label
        return try copyKey(query: query, interactionAllowed: interactionAllowed)
    }

    private func lookup(context: LAContext, interactionAllowed: Bool) throws -> KeychainItem {
        var query = baseQuery(context: context)
        query[kSecAttrApplicationTag] = Data(identity.applicationTag.utf8)
        return try copyKey(query: query, interactionAllowed: interactionAllowed)
    }

    private func baseQuery(context: LAContext) -> [CFString: Any] {
        [
            kSecClass: kSecClassKey,
            kSecAttrKeyClass: kSecAttrKeyClassPrivate,
            kSecAttrKeyType: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrAccessGroup: identity.accessGroup,
            kSecUseDataProtectionKeychain: true,
            kSecUseAuthenticationContext: context,
            kSecReturnAttributes: true,
            kSecReturnRef: true,
            kSecMatchLimit: kSecMatchLimitOne,
        ]
    }

    private func copyKey(query: [CFString: Any], interactionAllowed: Bool) throws -> KeychainItem {
        var item: CFTypeRef?
        let status = SecItemCopyMatching(query as CFDictionary, &item)
        if status == errSecItemNotFound { throw RootKeyStoreError.notFound }
        guard status == errSecSuccess else {
            throw RootKeyStoreError.osStatus(status, interactionAllowed: interactionAllowed)
        }
        guard let attributes = item as? [CFString: Any],
              let value = attributes[kSecValueRef],
              CFGetTypeID(value as CFTypeRef) == SecKeyGetTypeID()
        else { throw RootKeyStoreError.identityMismatch }
        let key = value as! SecKey
        return KeychainItem(key: key, attributes: attributes)
    }

    private func metadata(for item: KeychainItem) throws -> RootAuthorityPublicMetadata {
        let itemEvidence = RootAuthorityAttributeValidator.itemEvidence(item.attributes, identity: identity)
        guard let keyAttributes = SecKeyCopyAttributes(item.key) as? [CFString: Any],
              itemEvidence.matches,
              RootAuthorityAttributeValidator.keyEvidence(keyAttributes, identity: identity).matches
        else { throw RootKeyStoreError.identityMismatch }
        let publicBytes = try publicKeyBytes(for: item.key)
        return RootAuthorityPublicMetadata(
            version: 1,
            rootKeyID: identity.rootKeyID,
            applicationTag: identity.applicationTag,
            label: identity.label,
            accessGroup: identity.accessGroup,
            keychainContext: "data-protection-keychain",
            keyType: "P-256 Secure Enclave signing key",
            publicKey: AccountWireCodec.encodeBase64URL(publicBytes),
            publicKeySHA256: Data(SHA256.hash(data: publicBytes)).map { String(format: "%02x", $0) }.joined()
        )
    }

    private func publicKeyBytes(for key: SecKey) throws -> Data {
        guard let publicKey = SecKeyCopyPublicKey(key) else { throw RootKeyStoreError.identityMismatch }
        var exportError: Unmanaged<CFError>?
        guard let publicBytes = SecKeyCopyExternalRepresentation(publicKey, &exportError) as Data?,
              publicBytes.count == 65,
              (try? P256.Signing.PublicKey(x963Representation: publicBytes)) != nil
        else { throw RootKeyStoreError.securityFailure(exportError?.takeRetainedValue().localizedDescription ?? "public key export failed") }
        return publicBytes
    }
}

public enum RootKeyStoreError: Error, Equatable {
    case notFound
    case identityMismatch
    case osStatus(OSStatus, interactionAllowed: Bool)
    case securityFailure(String)
}
