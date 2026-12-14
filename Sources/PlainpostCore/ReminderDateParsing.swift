import Foundation

/// What a text typed in Remind Me's field means: nothing typed, a time, or not a time.
public enum ReminderDateParse: Equatable, Sendable {
    case empty, date(Date), unparseable
}

/// Remind Me's typed-time grammar (Spec E, E-5). The core answers it (`ParseReminderDate`, phase 5 plan,
/// decision 1; P5-S2b): `CoreReminderDateParser` in PlainpostDB. Synchronous, read while the user types.
public protocol ReminderDateParsing: Sendable {
    /// The time `text` means from `now`, read in `calendar`'s zone and with `locale`'s date order and clock.
    func parse(_ text: String, now: Date, calendar: Calendar, locale: Locale) -> ReminderDateParse
}

/// The grammar's explicit inputs, as the host reads them from its `Calendar` and `Locale` (the core never reads the
/// device's own): the IANA zone, whether a numeric date is month first (a US region), and whether the clock is
/// 24-hour (the locale's hour cycle, including the user's 24-hour setting on `Locale.autoupdatingCurrent`).
public struct ReminderDateParseOptions: Equatable, Sendable {
    public let timeZone: String
    public let monthFirst: Bool
    public let twentyFourHourClock: Bool

    public init(calendar: Calendar, locale: Locale) {
        timeZone = calendar.timeZone.identifier
        monthFirst = locale.region?.identifier == "US"
        twentyFourHourClock = [.zeroToTwentyThree, .oneToTwentyFour].contains(locale.hourCycle)
    }
}
