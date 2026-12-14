import SwiftUI

/// The quiet "Reply to Priya Shah…" line that ends a conversation while no reply is open there:
/// the Mac draws it as the last line of the thread's card (`MacReplyPill`), the iPhone as the text of its
/// glass reply pill. One copy and one rule for both.
enum ReplyPillModel {
    static let accessibilityIdentifier = "conversation.reply-pill"
    /// The key that opens what the pill opens: ↩ in the Mac reader (`MailKeyMap`).
    static let keyHint = "↩"

    /// "Reply to Priya Shah…", "Reply to all…" when the reply goes to everyone, "Reply…" with
    /// no name to show.
    static func title(recipientName: String?, replyGoesToAll: Bool) -> String {
        if replyGoesToAll { return "Reply to all…" }
        let name = recipientName?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        return name.isEmpty ? "Reply…" : "Reply to \(name)…"
    }

    /// Who a reply to `message` goes to, by name: its Reply-To address when that is someone else,
    /// else the sender's name.
    static func recipientName(for message: ThreadMessageModel) -> String {
        let sender = MailSenderIdentity(sender: message.sender, displayName: message.senderDisplayName)
        if let target = SourceVerifiedReplyTarget.recipient(for: message),
           target.caseInsensitiveCompare(sender.address) != .orderedSame {
            return target
        }
        return sender.displayName
    }

    /// The pill stands in for the reply card: only while the thread shows no reply, set-aside
    /// draft or Auto Draft, and the selected message can be replied to.
    static func shows(hasInlineReply: Bool, canReply: Bool) -> Bool {
        !hasInlineReply && canReply
    }

    /// What the pill says on both apps: the conversation's draft when it has one (its first written
    /// line under a "Draft" tag, so a tap visibly continues it), else "Reply to Priya Shah…".
    static func content(recipientName: String?, replyGoesToAll: Bool, draft: ComposeCoordinator.DraftOffer?) -> ReplyPillContent {
        guard let draft else {
            return ReplyPillContent(draftLabel: nil, text: title(recipientName: recipientName, replyGoesToAll: replyGoesToAll))
        }
        return ReplyPillContent(draftLabel: draft.isSaved ? "Draft" : "Not saved", text: draft.preview)
    }
}

/// The reply pill's words: a draft's tag and first line, or the reply prompt.
struct ReplyPillContent: Equatable {
    /// "Draft" (or "Not saved") when the pill continues the conversation's draft; nil for a new reply.
    let draftLabel: String?
    let text: String

    var isDraft: Bool { draftLabel != nil }
    var accessibilityLabel: String { draftLabel.map { "\($0): \(text)" } ?? text }
}

/// The pill's text on both apps: the draft's tag in the accent (a warning when unsaved) and its first line in the
/// primary ink; the reply prompt in secondary ink.
struct ReplyPillText: View {
    let content: ReplyPillContent

    var body: some View {
        HStack(spacing: 6) {
            if let label = content.draftLabel {
                Text(label)
                    .font(PlainpostTokens.Typography.body.weight(.semibold))
                    .foregroundStyle(label == "Draft" ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.statusWarning)
                    .layoutPriority(1)
            }
            Text(content.text)
                .font(PlainpostTokens.Typography.body)
                .foregroundStyle(content.isDraft ? AnyShapeStyle(.primary) : AnyShapeStyle(.secondary))
                .lineLimit(1)
                .truncationMode(.tail)
        }
        .accessibilityElement(children: .combine)
    }
}

/// The Mac reader's reply pill, as the caller fills it: what it says and what a click opens
/// (the same reply ↩ opens, or the conversation's draft).
struct ReplyPillSlot {
    let content: ReplyPillContent
    let open: () -> Void

    init(content: ReplyPillContent, open: @escaping () -> Void) {
        self.content = content
        self.open = open
    }

    /// A new reply's pill: "Reply to Priya Shah…".
    init(title: String, open: @escaping () -> Void) {
        self.init(content: ReplyPillContent(draftLabel: nil, text: title), open: open)
    }
}

#if os(macOS)
/// One quiet line that ends the thread's card (its last section, under a hairline): "Reply to
/// Priya Shah…" in secondary text, the ↩ keycap at its trailing edge. A click opens the inline
/// reply here, in its place.
struct MacReplyPill: View {
    let slot: ReplyPillSlot
    @Environment(\.readerStackEdges) private var edges

    static let height: CGFloat = 40

    var body: some View {
        Button(action: slot.open) {
            HStack(spacing: 8) {
                Group {
                    if slot.content.isDraft {
                        ReplyPillText(content: slot.content)
                    } else {
                        Text(slot.content.text)
                            .font(PlainpostTokens.Typography.body)
                            .hoverEmphasizedText()
                            .lineLimit(1)
                            .truncationMode(.tail)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                Keycap(ReplyPillModel.keyHint, on: .card)
            }
            .padding(.horizontal, PlainpostTokens.Shell.readerCardPadding)
            .frame(height: Self.height)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        // The last section of the thread's card: no card of its own, the card's hover fill
        // under the pointer.
        .hoverTile(in: (edges ?? .all).shape)
        .help(slot.content.isDraft ? "Continue Draft (\(ReplyPillModel.keyHint))" : "Reply (\(ReplyPillModel.keyHint))")
        .accessibilityLabel(slot.content.accessibilityLabel)
        .accessibilityIdentifier(ReplyPillModel.accessibilityIdentifier)
    }
}

#endif
