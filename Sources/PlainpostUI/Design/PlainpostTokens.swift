import SwiftUI
#if os(macOS)
import AppKit
#else
import UIKit
#endif

/// The one design-token namespace for both apps: colours (`Palette`, `Elevation`), radii,
/// spacing, type and metrics (`PlainpostTokens+Scale.swift`). A value that differs by platform
/// forks inside its token (`#if os`), never at a call site.
public enum PlainpostTokens {
    public enum Palette {
        // Made once: views read these on every redraw.
        /// The "post" blue from the app icon: the app's one accent. Selection, the primary
        /// button, links and an icon whose state is on wear it; nothing else in the chrome is
        /// coloured. The Mac app tints every window with it, so controls don't take the
        /// system accent.
        public static let accent = dynamic(light: 0x0A5BC4, dark: 0x5AA2F5)
        /// A filled control that carries white text (Send, Turn On AI, today's date, a toggle's
        /// on state): the full, saturated post blue. In dark it is the bright system-blue
        /// brightness (#1E7FF0, white on it ≈4:1 at semibold), not the #2F6FE0 that read as navy
        /// beside the dark canvas (r6 panel). Text and glyphs on the canvas keep `accent`.
        public static let accentFill = dynamic(light: 0x0A5BC4, dark: 0x1E7FF0)
        /// Text and glyphs on `accentFill`.
        public static let onAccent = Color.white
        /// A destructive filled button (`PlainpostButtonRole.destructive`) under its white label:
        /// the error red, a step deeper in the dark than `statusError` so white text keeps ≈4.5:1.
        public static let destructiveFill = dynamic(light: 0xC6281C, dark: 0xD93A2F)
        /// Laid over a filled button under the pointer (white 10%) and while pressed (black 12%).
        public static let filledHoverOverlay = Color.white.opacity(0.10)
        public static let filledPressedOverlay = Color.black.opacity(0.12)
        /// A filled primary that can't act yet (`PrimaryActionLook.disabled`): neutral grey,
        /// black 6% in light, white 10% in dark, never a faded accent.
        public static let disabledFill = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.06, darkAlpha: 0.10)
        /// The label on `disabledFill`: tertiary.
        public static let disabledLabel = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.30, darkAlpha: 0.32)
        /// A quiet secondary action beside a primary (Send later, Remind me): clearly enabled
        /// secondary text, #6E6E73 in light, white 60% in dark.
        public static let secondaryAction = dynamic(light: 0x6E6E73, dark: 0xFFFFFF, lightAlpha: 1, darkAlpha: 0.60)
        /// The shared side-layer surface (drawer, right panel, Settings sidebar): the raised
        /// level (`raisedSurface`), one neutral step off the canvas, never warm.
        static let sideSurface = raisedSurface
        /// An icon at rest (toolbar actions, per-message controls): grey, primary on hover.
        static let secondaryIcon = dynamic(light: 0x6E6E73, dark: 0x9A9A9A)
        /// The fill behind a hovered icon button.
        static let iconHoverFill = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.06, darkAlpha: 0.08)
        // MARK: Surfaces
        //
        // Four tonal levels across the window, darkest to lightest in the dark appearance, each
        // a visible step (≈4–8% apart, not the 2–3% that read as one flat grey), and a
        // `hairline` (white 8% dark, black 8% light) wherever two panes meet: the rail's
        // edge, the hint strip's top, the right panel's and the Settings sidebar's edges.
        // - Chrome (`chromeSurface`, #131315 dark, #EFEFF1 light): the frame around the work, the
        //   rail and the hint strip under it.
        // - Base (`canvas`, #1C1C1E dark, white light): the work itself, the list, the reader's
        //   canvas and the calendar grid. Cards (`cardSurface`) sit on it.
        // - Raised (`raisedSurface`, #242427 dark, #F5F5F7 light): side panels beside the base,
        //   the Ask / Contact right panel, the pinned drawer and the Settings sidebar.
        // - Overlay (`overlaySurface`, #2E2E31 dark, white light, with a stroke, a shadow and a
        //   scrim): anything floating over the window, the palettes, the floating drawer,
        //   popovers and toasts.
        //
        // Elevation over the base (`Elevation` holds the shadows):
        // 1. Card: content on the canvas (a reader message card, the composer): `cardSurface`,
        //    a 1 pt `cardStroke` and, in light, a soft `cardShadow`.
        // 2. Overlay: anything floating over the window (⌘K and the other palettes, Remind Me,
        //    the floating drawer): `overlaySurface`, a 0.5 pt `overlayStroke`, a large `overlayShadow`
        //    and a scrim under it. `.overlayElevation()` applies all three.

        /// Chrome, the darkest level: the rail and the hint strip, the frame around the work.
        static let chromeSurface = dynamic(light: 0xEFEFF1, dark: 0x131315)
        /// Raised, a step above the canvas: the side panels (right panel, pinned drawer,
        /// Settings sidebar). `sideSurface` is this.
        static let raisedSurface = dynamic(light: 0xF5F5F7, dark: 0x242427)
        /// The one hairline: between two panes (list | reader | right panel, the rail's edge, the
        /// hint strip's top, a sidebar's edge), under a row, round a field or a quiet card. White
        /// 8% in the dark, black 8% in the light on the Mac; the system separator at 72% on the
        /// iPhone, where 8% vanished on its brighter screens.
        public static let hairline: Color = {
#if os(macOS)
            dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.08, darkAlpha: 0.08)
#else
            Color(uiColor: .separator).opacity(0.72)
#endif
        }()
        /// A firmer hairline (a field's outline, a hovered card's edge): the full separator.
        public static let strongHairline: Color = {
#if os(macOS)
            Color(nsColor: .separatorColor)
#else
            Color(uiColor: .separator)
#endif
        }()
        /// A keycap on the chrome (the hint strip, the selection bar): neutral, a step up from
        /// the strip, white with a hairline in the light.
        static let chromeKeycapFill = dynamic(light: 0xFFFFFF, dark: 0xFFFFFF, lightAlpha: 1, darkAlpha: 0.08)
        static let chromeKeycapStroke = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.10, darkAlpha: 0.06)

        /// Level 0, the canvas: the work area (list, reader, calendar grid) and the compose
        /// page: #1C1C1E dark, white light on the Mac; the system background on the iPhone.
        public static let canvas: Color = {
#if os(macOS)
            dynamic(light: 0xFFFFFF, dark: 0x1C1C1E)
#else
            Color(uiColor: .systemBackground)
#endif
        }()
        /// Level 1, a card: #29292B on the dark canvas with a white 10% hairline, so its edge
        /// reads (7% read as no edge, r8 panel); white on the light one, where its #E6E6E6 stroke
        /// and soft shadow lift it.
        static let cardSurface = dynamic(light: 0xFFFFFF, dark: 0x29292B)
        /// The Mac settings page under its white cards: #F5F5F7 light, as System Settings, so a
        /// group reads as a card (r10); the canvas's #1C1C1E dark.
        static let settingsCanvas = dynamic(light: 0xF5F5F7, dark: 0x1C1C1E)
        static let cardStroke = dynamic(light: 0xE6E6E6, dark: 0xFFFFFF, darkAlpha: 0.10)
        static let cardShadow = dynamic(light: 0x000000, dark: 0x000000, lightAlpha: 0.07, darkAlpha: 0.25)
        /// The hairline between the sections of the reader's one card stack (the messages, the
        /// reply): white 6% dark, black 8% light.
        static let stackDivider = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.08, darkAlpha: 0.06)
        /// The inline reply's section of the reader's card: the card tinted ~4% toward the post
        /// blue, so the draft reads as the user's own, unsent text (r11: on the card's own
        /// surface it read as part of the message). A tint, not an edge rule: a rule on the
        /// card's border read as clipped by its corner (r6).
        static let draftWell = dynamic(light: 0xF5F8FD, dark: 0x2B2F35)
        /// The message N and P focus in the reader's card stack: a very quiet fill, so the list's
        /// accent bar keeps meaning "selected row".
        static let stackFocusFill = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.03, darkAlpha: 0.03)
        /// Level 2, an overlay: #2E2E31 dark with a white 8% hairline; white with a black 10% one
        /// in light. Its shadow (`overlayShadow`) is what lifts it in light.
        static let overlaySurface = dynamic(light: Elevation.overlaySurfaceLight, dark: Elevation.overlaySurfaceDark)
        static let overlayStroke = dynamic(
            light: 0x000000, dark: 0xFFFFFF,
            lightAlpha: Elevation.overlayStrokeLightAlpha, darkAlpha: Elevation.overlayStrokeDarkAlpha
        )
        static let overlayShadow = dynamic(
            light: 0x000000, dark: 0x000000,
            lightAlpha: Elevation.overlayShadowLightAlpha, darkAlpha: Elevation.overlayShadowDarkAlpha
        )
        /// The right panel's column (Contact, Ask) beside the list or the reader: a faint side
        /// surface in the light, #F7F7F8 with its hairline (r10: flat white everywhere let the
        /// column blend into the list; r6's #F5F5F7-and-shadow slab read as an iOS sheet, this is
        /// flatter), a step up in the dark, #222224, between the canvas and the raised level, so
        /// the dark window's columns read as distinct tones rather than one grey (r8 panel).
        static let panelSurface = dynamic(light: 0xF7F7F8, dark: 0x222224)
        /// The hint strip's band (and the selection bar that takes its place): the canvas in the
        /// light, a transparent-looking band under the work with only its top hairline (r10: the
        /// solid #EFEFF1 bar competed with the list); the chrome level in the dark, as the rail.
        static let hintStripSurface = dynamic(light: 0xFFFFFF, dark: 0x131315)
        /// The floating drawer's keyboard cursor (↑↓ before ↩): the hover's quiet grey, a step
        /// under the selection.
        static let keyCursorFill = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.05, darkAlpha: 0.07)
        /// A switch's off track edge (white 14% dark, black 10% light), where the system's off
        /// track otherwise sinks into the canvas (r10: nearly invisible on white in the light).
        static let switchOffStroke = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.10, darkAlpha: 0.14)
        /// Laid over a switch's off track in the light to darken it a step (#E9E9E9 to about
        /// #DDDDDF, the system's own off grey read as no track on white, r10); none in the dark.
        static let switchOffTrackShade = dynamic(light: 0x1C1C2E, dark: 0x000000, lightAlpha: 0.06, darkAlpha: 0)
        /// A quiet tag with no tint of its own: a grey fill, no border.
        static let quietTagFill = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.06, darkAlpha: 0.09)
        /// A segmented control's track (`PlainpostSegmentedControl`): a quiet grey field.
        static let segmentTrack = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.06, darkAlpha: 0.08)
        /// The chosen segment, raised on the track: white in light, #3A3A3D in dark, with
        /// primary text, never an accent fill.
        static let segmentSelected = dynamic(light: 0xFFFFFF, dark: 0x3A3A3D)
        static let segmentSelectedShadow = dynamic(light: 0x000000, dark: 0x000000, lightAlpha: 0.16, darkAlpha: 0.35)
        /// A tinted tag's fill: the tint at this opacity, its text in the tint.
        static let quietTagTintOpacity: Double = 0.16
        /// The selected row's fill: the accent, see-through (16% in the dark, where 22% read as
        /// an opaque slate band), under the 3 pt bar.
        static let selectionFill = dynamic(light: 0x0A5BC4, dark: 0x5AA2F5, lightAlpha: 0.10, darkAlpha: 0.16)
        /// A starred message's star: a clean warm yellow near the system's, so it reads as a
        /// star (r8's muted olive #A8893A read as a stain). A shade deeper in the light so the
        /// glyph keeps its edge on white.
        static let star = dynamic(light: 0xEBA80F, dark: 0xFFC53D)
        static let selectionBar = accent
        /// "Now" in the calendar: the system red, for the in-range now line and its dot and the
        /// off-screen now chip alike, so now has one colour.
        static let now = dynamic(light: 0xFF3B30, dark: 0xFF453A)
        /// The rail's column: the chrome level, darker than the list, so the list is the page.
        static let railBackground = chromeSurface
        static let railStroke = dynamic(light: 0xE3E3E6, dark: 0x2E2E31)
        /// The rail's selected item: a quiet grey tile, not an accent pill.
        static let railSelection = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.07, darkAlpha: 0.10)
        static let warmPanel = dynamic(light: 0xF7F5F2, dark: 0x262422)
        static let warmPanelStroke = dynamic(light: 0xE6E2DC, dark: 0x3A3734)
        static let keycapFill = dynamic(light: 0xFFFFFF, dark: 0x34312E)

        // MARK: Text

        public static let primaryText = Color.primary
        public static let secondaryText = Color.secondary
        /// Quieter than secondary (timestamps, hints, counts): secondary at 74%, so it keeps
        /// ≥3:1 where the system's tertiary label fell to ~2.6:1 (r7 panel).
        public static let tertiaryText = Color.secondary.opacity(0.74)
        /// An empty field's placeholder: 40% primary, quieter than any text.
        public static let placeholderText = Color.primary.opacity(0.4)

        // MARK: Status
        //
        // The one colour per status, for a message's text and glyph and a notice's tint. Deep
        // enough on white to read as text (≥4.5:1), the bright system hue in the dark.

        /// Something failed or can't be used (an invalid address, a failed save).
        public static let statusError = dynamic(light: 0xC6281C, dark: 0xFF6961)
        /// Needs attention but nothing is lost (a check to review, a retry later).
        public static let statusWarning = dynamic(light: 0xA65300, dark: 0xFFB340)
        /// Done (saved, connected, verified).
        public static let statusSuccess = dynamic(light: 0x1E7F34, dark: 0x30D158)
        /// Neutral information: the accent.
        public static let statusInfo = accent

        // MARK: Fills

        /// The window's own background behind panes and sheets (Mac window colour, iPhone
        /// system background).
        public static let windowBackground: Color = {
#if os(macOS)
            Color(nsColor: .windowBackgroundColor)
#else
            Color(uiColor: .systemBackground)
#endif
        }()
        /// An opaque card on the window (a panel, a setup card, an Ask block).
        public static let cardFill: Color = {
#if os(macOS)
            Color(nsColor: .controlBackgroundColor)
#else
            Color(uiColor: .secondarySystemBackground)
#endif
        }()
        /// A card a step above `cardFill` (the settings hero tile, a raised preview).
        public static let elevatedFill: Color = {
#if os(macOS)
            Color(nsColor: .windowBackgroundColor)
#else
            Color(uiColor: .tertiarySystemBackground)
#endif
        }()
        /// The one soft fill: a selected recipient, an active tool, a question bubble, a quiet
        /// control's or banner's ground. 7% primary on the Mac (its system control colour is white
        /// and vanished on white panes); the system's tertiary fill on the iPhone.
        public static let softFill: Color = {
#if os(macOS)
            Color.primary.opacity(0.07)
#else
            Color(uiColor: .tertiarySystemFill)
#endif
        }()
        /// A grouped sheet's background (Send options, Unsubscribe): clear in a Mac sheet, the
        /// system grouped background on the iPhone.
        public static let groupedBackground: Color = {
#if os(macOS)
            Color.clear
#else
            Color(uiColor: .systemGroupedBackground)
#endif
        }()
        /// A card on `groupedBackground`.
        public static let groupedCardFill: Color = {
#if os(macOS)
            Color.primary.opacity(0.07)
#else
            Color(uiColor: .secondarySystemGroupedBackground)
#endif
        }()
        /// An accent-tinted control under the pointer (a selected tile hovered).
        static let accentHoverFill = dynamic(light: 0x0A5BC4, dark: 0x5AA2F5, lightAlpha: 0.16, darkAlpha: 0.22)
        /// A glass icon button's raised face (`PlainpostIconBackground.glass`): white in light,
        /// a raised grey in dark.
        static let glassFaceLight = Color.white
        static let glassFaceDark = Color(white: 0.19)
        /// Compose's + circle: near-black in light and dark alike, as Superhuman's is.
        static let inkFill = dynamic(light: 0x161618, dark: 0x0B0B0C)

        // MARK: Calendar grid

        /// Hour lines and day rules: about 6% of the text colour, quieter than any event or now.
        static let calendarHourLine = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.07, darkAlpha: 0.06)
        /// The hairline under the all-day lane: a step above the hour lines, as it closes the header.
        static let calendarLaneLine = dynamic(light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.11, darkAlpha: 0.11)
        /// Today's column: the accent at 3% on white (6% in the dark), the only tinted column
        /// (weekends look like weekdays); well under any event's fill, so a block stands out in it.
        static let calendarToday = dynamic(light: 0x0A5BC4, dark: 0x5AA2F5, lightAlpha: 0.03, darkAlpha: 0.06)

        /// A day's name over its column: the accent for today, else secondary, weekend or not.
        static func calendarDayName(isToday: Bool, isWeekend: Bool) -> Color {
            isToday ? accent : secondaryText
        }

        /// Only today's column is tinted: a weekend shade competed with it.
        static func calendarColumnFill(isToday: Bool, isWeekend: Bool) -> Color {
            isToday ? calendarToday : .clear
        }

        /// A colour with one sRGB value per appearance.
        static func dynamic(
            light: UInt32, dark: UInt32, lightAlpha: Double = 1, darkAlpha: Double = 1
        ) -> Color {
            func components(_ hex: UInt32) -> (Double, Double, Double) {
                (
                    Double((hex >> 16) & 0xFF) / 255,
                    Double((hex >> 8) & 0xFF) / 255,
                    Double(hex & 0xFF) / 255
                )
            }
            let l = components(light)
            let d = components(dark)
#if os(macOS)
            return Color(nsColor: NSColor(name: nil) { appearance in
                let isDark = appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua
                let c = isDark ? d : l
                return NSColor(srgbRed: c.0, green: c.1, blue: c.2, alpha: isDark ? darkAlpha : lightAlpha)
            })
#else
            return Color(uiColor: UIColor { traits in
                let isDark = traits.userInterfaceStyle == .dark
                let c = isDark ? d : l
                return UIColor(red: c.0, green: c.1, blue: c.2, alpha: isDark ? darkAlpha : lightAlpha)
            })
#endif
        }
    }

    /// The overlay level's values, by appearance. Views that force an appearance (Remind Me is
    /// dark in both) resolve them for their own scheme rather than the window's.
    public enum Elevation {
        static let overlaySurfaceDark: UInt32 = 0x2E2E31
        static let overlaySurfaceLight: UInt32 = 0xFFFFFF
        static let overlayStrokeDarkAlpha = 0.12
        static let overlayStrokeLightAlpha = 0.10
        /// The overlay's border: a 0.5 pt hairline, black 10% light / white 10% dark (r7 panel).
        static let overlayStrokeWidth: CGFloat = 0.5
        static let overlayShadowDarkAlpha = 0.50
        static let overlayShadowLightAlpha = 0.18
        /// The overlay shadow: 0 20 50 in CSS terms. SwiftUI's radius is about half a CSS blur.
        static let overlayShadowRadius: CGFloat = 25
        static let overlayShadowY: CGFloat = 20
        /// A tight contact shadow under the large one, 0 2 8 in CSS terms, so the overlay's
        /// outline reads crisply on a white window with almost no scrim behind it.
        static let overlayContactShadowLightAlpha = 0.10
        static let overlayContactShadowDarkAlpha = 0.35
        static let overlayContactShadowRadius: CGFloat = 4
        static let overlayContactShadowY: CGFloat = 2
        /// The one scrim under every overlay (the palettes and the floating drawer), over the
        /// whole window (rail, list, right panel, hint strip): 45% black over the dark window
        /// (30% left the list barely dimmed, r8 panel; at 38% the r10 panel still read the right
        /// panel as undimmed) and 12% over the light one (8% was too faint to read as a scrim at
        /// all, r10), and no blur, so the window
        /// still reads as the app behind it. The overlay's own edge (its hairline and shadows)
        /// sets it apart, not a fog over the window (r6: a 25% light scrim read as a muddy
        /// #C4C4C4 slab; r7: 15% still greyed the window to #DCDCDC, as if disabled).
        static func scrimOpacity(_ scheme: ColorScheme) -> Double { scheme == .dark ? 0.45 : 0.12 }

        static func overlaySurface(_ scheme: ColorScheme) -> Color {
            let hex = scheme == .dark ? overlaySurfaceDark : overlaySurfaceLight
            return Color(.sRGB, red: Double((hex >> 16) & 0xFF) / 255, green: Double((hex >> 8) & 0xFF) / 255,
                         blue: Double(hex & 0xFF) / 255)
        }

        static func overlayStroke(_ scheme: ColorScheme) -> Color {
            scheme == .dark ? Color.white.opacity(overlayStrokeDarkAlpha) : Color.black.opacity(overlayStrokeLightAlpha)
        }

        static func overlayShadow(_ scheme: ColorScheme) -> Color {
            Color.black.opacity(scheme == .dark ? overlayShadowDarkAlpha : overlayShadowLightAlpha)
        }

        static func overlayContactShadow(_ scheme: ColorScheme) -> Color {
            Color.black.opacity(scheme == .dark ? overlayContactShadowDarkAlpha : overlayContactShadowLightAlpha)
        }

        // The keyboard palettes' parts on the overlay (⌘K, Move, Labels, Remind Me), resolved for
        // the palette's own scheme (Remind Me is dark in both).

        /// A palette's hairline between its field and its list: 8% white dark, 8% black light.
        static func overlayDivider(_ scheme: ColorScheme) -> Color {
            scheme == .dark ? Color.white.opacity(0.08) : Color.black.opacity(0.08)
        }

        /// A palette's selected row: a neutral fill (white 12% dark, black 9% light, about
        /// #E8E8ED on white). Not the accent, so it can't be taken for the list's selected row
        /// behind the scrim; strong enough to find at a glance (r6: 6% barely showed).
        static func overlaySelection(_ scheme: ColorScheme) -> Color {
            scheme == .dark ? Color.white.opacity(0.12) : Color.black.opacity(0.09)
        }

        static func overlayKeycapFill(_ scheme: ColorScheme) -> Color {
            scheme == .dark ? Color.white.opacity(0.06) : Color.black.opacity(0.03)
        }

        /// A keycap's 1 pt outline, so it keeps its shape on the selected row's fill too.
        static func overlayKeycapStroke(_ scheme: ColorScheme) -> Color {
            scheme == .dark ? Color.white.opacity(0.16) : Color.black.opacity(0.14)
        }
    }

    /// The dark command popover: the same in both appearances (spec §4.2).
    public enum CommandPopover {
        /// The overlay level's dark surface.
        static let surface = Elevation.overlaySurface(.dark)
        static let stroke = Color.white.opacity(0.10)
        static let divider = Color.white.opacity(0.08)
        static let highlight = Color.white.opacity(0.10)
        static let primaryText = Color.white.opacity(0.94)
        static let secondaryText = Color.white.opacity(0.56)
        static let keycapFill = Color.white.opacity(0.10)
        static let destructiveText = Color(.sRGB, red: 1, green: 0.48, blue: 0.44)
    }

    public enum Shell {
        static let railWidth: CGFloat = 52
        static let drawerWidth: CGFloat = 220
        static let hintStripHeight: CGFloat = 28
        static let minimumListWidth: CGFloat = 360
        static let selectionBarWidth: CGFloat = 3
        /// The reader's measure: 680 pt of text, so the thread's card is 720 pt wide (r5 panel:
        /// a ≈720 pt column, centred in the space between the rail and the context column).
        static let readerTextWidth: CGFloat = 680
        /// A message card's inner padding.
        static let readerCardPadding: CGFloat = 20
        /// The reading column's side padding, outside the cards.
        static let readerColumnPadding: CGFloat = 28
        /// The one sender avatar in the reader: every message's, so the names start on one x.
        static let readerAvatarSize: CGFloat = 24
        /// Between the reader's avatar and the sender's name.
        static let readerAvatarSpacing: CGFloat = 10
        /// The conversation's reading column, padding included, centred in the work area:
        /// cards whose text runs `readerTextWidth`, with the header aligned to that text.
        static let readerColumnWidth: CGFloat = readerTextWidth + 2 * (readerCardPadding + readerColumnPadding)
        /// The reader's message text column, from the card's leading edge: the card's padding,
        /// the sender avatar and the gap after it, where the sender's name and the body start.
        /// The inline reply in the card stack lines its text up on it.
        static var readerTextLeading: CGFloat {
            readerCardPadding + readerAvatarSize + readerAvatarSpacing
        }
    }
}

/// Level 2 of the elevation system on a rounded panel: the overlay surface, its 0.5 pt hairline
/// and a contact shadow under the large soft one, resolved for the view's own appearance (a palette may force dark).
private struct OverlayElevation: ViewModifier {
    let cornerRadius: CGFloat
    @Environment(\.colorScheme) private var colorScheme

    func body(content: Content) -> some View {
        let shape = RoundedRectangle(cornerRadius: cornerRadius, style: .continuous)
        let elevation = PlainpostTokens.Elevation.self
        content
            .clipShape(shape)
            .overlay(shape.strokeBorder(elevation.overlayStroke(colorScheme), lineWidth: elevation.overlayStrokeWidth))
            // The surface and its shadow behind the content: only the panel's outline casts it.
            .background {
                shape
                    .fill(elevation.overlaySurface(colorScheme))
                    .shadow(color: elevation.overlayContactShadow(colorScheme),
                            radius: elevation.overlayContactShadowRadius, x: 0, y: elevation.overlayContactShadowY)
                    .shadow(color: elevation.overlayShadow(colorScheme),
                            radius: elevation.overlayShadowRadius, x: 0, y: elevation.overlayShadowY)
            }
    }
}

extension View {
    /// Floats this panel over the window at the overlay level (see `PlainpostTokens.Palette`).
    func overlayElevation(cornerRadius: CGFloat = PlainpostTokens.Radius.card) -> some View {
        modifier(OverlayElevation(cornerRadius: cornerRadius))
    }
}
