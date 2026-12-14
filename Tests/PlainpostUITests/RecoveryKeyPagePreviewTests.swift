import SwiftUI
import XCTest
@testable import PlainpostUI

/// The recovery key page on screen: the printed page scaled to the sheet's width, never wider,
/// so the sheet's header and buttons keep the sheet's width (on an iPhone the 612 pt page pushed
/// them off both edges).
@MainActor
final class RecoveryKeyPagePreviewTests: XCTestCase {
    private let content = RecoveryKeyPageContent(
        words: (1...24).map { "word\($0)" }, code: "plainpost-recovery-test", address: "https://node.example.test", hosted: false)

    private func renderedSize(width: CGFloat) -> CGSize {
        let renderer = ImageRenderer(content: RecoveryKeyPagePreview(content: content))
        renderer.proposedSize = ProposedViewSize(width: width, height: nil)
        guard let image = renderer.cgImage else {
            XCTFail("the preview renders")
            return .zero
        }
        return CGSize(width: CGFloat(image.width) / renderer.scale, height: CGFloat(image.height) / renderer.scale)
    }

    func testThePageFitsAnIPhonesWidthWhole() {
        let page = RecoveryKeyPageView.pageSize
        let size = renderedSize(width: 353)
        XCTAssertEqual(size.width, 353, accuracy: 1, "no wider than the sheet gives it")
        XCTAssertEqual(size.height, 353 * page.height / page.width, accuracy: 1, "the whole page, in proportion")
    }

    func testThePageIsNeverScaledUp() {
        let page = RecoveryKeyPageView.pageSize
        let size = renderedSize(width: 900)
        XCTAssertEqual(size.width, 900, accuracy: 1, "centred in the width it's given")
        XCTAssertEqual(size.height, page.height, accuracy: 1, "at its print size, not larger")
    }
}
