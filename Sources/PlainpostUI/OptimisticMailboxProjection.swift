import Foundation

public struct OptimisticMailboxOverlay: Equatable, Sendable {
    public let rowID: String
    public let action: InboxMailAction

    public init(rowID: String, action: InboxMailAction) {
        self.rowID = rowID
        self.action = action
    }

    public var hidesRow: Bool {
        action.removesMessage
    }

    public var unreadOverride: Bool? {
        switch action {
        case .markRead:
            false
        case .markUnread:
            true
        case .archive, .delete, .deletePermanently, .flag, .unflag, .move, .markAsJunk, .markNotJunk:
            nil
        }
    }
}

/// A row an Undo brought back before the list has read it from the store again (client-runtime A5): the row as it
/// showed when the action took it, at the place it had.
public struct RevealedMailboxRow: Equatable, Sendable {
    public let row: MessageRowModel
    public let index: Int

    public init(row: MessageRowModel, index: Int) {
        self.row = row
        self.index = index
    }
}

public enum OptimisticMailboxProjection {
    /// `revealed` rows show where they were while `base` doesn't list them yet; once it does, its own row shows.
    public static func project(
        _ base: InboxViewModel,
        overlays: [String: OptimisticMailboxOverlay],
        revealed: [String: RevealedMailboxRow] = [:],
        projectionRevision: UInt64 = 0
    ) -> InboxViewModel {
        var rows = base.classicRows.compactMap { row -> MessageRowModel? in
            guard let overlay = overlays[row.id] else { return row }
            guard !overlay.hidesRow else { return nil }
            return row.replacing(isUnread: overlay.unreadOverride ?? row.isUnread)
                .replacing(isFlagged: overlay.action.flaggedChange ?? row.isFlagged)
        }
        if !revealed.isEmpty {
            let listed = Set(rows.map(\.id))
            for back in revealed.values.sorted(by: { $0.index < $1.index }) where !listed.contains(back.row.id) {
                rows.insert(back.row, at: min(max(back.index, 0), rows.count))
            }
        }
        var unreadCounts: SidebarUnreadCounts
        if let total = base.sidebarItems.first(where: { $0.title == "Smart Inbox" })?.badge {
            unreadCounts = SidebarUnreadCounts(total: total)
        } else {
            unreadCounts = SidebarUnreadCounts(rows: base.classicRows)
        }
        for overlay in overlays.values {
            guard let baseRow = base.classicRows.first(where: { $0.id == overlay.rowID }) else {
                continue
            }
            let unreadDelta: Int
            switch overlay.action {
            case .archive, .delete, .deletePermanently, .markRead, .move, .markAsJunk, .markNotJunk:
                unreadDelta = baseRow.isUnread ? -1 : 0
            case .markUnread:
                unreadDelta = baseRow.isUnread ? 0 : 1
            case .flag, .unflag:
                unreadDelta = 0
            }
            unreadCounts = unreadCounts.adjustingUnread(by: unreadDelta)
        }
        return InboxViewModel(
            chrome: base.chrome,
            sidebarItems: SidebarItemModel.defaultItems(
                unreadCounts: unreadCounts,
                pendingApprovalCount: base.sidebarItems.first { $0.title == "Agent approvals" }?.badge ?? 0,
                aiIndexWarningCount: base.sidebarItems.first { $0.title == "AI Index Status" }?.badge
            ),
            classicRows: rows,
            sentRows: base.sentRows,
            selectedThread: base.selectedThread,
            aiIndexStatus: base.aiIndexStatus,
            requiresAccountSetup: base.requiresAccountSetup,
            accountIdentity: base.accountIdentity,
            totalRowCount: base.totalRowCount,
            hasMoreRows: base.hasMoreRows,
            hasMoreSentRows: base.hasMoreSentRows,
            mailboxLoadFailure: base.mailboxLoadFailure,
            mailboxRevision: base.mailboxRevision,
            contentRevision: base.contentRevision &+ projectionRevision
        ).carryingOlderMail(from: base)
    }
}
