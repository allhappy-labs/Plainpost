import Foundation
import Combine

/// The conversations ticked in the mail list for a bulk action (X, ⇧J/⇧K, ⇧-click, ⌘-click,
/// ⌘A). Separate from the focused row (`MailboxController.selectedMessageID`), which the
/// reader follows.
struct MailSelection: Equatable {
    var ids: Set<String> = []
    /// Where a range starts: the row last toggled, or the first one extended from.
    var anchor: String?
    /// The rows the last `extend` added, which the next `extend` from the same anchor replaces,
    /// so ⇧K after ⇧J shrinks the range again.
    private var range: Set<String> = []

    var isEmpty: Bool { ids.isEmpty }
    var count: Int { ids.count }

    /// Adds or removes one row, and starts a range there.
    mutating func toggle(_ id: String) {
        if ids.contains(id) { ids.remove(id) } else { ids.insert(id) }
        anchor = id
        range = []
    }

    /// ⇧-click and ⇧J/⇧K: the rows from the anchor to `id`, inclusive, in list order, in place
    /// of the previous range. Without an anchor on the list, `id` alone, which becomes it.
    mutating func extend(to id: String, orderedIDs: [String]) {
        guard let anchor, let from = orderedIDs.firstIndex(of: anchor),
              let to = orderedIDs.firstIndex(of: id) else {
            ids.subtract(range)
            ids.insert(id)
            self.anchor = id
            range = [id]
            return
        }
        let next = Set(orderedIDs[min(from, to)...max(from, to)])
        ids.subtract(range)
        ids.formUnion(next)
        range = next
    }

    /// ⌘A: every loaded row.
    mutating func selectAll(_ orderedIDs: [String]) {
        ids = Set(orderedIDs)
        if anchor.map({ !ids.contains($0) }) ?? true { anchor = orderedIDs.first }
        range = []
    }

    /// Takes rows out (a bulk action removed them), keeping the rest and the anchor if it stays.
    mutating func deselect(_ messageIDs: some Sequence<String>) {
        ids.subtract(messageIDs)
        range.formIntersection(ids)
        if let anchor, !ids.contains(anchor) { self.anchor = nil }
    }

    mutating func clear() {
        self = MailSelection()
    }

    /// Drops rows no longer listed (a sync, another device, an action that took them off).
    mutating func reconcile(with orderedIDs: [String]) {
        let listed = Set(orderedIDs)
        ids.formIntersection(listed)
        range.formIntersection(listed)
        if let anchor, !listed.contains(anchor) { self.anchor = nil }
    }

    /// The selected rows still on the list, in list order: what actions, the bar's count and
    /// ⌘K act on. Rows an Undo restored count once the list shows them again.
    func ordered(in orderedIDs: [String]) -> [String] {
        orderedIDs.filter(ids.contains)
    }
}

/// Where the selection applies: the list only. In the reader the keys act on the open
/// conversation and the bar gives way to the hints.
enum MailSelectionRouting {
    /// Whether an action key acts on the selection rather than the focused or open conversation.
    static func actsOnSelection(inList: Bool, selectionIsEmpty: Bool) -> Bool {
        inList && !selectionIsEmpty
    }

    /// Whether the selection bar replaces the hint strip.
    static func showsBar(route: MailboxWorkspaceRoute, isMailbox: Bool, selectionIsEmpty: Bool) -> Bool {
        guard isMailbox, !selectionIsEmpty, case .list = route else { return false }
        return true
    }
}

/// What a bulk action that partly failed says: "1 couldn't be marked Done".
enum BulkMailStatus {
    static func failureMessage(_ action: InboxMailAction, count: Int, folderName: String? = nil) -> String {
        "\(count) couldn't be \(pastTense(action, folderName: folderName))"
    }

    private static func pastTense(_ action: InboxMailAction, folderName: String?) -> String {
        switch action {
        case .archive: "marked Done"
        case .delete: "moved to Trash"
        case .deletePermanently: "deleted"
        case .markAsJunk: "marked as spam"
        case .markNotJunk: "moved to Inbox"
        case .move(let path): "moved to \(folderName ?? path.split(separator: "/").last.map(String.init) ?? path)"
        case .markRead: "marked as read"
        case .markUnread: "marked as unread"
        case .flag: "starred"
        case .unflag: "unstarred"
        }
    }
}

/// Select mode on a touch list (the iPhone's Select): whether it's on, and the rows ticked in
/// it, kept as a `MailSelection` so ticking a row works as on the Mac. The selection bar takes
/// the nav's and the pill's place while it's on; Cancel ends it.
@MainActor
final class MailSelectMode: ObservableObject {
    @Published var isActive = false
    @Published private(set) var selection = MailSelection()

    var messageIDs: Set<String> { selection.ids }

    func begin(with messageID: String) {
        selection = MailSelection()
        selection.toggle(messageID)
        isActive = true
    }

    func toggle(_ messageID: String) {
        selection.toggle(messageID)
    }

    /// Drops rows no longer listed.
    func reconcile(with orderedIDs: [String]) {
        var next = selection
        next.reconcile(with: orderedIDs)
        if next != selection { selection = next }
    }

    func end() {
        isActive = false
        selection = MailSelection()
    }
}
