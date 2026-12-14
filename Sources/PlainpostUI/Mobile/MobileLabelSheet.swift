#if os(iOS)
import Combine
import PlainpostCore
import SwiftUI

/// Labels for one conversation, or for the chosen ones: a tap adds or removes one on each. A label
/// shows chosen when every one has it. Closing leaves the last change's Undo.
struct MobileLabelSheet: View {
    @ObservedObject var labels: MessageLabelActions
    let messageIDs: [String]
    let close: () -> Void
    @State private var appearances: [MessageLabelAppearanceToken] = []

    init(labels: MessageLabelActions, messageID: String, close: @escaping () -> Void) {
        self.init(labels: labels, messageIDs: [messageID], close: close)
    }

    init(labels: MessageLabelActions, messageIDs: [String], close: @escaping () -> Void) {
        self.labels = labels
        self.messageIDs = messageIDs
        self.close = close
    }

    /// The labels on offer, from the first conversation's account.
    private var messageID: String { messageIDs.first ?? "" }
    /// The last tap: which conversations it changed, so Undo puts back only those.
    @State private var lastChange: MailLabelChange?

    var body: some View {
        PlainpostSheet("Label", closeIdentifier: "label.close", onClose: finish) {
            List {
                switch labels.menuContent(for: messageID) {
                case .loading:
                    ProgressView().frame(maxWidth: .infinity)
                case .loadFailed:
                    Button("Try Again") { Task { await labels.retry(messageID: messageID) } }
                case .empty:
                    Text("No labels yet. Add them in Settings › Rules & Labels.").foregroundStyle(.secondary)
                case let .items(items):
                    ForEach(items) { item in
                        row(item)
                    }
                }
            }
        }
        .onAppear {
            appearances = messageIDs.compactMap { labels.beginAppearance(messageID: $0) }
        }
        // One task for every conversation, cancelled when the sheet goes.
        .task { await labels.runAppearanceTasks(messageIDs: messageIDs) }
        .onDisappear {
            appearances.forEach(labels.endAppearance)
        }
    }

    private func row(_ item: MessageLabelMenuItem) -> some View {
        let isSelected = MailLabelBatch.isOnEvery(item.id, labels, messageIDs: messageIDs)
        return Button {
            let labels = labels
            let messageIDs = messageIDs
            // The Undo is the change that took, recorded once it's in.
            Task {
                if let change = await labels.toggle(labelID: item.id, title: item.title, on: !isSelected, messageIDs: messageIDs) {
                    lastChange = change
                }
            }
        } label: {
            PlainpostRow(icon: nil, title: item.title, style: .list) {
                PlainpostRowCheckmark(isOn: isSelected)
            }
        }
        .disabled(MailLabelBatch.isBusy(labels, messageIDs: messageIDs))
        .accessibilityAddTraits(isSelected ? .isSelected : [])
        .accessibilityIdentifier("label.row.\(item.id)")
    }

    private func finish() {
        if let lastChange { MailLabelUndo.offer(lastChange, labels: labels) }
        close()
    }
}

#endif
