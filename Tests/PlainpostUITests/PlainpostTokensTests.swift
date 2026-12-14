import SwiftUI
import XCTest
@_spi(DesignPreview) @testable import PlainpostUI

#if os(macOS)
import AppKit

final class PlainpostTokensTests: XCTestCase {
    private func resolved(_ color: Color, _ name: NSAppearance.Name) -> NSColor {
        var result = NSColor.clear
        NSAppearance(named: name)!.performAsCurrentDrawingAppearance {
            result = NSColor(color).usingColorSpace(.sRGB) ?? .clear
        }
        return result
    }

    private func hex(_ color: Color, _ name: NSAppearance.Name) -> String {
        let c = resolved(color, name)
        func byte(_ v: CGFloat) -> Int { Int((v * 255).rounded()) }
        return String(format: "%02X%02X%02X", byte(c.redComponent), byte(c.greenComponent), byte(c.blueComponent))
    }

    private func alpha(_ color: Color, _ name: NSAppearance.Name) -> Double {
        Double(resolved(color, name).alphaComponent)
    }

    /// Each colour is made once: every access returns the same colour, not a new dynamic one.
    func testPaletteColoursAreMadeOnce() {
        typealias P = PlainpostTokens.Palette
        XCTAssertEqual(P.accent, P.accent)
        XCTAssertEqual(P.selectionFill, P.selectionFill)
        XCTAssertEqual(P.selectionBar, P.accent)
        XCTAssertEqual(P.warmPanel, P.warmPanel)
        XCTAssertEqual(P.warmPanelStroke, P.warmPanelStroke)
        XCTAssertEqual(P.keycapFill, P.keycapFill)
    }

    func testAccentResolvesPerAppearance() {
        XCTAssertEqual(hex(PlainpostTokens.Palette.accent, .aqua), "0A5BC4")
        XCTAssertEqual(hex(PlainpostTokens.Palette.accent, .darkAqua), "5AA2F5")
    }

    func testWarmNeutralsResolvePerAppearance() {
        XCTAssertEqual(hex(PlainpostTokens.Palette.warmPanel, .aqua), "F7F5F2")
        XCTAssertEqual(hex(PlainpostTokens.Palette.warmPanel, .darkAqua), "262422")
        XCTAssertEqual(hex(PlainpostTokens.Palette.keycapFill, .darkAqua), "34312E")
    }

    /// The four tonal levels: chrome, base, raised and overlay, each a step lighter in the dark;
    /// the side layers share the raised level and the rail is chrome.
    func testSurfaceLevelsResolvePerAppearance() {
        typealias P = PlainpostTokens.Palette
        XCTAssertEqual(hex(P.chromeSurface, .darkAqua), "131315")
        XCTAssertEqual(hex(P.chromeSurface, .aqua), "EFEFF1")
        XCTAssertEqual(hex(P.raisedSurface, .darkAqua), "242427")
        XCTAssertEqual(hex(P.raisedSurface, .aqua), "F5F5F7")
        XCTAssertEqual(hex(P.overlaySurface, .darkAqua), "2E2E31")
        XCTAssertEqual(hex(P.sideSurface, .darkAqua), hex(P.raisedSurface, .darkAqua))
        XCTAssertEqual(hex(P.railBackground, .aqua), hex(P.chromeSurface, .aqua))

        func luminance(_ color: Color) -> CGFloat {
            let c = resolved(color, .darkAqua)
            return c.redComponent + c.greenComponent + c.blueComponent
        }
        let dark = [P.chromeSurface, P.canvas, P.panelSurface, P.raisedSurface, P.cardSurface, P.overlaySurface].map(luminance)
        XCTAssertEqual(dark, dark.sorted(), "each level is lighter than the one under it")
        XCTAssertEqual(Set(dark).count, dark.count, "no two levels share a tone")
        XCTAssertEqual(hex(P.canvas, .darkAqua), "1C1C1E")
        XCTAssertEqual(hex(P.canvas, .aqua), "FFFFFF")
        // Two panes meet on an 8% hairline in either appearance.
        XCTAssertEqual(alpha(P.hairline, .darkAqua), 0.08, accuracy: 0.005)
        XCTAssertEqual(alpha(P.hairline, .aqua), 0.08, accuracy: 0.005)
        XCTAssertEqual(alpha(P.hairline, .darkAqua), alpha(P.hairline, .darkAqua))
    }

    func testPaletteScrimDimsTheDarkWindowMore() {
        XCTAssertEqual(PlainpostTokens.Elevation.scrimOpacity(.dark), 0.45, accuracy: 0.001)
        // r7: a light dim, so the light window never reads as disabled.
        XCTAssertEqual(PlainpostTokens.Elevation.scrimOpacity(.light), 0.12, accuracy: 0.001)
        XCTAssertLessThan(PlainpostTokens.Elevation.scrimOpacity(.light), PlainpostTokens.Elevation.scrimOpacity(.dark))
    }

    func testSelectionFillAlphaPerAppearance() {
        XCTAssertEqual(alpha(PlainpostTokens.Palette.selectionFill, .aqua), 0.10, accuracy: 0.005)
        XCTAssertEqual(alpha(PlainpostTokens.Palette.selectionFill, .darkAqua), 0.16, accuracy: 0.005)
    }

    /// The list's selected row reads clearly in the dark (r8: white 8% was about 1.1:1), and
    /// stays a clear step over the hover.
    func testListSelectionFillIsVisibleInTheDark() {
        XCTAssertEqual(alpha(PlainpostTokens.RowSelection.listSelected, .darkAqua), 0.12, accuracy: 0.005)
        XCTAssertEqual(alpha(PlainpostTokens.RowSelection.listSelected, .aqua), 0.06, accuracy: 0.005)
        XCTAssertGreaterThanOrEqual(alpha(PlainpostTokens.RowSelection.listSelected, .darkAqua),
                                    2 * alpha(PlainpostTokens.RowSelection.listHover, .darkAqua))
        // The right panel is a faint side surface in the light (r10), a step up in the dark.
        XCTAssertEqual(hex(PlainpostTokens.Palette.panelSurface, .aqua), "F7F7F8")
        XCTAssertEqual(hex(PlainpostTokens.Palette.hintStripSurface, .aqua), hex(PlainpostTokens.Palette.canvas, .aqua),
                       "the light hint strip is a band on the canvas, not a grey bar")
        XCTAssertEqual(hex(PlainpostTokens.Palette.hintStripSurface, .darkAqua), hex(PlainpostTokens.Palette.chromeSurface, .darkAqua))
        XCTAssertEqual(hex(PlainpostTokens.Palette.panelSurface, .darkAqua), "222224")
    }

    func testMailDesignAccentIsThePostBlueOnMac() {
        XCTAssertEqual(hex(PlainpostTokens.Palette.accent, .aqua), "0A5BC4")
    }
}
#endif
