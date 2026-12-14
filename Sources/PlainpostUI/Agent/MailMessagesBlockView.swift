import Parley
import SwiftUI

/// A list of messages the agent showed: sender, subject and date per row; a row opens its
/// message. A row whose message has since moved says where it went, and opens nothing. In a
/// step's details, which sit on their own card, the list goes without its card.
///
/// On a confirmation card the list is what the change covers, as the same rows: each opens
/// its message to check it, and while the card waits each has a tick to leave it out. Once
/// approved, the card lists only the messages it was approved for.
struct MailMessagesBlockView: View {
    let block: MailMessagesBlock
    let open: (String) -> Void
    /// What a row says once its message has moved; nil while it is where it was shown.
    var moved: (String) -> String? = { _ in nil }
    /// Whether a message is ticked on the waiting card with the given ID; nil shows no tick.
    var isTicked: (_ messageID: String, _ confirmationID: String) -> Bool? = { _, _ in nil }
    var toggle: (String) -> Void = { _ in }
    @Environment(\.parleyBlockPlacement) private var placement
    /// Whether a reply's sources show their rows; they start as one quiet line, "SOURCES ›".
    @State private var isExpanded = false

    /// A reply's sources start collapsed: the reply already says what they are, and each
    /// citation opens its message. Other lists show their rows.
    var isCollapsible: Bool { block.numbered == true }

    /// The confirmation card the list sits on, as it stands; nil anywhere else.
    var card: (confirmation: ParleyConfirmation, state: ParleyConfirmationState)? {
        if case let .confirmation(confirmation, state) = placement { (confirmation, state) } else { nil }
    }

    /// Whether the list has its own card: everywhere but in a step's details or on a
    /// confirmation, and a reply's sources, which sit under it as plain text.
    var hasCard: Bool { placement == .transcript && !isCollapsible }

    /// The rows shown: all, but an approved card's only those it was approved for.
    var shownRows: [MailMessagesBlock.Row] {
        guard let card, card.state == .approved, let approved = card.confirmation.reviewMessageIDs else { return block.rows }
        return block.rows.filter { approved.contains($0.id) }
    }

    /// A row's tick while its card waits; nil shows none.
    func tick(for row: MailMessagesBlock.Row) -> Bool? {
        guard let card, card.state == .pending else { return nil }
        return isTicked(row.id, card.confirmation.id)
    }

    func openRow(_ id: String) { open(id) }
    func movedLabel(for row: MailMessagesBlock.Row) -> String? { moved(row.id) }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            if isCollapsible {
                Button { withAnimation(.snappy) { isExpanded.toggle() } } label: {
                    HStack(spacing: PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs) {
                        Text(block.title).font(PlainpostTokens.Typography.footnote.weight(.medium)).textCase(.uppercase).tracking(0.6)
                        Image(systemName: "chevron.right").font(PlainpostTokens.Typography.caption.weight(.semibold))
                            .rotationEffect(.degrees(isExpanded ? 90 : 0))
                        Spacer(minLength: 0)
                    }
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .padding(.vertical, PlainpostTokens.Spacing.xs)
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                .padding(.bottom, isExpanded ? PlainpostTokens.Spacing.xs : 0)
                .accessibilityLabel(Text("\(block.title), \(block.rows.count)"))
                .accessibilityHint(Text(isExpanded ? "Hides the messages" : "Shows the messages"))
                .accessibilityIdentifier("ask-mail.sources.toggle")
            } else if !block.title.isEmpty {
                Text(block.title).font(PlainpostTokens.Typography.caption).textCase(.uppercase)
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .padding(.bottom, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            }
            if !isCollapsible || isExpanded {
                rows
            }
        }
        .modifier(AgentBlockCardIf(hasCard: hasCard))
    }

    private var rows: some View {
        let rows = shownRows
        return VStack(alignment: .leading, spacing: 0) {
            ForEach(Array(rows.enumerated()), id: \.element.id) { index, row in
                let label = movedLabel(for: row)
                // On a card only what to change matters, not whether each is read.
                let unread = row.unread && label == nil && card == nil
                let tick = tick(for: row)
                HStack(alignment: .center, spacing: 0) {
                    if let tick {
                        MailMessageTickButton(isOn: tick) { toggle(row.id) }
                            .accessibilityIdentifier("ask-mail.review.tick.\(row.id)")
                    }
                    rowButton(row, index: index, label: label, unread: unread)
                }
                .opacity(tick == false ? 0.55 : 1)
                if row.id != rows.last?.id { Divider() }
            }
        }
    }

    private func rowButton(_ row: MailMessagesBlock.Row, index: Int, label: String?, unread: Bool) -> some View {
        Button { openRow(row.id) } label: {
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
                if block.numbered == true {
                    // The number its citations in the reply show.
                    Text("\(index + 1)").font(PlainpostTokens.Typography.callout.monospacedDigit())
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                        .frame(minWidth: 16, alignment: .trailing)
                }
                // On a card only what to change matters, not whether each is read.
                if card == nil {
                    Circle().fill(unread ? PlainpostTokens.Palette.accent : .clear).frame(width: 7, height: 7)
                }
                VStack(alignment: .leading, spacing: PlainpostTokens.Spacing.xxs) {
                    Text(row.sender).font(PlainpostTokens.Typography.callout.weight(unread ? .semibold : .regular)).lineLimit(1)
                    Text(row.subject).font(PlainpostTokens.Typography.callout)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText).lineLimit(1)
                    if let label {
                        Text(label).font(PlainpostTokens.Typography.caption).foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    }
                }
                Spacer(minLength: PlainpostTokens.Spacing.s)
                if let date = row.date {
                    Text(date, format: .dateTime.month(.abbreviated).day()).font(PlainpostTokens.Typography.caption)
                        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                }
            }
            .padding(.vertical, PlainpostTokens.Spacing.xs + PlainpostTokens.Spacing.xxs)
            .opacity(label == nil ? 1 : 0.6)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityHint(Text(label ?? "Opens the message"))
        .accessibilityIdentifier("ask-mail.source.\(row.id)")
    }
}

/// The list's own card, where it has one (`MailMessagesBlockView.hasCard`).
private struct AgentBlockCardIf: ViewModifier {
    let hasCard: Bool

    func body(content: Content) -> some View {
        if hasCard { content.agentBlockCard() } else { content }
    }
}

/// A row's tick on a review card: ticked messages change, unticked ones are left out.
struct MailMessageTickButton: View {
    let isOn: Bool
    let toggle: () -> Void

    var body: some View {
        Button(action: toggle) {
            Image(systemName: isOn ? "checkmark.circle.fill" : "circle")
                .font(.title3)
                .foregroundStyle(isOn ? PlainpostTokens.Palette.accent : PlainpostTokens.Palette.secondaryText)
                .frame(width: 36, height: 44)
                .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityLabel(Text("Include"))
        .accessibilityValue(Text(isOn ? "Included" : "Left out"))
        .accessibilityAddTraits(isOn ? .isSelected : [])
        .accessibilityHint(Text(isOn ? "Leaves this message out of the change" : "Includes this message in the change"))
    }
}

/// A list of messages Ask Mail put in the mail list, as the chat shows it: one line saying how
/// many and where they are, with Show in List to bring them back after going elsewhere.
struct MailMessagesInListLine: View {
    let block: MailMessagesBlock
    let show: () -> Void

    var label: String {
        let count = block.rows.count == 1 ? "1 email" : "\(block.rows.count) emails"
        return block.title.isEmpty ? "\(count) in the mail list" : "\(block.title) · \(count) in the mail list"
    }

    var body: some View {
        // Show in List beside the line while both fit whole; else under it, the line wrapping in full.
        ValueActionRow(spacing: PlainpostTokens.Spacing.s) {
            HStack(alignment: .firstTextBaseline, spacing: PlainpostTokens.Spacing.s) {
                Image(systemName: "list.bullet.rectangle").foregroundStyle(PlainpostTokens.Palette.secondaryText)
                Text(label).font(PlainpostTokens.Typography.callout).foregroundStyle(PlainpostTokens.Palette.secondaryText)
            }
        } action: {
            Button("Show in List", action: show)
                .buttonStyle(.plainpost(.link))
                .accessibilityIdentifier("ask-mail.list.show")
        }
        .padding(.vertical, PlainpostTokens.Spacing.xs)
    }
}
