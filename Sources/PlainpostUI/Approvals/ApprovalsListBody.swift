import SwiftUI

/// Agent Approvals' list on both apps: the refresh failure, the filter, the held changes' cards (where the list holds
/// them: the iPhone's; the Mac shows them above its list), the requests as mail rows in the shared mail list
/// (`MailRowList`) and the empty state, with one set of ids. A row pushes the review on the iPhone and selects it
/// beside the list on the Mac (`selection`).
struct ApprovalsListBody: View {
    @ObservedObject var approvalQueue: ApprovalQueueViewModel
    /// Listed above the requests under Pending and All; nil where the screen shows them itself (the Mac's work area).
    var heldChanges: HeldChangesModel?
    @Binding var filter: ApprovalQueueFilter
    /// The Mac's selected request, shown in the review column; the iPhone pushes instead.
    var selection: Binding<String?>?
    /// Off where the screen's header holds the filters (the Mac's list header tabs).
    var showsFilterPicker = true

    var items: [ApprovalQueueItemModel] { approvalQueue.items(matching: filter) }

    static func items(_ items: [ApprovalQueueItemModel], filter: ApprovalQueueFilter) -> [ApprovalQueueItemModel] {
        items.filter { filter.matches($0) }
    }

    var body: some View {
        MailRowList(
            sections: [MailRowListSection(id: "approvals", items: items.map(listItem))],
            notice: approvalQueue.refreshFailure.map {
                MailRowListNotice(text: $0, systemImage: ApprovalsCopy.refreshFailureImage, identifier: ApprovalsCopy.refreshFailureIdentifier)
            },
            selectedID: selection?.wrappedValue,
            accessibilityIdentifier: "approvals.list",
            top: {
                if showsFilterPicker {
                    picker
                        #if os(iOS)
                        .listRowSeparator(.hidden)
                        #else
                        .labelsHidden()
                        .padding(12)
                        #endif
                }
                if let heldChanges, filter.listsHeldChanges {
                    HeldChangesSection(model: heldChanges)
                        #if os(iOS)
                        .listRowSeparator(.hidden)
                        .listRowInsets(EdgeInsets(top: 8, leading: 16, bottom: 12, trailing: 16))
                        #else
                        .padding(12)
                        #endif
                }
            },
            empty: {
                // Held changes listed above: nothing to review isn't true.
                UnlessHeldChangesShown(model: filter.listsHeldChanges ? heldChanges : nil) {
                    EmptyState(ApprovalsCopy.emptyTitle(for: filter), systemImage: ApprovalsCopy.systemImage,
                                   message: ApprovalsCopy.emptyMessage(for: filter), tint: MailEmptyStateTint.done)
                        .accessibilityIdentifier("approvals.empty")
                }
            }
        )
        .onChange(of: filter) { _, _ in
            approvalQueue.forgetRecentActions()
            heldChanges?.forgetRecentActions()
        }
        .onDisappear {
            approvalQueue.forgetRecentActions()
            heldChanges?.forgetRecentActions()
        }
    }

    private func listItem(_ item: ApprovalQueueItemModel) -> MailRowListItem {
        var row = MailRowListItem(
            id: item.id, content: .approval(item), accessibilityIdentifier: Self.rowIdentifier(item),
            accessibilityHint: "Opens the review", open: { selection?.wrappedValue = item.id }
        )
        #if os(iOS)
        row.route = .approval(requestID: item.id)
        #endif
        return row
    }

    static func rowIdentifier(_ item: ApprovalQueueItemModel) -> String { "approvals.row.\(item.id)" }

    private var picker: some View {
        PlainpostSegmentedPicker(
            label: "Filter", options: ApprovalQueueFilter.defaultFilters, selection: $filter, title: \.title
        )
    }

}

extension ApprovalQueueFilter {
    /// The filters that list the held changes above the send requests: Pending and All, not Failed.
    var listsHeldChanges: Bool { self == .pending || self == .all }
}

/// `content` unless `model` has held changes to show (nil: always `content`).
struct UnlessHeldChangesShown<Content: View>: View {
    let model: HeldChangesModel?
    @ViewBuilder let content: () -> Content

    var body: some View {
        if let model {
            Observed(model: model, content: content)
        } else {
            content()
        }
    }

    private struct Observed: View {
        @ObservedObject var model: HeldChangesModel
        let content: () -> Content
        var body: some View {
            if !model.isShown { content() }
        }
    }
}
