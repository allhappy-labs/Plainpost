import SwiftUI
import XCTest
@testable import PlainpostUI

/// The U2 kit's look models: role and state to colours, pure, so one test covers both apps.
final class DesignKitLookTests: XCTestCase {
    private let palette = PlainpostTokens.Palette.self

    // MARK: Buttons

    /// Primary is the settled filled accent: `accentFill` with its white label, and the neutral
    /// grey (never a faded accent) while it can't act.
    func testPrimaryIsTheFullAccentAndNeutralWhileDisabled() {
        let lit = PlainpostButtonLook.look(role: .primary, isEnabled: true)
        XCTAssertEqual(lit.fill, PrimaryActionLook.enabled.fill)
        XCTAssertEqual(lit.fill, palette.accentFill)
        XCTAssertEqual(lit.label, palette.onAccent)
        XCTAssertNil(lit.overlay)
        let off = PlainpostButtonLook.look(role: .primary, isEnabled: false, isHovered: true, isPressed: true)
        XCTAssertEqual(off.fill, PrimaryActionLook.disabled.fill)
        XCTAssertEqual(off.label, PrimaryActionLook.disabled.label)
        XCTAssertNil(off.overlay, "a disabled button doesn't answer the pointer")
    }

    func testFilledRolesLightUnderThePointerAndDarkenWhilePressed() {
        for role in [PlainpostButtonRole.primary, .destructive] {
            XCTAssertEqual(PlainpostButtonLook.look(role: role, isEnabled: true, isHovered: true).overlay, palette.filledHoverOverlay)
            XCTAssertEqual(PlainpostButtonLook.look(role: role, isEnabled: true, isHovered: true, isPressed: true).overlay,
                           palette.filledPressedOverlay)
        }
        XCTAssertEqual(PlainpostButtonLook.look(role: .destructive, isEnabled: true).fill, palette.destructiveFill)
        XCTAssertEqual(PlainpostButtonLook.look(role: .destructive, isEnabled: true).label, palette.onAccent)
    }

    func testSecondaryIsASoftNeutralFillWithTheHoverTileOverIt() {
        let rest = PlainpostButtonLook.look(role: .secondary, isEnabled: true)
        XCTAssertEqual(rest.fill, palette.softFill)
        XCTAssertEqual(rest.label, palette.primaryText)
        XCTAssertNil(rest.overlay)
        XCTAssertEqual(PlainpostButtonLook.look(role: .secondary, isEnabled: true, isHovered: true).overlay,
                       PlainpostTokens.RowSelection.hover)
        XCTAssertEqual(PlainpostButtonLook.look(role: .secondary, isEnabled: true, isPressed: true).overlay,
                       PlainpostTokens.RowSelection.pressed)
        let off = PlainpostButtonLook.look(role: .secondary, isEnabled: false)
        XCTAssertEqual(off.fill, palette.disabledFill)
        XCTAssertEqual(off.label, palette.disabledLabel)
    }

    /// Quiet is the r6 panel's clearly enabled secondary text, primary on the hover tile.
    func testQuietIsSecondaryTextThatTurnsPrimaryOnItsTile() {
        let rest = PlainpostButtonLook.look(role: .quiet, isEnabled: true)
        XCTAssertNil(rest.fill)
        XCTAssertEqual(rest.label, palette.secondaryAction)
        let hovered = PlainpostButtonLook.look(role: .quiet, isEnabled: true, isHovered: true)
        XCTAssertEqual(hovered.fill, PlainpostTokens.RowSelection.hover)
        XCTAssertEqual(hovered.label, palette.primaryText)
        XCTAssertEqual(PlainpostButtonLook.look(role: .quiet, isEnabled: false).label, palette.disabledLabel)
    }

    func testLinkIsTheAccentUnderlinedUnderThePointer() {
        let rest = PlainpostButtonLook.look(role: .link, isEnabled: true)
        XCTAssertEqual(rest.label, palette.accent)
        XCTAssertFalse(rest.underline)
        XCTAssertNil(rest.fill)
        XCTAssertTrue(PlainpostButtonLook.look(role: .link, isEnabled: true, isHovered: true).underline)
        XCTAssertEqual(PlainpostButtonLook.look(role: .link, isEnabled: true, isPressed: true).opacity, 0.7)
    }

    func testSizesForkPerPlatformInTheMetricsOnly() {
        XCTAssertNil(PlainpostButtonMetrics.height(.inline))
        XCTAssertNil(PlainpostButtonMetrics.font(.inline, role: .primary), "an inline button keeps its label's font")
        #if os(macOS)
        XCTAssertEqual(PlainpostButtonMetrics.height(.small), 24)
        XCTAssertEqual(PlainpostButtonMetrics.height(.regular), PlainpostTokens.Metrics.hitTarget)
        XCTAssertEqual(PlainpostButtonMetrics.height(.large), 44)
        #else
        XCTAssertEqual(PlainpostButtonMetrics.height(.regular), PlainpostTokens.Metrics.hitTarget)
        XCTAssertEqual(PlainpostButtonMetrics.height(.large), 50)
        #endif
        XCTAssertEqual(PlainpostButtonMetrics.horizontalPadding(.regular, role: .link), 0, "a link never pads")
        XCTAssertEqual(PlainpostButtonMetrics.radius(.small), PlainpostTokens.Radius.tag)
        XCTAssertEqual(PlainpostButtonMetrics.radius(.regular), PlainpostTokens.Radius.control)
    }

    /// A `reachesHitTarget` button's target reaches past a short face to a full hit target: a
    /// small iPhone face (32 pt) by 6 pt each way, a Mac one (24 pt) by 2; none past a face that
    /// is already as tall, nor for an inline button, which has no face height.
    func testHitTargetReachMakesAShortFaceAFullTarget() {
        for size in PlainpostButtonSize.allCases {
            let reach = PlainpostButtonMetrics.hitTargetReach(size)
            XCTAssertGreaterThanOrEqual(reach, 0, "\(size)")
            if let height = PlainpostButtonMetrics.height(size) {
                XCTAssertEqual(height + 2 * reach, max(height, PlainpostTokens.Metrics.hitTarget), "\(size)")
            } else {
                XCTAssertEqual(reach, 0, "\(size)")
            }
        }
        #if os(macOS)
        XCTAssertEqual(PlainpostButtonMetrics.hitTargetReach(.small), 2)
        #else
        XCTAssertEqual(PlainpostButtonMetrics.hitTargetReach(.small), 6)
        #endif
    }

    // MARK: Icon buttons

    func testIconButtonsAreGreyThenPrimaryWithTheAccentOnlyForAStateThatsOn() {
        let rest = PlainpostIconButtonLook.look(background: .tile, isEnabled: true)
        XCTAssertEqual(rest.glyph, palette.secondaryIcon)
        XCTAssertNil(rest.fill)
        let hovered = PlainpostIconButtonLook.look(background: .tile, isEnabled: true, isHovered: true)
        XCTAssertEqual(hovered.glyph, palette.primaryText)
        XCTAssertEqual(hovered.fill, PlainpostTokens.RowSelection.hover)
        XCTAssertEqual(PlainpostIconButtonLook.look(background: .tile, isEnabled: true, isActive: true).glyph, palette.accent)
        let selected = PlainpostIconButtonLook.look(background: .tile, isEnabled: true, isSelected: true)
        XCTAssertEqual(selected.glyph, palette.primaryText, "a chosen toggle keeps its tile, not the accent")
        XCTAssertEqual(selected.fill, PlainpostTokens.RowSelection.selected)
        XCTAssertNil(PlainpostIconButtonLook.look(background: .none, isEnabled: true, isHovered: true).fill)
        XCTAssertEqual(PlainpostIconButtonLook.look(background: .tile, isEnabled: false, isHovered: true).glyph, palette.disabledLabel)
    }

    /// Send's circle: the primary look, kept lit while busy.
    func testAccentCircleIsThePrimaryLook() {
        let lit = PlainpostIconButtonLook.look(background: .accent, isEnabled: true)
        XCTAssertEqual(lit.fill, palette.accentFill)
        XCTAssertEqual(lit.glyph, palette.onAccent)
        XCTAssertTrue(lit.castsShadow)
        let off = PlainpostIconButtonLook.look(background: .accent, isEnabled: false)
        XCTAssertEqual(off.fill, palette.disabledFill)
        XCTAssertFalse(off.castsShadow)
        XCTAssertEqual(PlainpostIconButtonLook.look(background: .accent, isEnabled: false, isBusy: true).fill, palette.accentFill)
    }

    // MARK: Hover tiles

    func testHoverTileStatesResolveStrongestFirst() {
        XCTAssertEqual(HoverTileState.resolve(), .rest)
        XCTAssertEqual(HoverTileState.resolve(hovered: true, keyboardCursor: true), .hovered)
        XCTAssertEqual(HoverTileState.resolve(pressed: true, hovered: true), .pressed)
        XCTAssertEqual(HoverTileState.resolve(selected: true, pressed: true, hovered: true), .selected)
        XCTAssertEqual(HoverTileState.resolve(keyboardCursor: true), .keyboardCursor)
        XCTAssertEqual(HoverTileState.resolve(keyboardCursor: true, focused: true), .keyboardCursor)
        XCTAssertEqual(HoverTileState.resolve(focused: true), .focused)
        XCTAssertEqual(HoverTileLook.fill(.focused), PlainpostTokens.RowSelection.focus)
        XCTAssertNil(HoverTileLook.fill(.rest))
        XCTAssertEqual(HoverTileLook.fill(.hovered), palette.iconHoverFill)
        XCTAssertEqual(HoverTileLook.fill(.keyboardCursor), palette.keyCursorFill)
        XCTAssertEqual(HoverTileLook.fill(.selected), palette.railSelection, "selected is neutral by default")
        XCTAssertEqual(HoverTileLook.fill(.selected, selection: .accent), palette.selectionFill)
    }

    // MARK: Surfaces and cards

    func testSurfacesTakeTheirFillsStrokesAndRadiiFromTokens() {
        XCTAssertEqual(PlainpostSurfaceStyle.card.fill, palette.cardSurface)
        XCTAssertEqual(PlainpostSurfaceStyle.card.stroke, palette.cardStroke)
        XCTAssertEqual(PlainpostSurfaceStyle.panel.fill, palette.cardFill)
        XCTAssertEqual(PlainpostSurfaceStyle.inset.fill, palette.softFill)
        XCTAssertEqual(PlainpostSurfaceStyle.inset.stroke, palette.hairline)
        XCTAssertEqual(PlainpostSurfaceStyle.card.defaultRadius, PlainpostTokens.Radius.card)
        XCTAssertEqual(PlainpostSurfaceStyle.inset.defaultRadius, PlainpostTokens.Radius.control)
        XCTAssertEqual(PlainpostSurfaceStyle.glass.defaultRadius, PlainpostTokens.Radius.sheet)
    }

    func testSelectableCardEdgesFirmUnderThePointerAndTakeTheAccentOnceChosen() {
        let rest = SelectableCardLook.look(isSelected: false)
        XCTAssertEqual(rest.fill, palette.cardFill)
        XCTAssertEqual(rest.stroke, palette.hairline)
        XCTAssertNil(rest.overlay)
        let hovered = SelectableCardLook.look(isSelected: false, isHovered: true)
        XCTAssertEqual(hovered.stroke, palette.strongHairline)
        XCTAssertEqual(hovered.overlay, PlainpostTokens.RowSelection.hover)
        let chosen = SelectableCardLook.look(isSelected: true)
        XCTAssertEqual(chosen.fill, palette.selectionFill)
        XCTAssertEqual(chosen.stroke, palette.accent)
        XCTAssertEqual(chosen.strokeWidth, 1.5)
        XCTAssertEqual(SelectableCardLook.look(isSelected: false, isEnabled: false, isHovered: true).stroke, palette.hairline)
    }

    // MARK: Chips, keycaps, tiles

    func testChipsShareOneLookFamily() {
        let grey = PlainpostChipLook.look(style: .tag)
        XCTAssertEqual(grey.fill, palette.quietTagFill)
        XCTAssertEqual(grey.label, palette.secondaryText)
        XCTAssertEqual(PlainpostChipLook.look(style: .tag, tint: palette.accent).label, palette.accent)
        XCTAssertEqual(PlainpostChipLook.look(style: .status(.error)).label, palette.statusError)
        XCTAssertEqual(PlainpostChipLook.look(style: .count, prominent: true).fill, palette.accentFill)
        XCTAssertEqual(PlainpostChipLook.look(style: .count).fill, palette.quietTagFill)
        XCTAssertEqual(PlainpostChipLook.look(style: .removable).fill, palette.quietTagFill)
    }

    func testKeycapsPickTheirFillBySurface() {
        let chrome = KeycapLook.look(.chrome, scheme: .light)
        XCTAssertEqual(chrome.fill, palette.chromeKeycapFill)
        XCTAssertEqual(chrome.stroke, palette.chromeKeycapStroke)
        XCTAssertEqual(chrome.strokeWidth, 0.5)
        let overlay = KeycapLook.look(.overlay, scheme: .dark)
        XCTAssertEqual(overlay.fill, PlainpostTokens.Elevation.overlayKeycapFill(.dark))
        XCTAssertEqual(overlay.strokeWidth, 1)
        XCTAssertNil(KeycapLook.look(.card, scheme: .light).stroke)
        XCTAssertEqual(KeycapLook.look(.popover, scheme: .light).label, PlainpostTokens.CommandPopover.secondaryText)
        XCTAssertEqual(Keycap.height, 18)
    }

    func testIconTilesOneScale() {
        XCTAssertEqual(IconTileSize.allCases.map(\.side), [20, 28, 32])
        XCTAssertEqual(IconTileLook.look(.filled, tint: palette.accent).glyph, palette.onAccent)
        XCTAssertEqual(IconTileLook.look(.filled, tint: palette.accent).fill, palette.accent)
        XCTAssertEqual(IconTileLook.look(.tinted, tint: palette.accent).glyph, palette.accent)
        XCTAssertNil(IconTileLook.look(.glyph(isSelected: true), tint: palette.accent).fill)
    }

    // MARK: Feedback (U3)

    func testStatusKindsMapToTheStatusColours() {
        XCTAssertEqual(StatusKind.error.color, palette.statusError)
        XCTAssertEqual(StatusKind.warning.color, palette.statusWarning)
        XCTAssertEqual(StatusKind.success.color, palette.statusSuccess)
        XCTAssertEqual(StatusKind.info.color, palette.accent, "info is the one accent")
        XCTAssertEqual(StatusKind.neutral.color, palette.secondaryText)
        XCTAssertEqual(Set(StatusKind.allCases.map(\.systemImage)).count, 4, "every outcome has its own glyph; neutral shares info's")
    }

    /// An outcome colours its words; a note (info, neutral) keeps them secondary.
    func testStatusMessagesColourAnOutcomeOnly() {
        for kind in [StatusKind.error, .warning, .success] {
            let look = StatusMessageLook.look(kind)
            XCTAssertEqual(look.text, kind.color)
            XCTAssertEqual(look.glyph, kind.color)
        }
        XCTAssertEqual(StatusMessageLook.look(.info).text, palette.secondaryText)
        XCTAssertEqual(StatusMessageLook.look(.info).glyph, palette.accent)
        XCTAssertEqual(StatusMessageLook.look(.neutral).text, palette.secondaryText)
        XCTAssertEqual(StatusMessageLook.look(.error).font, PlainpostTokens.Typography.callout)
        XCTAssertEqual(StatusMessageLook.look(.error, size: .compact).font, PlainpostTokens.Typography.footnote)
    }

    func testNoticesOneLookPerStyle() {
        let strip = PlainpostNoticeLook.look(kind: .warning, style: .strip)
        XCTAssertEqual(strip.fill, palette.statusWarning.opacity(PlainpostNoticeLook.washOpacity))
        XCTAssertNil(strip.stroke, "a strip runs edge to edge, no edge of its own")
        XCTAssertEqual(strip.radius, 0)
        XCTAssertEqual(strip.defaultActionsPlacement, .trailing)

        let banner = PlainpostNoticeLook.look(kind: .error, style: .banner)
        XCTAssertEqual(banner.fill, palette.statusError.opacity(PlainpostNoticeLook.washOpacity))
        XCTAssertEqual(banner.stroke, palette.statusError.opacity(PlainpostNoticeLook.edgeOpacity))
        XCTAssertEqual(banner.radius, PlainpostTokens.Radius.card)
        XCTAssertEqual(banner.defaultActionsPlacement, .below)

        let card = PlainpostNoticeLook.look(kind: .success, style: .card)
        XCTAssertEqual(card.fill, PlainpostSurfaceStyle.panel.fill, "a card is the panel surface")
        XCTAssertEqual(card.stroke, PlainpostSurfaceStyle.panel.stroke)
        XCTAssertEqual(card.glyph, palette.statusSuccess)

        let neutral = PlainpostNoticeLook.look(kind: .neutral, style: .banner)
        XCTAssertEqual(neutral.fill, palette.softFill)
        XCTAssertEqual(neutral.stroke, palette.hairline)
        XCTAssertEqual(PlainpostNoticeLook.look(kind: .info, style: .banner).message, palette.primaryText)
        XCTAssertEqual(PlainpostNoticeLook.look(kind: .info, style: .banner, hasTitle: true).message, palette.secondaryText)
    }

    /// One look on both apps (words, then Undo in the accent colour); only the metrics fork.
    func testToastsForkOnlyInTheirMetrics() {
        let look = PlainpostToastLook.current
        #if os(macOS)
        XCTAssertFalse(look.fillsWidth, "the Mac's capsule hugs its words")
        XCTAssertEqual(look.targetHeight, 32)
        XCTAssertEqual(look.titleFont, PlainpostTokens.Typography.headline)
        #else
        XCTAssertTrue(look.fillsWidth, "the iPhone's Undo sits at the trailing edge")
        XCTAssertEqual(look.targetHeight, PlainpostTokens.Metrics.hitTarget)
        XCTAssertEqual(look.titleFont, PlainpostTokens.Typography.callout.weight(.semibold))
        #endif
        XCTAssertEqual(look.horizontalPadding, PlainpostTokens.Spacing.l)
        XCTAssertEqual(look.spacing, PlainpostTokens.Spacing.m)
        XCTAssertEqual(PlainpostToastLook.lineLimit(1, accessibilitySize: false), 1)
        XCTAssertNil(PlainpostToastLook.lineLimit(1, accessibilitySize: true), "wraps at accessibility sizes")
        #if os(iOS)
        XCTAssertEqual(PlainpostToastLook.shown("Muted a@b.ch"), "Muted a@\u{200B}b\u{200B}.ch", "an address wraps at its parts")
        XCTAssertEqual(PlainpostToastLook.shown("Moved 12 to Trash."), "Moved 12 to Trash.")
        #else
        XCTAssertEqual(PlainpostToastLook.shown("Muted a@b.ch"), "Muted a@b.ch")
        #endif
    }

    func testEmptyStatesTwoSizesOnOneRecipe() {
        let hero = EmptyStateLook.look(.hero)
        let compact = EmptyStateLook.look(.compact)
        XCTAssertEqual(hero.discSize, 76)
        XCTAssertLessThan(compact.discSize, hero.discSize)
        XCTAssertEqual(hero.titleFont, PlainpostTokens.Typography.sheetTitle)
        XCTAssertEqual(compact.titleFont, PlainpostTokens.Typography.headline)
        XCTAssertEqual(hero.haloOpacity, compact.haloOpacity)
        XCTAssertEqual(hero.discOpacities, compact.discOpacities)
        XCTAssertEqual(hero.messageFont, PlainpostTokens.Typography.callout)
    }

    func testLoadingRowsShareTheAILinesMetrics() {
        let shimmer = LoadingRowLook.look(.shimmer)
        let progress = LoadingRowLook.look(.progress)
        XCTAssertEqual(shimmer.minHeight, PlainpostTokens.Metrics.statusLineMinHeight)
        XCTAssertEqual(AIStatusLine<EmptyView>.minHeight, shimmer.minHeight)
        XCTAssertEqual(shimmer.text, palette.tertiaryText)
        XCTAssertEqual(progress.text, palette.secondaryText)
        XCTAssertEqual(progress.font, PlainpostTokens.Typography.callout)
        XCTAssertEqual(shimmer.spacing, progress.spacing)
    }

    /// The kit renders on this platform, each primitive once.
    @MainActor
    func testKitPrimitivesRender() {
        func render<V: View>(_ view: V) {
            #if os(macOS)
            let size = NSHostingView(rootView: view).fittingSize
            #else
            let size = UIHostingController(rootView: view).sizeThatFits(in: CGSize(width: 1_000, height: 1_000))
            #endif
            XCTAssertGreaterThan(size.width, 0)
        }
        render(Button("Send") {}.buttonStyle(.plainpost(.primary)))
        render(Button {} label: { PlainpostIconGlyph(systemImage: "star") }.buttonStyle(.plainpostIcon(.tile)))
        render(Button {} label: { Image(systemName: "xmark") }.buttonStyle(.plainpostIcon(.glass)))
        render(PlainpostChip(text: "Tag"))
        render(Keycap("↩"))
        render(IconTile(symbol: "bell"))
        render(SectionHeader("Section"))
        render(SheetHeader(title: "Sheet", subtitle: "Detail", close: {}))
        render(Text("Card").plainpostSurface(.card))
        render(StatusMessage(.error, "Couldn't save"))
        render(PlainpostNotice(.warning, title: "Sign in again", message: "Plainpost can't reach this account."))
        render(PlainpostToast("Done", action: PlainpostToastAction("Undo") {}))
        render(EmptyState("Nothing here", systemImage: "tray", message: "Mail shows here.").frame(width: 400, height: 400))
        render(ActionPrompt(systemImage: "calendar", title: "Allow calendar access", actions: [PlainpostPromptAction("Allow", identifier: "a") {}]))
        render(LoadingRow("Setting up…"))
        render(LoadingRow("Thinking…", style: .shimmer, systemImage: "sparkles"))
        render(DesignKitGallery().frame(width: 800, height: 600))
    }
}
