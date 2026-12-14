#if os(macOS)
import SwiftUI

/// The Mac's Agent Approvals in the mail shell's work area, as a mailbox is: the list header
/// (its tabs are the filters, with counts), the held changes' cards across the work area under
/// Pending and All, then the requests beside the open review. With nothing to show, one empty
/// state across the work area instead of one per column.
struct ApprovalsMacWorkspace<Header: View>: View {
    @ObservedObject var viewModel: ApprovalQueueViewModel
    @ObservedObject var heldChanges: HeldChangesModel
    @Binding var filter: ApprovalQueueFilter
    @Binding var selectedRequestID: String?
    @ViewBuilder let header: () -> Header
    @State private var heldChangesHeight: CGFloat = 0

    private var showsHeldChanges: Bool { filter.listsHeldChanges && heldChanges.isShown }

    private var items: [ApprovalQueueItemModel] {
        viewModel.items(matching: filter)
    }

    var body: some View {
        VStack(spacing: 0) {
            header()
            if showsHeldChanges {
                heldChangesBand
            }
            // With held changes and no requests, the cards take the work area: no empty state under them.
            if items.isEmpty, !showsHeldChanges {
                VStack(spacing: 0) {
                    if let failure = viewModel.refreshFailure {
                        Label(failure, systemImage: ApprovalsCopy.refreshFailureImage)
                            .font(.footnote)
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .accessibilityIdentifier(ApprovalsCopy.refreshFailureIdentifier)
                            .padding(.top, 12)
                    }
                    EmptyState(ApprovalsCopy.emptyTitle(for: filter), systemImage: ApprovalsCopy.systemImage,
                                   message: ApprovalsCopy.emptyMessage(for: filter), tint: MailEmptyStateTint.done)
                        .accessibilityIdentifier("approvals.empty")
                }
            } else if !items.isEmpty {
                HStack(spacing: 0) {
                    ApprovalsListBody(approvalQueue: viewModel, filter: $filter, selection: $selectedRequestID,
                                      showsFilterPicker: false)
                    // Beside the review, the Ask panel covers the review, not the list.
                    .environment(\.mailboxTrailingOverlayInset, 0)
                    .contentMargins(.trailing, 0, for: .scrollContent)
                    .frame(width: ApprovalsMacLayout.listWidth)
                    Rectangle()
                        .fill(PlainpostTokens.Palette.hairline)
                        .frame(width: 1)
                    ApprovalDetailPane(item: items.first { $0.id == selectedRequestID }, viewModel: viewModel)
                }
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(PlainpostTokens.Palette.canvas)
        .task {
            try? await viewModel.refresh()
            await heldChanges.refresh()
            resolveSelection()
        }
        .onChange(of: filter) { _, _ in heldChanges.forgetRecentActions() }
        .onDisappear { heldChanges.forgetRecentActions() }
        .onChange(of: filter) { _, _ in resolveSelection() }
        .onChange(of: viewModel.items) { _, _ in resolveSelection() }
    }

    /// The held changes above the requests, at the reader's measure: as tall as they are, up to a third of a
    /// typical window while requests are listed under them; all of the work area when none are.
    private var heldChangesBand: some View {
        VStack(spacing: 0) {
            ScrollView {
                HeldChangesSection(model: heldChanges)
                    .frame(maxWidth: ApprovalDetailLayout.maximumContentWidth, alignment: .leading)
                    .padding(.horizontal, ApprovalDetailLayout.horizontalPadding)
                    .padding(.vertical, 14)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .onGeometryChange(for: CGFloat.self) { $0.size.height } action: { heldChangesHeight = $0 }
            }
            .scrollBounceBehavior(.basedOnSize)
            .frame(height: items.isEmpty ? nil : min(heldChangesHeight, ApprovalsMacLayout.heldChangesMaxHeight))
            .frame(maxHeight: items.isEmpty ? .infinity : nil)
            if !items.isEmpty {
                Rectangle()
                    .fill(PlainpostTokens.Palette.hairline)
                    .frame(height: 1)
            }
        }
    }

    /// Keeps a request open: the chosen one while the filter lists it, else the newest.
    private func resolveSelection() {
        if !items.contains(where: { $0.id == selectedRequestID }) {
            selectedRequestID = items.first?.id
        }
    }
}

enum ApprovalsMacLayout {
    static let listWidth: CGFloat = 340
    /// The held changes' band over listed requests: about two cards, then it scrolls.
    static let heldChangesMaxHeight: CGFloat = 300
}

#endif
