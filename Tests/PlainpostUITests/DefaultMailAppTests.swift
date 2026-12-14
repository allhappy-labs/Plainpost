#if os(macOS)
import Foundation
@testable import PlainpostUI
import XCTest

/// The default mail app over Launch Services, through its seam: the tests never read or change
/// this Mac's real mailto handler.
@MainActor
final class DefaultMailAppTests: XCTestCase {
    private let app = URL(fileURLWithPath: "/Applications/Plainpost.app", isDirectory: true)

    func testIsDefaultWhenMailtoOpensThisApp() {
        var handler: URL? = URL(fileURLWithPath: "/System/Applications/Mail.app", isDirectory: true)
        let setting = WorkspaceDefaultMailApp(appURL: app, handler: { handler }, setHandler: { _, _ in })
        XCTAssertFalse(setting.isDefault)
        handler = URL(fileURLWithPath: "/Applications/Plainpost.app/", isDirectory: true)
        XCTAssertTrue(setting.isDefault, "the same bundle, however the path is written")
        handler = nil
        XCTAssertFalse(setting.isDefault)
    }

    func testMakeDefaultSetsThisAppForMailto() async throws {
        var calls: [(URL, String)] = []
        let setting = WorkspaceDefaultMailApp(appURL: app, handler: { nil }, setHandler: { url, scheme in calls.append((url, scheme)) })
        try await setting.makeDefault()
        XCTAssertEqual(calls.map(\.0), [app])
        XCTAssertEqual(calls.map(\.1), ["mailto"])
    }

    func testFailureIsReported() async {
        struct Refused: Error {}
        let setting = WorkspaceDefaultMailApp(appURL: app, handler: { nil }, setHandler: { _, _ in throw Refused() })
        do {
            try await setting.makeDefault()
            XCTFail("the refusal reaches the caller")
        } catch {}
    }

    func testAppRegistersMailtoScheme() throws {
        // The packaged app declares mailto, or macOS never offers it as a mail app.
        let plist = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Support/PlainpostApp/Info.plist")
        let info = try XCTUnwrap(NSDictionary(contentsOf: plist) as? [String: Any])
        let types = try XCTUnwrap(info["CFBundleURLTypes"] as? [[String: Any]])
        let schemes = types.flatMap { $0["CFBundleURLSchemes"] as? [String] ?? [] }
        XCTAssertTrue(schemes.contains("mailto"))
        XCTAssertTrue(schemes.contains("plainpost-join"), "join links keep working")
    }
}
#endif
