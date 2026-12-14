#if os(iOS)
import PlainpostCore
import SwiftUI

/// A person's card in its own sheet: from the conversation's sender pill, or a message header's
/// name or avatar (`mobileMessagePeople`).
struct MobileContactSheet: View {
    let session: MailSession
    let person: ContactPaneSender
    /// A conversation from Recent Conversations; nil where none can open (the Ask Mail reader).
    let open: ((MessageRowModel) -> Void)?
    let unsubscribe: (() -> Void)?
    let close: () -> Void
    @Environment(\.mailContactDirectorySnapshot) private var directory

    var body: some View {
        let card = MailContactCard.card(address: person.address, displayName: person.displayName, directory: directory)
        PlainpostSheet(card.title, closeIdentifier: "contact.close", onClose: close) {
            MobileContactCard(session: session, person: person, open: open, unsubscribe: unsubscribe, close: close)
        }
    }
}

/// A person's card: their name and addresses, their last conversations and attachments, and what
/// can be done about them. Only the message's own sender's card offers Unsubscribe, and the
/// user's own addresses offer no sender actions (`ContactPaneSender`). Apple Contacts fills the
/// card only where it's already permitted; nothing here asks for access. It is a sheet's content
/// (`MobileContactSheet`) or pushed inside the People sheet.
struct MobileContactCard: View {
    let session: MailSession
    let person: ContactPaneSender
    let open: ((MessageRowModel) -> Void)?
    let unsubscribe: (() -> Void)?
    /// Closes the sheet the card is in, after an action.
    let close: () -> Void
    @ObservedObject private var mute: MuteController
    @ObservedObject private var splits: InboxSplitsModel
    @ObservedObject private var refreshBus: MailboxRefreshBus
    @Environment(\.mailContactDirectorySnapshot) private var directory
    @State private var activity = ContactActivity.empty

    init(
        session: MailSession, person: ContactPaneSender,
        open: ((MessageRowModel) -> Void)?, unsubscribe: (() -> Void)?, close: @escaping () -> Void
    ) {
        self.session = session
        self.person = person
        self.open = open
        self.unsubscribe = unsubscribe
        self.close = close
        _mute = ObservedObject(wrappedValue: session.mute)
        _splits = ObservedObject(wrappedValue: session.splits)
        _refreshBus = ObservedObject(wrappedValue: session.refreshBus)
    }

    private var pinnableSender: String? {
        guard session.mailbox.supportsSplits, session.mailbox.smartInboxEnabled, splits.isConnected else { return nil }
        return person.ruleAddress
    }

    private var pane: ContactPaneModel {
        let card = MailContactCard.card(address: person.address, displayName: person.displayName, directory: directory)
        return ContactPaneModel(
            card: card, activity: activity,
            senderMuted: mute.isMuted(.sender(address: card.addresses.first ?? "")),
            canUnsubscribe: unsubscribe != nil,
            senderOverride: pinnableSender.flatMap { splits.override(for: $0) },
            splitChoices: pinnableSender == nil ? [] : splits.pinTargets,
            openConversationMessageIDs: [person.messageID],
            isOwn: person.isOwn
        )
    }

    var body: some View {
        let pane = pane
        List {
            Section {
                HStack(spacing: 12) {
                    MailSenderAvatar(sender: pane.address, displayName: person.displayName, size: 44)
                        .accessibilityHidden(true)
                    VStack(alignment: .leading, spacing: 2) {
                        Text(pane.card.title).font(.headline)
                            .accessibilityIdentifier("contact.name")
                        if let role = pane.card.role {
                            Text(role).font(.subheadline).foregroundStyle(.secondary)
                        }
                    }
                }
                ForEach(pane.card.addresses, id: \.self) { address in
                    // Wraps at its parts; copied whole from the menu (a selection would carry the break marks).
                    Text(identifier: address).font(.subheadline).identifierWrapping()
                        .contextMenu {
                            Button(MessagePeopleCopy.copyAddress, systemImage: "doc.on.doc") { MailClipboard.copy(address) }
                        }
                        .accessibilityLabel(address)
                        .accessibilityIdentifier("contact.address")
                }
                if let domain = pane.websiteDomain, let url = pane.websiteURL {
                    Link(destination: url) { Label(domain, systemImage: "link") }
                        .accessibilityIdentifier("contact.website")
                }
            }
            if !pane.recentConversations.isEmpty {
                Section("Recent Conversations") {
                    ForEach(pane.recentConversations) { row in
                        if let open {
                            Button { open(row) } label: { MobileMessageRow(row: row) }
                                .buttonStyle(.plain)
                                .accessibilityIdentifier("contact.conversation.\(row.id)")
                        } else {
                            MobileMessageRow(row: row)
                        }
                    }
                }
            }
            if !pane.recentAttachments.isEmpty {
                Section("Recent Attachments") {
                    ForEach(pane.recentAttachments, id: \.id) { attachment in
                        Button(attachment.filename, systemImage: attachment.rowSymbol) {
                            Task { await session.openAttachment(attachment) }
                        }
                        .accessibilityHint(attachment.accessibilityHint)
                        .accessibilityIdentifier("contact.attachment.\(attachment.id)")
                    }
                }
            }
            if person.ruleAddress != nil {
                Section {
                    Button(pane.senderMuted ? "Unmute Sender" : "Mute Sender", systemImage: pane.muteSenderSymbol, action: toggleMute)
                        .disabled(!session.allowsMailboxMutations())
                        .accessibilityIdentifier("contact.muteSender")
                    if let unsubscribe {
                        Button("Unsubscribe", systemImage: "envelope.badge.minus", action: unsubscribe)
                            .accessibilityIdentifier("contact.unsubscribe")
                    }
                    if !pane.splitChoices.isEmpty, let important = pane.splitChoices.first {
                        Button("Always Important", systemImage: "star") {
                            move(to: SenderSplitTarget(splitID: important.id))
                        }
                        .accessibilityIdentifier("contact.alwaysImportant")
                        MobileContactSplitMenu(
                            currentSplitTitle: pane.currentSplitTitle,
                            choices: pane.moveToSplitChoices,
                            move: move(to:)
                        )
                        .equatable()
                    }
                }
            }
        }
        .accessibilityIdentifier("contact.sheet")
        .navigationTitle(pane.card.title)
        .task(id: ContactActivityLoad(
            key: ContactActivityKey(address: person.normalizedAddress, accountID: nil),
            refreshRevision: refreshBus.revision
        )) {
            activity = (try? await session.loadContactActivity(person.normalizedAddress, nil)) ?? .empty
        }
    }

    private func toggleMute() {
        let target = MuteTarget.sender(address: pane.address)
        if let rule = mute.rule(for: target) {
            Task { await mute.unmute(ruleID: rule.id, restoreToInboxMessageID: nil) }
        } else {
            Task { await mute.mute(target, conversationMessageID: nil) }
        }
        close()
    }

    private func move(to target: SenderSplitTarget?) {
        guard let address = pinnableSender else { return }
        _ = try? splits.moveSender(address, to: target)
        close()
    }
}

/// Everyone on a message, in a sheet: `MessagePeopleList`, whose rows push that person's card
/// inside the sheet.
struct MobilePeopleSheet: View {
    let session: MailSession
    let recipients: MessageRecipients
    let open: ((MessageRowModel) -> Void)?
    let unsubscribe: (ContactPaneSender) -> (() -> Void)?
    let close: () -> Void

    var body: some View {
        PlainpostSheet(MessagePeopleCopy.title, closeIdentifier: "people.close", onClose: close) {
            MessagePeopleList(recipients: recipients)
                .navigationDestination(for: ContactPaneSender.self) { person in
                    MobileContactCard(
                        session: session, person: person, open: open, unsubscribe: unsubscribe(person), close: close
                    )
                    .navigationBarTitleDisplayMode(.inline)
                    // Back to the list on the leading edge; the sheet's ✕ stays on the trailing one.
                    .toolbar {
                        ToolbarItem(placement: .topBarTrailing) {
                            Button("Close", systemImage: "xmark", action: close)
                                .accessibilityIdentifier("people.close")
                        }
                    }
                }
        }
    }
}

extension View {
    /// What the message headers inside open: a person's card in its own sheet (the name, the
    /// avatar), and the People sheet ("to …"), whose rows push a card inside it. The
    /// conversation screen and the Ask Mail source reader both set it.
    /// - Parameters:
    ///   - open: a conversation from a card's Recent Conversations, after the sheets close; nil
    ///     where none can open.
    ///   - unsubscribe: Unsubscribe for a person's card, where it is offered (only a message's
    ///     own sender's: `ContactPaneSender.offersUnsubscribe`).
    func mobileMessagePeople(
        session: MailSession,
        open: ((MessageRowModel) -> Void)?,
        unsubscribe: @escaping (ContactPaneSender) -> (() -> Void)?
    ) -> some View {
        modifier(MobileMessagePeople(session: session, open: open, unsubscribe: unsubscribe))
    }
}

private struct MobileMessagePeople: ViewModifier {
    let session: MailSession
    let open: ((MessageRowModel) -> Void)?
    let unsubscribe: (ContactPaneSender) -> (() -> Void)?
    @State private var people: MessageRecipients?
    @State private var contact: ContactPaneSender?

    func body(content: Content) -> some View {
        content
            .environment(\.messagePeopleActions, MessagePeopleActions(
                showContact: { contact = $0 },
                showPeople: { people = $0 }
            ))
            .sheet(item: $people) { recipients in
                MobilePeopleSheet(
                    session: session, recipients: recipients,
                    open: open.map { open in { row in people = nil; open(row) } },
                    unsubscribe: { person in unsubscribe(person).map { begin in { people = nil; begin() } } },
                    close: { people = nil }
                )
            }
            .sheet(item: $contact) { person in
                MobileContactSheet(
                    session: session, person: person,
                    open: open.map { open in { row in contact = nil; open(row) } },
                    unsubscribe: unsubscribe(person).map { begin in { contact = nil; begin() } },
                    close: { contact = nil }
                )
            }
    }
}

/// Isolated split picker menu for `MobileContactCard`: equatable on current title + choices so
/// background `refreshBus` bumps don't rebuild an open Move to Split `Menu`.
private struct MobileContactSplitMenu: View, Equatable {
    let currentSplitTitle: String
    let choices: [ContactPaneModel.SplitChoice]
    let move: (SenderSplitTarget?) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.currentSplitTitle == rhs.currentSplitTitle && lhs.choices == rhs.choices
    }

    var body: some View {
        Menu {
            ForEach(choices) { choice in
                Button {
                    move(choice.target)
                } label: {
                    if choice.isChecked {
                        Label(choice.title, systemImage: "checkmark")
                    } else {
                        Text(choice.title)
                    }
                }
            }
        } label: {
            Label("Move to Split: \(currentSplitTitle)", systemImage: "arrow.right.square")
        }
        .accessibilityIdentifier("contact.moveToSplit")
    }
}

extension MailSession {
    /// The sender Unsubscribe acts for on `person`'s card: only a message's own sender, whose
    /// message carries a usable List-Unsubscribe link, while the mailbox can change. Nil when it
    /// isn't offered.
    func unsubscribeSender(for person: ContactPaneSender) -> String? {
        guard person.offersUnsubscribe, allowsMailboxMutations(),
              let sender = muteSenderAddress(forMessageID: person.messageID),
              unsubscribe.offers(messageID: person.messageID, sender: sender) else { return nil }
        return sender
    }

    /// Unsubscribe's confirmation for `person`'s card; "also mark their mail Done" archives it
    /// from the Inbox.
    func beginUnsubscribe(for person: ContactPaneSender) {
        guard let sender = unsubscribeSender(for: person) else { return }
        unsubscribe.markDone = { [weak self] ids in
            guard let self else { return }
            Task { _ = await self.actions.performBatch(.archive, messageIDs: ids, shownIn: "INBOX", conversationKeys: [:]) }
        }
        unsubscribe.begin(messageID: person.messageID, sender: sender)
    }
}
#endif
