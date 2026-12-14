#if os(iOS)
import PlainpostCore
import SwiftUI

/// A message the agent showed, open over the Ask Mail chat on iPhone.
///
/// - The chat stays as it was underneath: same height, same text, same running answer.
/// - Flag, Mark as Unread, Move, Archive and Delete act here.
/// - Reply, Reply All and Forward close this first, then Compose opens over the chat.
/// - Show in Mailbox leaves the chat for the mailbox on purpose.
/// - Block and Snooze open over it, and their toasts show on it.
struct MobileSourceReaderSheet: View {
    @StateObject private var reader: SourceReaderModel
    let session: MailSession
    @AppStorage(PlainpostPrivacyPreference.blockRemoteImagesKey) private var blockRemoteImages = true
    @State private var allowsRemoteContent = false
    @State private var details: MessageDetails?

    init(reader: @autoclosure @escaping () -> SourceReaderModel, session: MailSession) {
        _reader = StateObject(wrappedValue: reader())
        self.session = session
    }

    /// Keeps toasts above the reader's bottom bar.
    static let noticeBottomInset: CGFloat = 64

    private var loadsRemoteContent: Bool { allowsRemoteContent || !blockRemoteImages }
    private var messageID: String { reader.source.messageID }
    private var removal: InboxMailAction { session.removalAction(forMessageID: messageID) }
    private var thread: ThreadDetailModel? {
        if case let .thread(thread) = reader.content { thread } else { nil }
    }
    private var title: String {
        guard let count = thread?.messages.count, count > 1 else { return "" }
        return "\(count) Messages"
    }
    private var failureIsPresented: Binding<Bool> {
        Binding(get: { reader.failure != nil }, set: { if !$0 { reader.clearFailure() } })
    }

    var body: some View {
        PlainpostSheet(
            title, close: .closeLeading, closeIdentifier: "ask-mail.source-reader.close",
            detents: [.large], dragIndicator: .visible, onClose: { reader.close() }
        ) {
            content
                .environment(\.inlineImageParts, InlineImagePartsLoader(session))
                .environment(\.messageBodyLoader, MessageBodyLoader(session))
                .environment(\.attachmentPreviewLoader, AttachmentPreviewLoader(load: session.loadAttachmentPreview))
                .environment(\.attachmentOpenState, session.attachmentState)
                .navigationDestination(item: $details) { MessageDetailsList(details: $0) }
        } toolbar: {
            toolbar
        }
        .task { await reader.load() }
        // The top of the stack: Block, Snooze and their toasts open here.
        .modifier(MobileMailActionPresenting(
            session: session, blockSender: session.blockSender, isTopmost: true, noticeBottomInset: Self.noticeBottomInset
        ))
        .alert(reader.failure ?? "", isPresented: failureIsPresented) {
            Button("OK") { reader.clearFailure() }
        }
    }

    @ViewBuilder private var content: some View {
        switch reader.content {
        case .loading:
            ProgressView()
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .accessibilityLabel("Loading message")
        case .unavailable:
            EmptyState("This message is no longer available", systemImage: "envelope",
                       message: "It may have been deleted or moved.", tint: MailEmptyStateTint.neutral)
                .accessibilityIdentifier("ask-mail.source-reader.unavailable")
        case let .thread(thread):
            let blocked = Set(thread.messages.flatMap(\.blockedRemoteImageURLs)).count
            MobileThreadReader(
                thread: thread,
                displayedBody: { $0.renderedBodySnapshot },
                allowsRemoteContent: loadsRemoteContent,
                openAttachment: session.openAttachment,
                ownAddresses: session.menuOwnAddresses,
                messageMenu: MessageMenuProvider(
                    entries: { session.messageMenuEntries(for: $0, shownIn: shownIn($0)) },
                    perform: { action, message in
                        session.performMenuAction(
                            action, on: message, shownIn: shownIn(message),
                            // Every reply, Quick Reply and Send Again included, closes this
                            // reader first, then opens over the chat on this conversation.
                            host: MessageMenuHost(compose: { reader.compose($0) }, showDetails: { details = $0 },
                                                  quickReplyComposes: true)
                        )
                    }
                )
            ) {
                if let code = thread.verificationCode {
                    VerificationCodeBanner(code: code)
                        .id(code)
                }
                if blocked > 0, !loadsRemoteContent {
                    RemoteImagesBanner(blockedCount: blocked, showImages: { allowsRemoteContent = true })
                }
            }
            // The headers' people, as in the conversation; a card's conversations don't open
            // from here (Show in Mailbox does).
            .mobileMessagePeople(session: session, open: nil) { person in
                session.unsubscribeSender(for: person).map { _ in { session.beginUnsubscribe(for: person) } }
            }
        }
    }

    @ToolbarContentBuilder private var toolbar: some ToolbarContent {
        ToolbarItem(placement: .primaryAction) {
            Button("Show in Mailbox") { reader.showInMailbox() }
                .disabled(!reader.source.isAvailable)
                .accessibilityIdentifier("ask-mail.source-reader.show-in-mailbox")
        }
        if thread != nil {
            ToolbarItemGroup(placement: .bottomBar) {
                Button { act(removal) } label: {
                    Label(MailRemovalPolicy.title(for: removal), systemImage: MailRemovalPolicy.systemImage(for: removal))
                }
                .disabled(!reader.allowsMutations)
                .accessibilityIdentifier("ask-mail.source-reader.remove")
                MobileSourceReaderMoreMenu(
                    isFlagged: reader.isFlagged,
                    isUnread: reader.isUnread,
                    allowsMutations: reader.allowsMutations,
                    moveFolders: session.moveDestinations(forMessageID: messageID, excluding: reader.source.mailboxPath).map {
                        MobileSourceReaderMoveFolder(
                            path: $0.path,
                            name: $0.name,
                            systemImage: MailboxFolder.systemImage(for: $0.role)
                        )
                    },
                    perform: act
                )
                .equatable()
                MobileSourceReaderReplyMenu(
                    allowsMutations: reader.allowsMutations,
                    offersReplyAll: session.offersReplyAll(toMessageID: messageID, in: thread),
                    reply: { reader.compose(.reply(messageID: messageID)) },
                    replyAll: { reader.compose(.replyAll(messageID: messageID)) },
                    forward: { reader.compose(.forward(messageID: messageID)) }
                )
                .equatable()
            }
        }
    }

    /// The message the chat cited is shown from its folder; another message of the thread is
    /// filed where it is, which the session looks up.
    private func shownIn(_ message: ThreadMessageModel) -> String? {
        message.id == messageID ? reader.source.mailboxPath : nil
    }

    private func act(_ action: InboxMailAction) {
        Task { await reader.perform(action) }
    }
}

private struct MobileSourceReaderMoveFolder: Equatable, Identifiable {
    let path: String
    let name: String
    let systemImage: String

    var id: String { path }
}

private struct MobileSourceReaderMoreMenu: View, Equatable {
    let isFlagged: Bool
    let isUnread: Bool
    let allowsMutations: Bool
    let moveFolders: [MobileSourceReaderMoveFolder]
    let perform: (InboxMailAction) -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.isFlagged == rhs.isFlagged
            && lhs.isUnread == rhs.isUnread
            && lhs.allowsMutations == rhs.allowsMutations
            && lhs.moveFolders == rhs.moveFolders
    }

    var body: some View {
        Menu {
            Button(isFlagged ? "Unstar" : "Star", systemImage: isFlagged ? "star.slash" : "star") {
                perform(isFlagged ? .unflag : .flag)
            }
            Button(isUnread ? "Mark as Read" : "Mark as Unread",
                   systemImage: isUnread ? "envelope.open" : "envelope.badge") {
                perform(isUnread ? .markRead : .markUnread)
            }
            // A menu, not the Move sheet: a third sheet can't open over two.
            Menu("Move to…", systemImage: "folder") {
                ForEach(moveFolders) { folder in
                    Button(folder.name, systemImage: folder.systemImage) { perform(.move(to: folder.path)) }
                }
            }
        } label: {
            Label("More", systemImage: "ellipsis.circle")
        }
        .disabled(!allowsMutations)
        .accessibilityIdentifier("ask-mail.source-reader.more")
    }
}

private struct MobileSourceReaderReplyMenu: View, Equatable {
    let allowsMutations: Bool
    let offersReplyAll: Bool
    let reply: () -> Void
    let replyAll: () -> Void
    let forward: () -> Void

    nonisolated static func == (lhs: Self, rhs: Self) -> Bool {
        lhs.allowsMutations == rhs.allowsMutations && lhs.offersReplyAll == rhs.offersReplyAll
    }

    var body: some View {
        Menu {
            Group {
                Button("Reply", systemImage: "arrowshape.turn.up.left", action: reply)
                    .accessibilityIdentifier("ask-mail.source-reader.reply-menu.reply")
                if offersReplyAll {
                    Button("Reply All", systemImage: "arrowshape.turn.up.left.2", action: replyAll)
                        .accessibilityIdentifier("ask-mail.source-reader.reply-menu.reply-all")
                }
                Button("Forward", systemImage: "arrowshape.turn.up.right", action: forward)
                    .accessibilityIdentifier("ask-mail.source-reader.reply-menu.forward")
            }
            .disabled(!allowsMutations)
        } label: {
            Label("Reply", systemImage: "arrowshape.turn.up.left")
        }
        .accessibilityIdentifier("ask-mail.source-reader.reply")
    }
}
#endif
