import SwiftUI
import XCTest
@testable import PlainpostUI

final class MailboxCanvasLayoutTests: XCTestCase {
    func testMailboxCanvasFillsEveryWorkspaceSurface() {
        XCTAssertTrue(MailboxCanvasLayout.maximumWidth.isInfinite)
        XCTAssertTrue(MailboxCanvasLayout.maximumHeight.isInfinite)
        XCTAssertEqual(
            MailboxCanvasLayout.listBackgroundVisibility,
            .hidden
        )
        XCTAssertEqual(MailboxCanvasLayout.surfaceRole, .workArea)
    }

    func testMailboxEmptyStateFillsTheEntireCanvas() {
        XCTAssertTrue(MailboxCanvasLayout.emptyStateMaximumWidth.isInfinite)
        XCTAssertTrue(MailboxCanvasLayout.emptyStateMaximumHeight.isInfinite)
    }

    /// The reader column takes the width there is; on the Mac the conversation inside it reads in
    /// a centred column of its own width (cc66ef6f9), on the iPhone it fills it.
    func testReaderWorkspaceContentUsesTheAvailableReaderWidth() {
        #if os(macOS)
        // The Mac reads in a centred column whose text runs 680 pt: a 720 pt card.
        XCTAssertEqual(
            MailboxCanvasLayout.readerContentMaximumWidth,
            PlainpostTokens.Shell.readerColumnWidth
        )
        XCTAssertEqual(
            PlainpostTokens.Shell.readerColumnWidth
                - 2 * (PlainpostTokens.Shell.readerColumnPadding + PlainpostTokens.Shell.readerCardPadding),
            680
        )
        #else
        XCTAssertTrue(
            MailboxCanvasLayout.readerContentMaximumWidth.isInfinite
        )
        #endif
        XCTAssertTrue(
            MailboxCanvasLayout.readerColumnMaximumWidth.isInfinite
        )
    }
}
