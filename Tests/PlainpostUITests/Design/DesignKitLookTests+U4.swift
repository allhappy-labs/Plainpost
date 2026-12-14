import SwiftUI
import XCTest
@testable import PlainpostUI

/// The U4 kit's look models (rows, search fields, the list row's chrome), pure, so one test
/// covers both apps.
final class DesignKitLookTestsU4: XCTestCase {
    private let palette = PlainpostTokens.Palette.self

    // MARK: Rows

    /// Each style keeps the density its surface had: the drawer's 26 pt rows, a palette's exact
    /// 36 pt rows with their keycap column, the iPhone list's own heights, Command's 60 pt.
    func testRowStylesKeepTheirDensity() {
        let sidebar = PlainpostRowLook.look(.sidebar)
        XCTAssertEqual(sidebar.height, 26)
        XCTAssertFalse(sidebar.fixedHeight)
        XCTAssertEqual(sidebar.iconColumnWidth, 20)
        XCTAssertEqual(sidebar.horizontalPadding, PlainpostTokens.Spacing.s)
        XCTAssertTrue(sidebar.hovers)

        let paletteRow = PlainpostRowLook.look(.palette)
        XCTAssertEqual(paletteRow.height, 36)
        XCTAssertTrue(paletteRow.fixedHeight, "a palette's list is sized to whole rows")
        XCTAssertEqual(paletteRow.accessoryMinWidth, 44)
        XCTAssertFalse(paletteRow.hovers)
        XCTAssertEqual(PlainpostPaletteMetrics.rowHeight, 36)
        XCTAssertEqual(PlainpostPaletteMetrics.sectionHeaderLeadingInset, 10 + 20 + 10)

        XCTAssertNil(PlainpostRowLook.look(.list).height, "the iPhone list sizes its own rows")
        XCTAssertEqual(PlainpostRowLook.look(.command).height, 60)
        XCTAssertTrue(PlainpostRowLook.look(.command).iconBackdrop)
        for style in PlainpostRowStyle.allCases {
            XCTAssertEqual(PlainpostRowLook.look(style).radius, PlainpostTokens.Radius.control)
        }
    }

    /// The glyph is grey at rest and the accent on the selected sidebar row; the iPhone list
    /// tints every glyph; an alert's glyph and count are red while its title stays primary.
    func testRowColoursFollowSelectionAndTone() {
        XCTAssertEqual(PlainpostRowLook.iconColor(.sidebar), palette.secondaryText)
        XCTAssertEqual(PlainpostRowLook.iconColor(.sidebar, isSelected: true), palette.accent)
        XCTAssertEqual(PlainpostRowLook.iconColor(.palette, isSelected: true), palette.primaryText)
        XCTAssertEqual(PlainpostRowLook.iconColor(.list), palette.accent)
        for style in PlainpostRowStyle.allCases {
            XCTAssertEqual(PlainpostRowLook.iconColor(style, tone: .alert), palette.statusError)
        }
        XCTAssertEqual(PlainpostRowLook.titleColor(tone: .alert), palette.primaryText)
        XCTAssertEqual(PlainpostRowLook.countColor(tone: .alert), palette.statusError)
        XCTAssertEqual(PlainpostRowLook.countColor(), palette.secondaryText)
        XCTAssertEqual(PlainpostRowLook.titleColor(tone: .quiet), palette.secondaryText)
        XCTAssertEqual(PlainpostRowLook.titleColor(tone: .quiet, isSelected: true), palette.primaryText)
    }

    /// A sidebar row is a hover tile with the accent selection; a palette row fills only while
    /// highlighted, in the overlay's neutral; an iPhone row leaves its fill to the list.
    func testRowFillsComeFromTheSelectionTokens() {
        XCTAssertNil(PlainpostRowLook.fill(.sidebar, state: .rest, colorScheme: .dark))
        XCTAssertEqual(PlainpostRowLook.fill(.sidebar, state: .hovered, colorScheme: .dark), PlainpostTokens.RowSelection.hover)
        XCTAssertEqual(PlainpostRowLook.fill(.sidebar, state: .keyboardCursor, colorScheme: .dark),
                       PlainpostTokens.RowSelection.keyboardCursor)
        XCTAssertEqual(PlainpostRowLook.fill(.sidebar, state: .selected, colorScheme: .dark),
                       PlainpostTokens.RowSelection.selectedAccent)
        for scheme in [ColorScheme.light, .dark] {
            XCTAssertEqual(PlainpostRowLook.fill(.palette, state: .selected, colorScheme: scheme),
                           PlainpostTokens.Elevation.overlaySelection(scheme))
            XCTAssertNil(PlainpostRowLook.fill(.palette, state: .hovered, colorScheme: scheme))
        }
        for style in [PlainpostRowStyle.list, .command] {
            XCTAssertNil(PlainpostRowLook.fill(style, state: .selected, colorScheme: .light))
        }
    }

    // MARK: Search fields

    /// The inline field is the soft-filled control with the focus hairline and glow; a palette's
    /// is the 48 pt field over a hairline; Command's is the 54 pt glass capsule without a glass.
    func testSearchFieldStyles() {
        let rest = SearchFieldLook.look(.inline)
        XCTAssertEqual(rest.height, SearchFieldLook.inlineHeight)
        XCTAssertEqual(rest.radius, PlainpostTokens.Radius.control)
        XCTAssertNotNil(rest.fill)
        XCTAssertNil(rest.focusStroke)
        XCTAssertNil(rest.focusGlow)
        XCTAssertEqual(rest.glyphSize, PlainpostTokens.Metrics.Glyph.s)
        let focused = SearchFieldLook.look(.inline, isFocused: true)
        XCTAssertEqual(focused.focusStroke, SearchFieldLook.focusHairline)
        XCTAssertEqual(focused.focusGlow, palette.accent.opacity(0.4))

        let paletteField = SearchFieldLook.look(.palette, isFocused: true)
        XCTAssertEqual(paletteField.height, 48)
        XCTAssertEqual(PlainpostPaletteMetrics.fieldHeight, 48)
        XCTAssertTrue(paletteField.showsDivider)
        XCTAssertNil(paletteField.fill)
        XCTAssertNil(paletteField.focusStroke, "a palette's field is always focused; it has no ring")
        XCTAssertEqual(paletteField.glyphColumnWidth, PlainpostRowLook.look(.palette).iconColumnWidth,
                       "the query starts on the rows' titles")

        let glass = SearchFieldLook.look(.glass)
        XCTAssertEqual(glass.height, 54)
        XCTAssertNil(glass.glyphSize)
    }

    // MARK: List row chrome

    /// The list's selected row is the neutral fill under the accent bar; a row in the bulk
    /// selection keeps the fill without the bar; the hover is the quieter grey.
    func testListRowChromeIsNeutralFillPlusAccentBar() {
        let selected = ListRowChromeLook.look(selected: true, hovered: true)
        XCTAssertEqual(selected.fill, PlainpostTokens.RowSelection.listSelected)
        XCTAssertTrue(selected.showsBar)
        let bulk = ListRowChromeLook.look(selected: false, inSelection: true)
        XCTAssertEqual(bulk.fill, PlainpostTokens.RowSelection.listSelected)
        XCTAssertFalse(bulk.showsBar)
        XCTAssertEqual(ListRowChromeLook.look(selected: false, hovered: true).fill, PlainpostTokens.RowSelection.listHover)
        XCTAssertNil(ListRowChromeLook.look(selected: false).fill)
        XCTAssertNotEqual(PlainpostTokens.RowSelection.listSelected, palette.selectionFill,
                          "the list's selection stays neutral; the bar carries the accent")
    }

    @MainActor
    func testU4ComponentsRender() {
        func render<V: View>(_ view: V) {
            #if os(macOS)
            let host = NSHostingView(rootView: view.frame(width: 360))
            host.layoutSubtreeIfNeeded()
            XCTAssertGreaterThan(host.fittingSize.height, 0)
            #else
            let host = UIHostingController(rootView: view.frame(width: 360))
            XCTAssertGreaterThan(host.sizeThatFits(in: CGSize(width: 360, height: 1000)).height, 0)
            #endif
        }
        for style in PlainpostRowStyle.allCases {
            render(PlainpostRow(icon: .symbol("tray"), title: "Inbox", style: style, isSelected: true) {
                PlainpostRowCount(count: 12, style: style)
            })
        }
        render(PlainpostRow(icon: .dot(.orange), title: "Receipts", subtitle: "Auto Label", style: .palette))
        render(SearchField(style: .inline, isFocused: true, clear: {}) { Text("parcel") })
        render(SearchField(style: .glass) { Text("Tap to type…") })
        render(Text("Row").listRowChrome(selected: true))
        render(MailSelectionBar(model: MailSelectionBarModel(count: 3, allStarred: false), perform: { _ in }, clear: {}))
    }
}
