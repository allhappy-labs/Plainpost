import Foundation
import SwiftUI

/// A row's small capsule. By default "Reminder", on a row whose reminder came back and hasn't been
/// seen: why it's pinned on top.
struct ReminderRowChip: View {
    var text = "Reminder"
    var tint = PlainpostTokens.Palette.accent

    var body: some View {
        Text(text)
            .font(.caption2.weight(.semibold))
            .foregroundStyle(tint)
            .lineLimit(1)
            .fixedSize()
            .padding(.horizontal, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            .padding(.vertical, 1)
            .background(tint.opacity(0.15), in: Capsule())
            .accessibilityLabel(text)
    }
}

/// What a list row says about its reminder that came back. Shared by the Mac and iPhone rows.
/// The row's date column already says when it came back (`MailListDateGrouping.dateLabel`
/// dates a returned reminder by its return), so the mark is the word alone, with a bell: a
/// clock there sat beside the Remind Me action's clock, two of the same glyph in one row.
enum MailRowReminder {
    /// The mark's text.
    static let title = "Reminder"
    /// The mark's glyph: a bell, never the clock Remind Me wears.
    static let systemImage = "bell"

    /// When the reminder came back, by the row's own date rules ("09:00" today, "Yesterday",
    /// "4 Nov"); nil for a row without one.
    static func label(
        returnedAt: Date?, now: Date = Date(), calendar: Calendar = .current, locale: Locale = .current
    ) -> String? {
        guard let returnedAt else { return nil }
        return MailTimestampFormatter.inboxLabel(for: returnedAt, now: now, calendar: calendar, locale: locale)
    }

    /// What VoiceOver reads for the mark: "Reminder, 09:00".
    static func accessibilityLabel(_ label: String) -> String {
        "\(title), \(label)"
    }
}

/// A row whose reminder came back: the label chips' quiet grey tag with a bell before
/// "Reminder" (`PlainpostChip`), so on the Mac it ends the chip slot in the chips' own style (r9
/// panel: a bare bell and word beside filled chips read as a different object).
struct ReminderRowMark: View {
    /// When it came back, for VoiceOver (the row's date column shows it).
    let label: String

    var body: some View {
        PlainpostChip(text: MailRowReminder.title, tint: nil, systemImage: MailRowReminder.systemImage)
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(MailRowReminder.accessibilityLabel(label))
    }
}
