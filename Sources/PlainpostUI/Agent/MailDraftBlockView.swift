import SwiftUI

/// A draft the agent saved: recipients, subject, the start of the body, and Open in Compose.
struct MailDraftBlockView: View {
    let block: MailDraftBlock
    let open: (String) -> Void

    var body: some View {
        VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
            Text("To \(block.to.joined(separator: ", ")) · \(block.subject)")
                .font(PlainpostTokens.Typography.caption)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .lineLimit(1)
            Text(block.body).font(PlainpostTokens.Typography.callout).lineLimit(8)
            Button("Open in Compose") { open(block.draftID) }
                .buttonStyle(.plainpost(.link))
                .fontWeight(.semibold)
        }
        .agentBlockCard()
    }
}

extension View {
    /// An agent chat block on its own card (a draft, a list of messages): the kit's inset well.
    func agentBlockCard() -> some View {
        padding(PlainpostTokens.Spacing.m)
            .frame(maxWidth: .infinity, alignment: .leading)
            .plainpostSurface(.inset, radius: PlainpostTokens.Radius.card)
    }
}
