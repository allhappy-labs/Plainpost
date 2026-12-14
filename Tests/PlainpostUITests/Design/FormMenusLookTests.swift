import SwiftUI
import XCTest
@testable import PlainpostUI

/// The kit's menus and row marks (`FormMenus.swift`): their measures, for both apps in one run.
final class FormMenusLookTests: XCTestCase {
    func testARowMarkIsTheSizeOfTheRowsIconTiles() {
        XCTAssertEqual(FormMetrics.rowIconSize(.mac), .small)
        XCTAssertEqual(FormMetrics.rowIconSize(.phone), .regular)
        XCTAssertEqual(FormMetrics.rowIconSide(.mac), IconTileSize.small.side)
        XCTAssertEqual(FormMetrics.rowIconSide(.phone), IconTileSize.regular.side)
    }

    func testTheMoreMenuHasAThumbTargetOnlyOnThePhone() {
        XCTAssertNil(FormMetrics.moreMenuMinSide(.mac), "the Mac's ⋯ is the glyph alone")
        XCTAssertEqual(FormMetrics.moreMenuMinSide(.phone), 44)
    }
}
