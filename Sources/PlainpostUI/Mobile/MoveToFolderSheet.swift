import SwiftUI

/// Move to…: the message's own account's folders; choosing one moves it there.
struct MoveToFolderSheet: View {
    let folders: [MailFolderRef]
    let choose: (MailFolderRef) -> Void
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        PlainpostSheet("Move to", close: .cancel, onClose: { dismiss() }) {
            List(folders, id: \.path) { folder in
                Button {
                    choose(folder)
                    dismiss()
                } label: {
                    PlainpostRow(systemImage: MailboxFolder.systemImage(for: folder.role), title: folder.name, style: .list)
                }
                .accessibilityIdentifier("move.folder.\(folder.path)")
            }
            .overlay {
                if folders.isEmpty {
                    EmptyState("No Other Folders", systemImage: "folder", message: "This account has no folder to move it to.",
                                   tint: MailEmptyStateTint.neutral)
                }
            }
        }
    }
}
