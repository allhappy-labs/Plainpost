import SwiftUI

struct MailboxHeaderPresentation: Equatable {
    let title: String
    let conversationCountLabel: String
    /// The count behind the label; nil where a presentation was built from a label alone.
    var conversationCount: Int? = nil
    /// The Sync Node status line ("Sync Node unavailable — connected
    /// directly", "Update your Sync Node", "Reconnect Sync Node"); nil while
    /// the Node is connected or there is none.
    var statusLine: String? = nil
    /// What the status line offers to do (the wrong clock's Date & Time settings).
    var statusAction: NodeMailModeStatusAction? = nil

    static func make(
        title: String,
        availableRows: [MessageRowModel],
        statusLine: String? = nil,
        statusAction: NodeMailModeStatusAction? = nil
    ) -> Self {
        let count = availableRows.count
        return Self(
            title: title,
            conversationCountLabel:
                "\(count) \(count == 1 ? "conversation" : "conversations")",
            conversationCount: count,
            statusLine: statusLine,
            statusAction: statusAction
        )
    }
}

struct MailboxHeaderIdentity: View {
    let presentation: MailboxHeaderPresentation

    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            Text(presentation.title)
                .font(.headline)
            Text(presentation.conversationCountLabel)
                .font(.caption)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
            if let statusLine = presentation.statusLine {
                NodeMailModeStatusLineView(text: statusLine, action: presentation.statusAction)
            }
        }
        .fixedSize()
        .accessibilityElement(children: .combine)
    }
}
