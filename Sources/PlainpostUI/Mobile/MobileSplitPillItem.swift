import Foundation
import PlainpostCore

/// One item of the iPhone's split pill: a split tab of Smart Inbox (Important first), with its
/// unread count.
struct MobileSplitPillItem: Identifiable, Equatable, Sendable {
    let id: InboxSplitID
    let title: String
    let unreadCount: Int?

    var accessibilityIdentifier: String { "mailbox.chip.\(id.rawValue)" }

    /// "Important 175", as its segment, the collapsed pill and its menu say it (`segmentTitle`).
    var menuTitle: String { Self.segmentTitle(title, count: unreadCount) }

    /// A split's segment on either app: "Important 175", the count only when there is one
    /// (the iPhone's pill and the Mac's list header).
    static func segmentTitle(_ title: String, count: Int?) -> String {
        count.map { "\(title) \($0)" } ?? title
    }

    /// The split tabs as items, in tab order: Important, All (the whole Inbox) while it shows,
    /// then the splits.
    static func items(for tabs: [InboxSplitTab]) -> [MobileSplitPillItem] {
        tabs.map { MobileSplitPillItem(id: $0.id, title: $0.title, unreadCount: $0.displayCount) }
    }

    /// Choosing an item shows its split; the item already shown stays chosen.
    @MainActor
    static func select(_ id: InboxSplitID, in mailbox: MailboxController) {
        guard mailbox.selectedSplitID != id else { return }
        mailbox.selectedSplitID = id
    }
}
