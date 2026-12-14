import Foundation
import PlainpostCore

/// The accounts whose folders the iPhone Mailboxes list and the Mac sidebar show collapsed.
/// How a device lays out its own list, so it is kept in that app's defaults
/// (`@AppStorage(storageKey)`) and survives a restart; it never syncs. An account that has
/// gone just stays in the set, harmlessly, and comes back collapsed if it is added again.
struct CollapsedMailboxAccounts: RawRepresentable, Equatable {
    static let storageKey = "mailboxes.collapsedAccounts"

    private(set) var ids: Set<AccountID>

    init() { ids = [] }

    init(rawValue: String) {
        ids = Set(rawValue.split(separator: "\n").map { AccountID(String($0)) })
    }

    var rawValue: String { ids.map(\.rawValue).sorted().joined(separator: "\n") }

    func contains(_ id: AccountID) -> Bool { ids.contains(id) }

    mutating func toggle(_ id: AccountID) {
        setCollapsed(!contains(id), for: id)
    }

    mutating func setCollapsed(_ collapsed: Bool, for id: AccountID) {
        if collapsed { ids.insert(id) } else { ids.remove(id) }
    }
}
