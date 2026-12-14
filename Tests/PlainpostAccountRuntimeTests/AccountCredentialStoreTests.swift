import CryptoKit
import Foundation
import XCTest
#if canImport(Security)
import Security
#endif
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime

final class AccountCredentialStoreTests: XCTestCase {

    func testDefaultCredentialAndTrustStoresDoNotRequestMacSharedGroup() throws {
        let backing = InMemoryAccountSecretStore()
        let store = AccountCredentialStore(
            secretStore: backing,
            service: "com.marynavdovenko.Plainpost.AccountTests.Default"
        )

        _ = try store.loadOrCreateDeviceIdentity()

        XCTAssertFalse(backing.records.isEmpty)
        XCTAssertTrue(backing.records.keys.allSatisfy { $0.accessGroup == nil })
    }

    func testExplicitSharedAccessGroupScopesCredentialAndTrustRecords() throws {
        let backing = InMemoryAccountSecretStore()
        let store = AccountCredentialStore(
            secretStore: backing,
            service: "com.marynavdovenko.Plainpost.AccountTests.SharedGroup",
            accessGroup: PlainpostAccountSharedKeychain.accessGroup
        )

        _ = try store.loadOrCreateDeviceIdentity()

        XCTAssertFalse(backing.records.isEmpty)
        XCTAssertTrue(backing.records.keys.allSatisfy {
            $0.accessGroup == PlainpostAccountSharedKeychain.accessGroup
        })
    }

    func testGroupedCredentialStoreDoesNotReadLegacyUngroupedIdentityMaterial() throws {
        let backing = InMemoryAccountSecretStore()
        let service = "com.marynavdovenko.Plainpost.AccountTests.LegacyGroup"
        try backing.replace(
            Data(repeating: 7, count: 32),
            key: AccountSecretKey(service: service, account: "identity.signing.v1"),
            attributes: .deviceOnly
        )
        try backing.replace(
            Data(repeating: 8, count: 32),
            key: AccountSecretKey(service: service, account: "identity.agreement.v1"),
            attributes: .deviceOnly
        )

        let store = AccountCredentialStore(
            secretStore: backing,
            service: service,
            accessGroup: PlainpostAccountSharedKeychain.accessGroup
        )
        _ = try store.loadOrCreateDeviceIdentity()

        XCTAssertNotNil(backing.records[AccountSecretKey(
            service: service,
            account: "identity.signing.v1",
            accessGroup: PlainpostAccountSharedKeychain.accessGroup
        )])
        XCTAssertNotNil(backing.records[AccountSecretKey(
            service: service,
            account: "identity.agreement.v1",
            accessGroup: PlainpostAccountSharedKeychain.accessGroup
        )])
    }

    func testGroupedIdentityCanBeResolvedByIndependentServiceStoreInstance() throws {
        let backing = InMemoryAccountSecretStore()
        let service = "com.marynavdovenko.Plainpost.AccountTests.CrossProcess"
        let first = AccountCredentialStore(
            secretStore: backing,
            service: service,
            accessGroup: PlainpostAccountSharedKeychain.accessGroup
        )
        let created = try first.loadOrCreateDeviceIdentity()
        let second = AccountCredentialStore(
            secretStore: backing,
            service: service,
            accessGroup: PlainpostAccountSharedKeychain.accessGroup
        )

        XCTAssertEqual(try second.loadOrCreateDeviceIdentity().publicBundle, created.publicBundle)
    }

    #if canImport(Security)
    func testSecureEnclaveDERParserAcceptsRequiredPositivePaddingAndNormalizesHighS() throws {
        let r = Data([0x80]) + Data(repeating: 0, count: 31)
        let highS = try XCTUnwrap(Data(hexCredential: "FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632550"))
        let raw = try AccountCredentialStore.rawP256Signature(fromDER: derSignature(r: r, s: highS))

        XCTAssertEqual(raw.prefix(32), r)
        XCTAssertEqual(raw.suffix(32), Data(repeating: 0, count: 31) + Data([1]))
        XCTAssertNoThrow(try AccountWireCodec.validateLowSSignature(raw))
    }

    func testSecureEnclaveDERParserRejectsNonCanonicalOrOutOfRangeIntegers() throws {
        let one = Data(repeating: 0, count: 31) + Data([1])
        let order = try XCTUnwrap(Data(hexCredential: "FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632551"))
        XCTAssertThrowsError(try AccountCredentialStore.rawP256Signature(fromDER: Data([0x30, 0x07, 0x02, 0x02, 0x00, 0x01, 0x02, 0x01, 0x01])))
        XCTAssertThrowsError(try AccountCredentialStore.rawP256Signature(fromDER: Data([0x30, 0x06, 0x02, 0x01, 0x80, 0x02, 0x01, 0x01])))
        XCTAssertThrowsError(try AccountCredentialStore.rawP256Signature(fromDER: Data([0x30, 0x81, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x01])))
        XCTAssertThrowsError(try AccountCredentialStore.rawP256Signature(fromDER: derSignature(r: order, s: one)))
    }
    #endif

    func testSupportedSecureEnclavePathStoresAnOpaqueSigningReferenceRatherThanARawSigningScalar() throws {
        let secrets = InMemoryAccountSecretStore()
        let signing = try P256.Signing.PrivateKey(rawRepresentation: scalar(11))
        let opaque = try AccountOpaqueSigningIdentity(
            publicKey: signing.publicKey.x963Representation,
            persistentReference: Data("test-secure-enclave-reference".utf8),
            sign: { transcript in try signing.signature(for: transcript).rawRepresentation }
        )
        let agreement = try P256.KeyAgreement.PrivateKey(rawRepresentation: scalar(12))
        let opaqueAgreement = try AccountOpaqueAgreementIdentity(
            publicKey: agreement.publicKey.x963Representation,
            persistentReference: Data("test-secure-enclave-agreement-reference".utf8),
            sharedSecret: { peer in
                AccountSharedSecret(try agreement.sharedSecretFromKeyAgreement(with: P256.KeyAgreement.PublicKey(x963Representation: peer)))
            }
        )
        let store = AccountCredentialStore(
            secretStore: secrets,
            service: "com.marynavdovenko.Plainpost.AccountSecureEnclaveTests",
            secureEnclaveIdentityProvider: { opaque },
            secureEnclaveIdentityResolver: { _ in opaque },
            secureEnclaveAgreementProvider: { opaqueAgreement },
            secureEnclaveAgreementResolver: { _ in opaqueAgreement }
        )

        let identity = try store.loadOrCreateDeviceIdentity()

        XCTAssertEqual(identity.publicBundle.signingKey, signing.publicKey.x963Representation)
        let record = try XCTUnwrap(secrets.records[.init(service: "com.marynavdovenko.Plainpost.AccountSecureEnclaveTests", account: "identity.signing.v1")])
        XCTAssertNotEqual(record.value, scalar(11))
        XCTAssertTrue(record.value.starts(with: Data("plainpost-secure-enclave-reference.v1:".utf8)))
        let agreementRecord = try XCTUnwrap(secrets.records[.init(service: "com.marynavdovenko.Plainpost.AccountSecureEnclaveTests", account: "identity.agreement.v1")])
        XCTAssertNotEqual(agreementRecord.value, scalar(12))
        XCTAssertTrue(agreementRecord.value.starts(with: Data("plainpost-secure-enclave-agreement.v1:".utf8)))
    }

    func testLoadOrCreateIdentityUsesDistinctThisDeviceOnlyNonSynchronizableRecords() throws {
        let secrets = InMemoryAccountSecretStore()
        let store = AccountCredentialStore(secretStore: secrets, service: "com.marynavdovenko.Plainpost.AccountTests")
        let first = try store.loadOrCreateDeviceIdentity()
        let reopened = try AccountCredentialStore(secretStore: secrets, service: "com.marynavdovenko.Plainpost.AccountTests")
            .loadOrCreateDeviceIdentity()

        XCTAssertEqual(first.publicBundle, reopened.publicBundle)
        XCTAssertEqual(secrets.records.count, 2)
        XCTAssertTrue(secrets.records.values.allSatisfy { $0.attributes.accessibility == .afterFirstUnlockThisDeviceOnly && !$0.attributes.synchronizable })
    }

    func testCorruptIdentityFailsClosed() throws {
        let secrets = InMemoryAccountSecretStore()
        let store = AccountCredentialStore(secretStore: secrets, service: "com.marynavdovenko.Plainpost.AccountTests")
        _ = try store.loadOrCreateDeviceIdentity()
        try secrets.replace(Data("corrupt".utf8), key: .init(service: "com.marynavdovenko.Plainpost.AccountTests", account: "identity.signing.v1"), attributes: .deviceOnly)
        XCTAssertThrowsError(try store.loadOrCreateDeviceIdentity())
        XCTAssertThrowsError(try store.loadExistingDeviceIdentity())
    }

    func testDeviceIdentityExposesOnlySigningOperationsForItsSigningRole() throws {
        // A tiny signing scalar such as 9 makes the public key 9G. CryptoKit's
        // P-256 verifier on macOS then rejects about 2.5% of valid
        // signatures, which Go's crypto/ecdsa accepts. Scalars 5, 13, 15,
        // 17, 29, and 33 do the same. That made this test flaky, so it
        // signs with a full-width fixed scalar, like a real generated key.
        let identity = try AccountDeviceIdentity(signingPrivateKey: nonDegenerateSigningScalar, agreementPrivateKey: scalar(10))
        let message = Data("role-isolated signing".utf8)
        let publicKey = try P256.Signing.PublicKey(x963Representation: identity.publicBundle.signingKey)
        for _ in 0..<64 {
            let signature = try identity.signature(for: message)
            XCTAssertNoThrow(try AccountWireCodec.validateLowSSignature(signature))
            XCTAssertTrue(publicKey.isValidSignature(try P256.Signing.ECDSASignature(rawRepresentation: signature), for: message))
        }
    }

    func testLowSNormalizationKeepsFixedWidthScalarsAcrossShortHighAndBoundaryValues() throws {
        func hex(_ value: String) throws -> Data { try XCTUnwrap(Data(hexCredential: value)) }
        let shortR = Data(repeating: 0, count: 31) + Data([1])
        let shortS = Data(repeating: 0, count: 3) + Data(repeating: 0xAB, count: 29)
        let half = try hex("7FFFFFFF800000007FFFFFFFFFFFFFFFDE737D56D38BCF4279DCE5617E3192A8")
        let cases: [(name: String, s: Data, expected: Data)] = [
            ("short low s is untouched", shortS, shortS),
            ("half order is already low", half, half),
            ("half order plus one maps to half order", try hex("7FFFFFFF800000007FFFFFFFFFFFFFFFDE737D56D38BCF4279DCE5617E3192A9"), half),
            ("high s gains a leading zero byte", try hex("FFFEFDFBFBFAF9F9F7F6F5F4F3F2F1F0ACD5E89A9302886DDBA0B0A7E0460732"), try hex("000102030405060708090A0B0C0D0E0F101112131415161718191A1B1C1D1E1F")),
            ("borrow chain yields a leading zero byte", try hex("FEFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632552"), try hex("00FFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFFF")),
            ("order minus one maps to one", try hex("FFFFFFFF00000000FFFFFFFFFFFFFFFFBCE6FAADA7179E84F3B9CAC2FC632550"), Data(repeating: 0, count: 31) + Data([1])),
        ]
        for testCase in cases {
            let normalized = AccountDeviceIdentity.normalizedLowS(shortR + testCase.s)
            XCTAssertEqual(normalized.count, 64, testCase.name)
            XCTAssertEqual(normalized.prefix(32), shortR, testCase.name)
            XCTAssertEqual(Data(normalized.suffix(32)), testCase.expected, testCase.name)
            XCTAssertNoThrow(try AccountWireCodec.validateLowSSignature(normalized), testCase.name)
            XCTAssertEqual(try AccountWireCodec.normalizedLowSSignature(shortR + testCase.s), normalized, testCase.name)
            #if canImport(Security)
            XCTAssertEqual(try AccountCredentialStore.rawP256Signature(fromDER: derSignature(r: shortR, s: testCase.s)), normalized, testCase.name)
            #endif
        }
    }

    // Task 1 spike: a persistent-reference lookup that also names an access
    // group fails with errSecParam (-50), so the service could never resolve
    // a Secure Enclave identity from the AccountShared group. A persistent
    // reference already names exactly one item; the lookup carries no group.
    func testSecureEnclaveKeyLookupByPersistentReferenceNeverNamesAnAccessGroup() {
        #if canImport(Security)
        let reference = Data([1, 2, 3, 4])
        let query = AccountCredentialStore.secureEnclaveKeyQuery(persistentReference: reference)
        XCTAssertNil(query[kSecAttrAccessGroup as String])
        XCTAssertEqual(query[kSecValuePersistentRef as String] as? Data, reference)
        XCTAssertEqual(query[kSecReturnRef as String] as? Bool, true)
        #endif
    }
}

private func scalar(_ value: UInt8) -> Data { Data(repeating: 0, count: 31) + Data([value]) }
// SHA-256 of "plainpost.device-identity.signing-role-test". It is a
// full-width scalar below the P-256 order.
private let nonDegenerateSigningScalar = Data(hexCredential: "63e7af4b79aa2f3d3f11db6c3b83195f2c29b4a4aaebee414df6e165d96e984a")!



#if canImport(Security)
private func derSignature(r: Data, s: Data) -> Data {
    func integer(_ value: Data) -> Data {
        var canonical = Data(value.drop { $0 == 0 })
        if canonical.isEmpty { canonical = Data([0]) }
        if canonical[0] & 0x80 != 0 { canonical.insert(0, at: 0) }
        return Data([0x02, UInt8(canonical.count)]) + canonical
    }
    let body = integer(r) + integer(s)
    return Data([0x30, UInt8(body.count)]) + body
}
#endif

private extension Data {
    init?(hexCredential: String) { guard hexCredential.count.isMultiple(of: 2) else { return nil }; self = Data(stride(from: 0, to: hexCredential.count, by: 2).compactMap { UInt8(hexCredential.dropFirst($0).prefix(2), radix: 16) }); guard count == hexCredential.count / 2 else { return nil } }
}
