import SwiftUI
import XCTest
@testable import PlainpostUI

/// The form kit's looks and measures (`Sources/PlainpostUI/Design/Form`). Pure, keyed by
/// `FormPlatform`, so one run covers both apps' looks.
final class FormKitLookTests: XCTestCase {
    private let palette = PlainpostTokens.Palette.self

    // MARK: Sheets

    func testSheetSharesTheSheetFormsMargin() {
        XCTAssertEqual(FormSheetLook.macMargin, 20)
        #if os(macOS)
        XCTAssertEqual(FormSheetLook.macMargin, SettingsGroupMetrics.sheetMargin, "title, cards and buttons share one edge")
        #endif
        XCTAssertGreaterThan(FormSheetLook.macHeight, 0)
    }

    func testSheetCancelIsASecondaryAction() {
        let cancel = FormSheetAction.cancel {}
        XCTAssertEqual(cancel.title, "Cancel")
        XCTAssertEqual(cancel.role, .secondary)
        XCTAssertTrue(cancel.isEnabled)
        let save = FormSheetAction("Save") {}
        XCTAssertEqual(save.role, .primary, "a sheet's confirm action is its primary")
        XCTAssertFalse(save.isWorking)
    }

    // MARK: Buttons

    func testMacRowButtonsAreGlassWithThePrimaryProminentInTheAccent() {
        let primary = FormButtonLook.look(role: .primary, platform: .mac)
        XCTAssertEqual(primary.surface, .prominentGlass)
        XCTAssertEqual(primary.tint, palette.accentFill)
        XCTAssertEqual(primary.label, palette.onAccent)
        let secondary = FormButtonLook.look(role: .secondary, platform: .mac)
        XCTAssertEqual(secondary.surface, .glass)
        XCTAssertNil(secondary.tint, "a secondary button is the system's plain glass")
        XCTAssertEqual(FormButtonLook.look(role: .link, platform: .mac).surface, .text)
    }

    func testPhoneRowButtonsAreAccentTextRowsNeverFilled() {
        for role in FormButtonRole.allCases {
            let look = FormButtonLook.look(role: role, platform: .phone)
            XCTAssertEqual(look.surface, .text, "\(role): no filled button inside a list")
            XCTAssertNil(look.tint)
        }
        XCTAssertEqual(FormButtonLook.look(role: .primary, platform: .phone).label, palette.accent)
        XCTAssertEqual(FormButtonLook.look(role: .secondary, platform: .phone).label, palette.accent)
    }

    func testDestructiveIsRedOnBothApps() {
        XCTAssertEqual(FormButtonLook.look(role: .destructive, platform: .mac).label, palette.statusError)
        XCTAssertEqual(FormButtonLook.look(role: .destructive, platform: .mac).tint, palette.statusError)
        XCTAssertEqual(FormButtonLook.look(role: .destructive, platform: .phone).label, palette.statusError)
        XCTAssertEqual(FormButtonLook.look(role: .destructive, placement: .standalone, platform: .phone).tint,
                       palette.destructiveFill)
    }

    func testStandaloneActionIsTheAccentProminentGlassOnBothApps() {
        for platform in FormPlatform.allCases {
            let look = FormButtonLook.look(role: .primary, placement: .standalone, platform: platform)
            XCTAssertEqual(look.surface, .prominentGlass)
            XCTAssertEqual(look.tint, palette.accentFill)
            XCTAssertEqual(look.weight, .semibold)
        }
    }

    func testADisabledTextButtonGreysOutAndGlassIsLeftToTheSystem() {
        let off = FormButtonLook.look(role: .primary, platform: .phone, isEnabled: false)
        XCTAssertEqual(off.label, palette.disabledLabel)
        XCTAssertEqual(FormButtonLook.look(role: .destructive, platform: .phone, isEnabled: false).label, palette.disabledLabel)
        XCTAssertEqual(FormButtonLook.look(role: .primary, platform: .mac, isEnabled: false),
                       FormButtonLook.look(role: .primary, platform: .mac), "the system dims glass")
    }

    // MARK: Fields

    func testMacFieldIsAlwaysBoxedWithTheAccentEdgeWhileFocused() {
        XCTAssertEqual(FormFieldChrome.chrome(.mac), .box)
        let rest = FormFieldLook.look(chrome: .box)
        XCTAssertEqual(rest.fill, FormFieldLook.boxFill, "boxed at rest too, so it never reads as a static value")
        XCTAssertEqual(rest.stroke, FormFieldLook.boxStroke)
        XCTAssertEqual(rest.strokeWidth, 1)
        let focused = FormFieldLook.look(chrome: .box, isFocused: true)
        XCTAssertEqual(focused.stroke, palette.accent)
        XCTAssertEqual(focused.strokeWidth, 1.5)
        XCTAssertEqual(FormFieldLook.look(chrome: .box, isFocused: true, isInvalid: true).stroke, palette.statusError,
                       "red wins over the focus edge")
        let off = FormFieldLook.look(chrome: .box, isFocused: true, isEnabled: false)
        XCTAssertEqual(off.fill, palette.disabledFill)
        XCTAssertEqual(off.stroke, FormFieldLook.boxStroke, "a disabled field shows no focus")
        XCTAssertEqual(off.text, palette.disabledLabel)
    }

    func testPhoneFieldIsBareAndAWrongValueTurnsRed() {
        XCTAssertEqual(FormFieldChrome.chrome(.phone), .bare)
        let rest = FormFieldLook.look(chrome: .bare, isFocused: true)
        XCTAssertNil(rest.fill)
        XCTAssertNil(rest.stroke)
        XCTAssertEqual(rest.text, palette.primaryText)
        XCTAssertEqual(FormFieldLook.look(chrome: .bare, isInvalid: true).text, palette.statusError)
    }

    func testMultilineFieldReservesItsLeastLines() {
        XCTAssertEqual(FormMetrics.multilineMinHeight(lines: 2, platform: .mac),
                       2 * FormMetrics.lineHeight(.mac) + 2 * FormMetrics.multilineVerticalInset)
        XCTAssertEqual(FormMetrics.multilineMinHeight(lines: 3, platform: .phone), 3 * FormMetrics.lineHeight(.phone))
        XCTAssertEqual(FormMetrics.multilineMinHeight(lines: 0, platform: .mac),
                       FormMetrics.multilineMinHeight(lines: 1, platform: .mac), "never under one line")
    }

    func testAnIPhoneMultilineFieldGrowsFromOneLine() {
        XCTAssertEqual(FormMetrics.fieldLines(2...4, platform: .mac), 2...4)
        XCTAssertEqual(FormMetrics.fieldLines(2...4, platform: .phone), 1...4)
    }

    func testMacFieldWidthIsSystemSettings() {
        XCTAssertTrue((FormMetrics.macFieldMinWidth...FormMetrics.macFieldMaxWidth).contains(FormMetrics.macFieldWidth))
        XCTAssertEqual(FormMetrics.macFieldMinWidth, 220)
        XCTAssertEqual(FormMetrics.macFieldMaxWidth, 320)
    }

    func testPhoneValueColumnTakesTheWidestLabelClamped() {
        XCTAssertEqual(FormMetrics.phoneLabelColumn([42, 97.2, 60]), 98)
        XCTAssertEqual(FormMetrics.phoneLabelColumn([20]), FormMetrics.phoneLabelMinWidth)
        XCTAssertEqual(FormMetrics.phoneLabelColumn([400]), FormMetrics.phoneLabelMaxWidth, "a long label wraps, not the column")
        XCTAssertEqual(FormMetrics.phoneLabelColumn([]), FormMetrics.phoneLabelMinWidth)
    }

    @MainActor
    func testLabelColumnFollowsItsFields() {
        let column = FormLabelColumn()
        XCTAssertNil(column.width)
        let name = UUID(), ask = UUID()
        column.report(name, width: 44)
        column.report(ask, width: 118)
        XCTAssertEqual(column.width, 118)
        column.remove(ask)
        XCTAssertEqual(column.width, FormMetrics.phoneLabelMinWidth)
    }

    // MARK: Status

    func testStatusKindsColourOutcomesOnly() {
        XCTAssertEqual(FormStatusKind.ok.color, palette.statusSuccess)
        XCTAssertEqual(FormStatusKind.attention.color, palette.statusWarning)
        XCTAssertEqual(FormStatusKind.error.color, palette.statusError)
        XCTAssertEqual(FormStatusKind.working.color, palette.secondaryText)
        XCTAssertEqual(FormStatusKind.note.color, palette.secondaryText)
        XCTAssertNil(FormStatusKind.working.systemImage, "a spinner instead")
        XCTAssertEqual(FormStatusKind(.success), .ok)
        XCTAssertEqual(FormStatusKind(.warning), .attention)
        XCTAssertEqual(FormStatusKind(.error), .error)
        XCTAssertEqual(FormStatusKind(.neutral), .note)
    }

    // MARK: Links

    /// A link row with a label of the caller's own (a device with its tag and status) draws that
    /// label, the chevron after it.
    @MainActor
    func testALinkWithACustomLabelDrawsIt() throws {
        let plain = ImageRenderer(content: FormLink("Device", action: {}).frame(width: 320))
        let custom = ImageRenderer(content: FormLink("Device", action: {}) {
            FormRow("Device", subtitle: "Not seen for 23 days\nRemove it to stop notifications", icon: "iphone")
        }.frame(width: 320))
        let plainHeight = try XCTUnwrap(plain.cgImage).height
        let customHeight = try XCTUnwrap(custom.cgImage).height
        XCTAssertGreaterThan(customHeight, plainHeight, "the custom label's subtitle lines, not the title row")
    }

    /// A flow's standalone actions with a glyph (Copy Link) and Share… draw the glyph beside the words: wider than
    /// the words alone, and the share action as wide as an action of the same words and glyph.
    @MainActor
    func testStandaloneActionsDrawTheirGlyph() throws {
        func width(_ view: some View) throws -> Int { try XCTUnwrap(ImageRenderer(content: view.fixedSize()).cgImage).width }
        let plain = try width(FormPrimaryAction("Share…", role: .secondary) {})
        let glyph = try width(FormPrimaryAction("Share…", role: .secondary, systemImage: "square.and.arrow.up") {})
        XCTAssertGreaterThan(glyph, plain)
        let share = try width(FormShareAction(item: try XCTUnwrap(URL(string: "https://example.com"))))
        XCTAssertEqual(Double(share), Double(glyph), accuracy: 2)
    }
}
