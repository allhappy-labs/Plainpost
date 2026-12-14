import Foundation
import PlainpostCore
import PlainpostProtocolTypes

/// Remind Me's typed time through the core (`ParseReminderDate`; phase 5 plan, decision 1; P5-S2b), on the reader of
/// the store's core file, looked up per call (a host's install after construction counts). The request is pure: the
/// core answers it without reading the store. A call, made on the caller's thread: the picker's rows read it while
/// the user types, so the last answer is kept per text and second.
///
/// Without a reader, or on an answer the core couldn't give, the text reads as unparseable: the picker offers Pick a
/// Date, never a wrong time.
public final class CoreReminderDateParser: ReminderDateParsing, @unchecked Sendable {
    private let reader: @Sendable () throws -> any CoreMailStoreReading
    private let lock = NSLock()
    private var last: (key: Key, value: ReminderDateParse)?

    private struct Key: Equatable {
        let text: String
        let now: Double
        let options: ReminderDateParseOptions
    }

    public convenience init(store: SQLiteMailStore) {
        self.init(reader: { try store.coreReads("CoreReminderDateParser").reader })
    }

    package init(reader: @escaping @Sendable () throws -> any CoreMailStoreReading) {
        self.reader = reader
    }

    public func parse(_ text: String, now: Date, calendar: Calendar, locale: Locale) -> ReminderDateParse {
        // Nothing typed needs no core (the grammar's own answer for blank text).
        guard text.contains(where: { !$0.isWhitespace && $0 != "," }) else { return .empty }
        let key = Key(text: text, now: now.timeIntervalSince1970, options: ReminderDateParseOptions(calendar: calendar, locale: locale))
        if let last = lock.withLock({ last }), last.key == key { return last.value }
        let value = answer(key)
        lock.withLock { last = (key, value) }
        return value
    }

    private func answer(_ key: Key) -> ReminderDateParse {
        let request = CoreAPIV1.Request.parseReminderDate(.init(
            text: key.text, now: key.now, timeZone: key.options.timeZone,
            monthFirst: key.options.monthFirst, twentyFourHourClock: key.options.twentyFourHourClock
        ))
        guard let envelope = try? JSONEncoder().encode(CoreAPIV1.RequestEnvelope.attributed(request)),
              let raw = try? reader().callRaw(envelope),
              let response = try? JSONDecoder().decode(CoreAPIV1.ResponseEnvelope.self, from: raw),
              response.ok, case .parseReminderDateResult(let result)? = response.result else { return .unparseable }
        switch result.outcome {
        case .empty: return .empty
        case .unparseable: return .unparseable
        case .date: return result.date.map { .date(Date(timeIntervalSince1970: $0)) } ?? .unparseable
        }
    }
}
