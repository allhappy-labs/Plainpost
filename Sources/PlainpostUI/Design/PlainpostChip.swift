import os
import SwiftUI

/// A label's hue, the same on both apps: one of a fixed 8-colour palette, handed out by the
/// labels' sorted order (`assign(primary:others:)`, the Smart Inbox labels first), so up to eight labels
/// never share a colour, the drawer's dot matches the iPhone's chip, and a label keeps its hue
/// until labels are added or removed. A title the assignment doesn't know falls back to a hue
/// from its letters. Labels have no colour of their own.
enum MailLabelTint {
    /// Eight hues 45° apart, quiet enough for a tinted tag or a dot: red, orange, yellow,
    /// green, teal, blue, purple, pink. Lighter in the dark, deeper in the light.
    static let tints: [Color] = [
        PlainpostTokens.Palette.dynamic(light: 0xC93C3C, dark: 0xEF6B6B),
        PlainpostTokens.Palette.dynamic(light: 0xC2621A, dark: 0xF0954A),
        PlainpostTokens.Palette.dynamic(light: 0x9C7A0F, dark: 0xE2C04F),
        PlainpostTokens.Palette.dynamic(light: 0x1F8A55, dark: 0x4CC38A),
        PlainpostTokens.Palette.dynamic(light: 0x12868A, dark: 0x3EC5C9),
        PlainpostTokens.Palette.dynamic(light: 0x2F6FD0, dark: 0x5A9CF5),
        PlainpostTokens.Palette.dynamic(light: 0x7656D6, dark: 0xA78BFA),
        PlainpostTokens.Palette.dynamic(light: 0xC23F75, dark: 0xF27BA8),
    ]

    private static let assigned = OSAllocatedUnfairLock<[String: Int]>(initialState: [:])

    /// The palette index for each title, by sorted order: `primary` (the Smart Inbox labels,
    /// which the drawer shows with dots) first, then `others`. Titles compare without case.
    static func indexes(primary: [String], others: [String] = []) -> [String: Int] {
        func sorted(_ titles: [String]) -> [String] {
            Array(Set(titles.map { $0.lowercased() })).sorted { $0.localizedStandardCompare($1) == .orderedAscending }
        }
        let first = sorted(primary)
        let rest = sorted(others).filter { !first.contains($0) }
        var result: [String: Int] = [:]
        for (offset, title) in (first + rest).enumerated() { result[title] = offset % tints.count }
        return result
    }

    /// Hands out the hues for the labels there are now. The splits model calls it as it
    /// reads the labels, on both apps.
    static func assign(primary: [String], others: [String] = []) {
        let map = indexes(primary: primary, others: others)
        assigned.withLock { $0 = map }
    }

    static func index(for title: String) -> Int {
        let key = title.lowercased()
        if let index = assigned.withLock({ $0[key] }) { return index }
        let sum = key.unicodeScalars.reduce(0) { $0 + Int($1.value) }
        return sum % tints.count
    }

    static func color(for title: String) -> Color { tints[index(for: title)] }
}

/// What a chip says:
/// - `tag`: a category or label beside a subject: a faint fill of its tint (grey with none), or
///   the grey tag with a label's hue as a 6 pt dot (`dot`), as Superhuman's chips.
/// - `count`: a number (an unread count, a citation): monospaced digits, neutral, or on the
///   accent fill when `prominent`.
/// - `removable`: a tag with a trailing ✕ that removes it (a search filter, a guest).
/// - `status`: a state in its status colour (`StatusKind`): Approved, Failed, Needs review.
public enum PlainpostChipStyle: Equatable, Sendable {
    case tag, count, removable, status(StatusKind)
}

/// One chip's colours. Pure, so one test covers both apps.
public struct PlainpostChipLook: Equatable {
    public let fill: Color
    public let label: Color

    public static func look(
        style: PlainpostChipStyle, tint: Color? = nil, prominent: Bool = false, increasedContrast: Bool = false
    ) -> PlainpostChipLook {
        let palette = PlainpostTokens.Palette.self
        let strength = palette.quietTagTintOpacity * (increasedContrast ? 2 : 1)
        switch style {
        case .count where prominent:
            return .init(fill: palette.accentFill, label: palette.onAccent)
        case .status(let kind):
            return .init(fill: kind.color.opacity(strength), label: kind.color)
        case .tag, .count, .removable:
            if let tint { return .init(fill: tint.opacity(strength), label: tint) }
            return .init(
                fill: increasedContrast ? palette.primaryText.opacity(0.16) : palette.quietTagFill,
                label: palette.secondaryText)
        }
    }
}

/// The one chip for both apps: small, borderless, its corners `Radius.chip` (4 pt) whatever its
/// style. One shape, decided in U2: the pills (capsule counts, capsule badges) and the 4 pt tags
/// read as two systems side by side, so every chip takes the tag's corners.
struct PlainpostChip: View {
    /// The hue dot's diameter, the drawer's label dot's too.
    nonisolated static let dotSize: CGFloat = 6
    /// A leading glyph's size: a step under the chip's text.
    nonisolated static let glyphSize: CGFloat = 9
    let text: String
    var style: PlainpostChipStyle = .tag
    var tint: Color?
    var increasedContrast = false
    /// A label's hue, as a dot before the text.
    var dot: Color? = nil
    /// A glyph before the text, in the text's colour (the returned reminder's bell).
    var systemImage: String? = nil
    /// A count on the accent fill.
    var prominent = false
    /// A removable chip's ✕.
    var onRemove: (() -> Void)? = nil

    var body: some View {
        let look = PlainpostChipLook.look(style: style, tint: tint, prominent: prominent, increasedContrast: increasedContrast)
        HStack(spacing: PlainpostTokens.Spacing.xs) {
            if let systemImage {
                Image(systemName: systemImage)
                    .font(PlainpostTokens.Typography.glyph(Self.glyphSize))
                    .accessibilityHidden(true)
            }
            if let dot {
                Circle()
                    .fill(dot)
                    .frame(width: Self.dotSize, height: Self.dotSize)
                    .accessibilityHidden(true)
            }
            Text(text)
                .font(style == .count ? PlainpostTokens.Typography.badge.monospacedDigit() : PlainpostTokens.Typography.tag)
                .lineLimit(1)
            if style == .removable, let onRemove {
                Button(action: onRemove) {
                    Image(systemName: "xmark")
                        .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs - 1, weight: .bold))
                        .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .accessibilityLabel("Remove \(text)")
            }
        }
        .foregroundStyle(look.label)
        .padding(.horizontal, style == .count ? PlainpostTokens.Spacing.xs : 6)
        .padding(.vertical, PlainpostTokens.Spacing.xxs)
        .frame(minWidth: style == .count ? 16 : nil)
        .background(look.fill, in: RoundedRectangle(cornerRadius: PlainpostTokens.Radius.chip, style: .continuous))
        .fixedSize()
    }
}
