import Foundation

/// The time zones calendar values may name: exact IANA identifiers, as the Sync Node and the core take them
/// (`core/calendar.CanonicalTimeZone`). Foundation also reads offset names it makes up ("UTC+1", "GMT+0100" as
/// GMT+0100), which the Node refuses.
public enum CalendarTimeZone {
    public static func named(_ identifier: String) -> TimeZone? {
        guard let zone = TimeZone(identifier: identifier) else { return nil }
        // Foundation names UTC "GMT"; both are IANA zones.
        if identifier == "UTC" { return zone }
        guard zone.identifier == identifier, !identifier.hasPrefix("GMT+"), !identifier.hasPrefix("GMT-") else { return nil }
        return zone
    }
}
