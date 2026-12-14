#if os(iOS)
import SwiftUI

/// Agent Approvals on iPhone: it opens on the list, the held changes' cards at its top; a request pushes its review.
struct MobileApprovalsScreen: View {
    @ObservedObject var approvalQueue: ApprovalQueueViewModel
    let heldChanges: HeldChangesModel
    @State private var filter: ApprovalQueueFilter = .pending

    var body: some View {
        ApprovalsListBody(approvalQueue: approvalQueue, heldChanges: heldChanges, filter: $filter, selection: nil)
        .navigationTitle(ApprovalsCopy.title)
        .navigationBarTitleDisplayMode(.inline)
        .refreshable {
            try? await approvalQueue.refresh()
            await heldChanges.refresh()
        }
        .task { await heldChanges.refresh() }
    }
}

struct MobileApprovalDetailScreen: View {
    @ObservedObject var approvalQueue: ApprovalQueueViewModel
    let requestID: String

    var body: some View {
        ApprovalDetailPane(item: approvalQueue.items.first { $0.id == requestID }, viewModel: approvalQueue)
            .navigationTitle("Review")
            .navigationBarTitleDisplayMode(.inline)
    }
}
#endif
