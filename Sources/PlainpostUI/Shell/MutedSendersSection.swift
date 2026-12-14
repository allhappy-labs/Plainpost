import SwiftUI
import PlainpostCore
import PlainpostDB

/// One muted sender in the Muted view: the address and the rule that mutes it.
struct MutedSender: Identifiable, Equatable {
    let ruleID: String
    let address: String
    var id: String { ruleID }
}

/// What the Muted view says besides its conversations: the muted senders above them, and the
/// empty state.
enum MutedView {
    static let emptyState = MailboxUtilityState(
        summary: "Review the conversations and senders you muted.",
        title: "Nothing muted",
        detail: "Conversations and senders you mute appear here.",
        symbol: "bell.slash",
        actionTitle: nil
    )

    /// The thread mute a conversation is under, by its own root, else by any root it carries (the
    /// Muted view lists a conversation by those). The core answers both (`RuleIndex`).
    @MainActor
    static func threadRule(mute: MuteController, target: MuteTarget?, messages: @autoclosure () -> [MessageSummary], accountID: AccountID?) -> MailRule? {
        if case .thread(let root, _, let owner)? = target, let rule = mute.threadRule(rootMessageID: root, accountID: owner) {
            return rule
        }
        return mute.threadRule(matching: messages(), accountID: accountID)
    }

    /// The sender mutes, by address. Sender rules are for every account, so they list under
    /// any account scope.
    static func senders(in index: MailRuleIndex) -> [MutedSender] {
        index.mutes
            .compactMap { mute -> MutedSender? in
                guard case .sender(let address) = mute.target else { return nil }
                return MutedSender(ruleID: mute.ruleID, address: address)
            }
            .sorted { $0.address < $1.address }
    }
}

/// "Muted senders" above the muted conversations: each address with an Unmute button.
struct MutedSendersSection: View {
    let senders: [MutedSender]
    let unmute: (MutedSender) -> Void

    var body: some View {
        if !senders.isEmpty {
            FormSection("Muted senders") {
                ForEach(senders) { sender in
                    MutedSenderRow(sender: sender, unmute: unmute)
                        .listRowInsets(EdgeInsets())
                }
            }
        }
    }
}

/// One muted sender with its Unmute button.
struct MutedSenderRow: View {
    let sender: MutedSender
    let unmute: (MutedSender) -> Void

    var body: some View {
        // The address whole beside Unmute where both fit, else Unmute under it.
        ValueActionRow(spacing: 8) {
            HStack(alignment: .firstTextBaseline) {
                Image(systemName: "bell.slash")
                    .foregroundStyle(.secondary)
                    .accessibilityHidden(true)
                Text(identifier: sender.address)
                    .identifierWrapping()
            }
        } action: {
            Button("Unmute") { unmute(sender) }
                .buttonStyle(.borderless)
                .accessibilityLabel("Unmute \(sender.address)")
                .accessibilityIdentifier("muted.sender.unmute")
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 6)
        .accessibilityElement(children: .contain)
    }
}
