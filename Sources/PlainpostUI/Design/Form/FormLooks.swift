import SwiftUI

// The form kit's pure looks and measures: every colour, chrome and size a form component
// draws comes from here, keyed by `FormPlatform`, so one test covers both apps. The views
// (`FormTextField`, `FormButton` …) only read these; the platform forks live in the views'
// bodies, never at a call site.

/// Which app a look is for. `current` is the app being built; tests pass each explicitly.
public enum FormPlatform: Equatable, Sendable, CaseIterable {
    case mac, phone

    public static var current: FormPlatform {
        #if os(macOS)
        .mac
        #else
        .phone
        #endif
    }
}

/// A form button's meaning, which sets how loud it is (`FormButtonLook`):
/// - `primary`: the one action of a row or a page (Save, Continue).
/// - `secondary`: an alternative beside it (Check Connection, Learn Again, Cancel).
/// - `destructive`: removes something for good (Clear, Erase): red on both apps, always.
/// - `link`: leads somewhere (Get an API key): accent text, no chrome.
public enum FormButtonRole: Equatable, Sendable, CaseIterable {
    case primary, secondary, destructive, link
}

/// Where a form button sits: in a row of a form section, or on its own outside the list (a
/// page's or a sheet's main action, onboarding's Continue: `FormPrimaryAction`).
public enum FormButtonPlacement: Equatable, Sendable, CaseIterable {
    case row, standalone
}

/// One form button's look. Mac rows: a small macOS glass button trailing in the row (primary
/// the accent-tinted prominent glass, destructive red glass). iPhone rows: a native text row,
/// the accent, red when destructive, never a filled button inside a card. Standalone (both
/// apps): the accent prominent glass.
public struct FormButtonLook: Equatable {
    public enum Surface: Equatable, Sendable {
        /// `.glassProminent`, filled with `tint`.
        case prominentGlass
        /// `.glass`, its label in `label`.
        case glass
        /// No chrome: the label alone (an iPhone row, a link).
        case text
    }

    public let surface: Surface
    /// The glass's tint; nil for the system's own.
    public let tint: Color?
    public let label: Color
    public let weight: Font.Weight

    public static func look(
        role: FormButtonRole, placement: FormButtonPlacement = .row, platform: FormPlatform = .current,
        isEnabled: Bool = true
    ) -> FormButtonLook {
        let look = enabledLook(role: role, placement: placement, platform: platform)
        // A text button greys out itself; a glass one is dimmed by the system.
        guard !isEnabled, look.surface == .text else { return look }
        return .init(surface: .text, tint: nil, label: PlainpostTokens.Palette.disabledLabel, weight: look.weight)
    }

    private static func enabledLook(
        role: FormButtonRole, placement: FormButtonPlacement, platform: FormPlatform
    ) -> FormButtonLook {
        let palette = PlainpostTokens.Palette.self
        if placement == .standalone {
            switch role {
            case .destructive:
                return .init(surface: .prominentGlass, tint: palette.destructiveFill, label: palette.onAccent, weight: .semibold)
            case .link:
                return .init(surface: .text, tint: nil, label: palette.accent, weight: .regular)
            case .primary:
                return .init(surface: .prominentGlass, tint: palette.accentFill, label: palette.onAccent, weight: .semibold)
            case .secondary:
                return .init(surface: .glass, tint: nil, label: palette.primaryText, weight: .semibold)
            }
        }
        switch (platform, role) {
        case (.mac, .primary):
            return .init(surface: .prominentGlass, tint: palette.accentFill, label: palette.onAccent, weight: .regular)
        case (.mac, .secondary):
            return .init(surface: .glass, tint: nil, label: palette.primaryText, weight: .regular)
        case (.mac, .destructive):
            return .init(surface: .glass, tint: palette.statusError, label: palette.statusError, weight: .regular)
        case (_, .link):
            return .init(surface: .text, tint: nil, label: palette.accent, weight: .regular)
        case (.phone, .destructive):
            return .init(surface: .text, tint: nil, label: palette.statusError, weight: .regular)
        case (.phone, .primary), (.phone, .secondary):
            return .init(surface: .text, tint: nil, label: palette.accent, weight: .regular)
        }
    }
}

/// A form text field's chrome: the Mac's box, or the iPhone's bare value in its column.
public enum FormFieldChrome: Equatable, Sendable {
    /// Mac: a subtle fill and a hairline, the accent edge while it has the cursor (System Settings).
    case box
    /// iPhone: no chrome; the value sits in the section's value column (Contacts' edit form).
    case bare

    public static func chrome(_ platform: FormPlatform = .current) -> FormFieldChrome {
        platform == .mac ? .box : .bare
    }
}

/// A form text field's colours in one state. Pure, so one test covers both apps.
public struct FormFieldLook: Equatable {
    public let fill: Color?
    public let stroke: Color?
    public let strokeWidth: CGFloat
    public let text: Color

    /// The Mac box's fill at rest: a step under the card, so the box reads as a place to type.
    public static let boxFill = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.035, darkAlpha: 0.06)
    /// The Mac box's edge at rest.
    public static let boxStroke = PlainpostTokens.Palette.dynamic(
        light: 0x000000, dark: 0xFFFFFF, lightAlpha: 0.12, darkAlpha: 0.14)

    public static func look(
        chrome: FormFieldChrome = .chrome(), isFocused: Bool = false, isInvalid: Bool = false, isEnabled: Bool = true
    ) -> FormFieldLook {
        let palette = PlainpostTokens.Palette.self
        let text = isEnabled ? palette.primaryText : palette.disabledLabel
        switch chrome {
        case .box:
            guard isEnabled else {
                return .init(fill: palette.disabledFill, stroke: boxStroke, strokeWidth: 1, text: text)
            }
            if isInvalid { return .init(fill: boxFill, stroke: palette.statusError, strokeWidth: 1.5, text: text) }
            if isFocused { return .init(fill: boxFill, stroke: palette.accent, strokeWidth: 1.5, text: text) }
            return .init(fill: boxFill, stroke: boxStroke, strokeWidth: 1, text: text)
        case .bare:
            // A wrong value turns red in its column; the row needs no box.
            return .init(fill: nil, stroke: nil, strokeWidth: 0, text: isInvalid && isEnabled ? palette.statusError : text)
        }
    }
}

/// What a form status line says about an outcome (`FormStatus`): it went well, it needs a
/// look, it failed, it's under way (a spinner), or a plain note with no outcome (grey).
public enum FormStatusKind: Equatable, Sendable, CaseIterable {
    case ok, attention, error, working, note

    /// A status message's kind as a form status: info and neutral lines are notes.
    public init(_ kind: StatusKind) {
        switch kind {
        case .success: self = .ok
        case .warning: self = .attention
        case .error: self = .error
        case .info, .neutral: self = .note
        }
    }

    /// Its glyph; nil for `working`, which shows a spinner.
    public var systemImage: String? {
        switch self {
        case .ok: StatusKind.success.systemImage
        case .attention: StatusKind.warning.systemImage
        case .error: StatusKind.error.systemImage
        case .note: StatusKind.info.systemImage
        case .working: nil
        }
    }

    /// The glyph's and the words' colour: an outcome is coloured, work in progress stays grey.
    public var color: Color {
        switch self {
        case .ok: StatusKind.success.color
        case .attention: StatusKind.warning.color
        case .error: StatusKind.error.color
        case .working, .note: PlainpostTokens.Palette.secondaryText
        }
    }
}

/// A picker's presentation (`FormPicker`): a pop-up menu trailing in the row, a segmented
/// control, or the options as rows with a checkmark on the chosen one.
public enum FormPickerStyle: Equatable, Sendable, CaseIterable {
    case menu, segmented, inline
}

/// The kit's measures; the platform forks live here.
public enum FormMetrics {
    /// The Mac's boxed single-line field: as wide as System Settings' (220–320), one width for
    /// every field so their edges line up.
    public static let macFieldWidth: CGFloat = 260
    public static let macFieldMinWidth: CGFloat = 220
    public static let macFieldMaxWidth: CGFloat = 320
    /// The Mac box's height: a 38 pt row less its padding.
    public static let macFieldHeight: CGFloat = 24
    public static let macFieldInset: CGFloat = 7
    public static let fieldRadius: CGFloat = 6

    /// One line of body text in a multi-line field, so the field reserves its minimum lines
    /// itself (a vertical field on the Mac collapsed to one line when focused without it).
    public static func lineHeight(_ platform: FormPlatform = .current) -> CGFloat {
        platform == .mac ? 16 : 22
    }

    /// A multi-line field's least height for `lines` lines, its padding included.
    public static func multilineMinHeight(lines: Int, platform: FormPlatform = .current) -> CGFloat {
        let padding: CGFloat = platform == .mac ? 2 * multilineVerticalInset : 0
        return CGFloat(max(1, lines)) * lineHeight(platform) + padding
    }

    public static let multilineVerticalInset: CGFloat = 5

    /// A multi-line field's lines: the Mac's box keeps its least lines; an iPhone row grows from
    /// one, as a list row would, so it never shows blank lines under a short value.
    public static func fieldLines(_ lines: ClosedRange<Int>, platform: FormPlatform = .current) -> ClosedRange<Int> {
        platform == .mac ? lines : 1...max(1, lines.upperBound)
    }

    /// The iPhone value column: the section's widest label, between these.
    public static let phoneLabelMinWidth: CGFloat = 80
    public static let phoneLabelMaxWidth: CGFloat = 150
    public static let phoneLabelSpacing: CGFloat = 12

    /// The iPhone column for labels measured at `widths`: the widest, clamped.
    public static func phoneLabelColumn(_ widths: [CGFloat]) -> CGFloat {
        let widest = widths.max() ?? phoneLabelMinWidth
        return min(max(widest.rounded(.up), phoneLabelMinWidth), phoneLabelMaxWidth)
    }

    /// The gap between a row's label and its control, and between two trailing buttons.
    public static let rowSpacing: CGFloat = 16
    /// The iPhone form's gap between groups, from a card's (or its footer's) bottom to the next
    /// group's header.
    public static let phoneSectionSpacing: CGFloat = 28
    public static let buttonSpacing: CGFloat = 8
}
