import Combine
import Foundation
import PlainpostCore

/// The Remind Me picker's state: the typed time, the rows, the highlight and the mode group.
/// Shared, so the iPhone's picker (Phase 6) reads the same rows.
@MainActor
public final class RemindMePickerModel: ObservableObject {
    nonisolated static let lastUsedKey = "Plainpost.remindMe.lastUsed"
    nonisolated static let lastModeKey = "Plainpost.remindMe.lastMode"

    public struct Context: Equatable {
        let targets: [SnoozeTarget]
        /// The newest live message of the one conversation is from the account's own address.
        let newestIsMine: Bool
        /// The reminder this conversation already has: a pick is Change Time.
        let existing: SnoozedRow?
        /// Every conversation's reminder runs on this device (Direct accounts; decision 19), which the header says.
        var onDevice = false
    }

    public enum Row: Equatable, Identifiable {
        case parsed(Date), pickADate, lastUsed(Date), preset(TimePreset), pickDateAndTime, removeReminder

        public var id: String {
            switch self {
            case .parsed: "parsed"
            case .pickADate: "pickADate"
            case .lastUsed: "lastUsed"
            case let .preset(preset): "preset.\(preset.id.rawValue)"
            case .pickDateAndTime: "pickDateAndTime"
            case .removeReminder: "removeReminder"
            }
        }
    }

    @Published public var text = "" {
        didSet { if text != oldValue { highlighted = nil } }
    }
    /// The row ↩ picks; nil is the first row.
    @Published public var highlighted: Row.ID?
    @Published public var mode: ReminderMode
    @Published public var isPickingDate = false
    @Published public var customDate: Date
    @Published public private(set) var errorMessage: String?

    private let context: Context
    private let now: () -> Date
    private let calendar: Calendar
    private let locale: Locale
    private let defaults: UserDefaults
    /// The typed time's grammar: the core's (`CoreReminderDateParser`), from the runtime. Without one (a preview) a
    /// typed time isn't understood and the picker offers Pick a Date.
    private let parser: (any ReminderDateParsing)?
    private let remind: ([SnoozeTarget], Date, ReminderMode) async -> ReminderBatchResult
    private let remove: (SnoozedRow) async -> Void

    public init(
        context: Context, now: @escaping () -> Date, calendar: Calendar, locale: Locale, defaults: UserDefaults,
        parser: (any ReminderDateParsing)?,
        remind: @escaping ([SnoozeTarget], Date, ReminderMode) async -> ReminderBatchResult,
        remove: @escaping (SnoozedRow) async -> Void
    ) {
        self.context = context
        self.now = now
        self.calendar = calendar
        self.locale = locale
        self.defaults = defaults
        self.remind = remind
        self.remove = remove
        self.parser = parser
        customDate = Self.tomorrowMorning(now: now(), calendar: calendar)
        let grouped = context.targets.count == 1 && context.newestIsMine
        mode = Self.initialMode(grouped: grouped, existing: context.existing?.mode, defaults: defaults)
    }

    /// Compose's follow-up: no conversation yet, so no mode group and nothing on the Node until
    /// the message is sent; a pick is the composer's time.
    public static func forCompose(
        setFollowUp: @escaping (Date) -> Void, parser: (any ReminderDateParsing)?, now: @escaping () -> Date = Date.init,
        calendar: Calendar = .current, locale: Locale = .current, defaults: UserDefaults = .standard
    ) -> RemindMePickerModel {
        RemindMePickerModel(
            context: Context(targets: [], newestIsMine: false, existing: nil), now: now, calendar: calendar, locale: locale, defaults: defaults,
            parser: parser,
            remind: { _, date, _ in
                setFollowUp(date)
                return ReminderBatchResult(accepted: [], refused: [], wakeAt: date)
            },
            remove: { _ in }
        )
    }

    /// The group's own value when the group shows (a live reminder's, else the last choice, else
    /// If no reply); without it, a live reminder keeps its mode and a new one is standard.
    private static func initialMode(grouped: Bool, existing: ReminderMode?, defaults: UserDefaults) -> ReminderMode {
        guard grouped else { return existing ?? .standard }
        if let existing, existing != .standard { return existing }
        return defaults.string(forKey: lastModeKey).flatMap(ReminderMode.init(rawValue:)).flatMap { $0 == .standard ? nil : $0 } ?? .ifNoReply
    }

    private static func tomorrowMorning(now: Date, calendar: Calendar) -> Date {
        let tomorrow = calendar.date(byAdding: .day, value: 1, to: calendar.startOfDay(for: now)) ?? now
        return calendar.date(bySettingHour: TimePresetResolver.remindHour, minute: 0, second: 0, of: tomorrow) ?? tomorrow
    }

    static let modeGroupLabel = "When a reply arrives"

    /// What VoiceOver says of the row ↩ would pick: the parsed time, or that it wasn't understood.
    public var announcement: String {
        guard let row = highlightedRow else { return "" }
        if row == .pickADate { return "That time wasn't understood. Pick a date." }
        return [title(for: row), trailing(for: row)].compactMap { $0 }.joined(separator: ", ")
    }

    public var showsModeGroup: Bool { context.targets.count == 1 && context.newestIsMine }

    /// "Comes back Fri 3:00 PM" on a conversation that already has a reminder; on a Direct account's, where the
    /// reminder is this device's alone, "… on this device" (or that alone, for a new one).
    public var header: String? {
        let place = context.onDevice ? " on this device" : ""
        if let existing = context.existing { return "Comes back " + trailingText(existing.wakeAt) + place }
        return context.onDevice ? "Comes back on this device" : nil
    }

    public var rows: [Row] {
        let current = now()
        let presets = TimePresetResolver.presets(now: current, calendar: calendar, locale: locale, purpose: .snooze)
        var rows: [Row] = []
        switch parse(text, now: current) {
        case .empty: break
        case let .date(date): rows.append(.parsed(date))
        case .unparseable: rows.append(.pickADate)
        }
        // Each instant once, under its nearest name: on a Saturday, In 2 days is also Next week.
        var instants = Set<Date>()
        rows += presets.filter { instants.insert($0.date).inserted }.map(Row.preset)
        // After the presets, so the ⌘ numbers read in order whichever presets show.
        if let lastUsed = defaults.object(forKey: Self.lastUsedKey) as? Date, lastUsed > current,
           !presets.contains(where: { $0.date == lastUsed }) {
            rows.append(.lastUsed(lastUsed))
        }
        rows.append(.pickDateAndTime)
        if context.existing != nil { rows.append(.removeReminder) }
        return rows
    }

    public var highlightedRow: Row? {
        let rows = rows
        return rows.first { $0.id == highlighted } ?? rows.first
    }

    public func title(for row: Row) -> String {
        switch row {
        case let .parsed(date): parsedTitle(date)
        case .pickADate: "Pick a date"
        case .lastUsed: "Last used"
        case let .preset(preset): preset.title
        case .pickDateAndTime: "Pick date & time…"
        case .removeReminder: "Remove Reminder"
        }
    }

    public func trailing(for row: Row) -> String? {
        switch row {
        case let .lastUsed(date): trailingText(date)
        case let .preset(preset): TimePresetResolver.weekdayTimeText(for: preset.date, calendar: calendar, locale: locale)
        case .parsed, .pickADate, .pickDateAndTime, .removeReminder: nil
        }
    }

    /// ⌘1–⌘6. Each keeps its row in every state, so ⌘2 is always Tomorrow, even from 19:00, when
    /// Later today is hidden and Tomorrow is the first row.
    public func shortcut(for row: Row) -> Int? {
        switch row {
        case let .preset(preset):
            switch preset.id {
            case .laterToday: 1
            case .tomorrow: 2
            case .inTwoDays: 3
            case .nextWeek: 4
            case .inTwoWeeks: 5
            case .thisEvening, .tomorrowMorning, .weekend: nil
            }
        case .lastUsed: 6
        case .parsed, .pickADate, .pickDateAndTime, .removeReminder: nil
        }
    }

    public func row(forShortcut number: Int) -> Row? {
        rows.first { shortcut(for: $0) == number }
    }

    public func toggleMode() {
        guard showsModeGroup else { return }
        mode = mode == .regardless ? .ifNoReply : .regardless
    }

    /// The popover can open under a resting pointer; only a pointer that moved takes the highlight.
    public func hover(over row: Row, pointerMoved: Bool) {
        if pointerMoved { highlighted = row.id }
    }

    public func moveHighlight(by offset: Int) {
        let rows = rows
        guard !rows.isEmpty else { return }
        let index = rows.firstIndex { $0.id == highlighted } ?? 0
        highlighted = rows[(index + offset + rows.count * max(1, abs(offset))) % rows.count].id
    }

    /// Picks a row. Nil when no reminder was asked for: the date picker opened, or Remove Reminder.
    @discardableResult
    public func pick(_ row: Row) async -> ReminderBatchResult? {
        switch row {
        case let .parsed(date):
            defaults.set(date, forKey: Self.lastUsedKey)
            return await schedule(date)
        case let .lastUsed(date):
            return await schedule(date)
        case let .preset(preset):
            return await schedule(preset.date)
        case .pickADate, .pickDateAndTime:
            customDate = Self.tomorrowMorning(now: now(), calendar: calendar)
            errorMessage = nil
            isPickingDate = true
            return nil
        case .removeReminder:
            if let existing = context.existing { await remove(existing) }
            return nil
        }
    }

    /// The date & time picker's Set Reminder. Nil, and it stays open, when the time has passed.
    @discardableResult
    public func pickCustom(_ date: Date) async -> ReminderBatchResult? {
        guard date > now() else {
            errorMessage = TimePresetSheetModel.passedMessage
            return nil
        }
        errorMessage = nil
        defaults.set(date, forKey: Self.lastUsedKey)
        return await schedule(date)
    }

    /// Whether picking this row ends the picker (the date picker's rows open more of it).
    public func endsPicker(_ row: Row) -> Bool {
        row != .pickADate && row != .pickDateAndTime
    }

    /// The next whole minute: the date picker's lower bound.
    public var earliestCustomDate: Date {
        let parts = calendar.dateComponents([.year, .month, .day, .hour, .minute], from: now().addingTimeInterval(60))
        return calendar.date(from: parts) ?? now()
    }

    private func parse(_ text: String, now: Date) -> ReminderDateParse {
        if let parser { return parser.parse(text, now: now, calendar: calendar, locale: locale) }
        return text.contains { !$0.isWhitespace && $0 != "," } ? .unparseable : .empty
    }

    private func schedule(_ date: Date) async -> ReminderBatchResult {
        if showsModeGroup { defaults.set(mode.rawValue, forKey: Self.lastModeKey) }
        return await remind(context.targets, date, mode)
    }

    private func trailingText(_ date: Date) -> String {
        TimePresetResolver.trailingText(for: date, now: now(), calendar: calendar, locale: locale)
    }

    /// "Fri, Oct 30 · 3:00 PM".
    private func parsedTitle(_ date: Date) -> String {
        let formatter = DateFormatter()
        formatter.calendar = calendar
        formatter.timeZone = calendar.timeZone
        formatter.locale = locale
        formatter.setLocalizedDateFormatFromTemplate("EEEMMMd")
        let day = formatter.string(from: date)
        formatter.setLocalizedDateFormatFromTemplate("jmm")
        return "\(day) · \(formatter.string(from: date))"
    }
}
