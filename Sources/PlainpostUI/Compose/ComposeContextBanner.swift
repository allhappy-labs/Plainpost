import SwiftUI

/// A note above the compose body about something the message may get wrong, with the ways to
/// fix it. The same view serves the iPhone sheet and the Mac composer; the host decides when
/// to show it and what each button does.
struct ComposeContextBanner: View {
    enum Kind: Equatable {
        /// To and Cc would show `count` people each other's addresses.
        case severalPeople(count: Int)
        /// The body mentions an attachment and none is attached.
        case missingAttachment
    }

    let kind: Kind
    /// Several people: Send separately, Move to Bcc, Keep. Missing attachment: Attach, Send
    /// anyway. A closure the kind doesn't use is never called.
    var sendSeparately: () -> Void = {}
    /// Whether the message can go out separately now (it has a subject, a body and valid
    /// recipients); Send Separately waits until then.
    var canSendSeparately = true
    var moveToBcc: () -> Void = {}
    var keep: () -> Void = {}
    var attach: () -> Void = {}
    var sendAnyway: () -> Void = {}

    var body: some View {
        PlainpostNotice(.warning, message: message, style: .card, actionsPlacement: .belowAsGiven) {
            // The form kit's glass buttons, side by side while they fit (they share the width on
            // an iPhone); else the first choice over the others' row, else one under another.
            ViewThatFits(in: .horizontal) {
                HStack(spacing: PlainpostTokens.Spacing.s) { primary; secondaries }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) {
                    primary
                    HStack(spacing: PlainpostTokens.Spacing.s) { secondaries }
                }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.s) { primary; secondaries }
            }
        }
        .padding(.horizontal, PlainpostTokens.Spacing.m)
        .padding(.vertical, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
        .accessibilityIdentifier(identifier)
    }

    private var message: String {
        switch kind {
        case .severalPeople(let count): "These \(count) will see each other's addresses."
        case .missingAttachment: "You mentioned an attachment, but nothing is attached."
        }
    }

    private var identifier: String {
        switch kind {
        case .severalPeople: "compose.context-banner"
        case .missingAttachment: "compose.attachment-prompt"
        }
    }

    @ViewBuilder
    private var primary: some View {
        switch kind {
        case .severalPeople:
            button("Send Separately", role: .primary, id: "compose.context-banner.send-separately", action: sendSeparately)
                .disabled(!canSendSeparately)
        case .missingAttachment:
            button("Attach", role: .primary, id: "compose.attachment-prompt.attach", action: attach)
        }
    }

    @ViewBuilder
    private var secondaries: some View {
        switch kind {
        case .severalPeople:
            button("Move to Bcc", id: "compose.context-banner.move-to-bcc", action: moveToBcc)
            button("Keep", id: "compose.context-banner.keep", action: keep)
        case .missingAttachment:
            button("Send Anyway", id: "compose.attachment-prompt.send-anyway", action: sendAnyway)
        }
    }

    private func button(
        _ title: String, role: FormButtonRole = .secondary, id: String, action: @escaping () -> Void
    ) -> some View {
        FormPrimaryAction(title, role: role, size: .regular, identifier: id, action: action)
            .lineLimit(1)
    }
}

#Preview("Several people") {
    ComposeContextBanner(kind: .severalPeople(count: 4))
        .frame(width: 380)
}

#Preview("Missing attachment") {
    ComposeContextBanner(kind: .missingAttachment)
        .frame(width: 380)
}
