import Foundation
import XCTest
@testable import PlainpostAccountRuntime

final class NotificationEnvironmentProvisioningTests: XCTestCase {
    /// A Release build signed with a development profile gets sandbox tokens; Central must
    /// send its pushes to the sandbox, so the profile decides, not the build configuration.
    func testTheEmbeddedProfileDecidesTheAPNsEnvironment() {
        func profile(apsEnvironment: String?) -> Data {
            let entitlement = apsEnvironment.map { "<key>aps-environment</key><string>\($0)</string>" } ?? ""
            // A CMS envelope around the plist: binary bytes on both sides.
            return Data([0x30, 0x82, 0x01]) + Data("""
                <?xml version="1.0" encoding="UTF-8"?>
                <plist version="1.0"><dict><key>Entitlements</key><dict>\(entitlement)</dict></dict></plist>
                """.utf8) + Data([0xA0, 0x00])
        }
        XCTAssertEqual(NotificationEnvironment.provisioned(embeddedProfile: profile(apsEnvironment: "development")), .sandbox)
        XCTAssertEqual(NotificationEnvironment.provisioned(embeddedProfile: profile(apsEnvironment: "production")), .production)
        XCTAssertEqual(NotificationEnvironment.provisioned(embeddedProfile: profile(apsEnvironment: nil)), .production)
        XCTAssertEqual(NotificationEnvironment.provisioned(embeddedProfile: nil), .production)
        XCTAssertEqual(NotificationEnvironment.provisioned(embeddedProfile: Data("not a profile".utf8)), .production)
    }
}
