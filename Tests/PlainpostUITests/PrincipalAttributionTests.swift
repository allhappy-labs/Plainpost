import CryptoKit
import PlainpostAccountProtocol
@testable import PlainpostUI
import XCTest

/// #41 H9 (O5 A): a team-visible item a departed person wrote keeps their principal ID; both apps name it
/// "Former member" through `PrincipalAttributionPresenter`.
final class PrincipalAttributionTests: XCTestCase {
    private let accountID = "6f0c1a2b-3c4d-4e5f-8a9b-0c1d2e3f4a5b"
    private let admin = "11111111-1111-4111-8111-111111111111"
    private let colleague = "22222222-2222-4222-8222-222222222222"
    private let recoveryOnly = "33333333-3333-4333-8333-333333333333"
    private let departed = "44444444-4444-4444-8444-444444444444"
    private let adminDevice = "a1a1a1a1-0000-4000-8000-000000000001"

    func testAPrincipalNoRecordCarriesIsAFormerMember() {
        let presenter = PrincipalAttributionPresenter(currentPersons: [admin, colleague], viewer: admin, teamPrincipal: accountID)
        XCTAssertEqual(presenter.attribution(of: departed), .formerMember)
        XCTAssertEqual(presenter.label(of: departed), "Former member")
        XCTAssertEqual(presenter.label(of: colleague), "Member")
        XCTAssertEqual(presenter.label(of: admin), "You")
        XCTAssertEqual(presenter.label(of: accountID), "Team")
    }

    /// Before the device holds a head it can't tell who left, so it names nobody a former member.
    func testWithoutAHeadNobodyIsAFormerMember() {
        let presenter = PrincipalAttributionPresenter(head: nil)
        XCTAssertEqual(presenter.attribution(of: departed), .member)
    }

    /// From a verified head: any record carries a person (a recovery key included); the Node's all-zero person names
    /// nobody; the viewer is this device's person; the team is the head's account ID.
    func testTheTrustHeadNamesWhoIsPresent() throws {
        let head = try makeHead()
        let presenter = PrincipalAttributionPresenter(head: head, viewer: try AccountDeviceID(adminDevice))
        XCTAssertEqual(presenter.attribution(of: admin), .you)
        XCTAssertEqual(presenter.attribution(of: colleague), .member)
        XCTAssertEqual(presenter.attribution(of: recoveryOnly), .member)
        XCTAssertEqual(presenter.attribution(of: departed), .formerMember)
        XCTAssertEqual(presenter.attribution(of: AccountPersonID.zero.rawValue), .formerMember)
        XCTAssertEqual(presenter.attribution(of: accountID), .team)
    }

    private func makeHead() throws -> AccountTrustStateV2 {
        let key = P256.Signing.PrivateKey()
        let sign: AccountTrustBuilderV2.Sign = { try key.signature(for: $0).rawRepresentation }
        let account = try PlainpostAccountID(accountID)
        let epoch = AccountTrustEpoch(rawValue: try PositiveUInt64(1))
        let one = try PositiveUInt64(1)
        let adminID = try AccountDeviceID(adminDevice)
        func record(_ device: String, _ person: AccountPersonID, kind: String, platform: String, role: String, revision: PositiveUInt64) throws -> AccountTrustRecordV2 {
            let bundle = try AccountPublicKeyBundle(
                signingKey: P256.Signing.PrivateKey().publicKey.x963Representation,
                agreementKey: P256.KeyAgreement.PrivateKey().publicKey.x963Representation
            )
            return try AccountTrustBuilderV2.record(
                accountID: account, epoch: epoch, revision: revision, deviceID: try AccountDeviceID(device), personID: person, kind: kind,
                platform: platform, role: role, bundle: bundle, signerDeviceID: adminID, sign: sign
            )
        }
        let genesis = try AccountTrustBuilderV2.genesis(
            accountID: account, policy: AccountTrustPolicyV2(audience: .team, noOperatorAdmission: true),
            members: [
                try record("90000000-0000-4000-8000-000000000002", .zero, kind: AccountTrustV2.kindNode, platform: "", role: "", revision: one),
                try record(adminDevice, try AccountPersonID(admin), kind: AccountTrustV2.kindDevice, platform: "macos", role: AccountTrustV2.roleAdmin, revision: one),
            ],
            signerDeviceID: adminID, evidenceDigest: nil, sign: sign
        )
        let two = try AccountTrustBuilderV2.nextRevision(genesis.revision)
        let colleagueID = "b2b2b2b2-0000-4000-8000-000000000003", recoveryID = "c3c3c3c3-0000-4000-8000-000000000004"
        let added = [
            try record(colleagueID, try AccountPersonID(colleague), kind: AccountTrustV2.kindDevice, platform: "ios", role: AccountTrustV2.roleMember, revision: two),
            try record(recoveryID, try AccountPersonID(recoveryOnly), kind: AccountTrustV2.kindRecovery, platform: "", role: AccountTrustV2.roleMember, revision: two),
        ]
        return try AccountTrustBuilderV2.successor(
            of: genesis, kind: AccountTrustV2.admission, members: genesis.members + added, targets: added.map(\.deviceID), priorOf: [],
            evidenceDigest: nil, signerDeviceID: adminID, sign: sign
        )
    }
}
