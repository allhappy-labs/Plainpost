import SwiftUI
import PlainpostAI
import PlainpostCore
import os

#if os(macOS)
import AppKit
#endif

struct PlainpostNowProviderKey: EnvironmentKey {
    static let defaultValue: @Sendable () -> Date = { Date() }
}

extension EnvironmentValues {
    var plainpostNow: @Sendable () -> Date {
        get { self[PlainpostNowProviderKey.self] }
        set { self[PlainpostNowProviderKey.self] = newValue }
    }
}

struct WaitingForSyncNodeBadge: View {
    static var title: String { "Waiting for \(NodeWording.current.productName)" }
    static var accessibilityText: String { "Waiting for \(NodeWording.current.productName) to confirm this change" }
    let selected: Bool

    var body: some View {
        PlainpostChip(text: Self.title, tint: selected ? Color.white.opacity(0.85) : nil, systemImage: "clock.arrow.circlepath")
            .accessibilityElement(children: .ignore)
            .accessibilityLabel(Text(Self.accessibilityText))
    }
}

struct MailboxDestinationWorkspace: View {
    let destination: PlainpostDestination
    let openComposer: () -> Void

    var body: some View {
        EmptyState(destination.utilityState.title, systemImage: destination.utilityState.symbol,
                       message: destination.utilityState.detail) {
            if let actionTitle = destination.utilityState.actionTitle {
                Button(actionTitle, systemImage: "square.and.pencil", action: openComposer)
                    .buttonStyle(.plainpost(.primary))
            }
        }
        .navigationTitle(destination.title)
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        .background(PlainpostTokens.Palette.windowBackground)
    }
}

struct MailboxUtilityState: Equatable {
    let summary: String
    let title: String
    let detail: String
    let symbol: String
    let actionTitle: String?
}

extension PlainpostDestination {
    var utilityState: MailboxUtilityState {
        switch self {
        case .drafts:
            MailboxUtilityState(
                summary: "Create and review a message before sending it from this device.",
                title: "No drafts yet",
                detail: "Start a local draft when you are ready, then send it directly from the composer.",
                symbol: "doc.text",
                actionTitle: "New Draft"
            )
        case .sent:
            MailboxUtilityState(
                summary: "Review sent-message history.",
                title: "No sent messages to show",
                detail: "No sent-message data is available in this view.",
                symbol: "paperplane",
                actionTitle: nil
            )
        case .archive:
            #if os(macOS)
            MailboxUtilityState(
                summary: "Review conversations you marked Done.",
                title: "Nothing marked Done yet",
                detail: "Conversations you mark Done appear here.",
                symbol: "checkmark.circle",
                actionTitle: nil
            )
            #else
            MailboxUtilityState(
                summary: "Review conversations removed from active inboxes.",
                title: "No archived messages to show",
                detail: "No archived-message data is available in this view.",
                symbol: "archivebox",
                actionTitle: nil
            )
            #endif
        case .trash:
            MailboxUtilityState(
                summary: "Review messages marked for deletion.",
                title: "No deleted messages to show",
                detail: "No deleted-message data is available in this view.",
                symbol: "trash",
                actionTitle: nil
            )
        default:
            MailboxUtilityState(
                summary: "Review mailbox contents.",
                title: "Nothing to show",
                detail: "No mailbox data is available in this view.",
                symbol: systemImage,
                actionTitle: nil
            )
        }
    }
}

struct ThreadTranslationPreparationID: Equatable, Hashable, Sendable {
    let orderedMessageIDs: [String]
    let orderedSourceFingerprints: [String]
    let targetLanguageID: String
    let providerID: String
    let modelID: String
}

struct UnconfiguredThreadTranslationHandler: ThreadTranslationHandling {
    let providerID: String
    let modelID: String

    init(providerID: String = "disabled", modelID: String = "disabled") {
        self.providerID = providerID
        self.modelID = modelID
    }

    func cachedTranslation(
        messageID _: MessageID,
        targetLanguageID _: String
    ) throws -> MessageTranslationResult? {
        nil
    }

    func translate(
        messageID _: MessageID,
        targetLanguageID _: String,
        targetLanguageName _: String
    ) async throws -> MessageTranslationResult {
        throw PlainpostError.notFound("Translation is unavailable.")
    }
}

/// The Mac's inline reply in the reader: shown under the message it answers, or a Continue
/// Draft row there for a reply set aside when the thread was left.
struct InlineComposerSlot {
    let anchorMessageID: String
    let content: AnyView

    static let scrollID = "compose.inline"
}

struct ThreadReaderWorkspace: View {
    let thread: ThreadDetailModel
    /// The inline reply (or its Continue Draft row), when this thread has one.
    var inlineComposer: InlineComposerSlot? = nil
    /// False where the caller draws the subject in its own header (the Mac's `ConversationHeader`).
    var showsSubjectHeader = true
    /// The Mac's "Reply to …" pill that ends the thread while no reply is open in it.
    var replyPill: ReplyPillSlot? = nil
    @ObservedObject var translation: ThreadTranslationViewModel
    let translationLanguage: TranslationLanguageOption
    let translationProviderID: String
    let translationModelID: String
    let openComposer: () -> Void
    let openAttachment: (MailAttachment) async -> Void
    let selectedMessageID: String?
    @ObservedObject var mailActions: InboxMailActionViewModel
    let dismissReader: () -> Void
    let performMessageAction: (InboxMailAction, String) -> Void
    let invitations: ThreadInvitationViewModel?
    let showInCalendar: ((CalendarEventSelection, String) -> Void)?
    let invitationScrollMessageID: String?
    /// Each message's "…" menu; no menu shows without one.
    let messageMenu: MessageMenuProvider?
    /// The user's addresses: recipients among them read "Me" in each header.
    let ownAddresses: Set<String>
    /// N and P on the Mac: each new step scrolls to the next or previous message.
    let messageStep: ReaderMessageStep?
    @AppStorage(PlainpostPrivacyPreference.blockRemoteImagesKey)
    private var blockRemoteImages = true
    @State private var allowsRemoteContent = false
    @State private var isRemoteContentBannerDismissed = false
    /// The language of the original bodies, for the translation pill.
    @State private var translationSourceLanguageName: String?
    /// The message N and P last stepped to; nil until they're used in this conversation.
    @State private var steppedMessageID: String?

    init(
        thread: ThreadDetailModel,
        translation: ThreadTranslationViewModel? = nil,
        translationLanguage: TranslationLanguageOption = TranslationLanguageOption(
            id: TranslationLanguageCatalog.defaultLanguageID,
            localizedName: "English"
        ),
        translationProviderID: String = "disabled",
        translationModelID: String = "disabled",
        openComposer: @escaping () -> Void,
        openAttachment: @escaping (MailAttachment) async -> Void = { _ in },
        selectedMessageID: String? = nil,
        mailActions: InboxMailActionViewModel = .preview(),
        dismissReader: @escaping () -> Void = {},
        performMessageAction: @escaping (InboxMailAction, String) -> Void = { _, _ in },
        invitations: ThreadInvitationViewModel? = nil,
        showInCalendar: ((CalendarEventSelection, String) -> Void)? = nil,
        invitationScrollMessageID: String? = nil,
        messageMenu: MessageMenuProvider? = nil,
        ownAddresses: Set<String> = [],
        messageStep: ReaderMessageStep? = nil,
        inlineComposer: InlineComposerSlot? = nil,
        showsSubjectHeader: Bool = true,
        replyPill: ReplyPillSlot? = nil
    ) {
        self.thread = thread
        self.inlineComposer = inlineComposer
        self.showsSubjectHeader = showsSubjectHeader
        self.replyPill = replyPill
        self.translation = translation
            ?? ThreadTranslationViewModel(
                handler: UnconfiguredThreadTranslationHandler()
            )
        self.translationLanguage = translationLanguage
        self.translationProviderID = translationProviderID
        self.translationModelID = translationModelID
        self.openComposer = openComposer
        self.openAttachment = openAttachment
        self.selectedMessageID = selectedMessageID
        self.mailActions = mailActions
        self.dismissReader = dismissReader
        self.performMessageAction = performMessageAction
        self.invitations = invitations
        self.showInCalendar = showInCalendar
        self.invitationScrollMessageID = invitationScrollMessageID
        self.messageMenu = messageMenu
        self.ownAddresses = ownAddresses
        self.messageStep = messageStep
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            ScrollViewReader { scrollProxy in
                ScrollView {
                    VStack(alignment: .leading, spacing: readerStackSpacing) {
                        if thread.messages.isEmpty {
                            EmptyState(
                                "No conversation selected", systemImage: "tray",
                                message: "Choose a message from the inbox to read the thread and use AI assistance.",
                                tint: MailEmptyStateTint.neutral, size: .compact
                            )
                            .frame(minHeight: 420)
                        } else {
                            if showsSubjectHeader {
                                subjectHeader
                            }

                            if let code = thread.verificationCode {
                                VerificationCodeBanner(code: code)
                                    .id(code)
                            }

                            if blockRemoteImages && blockedRemoteImageCount > 0 {
                                RemoteImagesBanner(
                                    blockedCount: blockedRemoteImageCount,
                                    imagesLoaded: allowsRemoteContent,
                                    isDismissed: isRemoteContentBannerDismissed,
                                    showImages: { allowsRemoteContent = true },
                                    dismiss: { isRemoteContentBannerDismissed = true }
                                )
                            }

                            // With the conversation header (the Mac), the translation's line sits
                            // under the subject with the summary's; without it, here.
                            if showsSubjectHeader {
                                TranslationStatusLine(translation: translation, sourceLanguageName: translationSourceLanguageName)
                            }

                            #if os(macOS)
                            readerCardStack(scrollProxy: scrollProxy)
                            #else
                            // Lazy, so a long thread builds (and reads the bodies of) only
                            // the messages scrolled to.
                            LazyVStack(alignment: .leading, spacing: readerStackSpacing) {
                                ForEach(stackSections) { section in
                                    stackSection(section, scrollProxy: scrollProxy).id(section.id)
                                }
                            }
                            #endif

                            if allowsReply && showsAutomatedReplyAdvisory {
                                ReplyAreaNoticeView(notice: .automatedSender)
                            } else if !allowsReply {
                                ReplyAreaNoticeView(notice: .replyUnavailable)
                            }
                        }
                    }
                    .padding(.horizontal, readerHorizontalPadding)
                    #if os(iOS)
                    .padding(.top, 12)
                    #else
                    // Under the Mac's `ConversationHeader` (14 pt below its last line) the first
                    // card starts 20 pt after the tag.
                    .padding(.top, showsSubjectHeader ? 20 : 6)
                    #endif
                    .padding(.bottom, 120)
                    .frame(
                        maxWidth: MailboxCanvasLayout.readerContentMaximumWidth,
                        alignment: .leading
                    )
                    #if os(macOS)
                    // A centred reading column, as Superhuman's.
                    .frame(maxWidth: .infinity)
                    #endif
                }
                #if os(iOS)
                .safeAreaPadding(.top, 12)
                #endif
                // An inline reply opening (or its thread shown again) scrolls into view.
                .onChange(of: inlineComposer?.anchorMessageID, initial: true) { _, anchor in
                    guard anchor != nil else { return }
                    DispatchQueue.main.async {
                        withAnimation(.snappy) { scrollProxy.scrollTo(InlineComposerSlot.scrollID, anchor: .bottom) }
                    }
                }
                .onChange(of: messageStep) { _, step in
                    guard let step else { return }
                    let current = steppedMessageID ?? selectedMessageID
                    guard let target = ReaderMessageStep.target(
                        forward: step.forward, from: current, in: thread.messages.map(\.id)
                    ), let id = scrollID(ofMessage: target) else { return }
                    steppedMessageID = target
                    withAnimation(.snappy) { scrollProxy.scrollTo(id, anchor: .top) }
                }
                // A conversation opens on its first unread message (or the one picked, else the
                // newest): every message shows in full, so a long thread would open on its oldest.
                // Back from Calendar to an invitation: its message's section first, so the lazy
                // stack builds it; the card then scrolls itself into view (`ThreadInvitationCards`).
                .onChange(of: invitationScrollMessageID, initial: true) { _, messageID in
                    guard let id = messageID.flatMap(scrollID(ofMessage:)) else { return }
                    DispatchQueue.main.async { scrollProxy.scrollTo(id, anchor: .top) }
                }
                .onChange(of: thread.messages.first?.id, initial: true) {
                    guard inlineComposer == nil, invitationScrollMessageID == nil,
                          let landing = ConversationOpenPolicy.landingMessageID(
                              in: thread.messages, selectedMessageID: selectedMessageID
                          ),
                          let id = scrollID(ofMessage: landing) else { return }
                    DispatchQueue.main.async { scrollProxy.scrollTo(id, anchor: .top) }
                }
            }
        }
        .mailboxReaderCanvas()
        #if os(iOS)
        .navigationBarTitleDisplayMode(.inline)
        .toolbarBackground(PlainpostTokens.Palette.canvas, for: .navigationBar)
        .toolbarBackground(.visible, for: .navigationBar)
        #else
        .navigationTitle(thread.messages.isEmpty ? "No Selection" : thread.subject)
        #endif
        // The summary is prepared by the ✦ pane (`PlainpostRootView` points it at the selection),
        // never here: a second preparer would drop a draft the pane must write again.
        .task(id: translationPreparationID) {
            await translation.prepare(
                messages: thread.messages,
                configuration: translationConfiguration
            )
        }
        .task(id: thread.messages.map(\.translationSourceFingerprint)) {
            translationSourceLanguageName = ConversationLanguage.dominantLanguageName(
                of: thread.messages.map(\.safeBodyText)
            )
        }
        .onChange(of: thread.messages.first?.id) {
            allowsRemoteContent = false
            isRemoteContentBannerDismissed = false
            steppedMessageID = nil
        }
        .threadInvitations(invitations, messageIDs: thread.messages.map(\.id))
    }

    /// Every message in order, the inline reply after the message it answers, then (the Mac)
    /// the reply pill.
    private var stackSections: [ReaderStackSection] {
        ReaderCardStack.sections(
            messageCount: thread.messages.count,
            composerAnchorIndex: inlineComposer.flatMap { slot in
                thread.messages.firstIndex { $0.id == slot.anchorMessageID }
            },
            hasComposer: inlineComposer != nil,
            showsReplyPill: replyPill != nil
                && ReplyPillModel.shows(hasInlineReply: inlineComposer != nil, canReply: allowsReply)
        )
    }

    /// The scroll target of a message's section: what N and P and the open land on. The stack is
    /// lazy, so the target is the section's own identity, there before the section is built.
    private func scrollID(ofMessage messageID: String) -> String? {
        thread.messages.firstIndex { $0.id == messageID }.map { ReaderStackSection.message($0).id }
    }

    #if os(macOS)
    /// The whole thread in one card: every message, the inline reply and the reply pill, split
    /// by hairlines (`ReaderCardStack`). Lazy, so a long thread builds (and reads the large
    /// bodies of) only the messages scrolled to; each section's slot is keyed by its message's
    /// offset, so SwiftUI updates the existing WKWebView across conversations instead of
    /// cold-starting a new WebKit reader.
    private func readerCardStack(scrollProxy: ScrollViewProxy) -> some View {
        let sections = stackSections
        return LazyVStack(spacing: 0) {
            ForEach(Array(sections.enumerated()), id: \.element.id) { position, section in
                VStack(spacing: 0) {
                    if position > 0 {
                        ReaderStackDivider()
                    }
                    stackSection(section, scrollProxy: scrollProxy)
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .environment(\.readerStackEdges, ReaderCardStack.edges(at: position, count: sections.count))
                }
                .id(section.id)
            }
        }
        .modifier(ReaderCardStackChrome())
    }
    #endif

    @ViewBuilder
    private func stackSection(_ section: ReaderStackSection, scrollProxy: ScrollViewProxy) -> some View {
        switch section {
        case .message(let index):
            messagePanel(thread.messages[index], scrollProxy: scrollProxy)
        case .composer:
            if let inlineComposer {
                #if os(macOS)
                ReaderStackComposerSection(content: inlineComposer.content)
                #else
                inlineComposer.content
                #endif
            }
        case .replyPill:
            #if os(macOS)
            if let replyPill {
                MacReplyPill(slot: replyPill)
            }
            #else
            EmptyView()
            #endif
        }
    }

    private func messagePanel(_ message: ThreadMessageModel, scrollProxy: ScrollViewProxy) -> some View {
        ConversationMessagePanel(
            message: message,
            displayedBody: translation.displayedBody(for: message),
            isSelected: message.id == selectedMessageID,
            allowsRemoteContent: allowsRemoteContent || !blockRemoteImages,
            allowsReply: message.id == selectedMessageID && allowsReply,
            openComposer: openComposer,
            openAttachment: openAttachment,
            invitationCards: invitationCards(for: message, scrollProxy: scrollProxy),
            menuEntries: messageMenu?.entries(message) ?? [],
            performMenuAction: { action in messageMenu?.perform(action, message) },
            ownAddresses: ownAddresses
        )
    }

    /// Calendar invitation cards for one message; the original message body,
    /// MIME and attachments render unchanged below them.
    private func invitationCards(for message: ThreadMessageModel, scrollProxy: ScrollViewProxy) -> AnyView? {
        guard let invitations else { return nil }
        let messageID = message.id
        return AnyView(ThreadInvitationCards(
            model: invitations,
            messageID: messageID,
            showInCalendar: showInCalendar.map { show in { show($0, messageID) } },
            scrollIntoView: invitationScrollMessageID == messageID
                ? { scrollProxy.scrollTo(ThreadInvitationCards.scrollID(messageID: messageID), anchor: .top) } : nil
        ))
    }

    private var blockedRemoteImageCount: Int {
        thread.messages.reduce(0) { $0 + $1.blockedRemoteImageCount }
    }

    private var readerHorizontalPadding: CGFloat {
        #if os(iOS)
        16
        #else
        PlainpostTokens.Shell.readerColumnPadding
        #endif
    }

    /// The gap between the reader's cards.
    private var readerStackSpacing: CGFloat {
        #if os(iOS)
        16
        #else
        12
        #endif
    }

    private var translationConfiguration: ThreadTranslationConfiguration {
        ThreadTranslationConfiguration(
            targetLanguageID: translationLanguage.id,
            targetLanguageName: translationLanguage.localizedName
        )
    }

    private var translationPreparationID: ThreadTranslationPreparationID {
        ThreadTranslationPreparationID(
            orderedMessageIDs: thread.messages.map(\.id),
            orderedSourceFingerprints: thread.messages.map(\.translationSourceFingerprint),
            targetLanguageID: translationLanguage.id,
            providerID: translationProviderID,
            modelID: translationModelID
        )
    }

    private var subjectHeader: some View {
        ViewThatFits(in: .horizontal) {
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                subjectTitle
                categoryBadge
            }

            VStack(alignment: .leading, spacing: 8) {
                subjectTitle
                categoryBadge
            }
        }
    }

    private var subjectTitle: some View {
        Text(thread.subject)
            .font(PlainpostTokens.Typography.readerSubject)
            .foregroundStyle(PlainpostTokens.Palette.primaryText)
            .lineLimit(2)
            .accessibilityIdentifier("mailbox.reader.subject")
    }

    @ViewBuilder
    private var categoryBadge: some View {
        if !thread.categoryLabel.isEmpty {
            MailCategoryBadge(label: thread.categoryLabel)
        }
    }

    private var allowsReply: Bool {
        sourceVerifiedReplyRecipient != nil
    }

    private var sourceVerifiedReplyRecipient: String? {
        SourceVerifiedReplyTarget.recipient(
            selectedMessageID: selectedMessageID,
            thread: thread
        )
    }

    private var showsAutomatedReplyAdvisory: Bool {
        SourceVerifiedReplyTarget.isLikelyAutomated(
            selectedMessageID: selectedMessageID,
            thread: thread
        )
    }

    private func performSelectedMessageAction(_ action: InboxMailAction) {
        guard let selectedMessageID else {
            return
        }
        performMessageAction(action, selectedMessageID)
    }
}

enum SourceVerifiedReplyTarget {
    static func recipient(for message: ThreadMessageModel) -> String? {
        let replyTo = message.replyTo.map(sanitizedAddress)
        let sender = sanitizedAddress(message.sender)
        return ReplyAddressPolicy.recipient(
            replyTo: replyTo.map { EmailAddress($0) },
            from: EmailAddress(sender)
        )?.rawValue
    }

    static func recipient(selectedMessageID: String?, thread: ThreadDetailModel) -> String? {
        guard thread.categoryLabel != "Notifications",
              let selectedMessageID,
              let message = thread.messages.first(where: { $0.id == selectedMessageID })
        else {
            return nil
        }
        return recipient(for: message)
    }

    static func isLikelyAutomated(selectedMessageID: String?, thread: ThreadDetailModel) -> Bool {
        guard let recipient = recipient(selectedMessageID: selectedMessageID, thread: thread) else {
            return false
        }
        return ReplyAddressPolicy.isLikelyAutomated(EmailAddress(recipient))
    }

    private static func sanitizedAddress(_ address: String) -> String {
        address
            .replacingOccurrences(of: "<", with: "")
            .replacingOccurrences(of: ">", with: "")
            .trimmingCharacters(in: .whitespacesAndNewlines)
    }
}

struct ToolbarIcon: View {
    let symbol: String
    let help: String
    let selected: Bool
    let action: () -> Void

    init(_ symbol: String, _ help: String, selected: Bool = false, action: @escaping () -> Void = {}) {
        self.symbol = symbol
        self.help = help
        self.selected = selected
        self.action = action
    }

    var body: some View {
        Button(action: action) {
            Image(systemName: symbol)
        }
        .foregroundStyle(PlainpostTokens.Palette.secondaryText)
        .frame(width: 30, height: 30)
        .mailGlassButtonStyle()
        .tint(selected ? PlainpostTokens.Palette.accent : nil)
        .help(help)
        .accessibilityLabel(Text(help))
    }
}

/// How a conversation opens, shared by the Mac reader and the iPhone's: every message shows in
/// full (nothing folds), so the open reads the large bodies only of the messages it lands on.
enum ConversationOpenPolicy {
    /// The newest messages whose large bodies the open reads: the iPhone shows the newest first
    /// and the Mac lands on the newest (or the first unread), so these are on screen at once.
    static let newestBodiesReadAtOpen = 3

    /// The messages whose large bodies an open reads (client-runtime C3, P4): the one opened, the
    /// unread ones and the newest `newestBodiesReadAtOpen`. Any other message reads its body
    /// when its section is first built, as the lazy reader scrolls to it (`ThreadMessageBlock`).
    static func bodiesReadAtOpen(of conversation: [MessageSummary], opening messageID: MessageID) -> Set<MessageID> {
        let oldestFirst = conversation.sorted {
            ($0.sentAt ?? .distantPast, $0.id.rawValue) < ($1.sentAt ?? .distantPast, $1.id.rawValue)
        }
        var reads = Set(oldestFirst.filter { $0.id == messageID || !$0.isSeen }.map(\.id))
        reads.formUnion(oldestFirst.suffix(newestBodiesReadAtOpen).map(\.id))
        return reads
    }

    /// Where the Mac reader lands on opening a conversation, oldest first: the message picked
    /// when it isn't the newest (a search result, an older message selected), else the first
    /// unread, else the newest. Nil to stay at the top (one message, or the landing is the
    /// first anyway), where the subject is.
    static func landingMessageID(in messages: [ThreadMessageModel], selectedMessageID: String?) -> String? {
        guard messages.count > 1, let newest = messages.last else { return nil }
        let landing: String
        if let selectedMessageID, selectedMessageID != newest.id, messages.contains(where: { $0.id == selectedMessageID }) {
            landing = selectedMessageID
        } else {
            landing = messages.first(where: \.isUnread)?.id ?? newest.id
        }
        return landing == messages.first?.id ? nil : landing
    }
}

/// One section of the reader's thread (on the Mac, of its single card stack): a message, the
/// inline reply (or its Continue Draft or Auto Draft), or the "Reply to …" pill. On the Mac
/// sections share one card and are split by hairlines.
enum ReaderStackSection: Equatable, Identifiable {
    case message(Int)
    case composer
    case replyPill

    /// A message keeps its offset, so an open card keeps its slot (and its web view) from one
    /// conversation to the next; the reply keeps its own wherever it sits, the scroll target
    /// an opening reply scrolls to.
    var id: String {
        switch self {
        case .message(let index): "message.\(index)"
        case .composer: InlineComposerSlot.scrollID
        case .replyPill: "reply-pill"
        }
    }
}

/// Where a section sits in the card stack: the first rounds its top corners, the last its
/// bottom ones, so a fill inside (hover, focus, the reply's surface) follows the card.
struct ReaderStackEdges: Equatable {
    var top: Bool
    var bottom: Bool

    static let all = ReaderStackEdges(top: true, bottom: true)
}

/// How the reader stacks a conversation (on the Mac, into one card).
enum ReaderCardStack {
    /// The conversation's messages in order, the inline reply right after the message it
    /// answers (last when that message isn't shown), then the reply pill, which only shows while
    /// no reply is open (`ReplyPillModel.shows`).
    static func sections(
        messageCount: Int,
        composerAnchorIndex: Int?,
        hasComposer: Bool,
        showsReplyPill: Bool
    ) -> [ReaderStackSection] {
        var sections: [ReaderStackSection] = []
        var placedComposer = false
        for index in 0..<messageCount {
            sections.append(.message(index))
            if hasComposer, composerAnchorIndex == index {
                sections.append(.composer)
                placedComposer = true
            }
        }
        if hasComposer && !placedComposer { sections.append(.composer) }
        if showsReplyPill { sections.append(.replyPill) }
        return sections
    }

    static func edges(at position: Int, count: Int) -> ReaderStackEdges {
        ReaderStackEdges(top: position == 0, bottom: position == count - 1)
    }
}

/// One message of the reader's thread, always in full: its header (who sent it over "to …",
/// the date, reply and "…") and its body. The sender's name and avatar open their contact card
/// (`MessagePeopleActions.showContact`); "to …" opens everyone on the message (on the Mac a
/// popover of `MessagePeopleList`).
struct ConversationMessagePanel: View {
    let message: ThreadMessageModel
    let displayedBody: RenderedEmailBody
    let isSelected: Bool
    let allowsRemoteContent: Bool
    let allowsReply: Bool
    let openComposer: () -> Void
    let openAttachment: (MailAttachment) async -> Void
    let invitationCards: AnyView?
    /// This message's "…" entries; no menu shows while it has none.
    let menuEntries: [MessageMenuEntry]
    let performMenuAction: @MainActor (MessageMenuAction) -> Void
    /// The user's addresses: recipients among them read "Me".
    let ownAddresses: Set<String>
    @Environment(\.messagePeopleActions) private var people
    /// "to …" opened into the People popover.
    @State private var showsPeople = false

    /// The header's avatar, and the gap after it: the body starts on the sender's name.
    static let avatarSize: CGFloat = PlainpostTokens.Shell.readerAvatarSize
    static let avatarSpacing: CGFloat = PlainpostTokens.Shell.readerAvatarSpacing
    /// Where the body starts inside the card: on the sender's name.
    static let bodyIndent: CGFloat = avatarSize + avatarSpacing

    init(
        message: ThreadMessageModel,
        displayedBody: RenderedEmailBody? = nil,
        isSelected: Bool,
        allowsRemoteContent: Bool,
        allowsReply: Bool,
        openComposer: @escaping () -> Void,
        openAttachment: @escaping (MailAttachment) async -> Void = { _ in },
        invitationCards: AnyView? = nil,
        menuEntries: [MessageMenuEntry] = [],
        performMenuAction: @escaping @MainActor (MessageMenuAction) -> Void = { _ in },
        ownAddresses: Set<String> = []
    ) {
        self.message = message
        self.displayedBody = displayedBody ?? message.renderedBodySnapshot
        self.invitationCards = invitationCards
        self.menuEntries = menuEntries
        self.performMenuAction = performMenuAction
        self.ownAddresses = ownAddresses
        self.isSelected = isSelected
        self.allowsRemoteContent = allowsRemoteContent
        self.allowsReply = allowsReply
        self.openComposer = openComposer
        self.openAttachment = openAttachment
    }

    private var senderName: String {
        MailSenderIdentity(sender: message.sender, displayName: message.senderDisplayName).displayName
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            header

            #if os(macOS)
            Spacer().frame(height: 16)
            #else
            Divider()
                .padding(.vertical, 12)
            #endif

            VStack(alignment: .leading, spacing: 0) {
                if let invitationCards {
                    invitationCards.padding(.bottom, 12)
                }

                ThreadMessageBlock(
                    message: message,
                    displayedBody: displayedBody,
                    allowsRemoteContent: allowsRemoteContent,
                    openAttachment: openAttachment
                )
            }
            #if os(macOS)
            // The body starts on the sender's name, past the avatar, as Superhuman's does.
            .padding(.leading, Self.bodyIndent)
            #endif
        }
        #if os(macOS)
        .padding(PlainpostTokens.Shell.readerCardPadding)
        #else
        .padding(14)
        .plainpostSurface(.panel)
        #endif
        .readerPanelLayoutProbe("reader-message-panel")
    }

    /// The sender's card, from the name or the avatar; nil where the reader's host shows none.
    private var openSenderContact: (() -> Void)? {
        guard let showContact = people.showContact else { return nil }
        let contact = MessageRecipients(message: message, ownAddresses: ownAddresses).senderContact
        return { showContact(contact) }
    }

    #if os(macOS)
    /// Who sent it over "to Me", then the same quiet reply and "…" on every message and the
    /// date. The name and the avatar open the sender's contact card in the Contact pane; "to …"
    /// opens the People popover on itself.
    private var header: some View {
        let recipients = MessageRecipients(message: message, ownAddresses: ownAddresses)
        // The avatar, reply, "…" and date centre on the line between the name and "to …".
        return HStack(alignment: .messageHeaderNameLine, spacing: 8) {
            HStack(alignment: .messageHeaderNameLine, spacing: Self.avatarSpacing) {
                Button { openSenderContact?() } label: {
                    MailSenderAvatar(
                        sender: message.sender,
                        displayName: message.senderDisplayName,
                        size: Self.avatarSize,
                        // The contact column's pale tint, the letter in the hue: one avatar style app-wide.
                        style: .tinted
                    )
                }
                .buttonStyle(.plain)
                .help(MessagePeopleCopy.nameHint)
                // VoiceOver has the name's button for the same card.
                .accessibilityHidden(true)

                // Sibling buttons, not one inside another: the name opens the sender's card, the
                // line under it everyone on the message.
                VStack(alignment: .leading, spacing: 1) {
                    Button { openSenderContact?() } label: {
                        Text(senderName)
                            .font(PlainpostTokens.Typography.headline)
                            .foregroundStyle(PlainpostTokens.Palette.primaryText)
                            .lineLimit(1)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .help(MessagePeopleCopy.nameHint)
                    .accessibilityHint(MessagePeopleCopy.nameHint)
                    .accessibilityIdentifier("conversation.message.sender")
                    // With no line under the name, everything centres on the name itself.
                    .alignmentGuide(.messageHeaderNameLine) {
                        recipients.summary == nil ? $0[VerticalAlignment.center] : $0[.bottom]
                    }
                    if let summary = recipients.summary {
                        Button { showsPeople = true } label: {
                            Text(summary)
                                .font(PlainpostTokens.Typography.footnote)
                                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                                .lineLimit(1)
                                .truncationMode(.tail)
                                .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .help(MessagePeopleCopy.recipientsHint)
                        .accessibilityHint(MessagePeopleCopy.recipientsHint)
                        .accessibilityIdentifier("conversation.message.recipients-summary")
                        .popover(isPresented: $showsPeople, arrowEdge: .bottom) {
                            MessagePeopleList(recipients: recipients, open: { contact in
                                showsPeople = false
                                people.showContact?(contact)
                            })
                        }
                    }
                }
                .frame(minWidth: 0, alignment: .leading)
                .layoutPriority(1)

                Spacer(minLength: 8)
            }

            // Reply and "…" sit before the date, so the date ends on the card's trailing edge:
            // one right-aligned time column down the thread (r9, r11).
            HStack(spacing: 4) {
                replyControl
                if !menuEntries.isEmpty {
                    MessageActionsMenu(messageID: message.id, entries: menuEntries, perform: performMenuAction)
                        .equatable()
                }
            }
            .fixedSize()

            // "Today 00:52": the long form on hover.
            let date = message.threadDateLabel()
            if !date.isEmpty {
                Text(date)
                    .font(PlainpostTokens.Typography.footnote)
                    .monospacedDigit()
                    .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                    .lineLimit(1)
                    .fixedSize()
                    .padding(.leading, 4)
                    .help(message.fullDateLabel)
                    .accessibilityHidden(true)
            }
        }
    }

    /// Reply to this message: its menu's Reply, so every card replies to its own message.
    @ViewBuilder
    private var replyControl: some View {
        if let reply = menuEntries.first(where: { $0.action == .reply }) {
            Button { performMenuAction(.reply) } label: {
                PlainpostIconGlyph(systemImage: "arrowshape.turn.up.left")
            }
            .buttonStyle(.plain)
            .plainpostIconControl(.tile)
            .disabled(!reply.isEnabled)
            .help(reply.disabledReason ?? "Reply")
            .accessibilityLabel("Reply")
            .accessibilityIdentifier("conversation.message.reply.\(message.id)")
        } else if allowsReply {
            Button(action: openComposer) {
                PlainpostIconGlyph(systemImage: "arrowshape.turn.up.left")
            }
            .buttonStyle(.plain)
            .plainpostIconControl(.tile)
            .help("Reply")
            .accessibilityLabel("Reply")
            .accessibilityIdentifier("conversation.message.reply.\(message.id)")
        }
    }
    #else
    /// The iPad's panel header (the iPhone reads conversations in `MobileThreadReader`): the
    /// sender, whose name opens their card, then the date, reply and "…".
    private var header: some View {
        HStack(alignment: .center, spacing: 8) {
            MailSenderAvatar(sender: message.sender, displayName: message.senderDisplayName, size: 34)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                Button { openSenderContact?() } label: {
                    Text(senderName).font(.headline).lineLimit(1)
                }
                .buttonStyle(.plain)
                .accessibilityHint(MessagePeopleCopy.nameHint)
                .accessibilityIdentifier("conversation.message.sender")
                Text(MailSenderDisplay.address(message.sender))
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
                    .truncationMode(.middle)
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            if !message.dateLabel.isEmpty {
                Text(message.dateLabel).font(.caption).foregroundStyle(.secondary).fixedSize()
            }
            if allowsReply {
                ToolbarIcon("arrowshape.turn.up.left", "Reply", action: openComposer)
            }
            if !menuEntries.isEmpty {
                MessageActionsMenu(messageID: message.id, entries: menuEntries, perform: performMenuAction)
                    .equatable()
            }
        }
    }
    #endif
}

#if os(macOS)
extension EnvironmentValues {
    /// Set on each section of the reader's card stack (`ReaderCardStack`): which of the card's
    /// rounded edges it touches. Nil outside the stack, where a reply card draws its own card.
    @Entry var readerStackEdges: ReaderStackEdges? = nil
}

extension ReaderStackEdges {
    /// The section's outline: the card's corners where it touches the card's top or bottom.
    var shape: UnevenRoundedRectangle {
        let radius = PlainpostTokens.Radius.card
        return UnevenRoundedRectangle(
            topLeadingRadius: top ? radius : 0, bottomLeadingRadius: bottom ? radius : 0,
            bottomTrailingRadius: bottom ? radius : 0, topTrailingRadius: top ? radius : 0,
            style: .continuous
        )
    }
}

/// The reader's one card around the thread: the card surface, its 1 pt stroke and soft shadow.
/// The shadow sits on the card's shape only, never on the web views inside it.
struct ReaderCardStackChrome: ViewModifier {
    func body(content: Content) -> some View {
        content
            .plainpostSurface(.card)
            .readerPanelLayoutProbe("reader-card-stack")
    }
}

/// The 1 pt hairline between two sections of the card stack.
struct ReaderStackDivider: View {
    var body: some View {
        Rectangle()
            .fill(PlainpostTokens.Palette.stackDivider)
            .frame(height: 1)
            .accessibilityHidden(true)
    }
}

/// The inline reply (or its Continue Draft or Auto Draft) as the stack's section: clipped to the
/// card's corners where it ends the card. It draws no card of its own here (`readerStackEdges`).
/// No accent rule down its edge: on the card's border it read as a clipped border in r5 and r6
/// (all three r6 reviewers); the header's semibold "Draft" already marks the reply as the user's.
struct ReaderStackComposerSection: View {
    let content: AnyView
    @Environment(\.readerStackEdges) private var edges

    var body: some View {
        content
            .clipShape((edges ?? .all).shape)
            .readerPanelLayoutProbe("reader-stack-reply")
    }
}

#endif

struct RemoteImagesBanner: View {
    let blockedCount: Int
    let imagesLoaded: Bool
    let isDismissed: Bool
    let showImages: () -> Void
    let dismiss: () -> Void

    init(
        blockedCount: Int = 1,
        imagesLoaded: Bool = false,
        isDismissed: Bool = false,
        showImages: @escaping () -> Void = {},
        dismiss: @escaping () -> Void = {}
    ) {
        self.blockedCount = blockedCount
        self.imagesLoaded = imagesLoaded
        self.isDismissed = isDismissed
        self.showImages = showImages
        self.dismiss = dismiss
    }

    /// The Mac drops the ✕ once images load (the line clears with the next message); the iPhone's
    /// reader keeps it, so "Remote images loaded." can be put away.
    static func offersDismiss(imagesLoaded: Bool) -> Bool {
        #if os(iOS)
        true
        #else
        !imagesLoaded
        #endif
    }

    var body: some View {
        Group {
            if isDismissed {
                Color.clear
                    .accessibilityHidden(true)
            } else {
                // One notice on both apps: the Mac keeps its buttons on the text's row, the
                // iPhone's narrower reader puts Show images under the words.
                PlainpostNotice(
                    imagesLoaded ? .info : .neutral,
                    message: statusText,
                    systemImage: imagesLoaded ? "checkmark.circle.fill" : "photo",
                    actionsPlacement: Self.actionsPlacement,
                    dismiss: Self.offersDismiss(imagesLoaded: imagesLoaded) ? dismiss : nil,
                    dismissLabel: "Dismiss remote image warning"
                ) {
                    if !imagesLoaded {
                        Button("Show images", action: showImages)
                            .buttonStyle(.plainpost(.secondary, size: .small))
                            .accessibilityHint("Loads remote images for this message.")
                    }
                }
            }
        }
        .frame(minHeight: 44)
    }

    #if os(macOS)
    private static let actionsPlacement: PlainpostNoticeActionsPlacement = .trailing
    #else
    private static let actionsPlacement: PlainpostNoticeActionsPlacement = .below
    #endif

    private var statusText: String {
        if imagesLoaded {
            return blockedCount == 1 ? "Remote image loaded." : "\(blockedCount) remote images loaded."
        }
        return blockedCount == 1
            ? "1 remote image blocked to protect your privacy."
            : "\(blockedCount) remote images blocked to protect your privacy."
    }
}

private struct InlineImageTaskID: Equatable {
    let messageID: String
    let html: String
}

/// Reads the image parts a message's HTML names by `cid:`, and downloads the ones its account's sync left for
/// later (issue #60: an inline image over 1 MiB arrives when its message is opened).
struct InlineImagePartsLoader {
    let load: @MainActor (String) -> [InlineImagePart]
    /// Downloads the message's waiting inline images; true when `load` is worth calling again.
    var download: @MainActor (String) async -> Bool = { _ in false }

    init(load: @escaping @MainActor (String) -> [InlineImagePart],
         download: @escaping @MainActor (String) async -> Bool = { _ in false }) {
        self.load = load
        self.download = download
    }

    @MainActor
    init(_ session: MailSession) {
        self.init(load: session.loadInlineImages, download: session.downloadInlineImages)
    }

    /// Shows `html` with its `cid:` images: `show` gets the body with the images this device holds, a grey box
    /// where one waits for its download; then, once the waiting ones arrived, the body with them too. `show` is
    /// not called when nothing resolves, and never after the task is cancelled.
    @MainActor
    func resolve(html: String, messageID: String, show: @MainActor (String) -> Void) async {
        guard InlineImageResolver.references(in: html) else { return }
        var parts = load(messageID)
        var shown = html
        for pass in 0 ..< 2 {
            guard !parts.isEmpty else { return }
            let resolved = await Task.detached(priority: .userInitiated) { [parts] in
                InlineImageResolver.resolve(html: html, parts: parts)
            }.value
            guard !Task.isCancelled else { return }
            if resolved != shown {
                shown = resolved
                show(resolved)
            }
            guard pass == 0, parts.contains(where: \.isPending), await download(messageID), !Task.isCancelled else { return }
            parts = load(messageID)
        }
    }
}

/// Reads the large body a message's open left unread, once the reader scrolls to the message (client-runtime C3,
/// P4): the session swaps the whole message into the shown conversation. Both apps' readers set it.
struct MessageBodyLoader {
    let load: @MainActor (String) async -> Void

    init(load: @escaping @MainActor (String) async -> Void = { _ in }) {
        self.load = load
    }

    @MainActor
    init(_ session: MailSession) {
        self.init(load: { [weak session] in await session?.inboxSnapshot.loadBody(ofMessage: $0) })
    }
}

private struct MessageBodyLoaderKey: EnvironmentKey {
    static let defaultValue = MessageBodyLoader()
}

private struct InlineImagePartsKey: EnvironmentKey {
    static let defaultValue = InlineImagePartsLoader(load: { _ in [] })
}

extension EnvironmentValues {
    var inlineImageParts: InlineImagePartsLoader {
        get { self[InlineImagePartsKey.self] }
        set { self[InlineImagePartsKey.self] = newValue }
    }

    var messageBodyLoader: MessageBodyLoader {
        get { self[MessageBodyLoaderKey.self] }
        set { self[MessageBodyLoaderKey.self] = newValue }
    }
}

/// What a message block's body tasks run for: the message, and whether its large body has arrived.
struct MessageBodyTaskID: Equatable {
    let messageID: String
    let awaitsBody: Bool

    init(_ message: ThreadMessageModel) {
        messageID = message.id
        awaitsBody = message.awaitsBody
    }
}

struct ThreadMessageBlock: View {
    let message: ThreadMessageModel
    let displayedBody: RenderedEmailBody
    let allowsRemoteContent: Bool
    let openAttachment: (MailAttachment) async -> Void
    /// The plain-text body's font. The iPhone conversation passes a text style so the body
    /// follows Dynamic Type; everywhere else keeps the reader body's fixed 15 pt.
    let plainTextFont: Font
    /// Folds the quoted history under an HTML reply behind "…", as the iPhone conversation
    /// does for plain text.
    let foldsQuotedHistory: Bool
    @State private var htmlContentHeight: CGFloat = 180
    @State private var deferredRenderedBody: RenderedEmailBody?
    /// The HTML with its `cid:` images swapped for the message's own parts.
    @State private var inlineResolved: (source: String, html: String)?
    @Environment(\.colorScheme) private var colorScheme
    @Environment(\.inlineImageParts) private var inlineImageParts
    @Environment(\.messageBodyLoader) private var messageBodyLoader

    init(
        message: ThreadMessageModel,
        displayedBody: RenderedEmailBody? = nil,
        allowsRemoteContent: Bool = false,
        openAttachment: @escaping (MailAttachment) async -> Void = { _ in },
        plainTextFont: Font = PlainpostTokens.Typography.readerBody,
        foldsQuotedHistory: Bool = false
    ) {
        self.message = message
        self.displayedBody = displayedBody ?? message.renderedBodySnapshot
        self.allowsRemoteContent = allowsRemoteContent
        self.openAttachment = openAttachment
        self.plainTextFont = plainTextFont
        self.foldsQuotedHistory = foldsQuotedHistory
        // A message rendered before shows its HTML, at its last height, on the first frame.
        _deferredRenderedBody = State(initialValue: Self.cachedRenderedBody(for: message))
        _htmlContentHeight = State(initialValue: HTMLMessageHeightCache.height(for: message.id) ?? 180)
    }

    /// The Mac reads at the reader body's 1.5 line height (`readerBodyLineSpacing`); the
    /// iPhone keeps its looser 6 pt under Dynamic Type.
    /// What the reader shows for a message with nothing in its body (both apps).
    static let emptyBodyNotice = "This message has no text."

    #if os(macOS)
    static let plainTextLineSpacing = PlainpostTokens.Typography.readerBodyLineSpacing
    #else
    static let plainTextLineSpacing: CGFloat = 6
    #endif

    private static func cachedRenderedBody(for message: ThreadMessageModel) -> RenderedEmailBody? {
        message.deferredBody.flatMap {
            DeferredEmailBodyRenderStore.shared.cachedBody(messageID: message.id, input: $0)
        }
    }

    @ViewBuilder
    var body: some View {
        Group {
            if message.awaitsBody {
                // A message the open didn't land on reads its large body now that it shows.
                ProgressView()
                    .frame(maxWidth: .infinity, minHeight: 80)
                    .accessibilityLabel("Loading message")
                    .accessibilityIdentifier("mailbox.reader.bodyLoading")
            } else if bodyIsReady, !resolvedDisplayedBody.hasVisibleContent {
                // A subject-only message: say so rather than draw an empty card.
                noTextLine
            } else if resolvedDisplayedBody.kind == .html,
               let html = resolvedDisplayedBody.safeHTML {
                // A page that renders nothing (its only content hidden by the sender's own
                // stylesheet, or a tracking pixel) reports height 0: the notice stands in for the
                // card, and the page stays loaded, unseen, so a wider reader that shows it again
                // brings the card back.
                let rendersNothing = htmlContentHeight == 0
                if rendersNothing { noTextLine }
                HTMLMessageView(
                    html: inlineResolved?.source == html ? inlineResolved?.html ?? html : html,
                    allowsRemoteContent: allowsRemoteContent,
                    foldsQuotedHistory: foldsQuotedHistory,
                    contentHeight: $htmlContentHeight
                )
                .task(id: InlineImageTaskID(messageID: message.id, html: html)) {
                    await inlineImageParts.resolve(html: html, messageID: message.id) { resolved in
                        inlineResolved = (html, resolved)
                    }
                }
                .frame(maxWidth: .infinity)
                .frame(height: htmlContentHeight)
                .background(PlainpostTokens.Palette.canvas)
                .clipShape(RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control))
                .overlay {
                    if !rendersNothing {
                        RoundedRectangle(cornerRadius: PlainpostTokens.Radius.control).stroke(PlainpostTokens.Palette.strongHairline)
                    }
                }
                .opacity(rendersNothing ? 0 : 1)
                .accessibilityHidden(rendersNothing)
                .onChange(of: message.id) {
                    htmlContentHeight = HTMLMessageHeightCache.height(for: message.id) ?? 180
                }
                .onChange(of: htmlContentHeight) { _, height in
                    HTMLMessageHeightCache.record(height, for: message.id)
                }
            } else {
                Text(resolvedDisplayedBody.safeText)
                    .font(plainTextFont)
                    .lineSpacing(Self.plainTextLineSpacing)
                    .foregroundStyle(PlainpostTokens.Palette.primaryText)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            if case let files = MailAttachment.files(message.attachments), !files.isEmpty {
                AttachmentPreviewGrid(
                    attachments: files,
                    loadsPreviews: bodyIsReady,
                    openAttachment: openAttachment
                )
                .padding(.top, 4)
            }
        }
        .task(id: MessageBodyTaskID(message)) {
            if message.awaitsBody {
                deferredRenderedBody = nil
                await messageBodyLoader.load(message.id)
                return
            }
            guard let deferredBody = message.deferredBody else {
                deferredRenderedBody = nil
                return
            }
            if let cached = Self.cachedRenderedBody(for: message) {
                deferredRenderedBody = cached
                return
            }
            deferredRenderedBody = nil
            let started = ContinuousClock.now
            let renderedBody = await DeferredEmailBodyRenderStore.shared.render(
                messageID: message.id,
                input: deferredBody
            )
            notificationOpenLogger.notice("reader_body_rendered html=\(renderedBody.kind == .html, privacy: .public) elapsed=\(started.duration(to: .now).formatted(.units(allowed: [.milliseconds])), privacy: .public)")
            guard !Task.isCancelled else {
                return
            }
            deferredRenderedBody = renderedBody
        }
    }

    /// "This message has no text.", unless the message's files are its content.
    @ViewBuilder
    private var noTextLine: some View {
        if MailAttachment.files(message.attachments).isEmpty {
            Text(Self.emptyBodyNotice)
                .font(plainTextFont)
                .foregroundStyle(PlainpostTokens.Palette.secondaryText)
                .frame(maxWidth: .infinity, alignment: .leading)
                .accessibilityIdentifier("mailbox.reader.emptyBody")
        }
    }

    /// The body has rendered, so attachment thumbnails may start loading behind it.
    private var bodyIsReady: Bool {
        !message.awaitsBody && (message.deferredBody == nil || deferredRenderedBody != nil)
    }

    private var resolvedDisplayedBody: RenderedEmailBody {
        let candidate = displayedBody == message.renderedBodySnapshot
            ? deferredRenderedBody ?? displayedBody
            : displayedBody
        return Self.bodyOnlyReplacement(
            for: message,
            displayedBody: candidate
        )
    }

    static func bodyOnlyReplacement(
        for message: ThreadMessageModel,
        displayedBody: RenderedEmailBody
    ) -> RenderedEmailBody {
        RenderedEmailBody(
            kind: displayedBody.kind,
            safeText: displayedBody.safeText,
            safeHTML: displayedBody.safeHTML,
            blockedRemoteImageURLs: message.blockedRemoteImageURLs
        )
    }
}

enum AISummaryMarkdown {
    static func attributedString(from source: String) -> AttributedString {
        let options = AttributedString.MarkdownParsingOptions(
            interpretedSyntax: .inlineOnlyPreservingWhitespace
        )
        return (try? AttributedString(markdown: source, options: options))
            ?? AttributedString(source)
    }
}

private extension View {
    @ViewBuilder
    func readerPanelLayoutProbe(_ identifier: String) -> some View {
#if DEBUG && os(macOS)
        background(ReaderPanelLayoutProbe(identifier: identifier))
#else
        self
#endif
    }
}

#if DEBUG && os(macOS)
private struct ReaderPanelLayoutProbe: NSViewRepresentable {
    let identifier: String

    func makeNSView(context _: Context) -> NSView {
        let view = ReaderPanelLayoutProbeView()
        view.identifier = NSUserInterfaceItemIdentifier(identifier)
        view.setAccessibilityIdentifier(identifier)
        return view
    }

    func updateNSView(_ view: NSView, context _: Context) {
        view.identifier = NSUserInterfaceItemIdentifier(identifier)
        view.setAccessibilityIdentifier(identifier)
    }
}

private final class ReaderPanelLayoutProbeView: NSView {
    override func hitTest(_ point: NSPoint) -> NSView? {
        nil
    }
}
#endif

/// The reply area's note when replying won't reach anyone: an automated sender, or a message
/// with no usable reply address. One notice on both apps.
enum ReplyAreaNotice: Equatable {
    case automatedSender
    case replyUnavailable

    var message: String {
        switch self {
        case .automatedSender: "This automated sender may not monitor replies."
        case .replyUnavailable: "Reply is unavailable because this message has no usable reply address."
        }
    }
}

struct ReplyAreaNoticeView: View {
    let notice: ReplyAreaNotice

    var body: some View {
        PlainpostNotice(.neutral, message: notice.message, systemImage: "bell.badge")
    }
}
