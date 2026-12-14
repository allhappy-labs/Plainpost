@testable import PlainpostAccountProtocol
import PlainpostProtocolTypes
import XCTest

/// Pins AccountProtocol's typed enums and trust bounds against the constants Scripts/protocol-codegen generates
/// from Protocol/account-v1/account.schema.json. The Go twin is
/// Services/PlainpostGo/protocol/account/generated_constants_test.go.
final class GeneratedAccountSchemaConstantsTests: XCTestCase {
    func testEnumsMatchTheSchema() {
        // Trust v2's platform is open (`^[a-z][a-z0-9_]{0,15}$`): the platforms this app names are no schema enum.
        XCTAssertTrue(AccountPlatform.allCases.allSatisfy { AccountTrustCodecV2.validName($0.rawValue) })
        XCTAssertEqual(Set(AccountKeyPurpose.allCases.map(\.rawValue)), Set(AccountV1Schema.centralBootstrapKeyEntryV1PurposeValues))
        XCTAssertEqual(Set(AccountKeyStatus.allCases.map(\.rawValue)), Set(AccountV1Schema.centralBootstrapKeyEntryV1StatusValues))
    }

    func testTrustBoundsAgree() {
        // Trust v2's signed ceilings (Q2 b: 512 members; ten devices and one recovery key per person).
        XCTAssertEqual(AccountTrustV2.maximumMembers, 512)
        XCTAssertEqual(AccountTrustV2.maximumDevicesPerPerson, 10)
        XCTAssertEqual(AccountTrustV2.maximumRecoveryKeysPerPerson, 1)
        XCTAssertEqual(AccountTrustV2.nodesPerState, 1)
    }
}
