import Foundation
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostUI

/// "Update Plainpost" for linking devices (#87, design §6), one presenter for both apps (macOS and the iOS simulator).
final class BootstrapManifestUpdatePresenterTests: XCTestCase {
    private static let expiresAt = 1_820_188_800 // 2027-09-06T00:00:00Z
    private let locale = Locale(identifier: "en_US")
    private let utc = TimeZone(identifier: "UTC")!

    private func status(valid: Bool, needsUpdate: Bool, lastFailure: CoreAPIV1.BootstrapManifestFailure? = nil) -> CoreAPIV1.BootstrapManifestStatusResult {
        CoreAPIV1.BootstrapManifestStatusResult(
            source: .bundled, manifestVersion: "1", notBefore: 1_788_652_800, expiresAt: Self.expiresAt,
            valid: valid, needsUpdate: needsUpdate, response: "{}", lastFailure: lastFailure)
    }

    func testNothingIsShownWithoutACoreOrWhileNoUpdateIsNeeded() {
        XCTAssertNil(BootstrapManifestUpdatePresenter.message(for: nil))
        XCTAssertNil(BootstrapManifestUpdatePresenter.message(for: status(valid: true, needsUpdate: false)))
        // A failed refresh alone is for logs, not the person.
        XCTAssertNil(BootstrapManifestUpdatePresenter.message(for: status(valid: true, needsUpdate: false, lastFailure: .network)))
    }

    func testTheLastThirtyDaysNameTheExpiryDate() {
        XCTAssertEqual(
            BootstrapManifestUpdatePresenter.message(for: status(valid: true, needsUpdate: true), locale: locale, timeZone: utc),
            "Update Plainpost before September 6, 2027 to keep linking devices with Plainpost.")
    }

    func testTheDateIsTheDevicesLocalDate() {
        // 00:00 UTC is still September 5 in California.
        XCTAssertEqual(
            BootstrapManifestUpdatePresenter.message(for: status(valid: true, needsUpdate: true), locale: locale, timeZone: TimeZone(identifier: "America/Los_Angeles")!),
            "Update Plainpost before September 5, 2027 to keep linking devices with Plainpost.")
    }

    func testOnceExpiredItAsksForTheUpdateWithoutADate() {
        XCTAssertEqual(
            BootstrapManifestUpdatePresenter.message(for: status(valid: false, needsUpdate: true), locale: locale, timeZone: utc),
            "Update Plainpost to link devices with Plainpost.")
    }

    @MainActor
    func testTheModelRefreshesFromTheCoresRead() {
        nonisolated(unsafe) var answer: CoreAPIV1.BootstrapManifestStatusResult? = nil
        let model = BootstrapManifestUpdateModel(read: { answer })
        model.refresh()
        XCTAssertNil(model.message)
        answer = status(valid: false, needsUpdate: true)
        model.refresh()
        XCTAssertEqual(model.message, "Update Plainpost to link devices with Plainpost.")
    }
}
