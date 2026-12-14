import SwiftUI

enum MailboxListWidthClass: Equatable, Sendable {
    case wide
    case narrow

    static let boundary: CGFloat = 900

    static func resolve(availableWidth: CGFloat) -> Self {
        availableWidth >= boundary ? .wide : .narrow
    }
}

struct MailboxListMetrics: Equatable, Sendable {
    let rowMinimumHeight: CGFloat
    let senderColumnWidth: CGFloat?
    let senderMinimumWidth: CGFloat?

    static let horizontalPadding: CGFloat = 12
    static let unreadDotWidth: CGFloat = 7
    /// Whether a row leads with the read dot. On the Mac it is a plain 6 pt accent dot in a
    /// fixed gutter before the sender (unread rows are also primary and semibold, read rows
    /// dimmer and regular: two signals, not weight alone); U and the row's menu mark read or unread.
    static let showsReadDot = true
    #if os(macOS)
    /// The Mac row's leading padding, before the read dot's gutter: just clear of the selected
    /// row's 3 pt bar. (r11's 34 pt Superhuman gutter read as dead space on the left; the
    /// date headers, search and the list header's tabs follow this through `listTextInset`.)
    static let leadingPadding: CGFloat = 10
    #else
    static let leadingPadding: CGFloat = horizontalPadding
    #endif
    /// The Mac row's read-dot gutter, its dot, and the space between the gutter and the sender.
    static let unreadGutterWidth: CGFloat = 12
    static let unreadDotDiameter: CGFloat = 6
    static let unreadGutterSpacing: CGFloat = 4
    static let contentSpacing: CGFloat = 10
    #if os(macOS)
    /// Between the Mac row's fixed sender column and its subject: every subject starts on one x.
    static let senderSubjectGap: CGFloat = 16
    #else
    static let senderSubjectGap: CGFloat = contentSpacing
    #endif
    static let narrowLineSpacing: CGFloat = 4
    /// Between the subject and its preview: enough air that they read as two things.
    static let subjectPreviewSpacing: CGFloat = 11
    /// Between the row's text and its trailing cluster (or the actions before it): the preview
    /// runs on to here.
    static let trailingTextGap: CGFloat = 16
    /// The cap on the Mac wide row's chip lane (`MailRowChipSlot`), which is only as wide as
    /// the row's chips (none on a chip-less row). Two short chips and "+N" ("Clients
    /// Receipts +1"), or one chip and "+N" beside a reminder, fit in it.
    static let chipSlotWidth: CGFloat = 168
    /// Between the chip slot and the star's lane, and between the row's text and the chip slot.
    static let chipSlotGap: CGFloat = 8
    static let quickActionSpacing: CGFloat = 4
    static let quickActionButtonSize: CGFloat = 28
    /// A Mac row action's width: three 13 pt glyphs on a 24 pt pitch (about 10 pt of air
    /// between them), tiled with no gaps so the bar is exactly the state slot it replaces.
    static let quickActionButtonWidth: CGFloat = 24
    static let quickActionCount = 3
    static let quickActionSeparatorWidth: CGFloat = 1
    static let quickActionCapsuleInset: CGFloat = 2
    /// The Mac row's state slot: the hover bar's three buttons, which take the place of the
    /// resting star and time (`MailboxRowStyle.stateLanesWidth` is the same 72 pt).
    static let trailingActionSlotWidth: CGFloat = CGFloat(quickActionCount) * quickActionButtonWidth

    #if os(macOS)
    /// The Mac's wide row: the read dot's gutter, no avatar (as Superhuman's list: the
    /// monograms were noise, not identity), a fixed 128 pt sender column that truncates (about
    /// "Jordan Lee (Acme)" and a count; 150 left a ragged gap after short names, r9 panel), 16 pt
    /// to the subject, 38 pt of height (between Superhuman's 33 and Spark's 44).
    static let wide = Self(
        rowMinimumHeight: 38,
        senderColumnWidth: 128,
        senderMinimumWidth: 128
    )
    #else
    static let wide = Self(
        rowMinimumHeight: 36,
        senderColumnWidth: 220,
        senderMinimumWidth: 140
    )
    #endif
    /// The narrow row: two lines (on the phone and iPad, three), no avatar either.
    static let narrow = Self(
        rowMinimumHeight: 54,
        senderColumnWidth: nil,
        senderMinimumWidth: nil
    )

    static func resolve(_ widthClass: MailboxListWidthClass) -> Self {
        widthClass == .wide ? .wide : .narrow
    }

    /// The widest a Mac list row gets (its fill, inside the table's margins): about Superhuman's
    /// 1025 pt list. Past it the row stops and the canvas carries on, so the time and chips sit
    /// near the text (about 790 pt of subject and preview) instead of 1400 pt from the sender
    /// at 1440 pt. Narrower windows use their full width.
    static let maxRowWidth: CGFloat = 1080

    /// What a row leaves empty at its trailing side to stay within `maxRowWidth`, in whole
    /// points: `rowsWidth` is the width the rows' fills could take (the list's, less its
    /// margins and any panel over it).
    /// With the drawer open beside the list (`uncapped`), the rows run on to 16 pt from the
    /// window's edge instead: the cap there left a ~130 pt empty strip under the toolbar's
    /// trailing icons (r11 panel).
    static func rowWidthCapInset(rowsWidth: CGFloat, uncapped: Bool = false) -> CGFloat {
        guard rowsWidth.isFinite, rowsWidth < 100_000 else { return 0 }
        if uncapped { return uncappedTrailingInset }
        return max(0, (rowsWidth - maxRowWidth).rounded(.down))
    }

    /// An uncapped row's trailing inset past the table's own 9 pt margin
    /// (`MacMailRowNativePainter.rowInset`), so its fill ends 16 pt from the window's edge.
    static let uncappedTrailingInset: CGFloat = 7

    /// Native `List` rows use a fixed height so AppKit does not need to
    /// repeatedly ask every recycled row for its intrinsic size while scrolling.
    var fixedRowHeight: CGFloat {
        rowMinimumHeight
    }

    var contentColumnOrigin: CGFloat {
        contentColumnOrigin(senderWidth: senderColumnWidth ?? 0)
    }

    var contractedContentColumnOrigin: CGFloat {
        contentColumnOrigin(senderWidth: senderMinimumWidth ?? 0)
    }

    private func contentColumnOrigin(senderWidth: CGFloat) -> CGFloat {
        Self.readDotRegionWidth
            + senderWidth
            + Self.senderSubjectGap
    }

    /// What the read dot takes before the sender.
    static var readDotRegionWidth: CGFloat {
        guard showsReadDot else { return 0 }
        #if os(macOS)
        return unreadGutterWidth + unreadGutterSpacing
        #else
        return unreadDotWidth + contentSpacing
        #endif
    }

    var identityRegionWidth: CGFloat? {
        guard senderColumnWidth != nil else { return nil }
        return contentColumnOrigin - Self.senderSubjectGap
    }

    var contractedIdentityRegionWidth: CGFloat? {
        guard senderMinimumWidth != nil else { return nil }
        return contractedContentColumnOrigin - Self.senderSubjectGap
    }
}

/// The Mac row's trailing side, in fixed lanes against the edge: [count][state slot], where the
/// state slot holds [reminder][pin][★][time] at rest. Under the pointer (or while the keyboard
/// is in the row's actions) Done, Remind Me and one Star toggle take the state slot's place, in
/// the same spot: never a filled star, a Reminder chip and a clock side by side. The count
/// stays, and the row's text never moves.
struct MailboxRowTrailingSlotPresentation: Equatable, Sendable {
    enum Content: Equatable, Sendable {
        case metadata
        case quickActions
    }

    let content: Content

    /// The resting star, reminder and time show only without the actions: the actions' Star
    /// (filled on a starred row) is the state then.
    var showsStateLanes: Bool { content == .metadata }

    static func resolve(showsQuickActions: Bool) -> Self {
        Self(content: showsQuickActions ? .quickActions : .metadata)
    }
}

enum MailboxRowLayoutPriority {
    static let sender = 0.0
    static let subjectAndPreview = 1.0
    static let trailingMetadata = 2.0
}

enum MailboxRowMoveDirection: Sendable {
    case up
    case down
}

enum MailboxRowKeyboardNavigation {
    static func nextID(
        current: String?,
        direction: MailboxRowMoveDirection,
        orderedIDs: [String]
    ) -> String? {
        guard !orderedIDs.isEmpty else { return nil }
        guard let current, let index = orderedIDs.firstIndex(of: current) else {
            return orderedIDs.first
        }
        switch direction {
        case .up:
            return orderedIDs[max(orderedIDs.startIndex, index - 1)]
        case .down:
            return orderedIDs[min(orderedIDs.index(before: orderedIDs.endIndex), index + 1)]
        }
    }
}

enum MailboxScrollID {
    static func message(_ id: String) -> String {
        "message-\(id)"
    }
}

enum MailboxScrollItemFactory {
    static func flat(messageIDs: [String]) -> [MailboxScrollItem] {
        messageIDs.map {
            MailboxScrollItem(
                id: MailboxScrollID.message($0),
                sectionID: .mailbox
            )
        }
    }
}

/// What a Mac list row draws with, shared by `MailMessageListRow` (SwiftUI) and
/// `MacMailRowNativePainter` (Core Text), so the two stay the same picture.
enum MailboxRowStyle {
    /// Read state by brightness and weight, obvious at a glance: unread rows have the dot, the
    /// sender (semibold) and subject (regular) at full primary (96% white / 90% black); read rows have
    /// them regular at about two thirds of that (64–67% white, 55–58% black). The preview is a
    /// clear third step (42% / 40%) in both.
    static func senderColor(unread: Bool) -> Color {
        unread ? unreadTitle : readSender
    }

    static func subjectColor(unread: Bool) -> Color {
        unread ? unreadTitle : readSubject
    }

    /// The subject's colour (the older name: the title is the subject).
    static func titleColor(unread: Bool) -> Color {
        subjectColor(unread: unread)
    }

    static func previewColor(unread: Bool) -> Color {
        preview
    }

    /// Full primary: near-white in the dark, near-black in the light.
    static let unreadTitle = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.90, darkAlpha: 0.96
    )
    static let readSender = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.55, darkAlpha: 0.64
    )
    static let readSubject = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.58, darkAlpha: 0.67
    )
    static let preview = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.40, darkAlpha: 0.42
    )

    /// The sender's weight: semibold while unread, regular once read.
    static func senderWeight(unread: Bool) -> Font.Weight {
        unread ? .semibold : .regular
    }

    /// A starred row's star: the amber token at 12 pt, the cluster's one coloured mark.
    static let starSize: CGFloat = 12
    static var starColor: Color { PlainpostTokens.Palette.star }

    /// The subject's weight: regular, read or not. The dot and the semibold sender carry
    /// unread, and the unread subject is in full primary (read: about two thirds): a medium
    /// subject beside a semibold sender read as a wall of bold.
    static func subjectWeight(unread: Bool) -> Font.Weight {
        .regular
    }

    /// The trailing lanes: [reminder][pin][star][date], 8 pt apart, against the row's trailing
    /// edge. The star and date lanes have fixed widths, so every row's star and time sit on the
    /// same x whether or not its neighbours have them.
    static let clusterSpacing: CGFloat = 8
    static let dateFontSize: CGFloat = 12
    /// The thread's message count, right after the sender's name ("Priya Shah 2", as
    /// Superhuman): 12 pt tabular, quiet, 5 pt after the name, inside the sender column (a long
    /// name truncates to make room for it).
    static let countFontSize: CGFloat = 12
    static let countGap: CGFloat = 5
    static let countColor = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.42, darkAlpha: 0.46
    )
    /// The star's lane, kept on every row (empty without a star).
    static let starLaneWidth: CGFloat = 14
    /// The time's lane: "04:12", "23 Aug" and "4:12 PM" right-aligned in it ("Yesterday" and a
    /// date with its year widen it).
    static let dateLaneWidth: CGFloat = 50
    /// The resting star and time: the same 72 pt as the actions that replace them.
    static var stateLanesWidth: CGFloat { starLaneWidth + clusterSpacing + dateLaneWidth }
    /// The reminder mark: a bell and "Reminder" in quiet grey text, no chip behind it.
    static let reminderFontSize: CGFloat = 11
    static let countChipHeight: CGFloat = 16
}

/// The Mac list's date headers ("Today", "Yesterday", …): quiet section labels, 12 pt medium
/// at about 45% (11 pt drew half a point apart in SwiftUI and Core Text), no rules
/// (Superhuman's whitespace does the separating). Every header has the same air: 14 pt above
/// its line and 4 pt below, which with a 38 pt row's own 11 pt of air around its text reads as
/// about 25 pt above the label and 17 pt below it, so the header belongs to the rows under it.
/// (26 pt above read as about 40 under "Yesterday" against 14 under "Today".)
enum MailListDateHeaderMetrics {
    static let fontSize: CGFloat = 12
    static let lineHeight: CGFloat = 15
    static let spaceAbove: CGFloat = 14
    static let firstSpaceAbove: CGFloat = 12
    static let spaceBelow: CGFloat = 4
    static let color = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.48, darkAlpha: 0.45
    )

    /// iPhone: from the divider above (or the bar's buttons, at the top and pinned) to the title.
    static let phoneSpaceAbove: CGFloat = 16
    /// iPhone: the header's backdrop runs this far under the title; pinned, rows pass under it.
    static let phoneSpaceBelow: CGFloat = 4
    /// iPhone: a group's first row's top inset under the header's 4 pt, so its sender sits as
    /// far under the title (about 22 pt) as a row's text sits from the divider above it.
    static let phoneFirstRowTopInset: CGFloat = 8
    static let phoneLeadingInset: CGFloat = 16
    /// iPhone: the nav bar's empty strip under its buttons (54 pt bar, 36 pt buttons from 4 pt);
    /// the list starts at the buttons instead, so headers sit and pin 16 pt under them.
    static let phoneBarStrip: CGFloat = 14
    /// iPhone: a pinned header's top stays clear this far, so the bar's backdrop (the scroll edge
    /// blur over rows passing under it, which runs on past where the list starts) shows to 4 pt
    /// under the glass buttons, whose rim reaches about 4 pt past the list's start, instead of
    /// the header cutting it off across them.
    static let phoneBackdropOverhang: CGFloat = 8
    /// iPhone: under that, the header fades in to the list's background over this much; overhang
    /// and fade are the header's 16 pt above its title, so it is solid from the title down.
    static let phoneBackdropFade: CGFloat = 8

    static func height(isFirst: Bool) -> CGFloat {
        (isFirst ? firstSpaceAbove : spaceAbove) + lineHeight + spaceBelow
    }

    /// The title's leading edge in the row, where the rows' senders start.
    static var leadingInset: CGFloat {
        MailboxListMetrics.leadingPadding + MailboxListMetrics.readDotRegionWidth
    }
}

extension MailAccessibilityPreviewOverrides {
    /// A palette or sheet covers the list (`suppressingRowHover()`): no row shows its actions,
    /// not the one under the pointer and not the focused one, which otherwise always does.
    var suppressesRowHover: Bool { hoveredMailboxRowID == Self.noHoveredRowID }
}

extension VerticalAlignment {
    private enum MailRowSenderLine: AlignmentID {
        static func defaultValue(in context: ViewDimensions) -> CGFloat { context[VerticalAlignment.center] }
    }

    /// The middle of a mail row's sender line, which its read dot centres on (as in Spark), so
    /// the dot stays with the name however many lines of subject and preview follow.
    static let mailRowSenderLine = VerticalAlignment(MailRowSenderLine.self)
}
