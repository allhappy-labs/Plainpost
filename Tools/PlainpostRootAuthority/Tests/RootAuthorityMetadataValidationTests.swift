import Foundation
@preconcurrency import Security
@testable import PlainpostRootAuthorityCore
import XCTest

final class RootAuthorityMetadataValidationTests: XCTestCase {
    func testFixedAccountAndSessionIdentitiesAreDistinctExceptForReviewedAccessGroup() {
        XCTAssertEqual(RootAuthorityKeyIdentity.account.rootKeyID, "plainpost-root-prod-2026-09")
        XCTAssertEqual(RootAuthorityKeyIdentity.account.applicationTag, "com.marynavdovenko.Plainpost.account.offline-root.prod-2026-09")
        XCTAssertEqual(RootAuthorityKeyIdentity.account.label, "Plainpost - Production trust root - 2026-09 - Secure Enclave")
        XCTAssertEqual(RootAuthorityKeyIdentity.session.rootKeyID, "plainpost-session-root-prod-2026-09")
        XCTAssertEqual(RootAuthorityKeyIdentity.session.applicationTag, "com.marynavdovenko.Plainpost.session.offline-root.prod-2026-09")
        XCTAssertEqual(RootAuthorityKeyIdentity.session.label, "Plainpost - Production session trust root - 2026-09 - Secure Enclave")
        XCTAssertNotEqual(RootAuthorityKeyIdentity.account.rootKeyID, RootAuthorityKeyIdentity.session.rootKeyID)
        XCTAssertNotEqual(RootAuthorityKeyIdentity.account.applicationTag, RootAuthorityKeyIdentity.session.applicationTag)
        XCTAssertNotEqual(RootAuthorityKeyIdentity.account.label, RootAuthorityKeyIdentity.session.label)
        XCTAssertEqual(RootAuthorityKeyIdentity.account.accessGroup, RootAuthorityKeyIdentity.session.accessGroup)
        XCTAssertEqual(RootAuthorityKeyIdentity.account.accessGroup, "9XN7WN8JN2.com.marynavdovenko.Plainpost.RootAuthority")
    }

    func testSessionIdentityValidationRejectsAccountAttributes() {
        let attributes: [CFString: Any] = [
            kSecAttrApplicationTag: Data(RootAuthorityKeyIdentity.account.applicationTag.utf8),
            kSecAttrLabel: RootAuthorityKeyIdentity.account.label,
            kSecAttrAccessGroup: RootAuthorityKeyIdentity.account.accessGroup,
        ]

        let evidence = RootAuthorityAttributeValidator.itemEvidence(attributes, identity: .session)

        XCTAssertFalse(evidence.matches)
        XCTAssertFalse(evidence.applicationTag.matches)
        XCTAssertFalse(evidence.label.matches)
        XCTAssertTrue(evidence.accessGroup.matches)
    }

    func testItemIdentityUsesReturnedKeychainItemAttributes() {
        let attributes: [CFString: Any] = [
            kSecAttrApplicationTag: Data(RootAuthorityKeyIdentity.account.applicationTag.utf8),
            kSecAttrLabel: RootAuthorityKeyIdentity.account.label,
            kSecAttrAccessGroup: RootAuthorityKeyIdentity.account.accessGroup,
        ]

        let evidence = RootAuthorityAttributeValidator.itemEvidence(attributes, identity: .account)

        XCTAssertTrue(evidence.matches)
        XCTAssertEqual(evidence.applicationTag, .init(present: true, type: "data", matches: true))
        XCTAssertEqual(evidence.label, .init(present: true, type: "string", matches: true))
        XCTAssertEqual(evidence.accessGroup, .init(present: true, type: "string", matches: true))
    }

    func testKeyCapabilitiesDoNotRequireItemTagLabelOrAccessGroup() {
        let attributes: [CFString: Any] = [
            kSecAttrKeyType: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrKeySizeInBits: 256,
            kSecAttrTokenID: kSecAttrTokenIDSecureEnclave,
        ]

        let evidence = RootAuthorityAttributeValidator.keyEvidence(attributes, identity: .account)

        XCTAssertTrue(evidence.matches)
        XCTAssertEqual(evidence.applicationTag, .init(present: false, type: "absent", matches: false))
        XCTAssertEqual(evidence.label, .init(present: false, type: "absent", matches: false))
        XCTAssertEqual(evidence.accessGroup, .init(present: false, type: "absent", matches: false))
        XCTAssertEqual(evidence.keyType, .init(present: true, type: "string", matches: true))
        XCTAssertEqual(evidence.keySizeInBits, .init(present: true, type: "number", matches: true))
        XCTAssertEqual(evidence.tokenID, .init(present: true, type: "string", matches: true))
    }

    func testIdentityAndCapabilitiesRejectMissingRequiredSourceAttributes() {
        let item = RootAuthorityAttributeValidator.itemEvidence([
            kSecAttrApplicationTag: Data(RootAuthorityKeyIdentity.account.applicationTag.utf8),
            kSecAttrAccessGroup: RootAuthorityKeyIdentity.account.accessGroup,
        ], identity: .account)
        let key = RootAuthorityAttributeValidator.keyEvidence([
            kSecAttrKeyType: kSecAttrKeyTypeECSECPrimeRandom,
            kSecAttrKeySizeInBits: 256,
        ], identity: .account)

        XCTAssertFalse(item.matches)
        XCTAssertFalse(key.matches)
        XCTAssertFalse(item.label.present)
        XCTAssertFalse(key.tokenID.present)
    }
}
