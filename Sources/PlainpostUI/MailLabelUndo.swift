import Foundation

/// One label change over one or more conversations: which label, whether it went on or off, and
/// the conversations it really changed, so Undo puts back only those. `MessageLabelActions.toggle`
/// makes one from a tap on either app (the iPhone's label sheet, the Mac's palette and row menus).
struct MailLabelChange: Equatable, Sendable {
    let labelID: String
    let title: String
    let selected: Bool
    let changed: [String]

    /// "Labeled Work", "Removed Work": the toast's line.
    var toastTitle: String { selected ? "Labeled \(title)" : "Removed \(title)" }
}

/// A label change's Undo, on the undo ledger as a host kind (client-runtime A6), on both apps: the ledger's
/// "Labeled Work · Undo" toast, and ⌘Z on the Mac while it is the newest entry. Undo sets the label back on the
/// conversations the change really changed, so it needs nothing else and stays on the stack its ten minutes.
@MainActor
enum MailLabelUndo {
    /// The iPhone's toast keeps its own button identifier.
    static var buttonIdentifier: String? {
        #if os(iOS)
        "mailbox.label-undo"
        #else
        nil
        #endif
    }

    /// Puts `change` on `labels`' ledger with its toast; returns the entry's ID. A change that changed nothing, or
    /// labels with no ledger (previews), leaves nothing.
    @discardableResult
    static func offer(_ change: MailLabelChange, labels: MessageLabelActions) -> String? {
        guard !change.changed.isEmpty, let ledger = labels.undoLedger else { return nil }
        let action = UndoLedger.HostAction(kind: .labels) { [weak labels] in
            guard let labels else { return false }
            await revert(change, labels: labels)
            return true
        }
        return ledger.registerHost(
            action, title: change.toastTitle, toast: MailUndoToastModel(title: change.toastTitle),
            buttonIdentifier: buttonIdentifier
        )
    }

    /// Sets the label back on each conversation the change changed.
    static func revert(_ change: MailLabelChange, labels: MessageLabelActions) async {
        // Each conversation at once, as the change was made; done when every one is.
        let tasks = change.changed.map { messageID in
            Task { @MainActor in
                let appearance = labels.beginAppearance(messageID: messageID)
                await labels.setLabel(change.labelID, on: messageID, selected: !change.selected)
                if let appearance { labels.endAppearance(appearance) }
            }
        }
        for task in tasks { await task.value }
    }
}
