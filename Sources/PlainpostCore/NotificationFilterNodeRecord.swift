import Foundation
import PlainpostAccountProtocol

/// The iPhone's new-mail alert filter as it goes to the Sync Node: a `notification_filter.v1`
/// user record, one per device (its ID the device's, the one the Node pushes to). The Node
/// runs the same filter before it seals a push for that device (its Go copy runs
/// `Protocol/node-notification-v1/fixtures/mail-filter-v1.json` too), so mail the phone
/// wouldn't alert on is never pushed.
///
/// The payload is a `NotificationMailFilterRecord` in JSON. Its bytes are deterministic (sorted
/// keys and lists), so an unchanged filter is never sent again, and it fits the Node's 64 KiB
/// record cap: pins to other splits go first, oldest first, then pins to Important, oldest
/// first. Dropping a pin to another split costs at most an extra alert; dropping one to
/// Important could cost a missed one, so those go last.
public enum NotificationFilterNodeRecord {
    public static let kind = "notification_filter.v1"
    /// The Node's user record payload cap (`userrecord.MaxPayloadBytes`).
    public static let maxPayloadBytes = 64 << 10

    /// The payload for `record` (the core's `NotificationFilterRecord` for the accounts' policies and the splits),
    /// its pins trimmed oldest first as `overrides` dates them.
    public static func payload(
        _ record: NotificationMailFilterRecord, overrides: [SenderSplitOverride], maxBytes: Int = maxPayloadBytes
    ) throws -> Data {
        var newestFirst: [String] = []
        var seen: Set<String> = []
        let ordered = overrides.map { (sender: NotificationMailFilter.canonical($0.address), updatedAt: $0.updatedAt) }
            .sorted { $0.updatedAt != $1.updatedAt ? $0.updatedAt > $1.updatedAt : $0.sender < $1.sender }
        for pin in ordered where seen.insert(pin.sender).inserted { newestFirst.append(pin.sender) }
        return try payload(record, newestFirst: newestFirst, maxBytes: maxBytes)
    }

    /// `record` as the Node takes it, trimmed to `maxBytes` by dropping the oldest pins as
    /// `newestFirst` orders them (a pin it doesn't name counts as the oldest). Only Important
    /// reads categories and pins, so an All mail or None account goes without them. Should
    /// even no pins not fit, no account goes: the Node then pushes everything, as without a
    /// record.
    public static func payload(_ record: NotificationMailFilterRecord, newestFirst: [String], maxBytes: Int = maxPayloadBytes) throws -> Data {
        let important = order(record.accounts.values.filter { $0.policy == .important }.flatMap(\.pinnedImportant), by: newestFirst)
        let elsewhere = order(record.accounts.values.filter { $0.policy == .important }.flatMap(\.pinnedElsewhere), by: newestFirst)
        func encoded(important keptImportant: Int, elsewhere keptElsewhere: Int) throws -> Data {
            try encode(record, important: Set(important.prefix(keptImportant)), elsewhere: Set(elsewhere.prefix(keptElsewhere)))
        }
        let full = try encoded(important: important.count, elsewhere: elsewhere.count)
        if full.count <= maxBytes { return full }
        if let fitted = try largestFitting(upTo: elsewhere.count, maxBytes: maxBytes, { try encoded(important: important.count, elsewhere: $0) }) {
            return fitted
        }
        if let fitted = try largestFitting(upTo: important.count, maxBytes: maxBytes, { try encoded(important: $0, elsewhere: 0) }) {
            return fitted
        }
        return try encode(NotificationMailFilterRecord(accounts: [:]), important: [], elsewhere: [])
    }

    /// The pins in `newestFirst`'s order, then any it doesn't name, alphabetically.
    private static func order(_ pins: [String], by newestFirst: [String]) -> [String] {
        let present = Set(pins)
        let named = newestFirst.filter(present.contains)
        let rest = present.subtracting(named).sorted()
        return named + rest
    }

    /// The largest `count` in 0...limit whose payload fits, by binary search (a payload only
    /// grows with more pins); nil when not even 0 fits.
    private static func largestFitting(upTo limit: Int, maxBytes: Int, _ payload: (Int) throws -> Data) throws -> Data? {
        let smallest = try payload(0)
        guard smallest.count <= maxBytes else { return nil }
        var best = smallest
        var low = 1, high = limit
        while low <= high {
            let middle = (low + high) / 2
            let candidate = try payload(middle)
            if candidate.count <= maxBytes {
                best = candidate
                low = middle + 1
            } else {
                high = middle - 1
            }
        }
        return best
    }

    private struct Wire: Encodable {
        struct Account: Encodable {
            let policy: String
            let claimingCategories: [String]
            let pinnedImportant: [String]
            let pinnedElsewhere: [String]
        }
        let accounts: [String: Account]
    }

    private static func encode(_ record: NotificationMailFilterRecord, important: Set<String>, elsewhere: Set<String>) throws -> Data {
        let wire = Wire(accounts: record.accounts.mapValues { account in
            guard account.policy == .important else {
                return Wire.Account(policy: account.policy.rawValue, claimingCategories: [], pinnedImportant: [], pinnedElsewhere: [])
            }
            return Wire.Account(
                policy: account.policy.rawValue,
                claimingCategories: account.claimingCategories.sorted(),
                pinnedImportant: account.pinnedImportant.intersection(important).sorted(),
                pinnedElsewhere: account.pinnedElsewhere.intersection(elsewhere).sorted()
            )
        })
        let encoder = JSONEncoder()
        encoder.outputFormatting = [.sortedKeys, .withoutEscapingSlashes]
        return try encoder.encode(wire)
    }
}
