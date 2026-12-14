import SwiftUI
import XCTest
@testable import PlainpostUI

/// The U5 kit's look models: the raised face, the input bar's measures, the recipient chips'
/// selection and the compose status capsule. Pure, so one test covers both apps.
final class DesignKitLookTestsU5: XCTestCase {
    private let palette = PlainpostTokens.Palette.self

    // MARK: Raised face

    func testTheRaisedFaceIsWhiteInLightAndARaisedGreyInDark() {
        let light = RaisedFaceLook.look(.light)
        XCTAssertEqual(light.fill, palette.glassFaceLight)
        XCTAssertEqual(light.edgeWidth, 0.5)
        let dark = RaisedFaceLook.look(.dark)
        XCTAssertEqual(dark.fill, palette.glassFaceDark)
        XCTAssertNotEqual(light.shadow, dark.shadow, "the dark shadow is deeper")
        XCTAssertEqual(light.shadowRadius, dark.shadowRadius)
    }

    func testTheRaisedSurfaceIsACapsuleUnlessGivenARadius() {
        XCTAssertTrue(PlainpostSurfaceStyle.raised.defaultRadius.isInfinite)
        XCTAssertNil(PlainpostSurfaceStyle.raised.fill, "it resolves its face for the appearance")
        XCTAssertNil(PlainpostSurfaceStyle.raised.stroke)
    }

    // MARK: Input bar

    func testTheInputBarHasTheAgentChatsMeasures() {
        #if os(macOS)
        XCTAssertEqual(InputBarMetrics.minHeight, 40)
        XCTAssertEqual(InputBarMetrics.actionDiameter, 28)
        #else
        XCTAssertEqual(InputBarMetrics.minHeight, 50)
        XCTAssertEqual(InputBarMetrics.actionDiameter, 34)
        #endif
        XCTAssertEqual(InputBarMetrics.actionInset * 2 + InputBarMetrics.actionDiameter, InputBarMetrics.minHeight,
                       "a circle sits in the middle of the one-line bar")
        XCTAssertEqual(InputBarMetrics.radius, InputBarMetrics.minHeight / 2)
    }

    func testTheInputBarsSubmitIsTheAccentCircleAndGreyWhileItCantAct() {
        let lit = PlainpostIconButtonLook.look(background: .accent, isEnabled: true)
        XCTAssertEqual(lit.fill, PrimaryActionLook.enabled.fill)
        let waiting = PlainpostIconButtonLook.look(background: .accent, isEnabled: false)
        XCTAssertEqual(waiting.fill, PrimaryActionLook.disabled.fill)
    }

    // MARK: Recipient chips

    func testAPickedChipTakesTheSelectionFillAndAnInvalidOneStaysRed() {
        let rest = ChipTokenLook.look(isValid: true)
        XCTAssertEqual(rest.fill, palette.keycapFill)
        let picked = ChipTokenLook.look(isValid: true, isSelected: true)
        XCTAssertEqual(picked.fill, palette.selectionFill)
        XCTAssertEqual(picked.label, palette.primaryText)
        let wrong = ChipTokenLook.look(isValid: false, isSelected: true)
        XCTAssertEqual(wrong.label, palette.statusError)
        XCTAssertEqual(wrong.radius, PlainpostTokens.Radius.chip, "no capsule tokens")
    }

    func testAChipLinesUpWithTheEntryBesideIt() {
        XCTAssertEqual(ChipTokenMetrics.chipMinHeight + 2 * ChipTokenMetrics.chipVerticalPadding, ChipTokenMetrics.entryMinHeight)
    }
}
