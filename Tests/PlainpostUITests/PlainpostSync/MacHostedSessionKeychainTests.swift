#if os(macOS)
import Foundation
import XCTest
import PlainpostAccountRuntime
@testable import PlainpostUI

/// Final review I4: the Mac keeps the hosted session in the app's own Keychain group, which the
/// PlainpostService process isn't entitled to.
final class MacHostedSessionKeychainTests: XCTestCase {
    private static let repository = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

    private static func entitlements(_ path: String) throws -> [String: Any] {
        let data = try Data(contentsOf: repository.appendingPathComponent(path))
        return try XCTUnwrap(PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any])
    }

    @MainActor
    func testTheMacSessionLivesInTheAppsOwnGroup() throws {
        XCTAssertEqual(DeviceAccountModel.macHostedSessionStore().accessGroup, PlainpostMacAppKeychain.accessGroup)
        XCTAssertNotEqual(PlainpostMacAppKeychain.accessGroup, PlainpostAccountSharedKeychain.accessGroup)

        // The app's application identifier is always one of its groups; the service has neither it
        // nor any group but the shared one.
        let app = try Self.entitlements("Support/PlainpostApp/PlainpostApp.entitlements")
        XCTAssertEqual(app["com.apple.application-identifier"] as? String, PlainpostMacAppKeychain.accessGroup)
        let service = try Self.entitlements("Support/PlainpostService/PlainpostService.entitlements")
        XCTAssertNotEqual(service["com.apple.application-identifier"] as? String, PlainpostMacAppKeychain.accessGroup)
        XCTAssertEqual(service["keychain-access-groups"] as? [String], [PlainpostAccountSharedKeychain.accessGroup])
    }
}
#endif
