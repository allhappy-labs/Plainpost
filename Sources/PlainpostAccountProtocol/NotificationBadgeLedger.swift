import Foundation

/// The app icon badge between the app's counts, shared with the notification extension.
///
/// The app sets the badge to its own count (unread inbox conversations, `AppIconBadgeController`)
/// and records it here with each Sync Node's part of it: the unread conversations of the accounts
/// whose count is that Node's (a Node all of whose accounts here count its server conversations,
/// the number its pushes badge). A new-mail push from such a Node shows the other accounts' part
/// plus the push's own badge, the Node's count after the new mail (the scroll-past-window design,
/// decision 6). A push from any other Node (an older one that badges messages, one whose accounts
/// count otherwise here, or one this iPhone holds several memberships of) shows the app's last
/// count plus one per new mail. Either holds until the app counts again (the push's wake, or the
/// next launch). Kept per Node ID, as the push's envelope names its Node.
public struct NotificationBadgeLedger: Sendable {
    /// The shared keychain item's account.
    public static let account = "appBadge"
    /// The Sync Node caps its badge here too (`AppIconBadgeController.maximum`).
    public static let maximum = 999

    /// What the app last set: the badge's number and each Node's part of it, by lowercase Node ID.
    public struct Record: Codable, Equatable, Sendable {
        public let total: Int
        public let nodes: [String: Int]

        public init(total: Int, nodes: [String: Int] = [:]) {
            self.total = Self.clamped(total)
            self.nodes = Dictionary(nodes.map { ($0.key.lowercased(), Self.clamped($0.value)) }, uniquingKeysWith: +)
        }

        static func clamped(_ count: Int) -> Int { min(max(count, 0), NotificationBadgeLedger.maximum) }
    }

    private let load: @Sendable () throws -> Data?
    private let save: @Sendable (Data) throws -> Void

    public init(load: @escaping @Sendable () throws -> Data?, save: @escaping @Sendable (Data) throws -> Void) {
        self.load = load
        self.save = save
    }

    /// What the app last recorded, nil when it never recorded a count (or it can't be read). An earlier
    /// build's plain number reads as a count without Node parts.
    public var recordedState: Record? {
        guard let data = try? load() else { return nil }
        if let record = try? JSONDecoder().decode(Record.self, from: data) {
            return Record(total: record.total, nodes: record.nodes)
        }
        guard let text = String(data: data, encoding: .utf8), let total = Int(text) else { return nil }
        return Record(total: total)
    }

    /// The count the app last set, nil when it never recorded one (or it can't be read).
    public var recorded: Int? { recordedState?.total }

    /// The app set the badge to `count`, of which each Node's part is `nodeParts` (by Node ID).
    public func record(_ count: Int, nodeParts: [String: Int] = [:]) {
        store(Record(total: count, nodes: nodeParts))
    }

    /// The badge a shown push sets: new mail counts (`countingNewMail`); any other kind (a reminder,
    /// a scheduled send, a service notice) leaves the badge as it is. `nodeID` is the Node the push
    /// came from when it can stand for one part (nil otherwise), `nodeBadge` the push's own badge.
    public func badge(forCategory categoryIdentifier: String?, nodeID: String? = nil, nodeBadge: Int? = nil) -> Int? {
        guard categoryIdentifier == PlainpostNotificationKind.newMail.categoryIdentifier else { return nil }
        return countingNewMail(nodeID: nodeID, nodeBadge: nodeBadge)
    }

    /// The badge a new-mail push shows, recorded in turn so the next push adds to it. From a Node
    /// with a part: the other parts plus the push's badge, which becomes the Node's part. Otherwise
    /// (no part, no badge on the push): the recorded count plus one. Nil while the app never
    /// recorded a count: the push then leaves the badge as it is.
    public func countingNewMail(nodeID: String? = nil, nodeBadge: Int? = nil) -> Int? {
        guard let state = recordedState else { return nil }
        if let node = nodeID?.lowercased(), let nodeBadge, let part = state.nodes[node] {
            let next = Record.clamped(max(0, state.total - part) + Record.clamped(nodeBadge))
            var nodes = state.nodes
            nodes[node] = Record.clamped(nodeBadge)
            store(Record(total: next, nodes: nodes))
            return next
        }
        let next = Record.clamped(state.total + 1)
        store(Record(total: next, nodes: state.nodes))
        return next
    }

    private func store(_ record: Record) {
        guard let data = try? JSONEncoder().encode(record) else { return }
        try? save(data)
    }
}

#if canImport(Security)
extension NotificationBadgeLedger {
    /// The ledger in the keychain group the app and its notification extension share.
    public init(store: NotificationSharedKeychainStore) {
        self.init(
            load: { try store.load(account: Self.account) },
            save: { try store.save($0, account: Self.account) }
        )
    }
}
#endif
