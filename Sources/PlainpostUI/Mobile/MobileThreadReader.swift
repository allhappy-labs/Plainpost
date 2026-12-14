#if os(iOS)
import PlainpostCore
import SwiftUI

/// A conversation as the iPhone reads it: newest message first, every message in full, and the
/// subject under the newest header. Lazy, so a long thread builds (and reads the large bodies
/// of) only the messages scrolled to. The conversation screen and the source reader over the
/// Ask Mail chat both show it; the screen that shows it sets what the headers' people open
/// (`MessagePeopleActions`, through `mobileMessagePeople`).
struct MobileThreadReader<Banners: View, SubjectLines: View>: View {
    let thread: ThreadDetailModel
    let displayedBody: (ThreadMessageModel) -> RenderedEmailBody
    let allowsRemoteContent: Bool
    let openAttachment: (MailAttachment) async -> Void
    /// The user's addresses: recipients among them read "Me".
    let ownAddresses: Set<String>
    /// Each message's "…" menu; no menu shows without one.
    let messageMenu: MessageMenuProvider?
    /// Pulling past the top: Command, on the conversation screen.
    let pull: MobilePullHandler?
    let banners: Banners
    /// What the conversation is (`ConversationStateLine`), under the subject as on the Mac.
    let subjectLines: SubjectLines
    /// The device calendar's invitations (`ThreadInvitationReaderHost`): each message's cards above its body, as on
    /// the Mac. Nil shows none.
    let invitations: ThreadInvitationViewModel?
    /// "Show in calendar" on a card: the Calendar tab, on that occurrence.
    let showInCalendar: ((CalendarEventSelection) -> Void)?

    init(thread: ThreadDetailModel, displayedBody: @escaping (ThreadMessageModel) -> RenderedEmailBody,
         allowsRemoteContent: Bool, openAttachment: @escaping (MailAttachment) async -> Void,
         ownAddresses: Set<String>, messageMenu: MessageMenuProvider? = nil,
         pull: MobilePullHandler? = nil,
         invitations: ThreadInvitationViewModel? = nil, showInCalendar: ((CalendarEventSelection) -> Void)? = nil,
         @ViewBuilder banners: () -> Banners,
         @ViewBuilder subjectLines: () -> SubjectLines = { EmptyView() }) {
        self.thread = thread
        self.displayedBody = displayedBody
        self.allowsRemoteContent = allowsRemoteContent
        self.openAttachment = openAttachment
        self.ownAddresses = ownAddresses
        self.messageMenu = messageMenu
        self.pull = pull
        self.invitations = invitations
        self.showInCalendar = showInCalendar
        self.banners = banners()
        self.subjectLines = subjectLines()
    }

    var body: some View {
        let newestFirst = Array(thread.messages.reversed())
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 12) {
                banners
                ForEach(newestFirst) { shownMessage in
                    // As in the mockup, the subject sits under the newest message's header, and
                    // the conversation's state under the subject.
                    if shownMessage.id == newestFirst.first?.id {
                        message(
                            shownMessage,
                            subject: thread.subject.isEmpty ? "(No subject)" : thread.subject,
                            subjectLines: subjectLines
                        )
                    } else {
                        message(shownMessage, subjectLines: EmptyView())
                    }
                }
            }
            .padding(.horizontal, 16)
            .padding(.bottom, 8)
        }
        // Scrolling the thread lowers the keyboard of the reply card under it.
        .scrollDismissesKeyboard(.interactively)
        .modifier(MobilePullMenuModifier(handler: pull))
        .threadInvitations(invitations, messageIDs: thread.messages.map(\.id))
    }

    private func message<Lines: View>(_ message: ThreadMessageModel, subject: String? = nil, subjectLines: Lines) -> some View {
        MobileThreadMessage(
            message: message,
            subject: subject,
            subjectLines: subjectLines,
            displayedBody: displayedBody(message),
            allowsRemoteContent: allowsRemoteContent,
            openAttachment: openAttachment,
            ownAddresses: ownAddresses,
            menuEntries: messageMenu?.entries(message) ?? [],
            performMenuAction: { action in messageMenu?.perform(action, message) },
            invitations: invitations,
            showInCalendar: showInCalendar
        )
    }
}

/// One message in a conversation, always in full: a header (avatar, name, time, "to …"), the
/// thread's subject under the newest message's header (with the conversation's state under it),
/// and its body with quoted history folded behind "Show quoted text". The name and the avatar
/// open the sender's contact card, "to …" the People sheet (`MessagePeopleActions`).
struct MobileThreadMessage<SubjectLines: View>: View {
    let message: ThreadMessageModel
    let subject: String?
    /// Under the subject: the state chips; `EmptyView` without them.
    let subjectLines: SubjectLines
    let displayedBody: RenderedEmailBody
    let allowsRemoteContent: Bool
    /// The thread is still loading: a spinner stands where the body will be.
    let bodyIsLoading: Bool
    let openAttachment: (MailAttachment) async -> Void
    /// The user's addresses: recipients among them read "Me".
    let ownAddresses: Set<String>
    /// This message's "…" entries; no menu shows while it has none (the loading header).
    let menuEntries: [MessageMenuEntry]
    let performMenuAction: @MainActor (MessageMenuAction) -> Void
    /// The message's calendar invitations, above its body; they draw nothing while it carries none.
    let invitations: ThreadInvitationViewModel?
    let showInCalendar: ((CalendarEventSelection) -> Void)?
    @State private var showsQuoted = false
    @State private var originalFold: MobileQuoteSplitter.Fold?
    @Environment(\.dynamicTypeSize) private var dynamicTypeSize
    @Environment(\.messagePeopleActions) private var people

    init(
        message: ThreadMessageModel,
        subject: String?,
        subjectLines: SubjectLines,
        displayedBody: RenderedEmailBody,
        allowsRemoteContent: Bool,
        bodyIsLoading: Bool = false,
        openAttachment: @escaping (MailAttachment) async -> Void,
        ownAddresses: Set<String> = [],
        menuEntries: [MessageMenuEntry] = [],
        performMenuAction: @escaping @MainActor (MessageMenuAction) -> Void = { _ in },
        invitations: ThreadInvitationViewModel? = nil,
        showInCalendar: ((CalendarEventSelection) -> Void)? = nil
    ) {
        self.message = message
        self.subject = subject
        self.subjectLines = subjectLines
        self.displayedBody = displayedBody
        self.allowsRemoteContent = allowsRemoteContent
        self.bodyIsLoading = bodyIsLoading
        self.openAttachment = openAttachment
        self.ownAddresses = ownAddresses
        self.menuEntries = menuEntries
        self.performMenuAction = performMenuAction
        self.invitations = invitations
        self.showInCalendar = showInCalendar
    }

    /// Plain text shown as written folds its quoted history here; HTML folds its own inside
    /// the reader. Translations and bodies without a quote keep `ThreadMessageBlock`'s display.
    private var fold: MobileQuoteSplitter.Fold? {
        displayedBody == message.renderedBodySnapshot ? originalFold : nil
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 6) {
            header
            if let subject {
                Text(subject)
                    .font(PlainpostTokens.Typography.readerSubject)
                    .accessibilityAddTraits(.isHeader)
                    .accessibilityIdentifier("mailbox.reader.subject")
            }
            subjectLines
            if bodyIsLoading {
                ProgressView()
                    .frame(maxWidth: .infinity, minHeight: 120)
                    .accessibilityLabel("Loading message")
            } else {
                if let invitations {
                    ThreadInvitationCards(model: invitations, messageID: message.id, showInCalendar: showInCalendar)
                        .padding(.vertical, 6)
                }
                let fold = fold
                ThreadMessageBlock(
                    message: message,
                    displayedBody: fold?.body ?? displayedBody,
                    allowsRemoteContent: allowsRemoteContent,
                    openAttachment: openAttachment,
                    plainTextFont: .subheadline,
                    foldsQuotedHistory: true
                )
                .task(id: MessageBodyTaskID(message)) {
                    guard !message.awaitsBody else { return }
                    let folded = await MobileQuoteSplitter.fold(message)
                    guard !Task.isCancelled else { return }
                    originalFold = folded
                }
                if let quoted = fold?.quoted {
                    if showsQuoted {
                        Text(quoted).font(.subheadline).foregroundStyle(.secondary).textSelection(.enabled)
                    } else {
                        // A caption-sized pill, as the HTML reader's toggle, but a 44 pt target:
                        // the target reaches past the face and the negative padding gives that
                        // back to the layout.
                        Button { showsQuoted = true } label: {
                            HStack(spacing: PlainpostTokens.Spacing.xs) {
                                Image(systemName: "text.quote")
                                    .font(PlainpostTokens.Typography.glyph(PlainpostTokens.Metrics.Glyph.xxs))
                                    .accessibilityHidden(true)
                                Text("Show quoted text")
                                    .font(PlainpostTokens.Typography.caption.weight(.medium))
                            }
                            .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                            .padding(.horizontal, 10)
                            .frame(minHeight: Self.quotedToggleHeight)
                            .background(PlainpostTokens.Palette.softFill, in: Capsule())
                            .padding(.vertical, Self.quotedToggleReach)
                            .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .padding(.vertical, -Self.quotedToggleReach)
                        .accessibilityIdentifier("conversation.message.show-quoted")
                    }
                }
            }
            Divider()
        }
    }

    /// "Show quoted text": a 24 pt pill whose touch reaches 10 pt above and below it.
    private static var quotedToggleHeight: CGFloat { 24 }
    private static var quotedToggleReach: CGFloat { (PlainpostTokens.Metrics.hitTarget - quotedToggleHeight) / 2 }

    private var recipients: MessageRecipients {
        MessageRecipients(message: message, ownAddresses: ownAddresses)
    }

    /// Avatar, then the sender over "to Me", then the time: the avatar and the time centre on
    /// the line between the name and "to Me". The avatar and the name open the sender's card;
    /// "to Me" the People sheet.
    private var header: some View {
        let recipients = recipients
        let accessibilitySize = dynamicTypeSize.isAccessibilitySize
        return HStack(alignment: .messageHeaderNameLine, spacing: 10) {
            Button { people.showContact?(recipients.senderContact) } label: {
                MailSenderAvatar(sender: MailSenderDisplay.address(message.sender), displayName: message.senderDisplayName, size: Self.avatarSize)
                    // A 44 pt target around the 36 pt avatar, given back to the layout.
                    .padding(Self.avatarReach)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .padding(-Self.avatarReach)
            // VoiceOver has the name's button for the same card.
            .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                // Two sibling buttons, not one inside another: VoiceOver reads the sender (their
                // card) and the recipients (everyone on the message) apart.
                senderLine(recipients: recipients)
                    // With no line under the name, everything centres on the name itself.
                    .alignmentGuide(.messageHeaderNameLine) {
                        recipients.summary != nil ? $0[.bottom] + 1 : $0[VerticalAlignment.center]
                    }
                if let summary = recipients.summary {
                    Button { people.showPeople?(recipients) } label: {
                        // At accessibility sizes the recipients wrap rather than clip, like the name,
                        // an address at its parts ("maria.chen@" / "northwind.example"), not mid-word.
                        Text(verbatim: IdentifierLineBreaks.breakable(summary)).font(.footnote).foregroundStyle(.secondary)
                            .lineLimit(accessibilitySize ? nil : 1)
                            .frame(maxWidth: .infinity, alignment: .leading)
                            .headerTarget(.recipients, accessibilitySize: accessibilitySize)
                    }
                    .buttonStyle(.plain)
                    .headerTargetLayout(.recipients, accessibilitySize: accessibilitySize)
                    .accessibilityLabel(summary)
                    .accessibilityHint(MessagePeopleCopy.recipientsHint)
                    .accessibilityIdentifier("conversation.message.recipients-summary")
                }
                // At accessibility sizes the time moves under the name.
                if accessibilitySize { time }
            }
            if !accessibilitySize { time }
            if !menuEntries.isEmpty {
                MessageActionsMenu(messageID: message.id, entries: menuEntries, perform: performMenuAction)
                    .equatable()
            }
        }
        .frame(minHeight: 44, alignment: .top)
    }

    private static var avatarSize: CGFloat { 36 }
    private static var avatarReach: CGFloat { (PlainpostTokens.Metrics.hitTarget - avatarSize) / 2 }

    /// The name: it opens the sender's card. At accessibility sizes it wraps rather than clips.
    private func senderLine(recipients: MessageRecipients) -> some View {
        let accessibilitySize = dynamicTypeSize.isAccessibilitySize
        return Button { people.showContact?(recipients.senderContact) } label: {
            Text(MailSenderDisplay.name(displayName: message.senderDisplayName, address: message.sender))
                .font(.headline)
                .foregroundStyle(PlainpostTokens.Palette.primaryText)
                .lineLimit(accessibilitySize ? nil : 1)
                .frame(maxWidth: .infinity, alignment: .leading)
                .headerTarget(.sender, accessibilitySize: accessibilitySize)
        }
        .buttonStyle(.plain)
        .headerTargetLayout(.sender, accessibilitySize: accessibilitySize)
        .accessibilityHint(MessagePeopleCopy.nameHint)
        .accessibilityIdentifier("conversation.message.sender")
    }

    private var time: some View {
        Text(message.threadDateLabel()).font(.footnote).foregroundStyle(.secondary).fixedSize()
    }
}

extension MobileThreadMessage where SubjectLines == EmptyView {
    init(
        message: ThreadMessageModel,
        subject: String?,
        displayedBody: RenderedEmailBody,
        allowsRemoteContent: Bool,
        bodyIsLoading: Bool = false,
        openAttachment: @escaping (MailAttachment) async -> Void,
        ownAddresses: Set<String> = [],
        menuEntries: [MessageMenuEntry] = [],
        performMenuAction: @escaping @MainActor (MessageMenuAction) -> Void = { _ in },
        invitations: ThreadInvitationViewModel? = nil,
        showInCalendar: ((CalendarEventSelection) -> Void)? = nil
    ) {
        self.init(
            message: message,
            subject: subject,
            subjectLines: EmptyView(),
            displayedBody: displayedBody,
            allowsRemoteContent: allowsRemoteContent,
            bodyIsLoading: bodyIsLoading,
            openAttachment: openAttachment,
            ownAddresses: ownAddresses,
            menuEntries: menuEntries,
            performMenuAction: performMenuAction,
            invitations: invitations,
            showInCalendar: showInCalendar
        )
    }
}

/// A header line's button is at least 44 pt tall, though the line takes only its text's height,
/// so the recipients still follow the name directly. The button's frame (its tap target and
/// accessibility frame) reaches past the text and negative padding gives that back to the
/// layout. The name reaches up and the recipients down, and they split the 2 pt gap between
/// them, so neither target covers the other's text: 24 pt makes a one-line headline (about
/// 20 pt) and 28 pt a one-line footnote (about 16 pt) a 44 pt target. At accessibility sizes
/// the lines wrap and the time sits under them, so each line simply takes at least 44 pt.
private enum HeaderLine {
    case sender, recipients

    /// How far the target reaches above and below the text.
    var reach: (up: CGFloat, down: CGFloat) {
        switch self {
        case .sender: (23, 1)
        case .recipients: (1, 27)
        }
    }
}

private extension View {
    /// On the button's label: the text with its target's reach around it.
    @ViewBuilder
    func headerTarget(_ line: HeaderLine, accessibilitySize: Bool) -> some View {
        if accessibilitySize {
            frame(minHeight: 44, alignment: .leading).contentShape(Rectangle())
        } else {
            padding(.top, line.reach.up).padding(.bottom, line.reach.down)
                .frame(minHeight: 44)
                .contentShape(Rectangle())
        }
    }

    /// On the button: gives the reach back to the layout, leaving the button's frame 44 pt.
    /// One padding, not a top then a bottom one: chained, the HStack still centred on the
    /// recipients' reach and the avatar and time sat 13 pt below the lines.
    @ViewBuilder
    func headerTargetLayout(_ line: HeaderLine, accessibilitySize: Bool) -> some View {
        if accessibilitySize {
            self
        } else {
            padding(EdgeInsets(top: -line.reach.up, leading: 0, bottom: -line.reach.down, trailing: 0))
        }
    }
}

#endif
