import SwiftUI
import XCTest
@testable import PlainpostUI

/// A computed padding length is SwiftUI's padding, not a dependency's look-alike overload.
@MainActor
final class PaddingResolutionTests: XCTestCase {
    func testAComputedPaddingLengthPadsTheView() {
        let body = String(describing: type(of: PaddingResolutionProbe().body))
        XCTAssertTrue(body.contains("_PaddingLayout"), "`.padding(.horizontal, a + b)` resolved to \(body)")
    }
}
