import SwiftUI

// The scales: radius, spacing, type and metrics. One step per concept; a value that differs by
// platform forks here, never at a call site.
extension PlainpostTokens {
    /// Corner radii: tag 4 · control 8 · card 12 · panel 16 · sheet 22, and `Capsule()` for
    /// pills. Nothing else; a shape whose corners follow its own geometry (a circle, an avatar,
    /// a bar as round as it is thick) says so where it's drawn.
    public enum Radius {
        /// A tag, chip, keycap or count: small corners, not a pill button.
        public static let tag: CGFloat = 4
        public static let keycap = tag
        public static let chip = tag
        /// A control: a button, a field, a row's hover or selected fill, an icon button's hover.
        public static let control: CGFloat = 8
        /// A card: a reader message card, a grouped settings card, a palette or popover panel,
        /// a banner.
        public static let card: CGFloat = 12
        /// A large panel: a setup card, a search tips panel, a floating side panel.
        public static let panel: CGFloat = 16
        /// A sheet or a window-sized surface (glass panels, the iPhone's floating cards).
        public static let sheet: CGFloat = 22
    }

    /// Spacing steps for padding and stacks: 2 · 4 · 8 · 12 · 16 · 20 · 24.
    public enum Spacing {
        public static let xxs: CGFloat = 2
        public static let xs: CGFloat = 4
        public static let s: CGFloat = 8
        public static let m: CGFloat = 12
        public static let l: CGFloat = 16
        public static let xl: CGFloat = 20
        public static let xxl: CGFloat = 24
    }

    /// The type roles, largest first. The Mac keeps its tuned point sizes (display 24 › page
    /// title 20 › sheet title 17 › panel title 15 › body 13 › footnote 12 › caption, section
    /// header, tag and keycap 11); the iPhone maps each role to its Dynamic Type text style, so
    /// text follows the reader's size setting. Add a weight at the call site
    /// (`Typography.body.weight(.semibold)`), never a size.
    public enum Typography {
        /// The display level, the largest type in the app: the reader's subject. Wear it on the
        /// one thing a screen is about, so screens don't all top out at the page title.
        public static let readerSubject = role(mac: 24, .semibold, iOS: .title2, .semibold)
        /// The one page-title style: Calendar's month, a Settings page, search and Ask titles,
        /// onboarding's and setup's headings.
        public static let pageTitle = role(mac: 20, .semibold, iOS: .largeTitle, .semibold)
        /// The one sheet or dialog title (Add a Device, Block sender, Get me to zero).
        public static let sheetTitle = role(mac: 17, .semibold, iOS: .title3, .semibold)
        /// A side panel's title (Ask, Contact, the agent chat): a step under the page title, so
        /// the panel never competes with the page beside it.
        public static let panelTitle = role(mac: 15, .semibold, iOS: .headline, .semibold)
        /// A title-bar tab (the list's split tabs, the right panel's Contact and Ask tabs, the
        /// drawer's account switcher): 14 pt, one step over body, so the tabs read as the bar's
        /// titles (r9 panel).
        public static let headerTab = role(mac: headerTabSize, .regular, iOS: .body, .regular)
        static let headerTabSize: CGFloat = 14
        /// An emphasised line in a row or card (a sender, a toast's title, an event title).
        public static let headline = role(mac: 13, .semibold, iOS: .headline, .semibold)
        /// A section header inside a page or list (date groups, Settings groups, drawer and
        /// palette sections): 11 pt semibold in the secondary colour, a quiet divider rather
        /// than a heading.
        public static let sectionHeader = role(mac: 11, .semibold, iOS: .footnote, .semibold)
        /// The text of a row, a field or a card: recipients, subject, list rows.
        public static let body = role(mac: 13, .regular, iOS: .body, .regular)
        /// A secondary line beside body text: compose's labels and meta line ("to Maria…"),
        /// a row's detail.
        public static let callout = role(mac: 13, .regular, iOS: .subheadline, .regular)
        /// Small supporting text: a date, a chip, a hint under a field.
        public static let footnote = role(mac: 12, .regular, iOS: .footnote, .regular)
        /// The smallest reading text: counts, captions, the hint strip.
        public static let caption = role(mac: 11, .regular, iOS: .caption, .regular)
        /// A quiet tag's label (category, label).
        public static let tag = role(mac: 11, .medium, iOS: .caption2, .medium)
        /// A keycap's glyph.
        public static let keycap = role(mac: 11, .medium, iOS: .caption2, .medium)
        /// A count badge's digits (the rail's unread count).
        public static let badge = role(mac: 9, .semibold, iOS: .caption2, .semibold)
        /// A calendar column's day number ("6"): bigger than the body so the week reads by day.
        public static let calendarDayNumber = Font.system(size: 18, weight: .semibold)
        /// A calendar column's weekday ("Fri") above or beside its number: wear it with
        /// `.secondary`.
        public static let calendarWeekday = Font.system(size: 11, weight: .medium)
        /// The calendar's now time and its off-screen now chip.
        public static let calendarNow = role(mac: 10, .semibold, iOS: .caption2, .semibold)
        /// The Mac reader's message body, plain text and HTML alike: 15 pt at a 1.5 line height
        /// (Superhuman's 15/22), two steps over the 13 pt list so the open message leads.
        static let readerBodySize: CGFloat = 15
        static let readerBodyLineHeight: CGFloat = 1.5
        public static let readerBody = role(mac: readerBodySize, .regular, iOS: .body, .regular)
        /// The extra leading SwiftUI adds under each plain-text line for that line height:
        /// the system font's own line is about 1.2 em.
        static let readerBodyLineSpacing: CGFloat = readerBodySize * (readerBodyLineHeight - 1.2)
        /// The Mac compose body and its placeholder: 14 pt, a step over the 13 pt fields and
        /// labels, so what is written reads as the page's content (r7 panel).
        static let composeBodySize: CGFloat = 14

        /// An SF Symbol or a mark drawn at a size of its own (`Metrics.Glyph`, or a size that
        /// follows its container: a circle's diameter, an avatar's size). Not for text.
        /// A fixed point size that never follows Dynamic Type: a printed page is the same on
        /// both apps.
        public static func printed(
            _ size: CGFloat, weight: Font.Weight = .regular, design: Font.Design = .default
        ) -> Font {
            Font.system(size: size, weight: weight, design: design)
        }

        public static func glyph(
            _ size: CGFloat, weight: Font.Weight = .regular, design: Font.Design = .default
        ) -> Font {
            Font.system(size: size, weight: weight, design: design)
        }

        private static func role(
            mac size: CGFloat, _ macWeight: Font.Weight, iOS style: Font.TextStyle, _ iOSWeight: Font.Weight
        ) -> Font {
#if os(macOS)
            Font.system(size: size, weight: macWeight)
#else
            iOSWeight == .regular ? Font.system(style) : Font.system(style).weight(iOSWeight)
#endif
        }
    }

    public enum Metrics {
        /// The smallest a tap or click target may be: 28 pt on the Mac, 44 pt on the iPhone.
        public static let hitTarget: CGFloat = {
#if os(macOS)
            28
#else
            44
#endif
        }()
        /// An icon button's face (`PlainpostIconGlyph`, the reader's per-message controls).
        static let iconButton: CGFloat = 28
        static let iconGlyph: CGFloat = 14
        /// A header's round glass button (the agent chat's close and new-chat).
        static let headerButton: CGFloat = {
#if os(macOS)
            32
#else
            44
#endif
        }()
        /// A header's top padding above its buttons (the agent chat).
        static let headerTopPadding: CGFloat = {
#if os(macOS)
            10
#else
            14
#endif
        }()
        /// An AI status line's height (Summarising…, Drafting…): tight, yet a tap still lands.
        static let statusLineMinHeight: CGFloat = {
#if os(macOS)
            22
#else
            32
#endif
        }()
        /// A suggestion chip's height and side padding (the auto-draft card's chips).
        static let chipHeight: CGFloat = {
#if os(macOS)
            26
#else
            34
#endif
        }()
        static let chipHorizontalPadding: CGFloat = {
#if os(macOS)
            10
#else
            12
#endif
        }()
        /// A floating card over the mail (the auto-draft card): a card on the Mac, a sheet-round
        /// card on the iPhone, where it floats over the conversation as a sheet would.
        static let floatingCardRadius: CGFloat = {
#if os(macOS)
            Radius.card
#else
            Radius.sheet
#endif
        }()
        static let floatingCardSpacing: CGFloat = {
#if os(macOS)
            Spacing.m
#else
            10
#endif
        }()
        /// The page margin compose's text lines up on: 16 pt on the Mac, 20 on the iPhone.
        static let pageMargin: CGFloat = {
#if os(macOS)
            Spacing.l
#else
            Spacing.xl
#endif
        }()
        /// Compose's header form label column: just wide enough for "From", so To, Cc, Bcc and
        /// From read as short prefixes with their values straight after; Subject has no label
        /// (its placeholder names it) and starts on the body's edge.
        static let composeFormLabelWidth: CGFloat = {
#if os(macOS)
            34
#else
            44
#endif
        }()
        /// A compose form row: 24 pt of content and 6 pt above and below, 36 pt from hairline
        /// to hairline.
        static let composeFormRowContentHeight: CGFloat = 24
        static let composeFormRowVerticalPadding: CGFloat = 6
        /// The From row's account avatar.
        static let composeFromAvatarSize: CGFloat = 18
        /// The compose window's body measure: the text wraps at ~640 pt however wide the window.
        static let composeWindowBodyMaxWidth: CGFloat = 640

        /// SF Symbol sizes, for `Typography.glyph(_:)`: a symbol beside text takes the text's
        /// font instead.
        public enum Glyph {
            /// A disclosure chevron or a badge's glyph.
            public static let xxs: CGFloat = 9
            /// A small inline glyph (a row's status mark, a field's clear button).
            public static let xs: CGFloat = 11
            /// A row's or a menu's glyph.
            public static let s: CGFloat = 13
            /// A toolbar or a palette row's glyph.
            public static let m: CGFloat = 15
            /// A header control's or a bottom bar's glyph.
            public static let l: CGFloat = 17
            /// A large control's glyph (the iPhone tab bar, a tile).
            public static let xl: CGFloat = 20
            /// An icon tile's glyph (a setup provider, a settings hero).
            public static let xxl: CGFloat = 24
            /// An empty state's or a permission screen's glyph.
            public static let hero: CGFloat = 34
            /// A full-screen illustration's glyph (onboarding, a finished state).
            public static let display: CGFloat = 44
        }
    }
}
