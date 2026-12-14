import SwiftUI
import XCTest
@testable import PlainpostUI

/// The U6 kit's look models: the text field and the token chips. Pure, so one test covers both apps.
final class DesignKitLookTestsU6: XCTestCase {
    private let palette = PlainpostTokens.Palette.self

    // MARK: Text field

    func testBoxedFieldTakesTheAccentEdgeWhileFocusedAndRedWhenWrong() {
        let rest = PlainpostTextFieldLook.look(style: .boxed)
        XCTAssertEqual(rest.fill, palette.cardFill)
        XCTAssertEqual(rest.stroke, palette.hairline)
        XCTAssertEqual(rest.strokeWidth, 1)
        XCTAssertEqual(rest.radius, PlainpostTokens.Radius.control)
        let focused = PlainpostTextFieldLook.look(style: .boxed, isFocused: true)
        XCTAssertEqual(focused.stroke, palette.accent)
        XCTAssertEqual(focused.strokeWidth, 1.5)
        let wrong = PlainpostTextFieldLook.look(style: .boxed, isFocused: true, isInvalid: true)
        XCTAssertEqual(wrong.stroke, palette.statusError, "red wins over the focus edge")
        let off = PlainpostTextFieldLook.look(style: .boxed, isFocused: true, isEnabled: false)
        XCTAssertEqual(off.fill, palette.disabledFill)
        XCTAssertEqual(off.stroke, palette.hairline, "a disabled field shows no focus")
    }

    func testPlainFieldDrawsNoChrome() {
        XCTAssertNil(PlainpostTextFieldLook.look(style: .plain, isFocused: true).stroke)
        XCTAssertNil(PlainpostTextFieldLook.look(style: .plain).fill)
    }

    func testFieldKindsPickTheSecureFieldAndTheVerbatimKeyboard() {
        XCTAssertEqual(PlainpostFieldKind.allCases.filter(\.isSecure), [.password, .newPassword])
        XCTAssertFalse(PlainpostFieldKind.name.isVerbatim)
        XCTAssertFalse(PlainpostFieldKind.text.isVerbatim)
        XCTAssertTrue(PlainpostFieldKind.email.isVerbatim)
        XCTAssertTrue(PlainpostFieldKind.host.isVerbatim)
    }

    func testBoxedFieldHeightsForkInTheMetricsOnly() {
        XCTAssertEqual(PlainpostTextFieldMetrics.boxedHeight(.large), 44)
        XCTAssertEqual(PlainpostTextFieldMetrics.boxedHeight(.regular), PlainpostTokens.Metrics.hitTarget)
    }

    // MARK: Token chips

    func testTokenChipsAreKeycapFilledTagsRedWhenInvalid() {
        let valid = ChipTokenLook.look(isValid: true)
        XCTAssertEqual(valid.fill, palette.keycapFill)
        XCTAssertEqual(valid.label, palette.primaryText)
        XCTAssertEqual(valid.glyph, palette.secondaryText)
        XCTAssertEqual(valid.radius, PlainpostTokens.Radius.chip, "every chip takes the tag's corners")
        XCTAssertEqual(ChipTokenLook.look(isValid: false).label, palette.statusError)
    }
}
