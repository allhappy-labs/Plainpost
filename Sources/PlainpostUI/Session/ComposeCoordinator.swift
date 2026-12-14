import Combine
import Foundation
import PlainpostCore

/// What a platform asks the composer to show.
enum ComposeRequest: Equatable {
    case new
    case reply(messageID: String)
    case replyAll(messageID: String)
    /// Forwards the message with its quoted body and original files.
    case forward(messageID: String)
    /// Send Again: a sent message's recipients, subject, body and files as a new draft.
    case sendAgain(messageID: String)
    /// A reply whose AI-written body is already known (Ask Mail's draft block).
    case aiDraftReply(messageID: String, bodyMarkdown: String, recipient: String)
    /// Reply All with an AI-written body already known (↩ on an Auto Draft).
    case aiDraftReplyAll(messageID: String, bodyMarkdown: String)
    /// A reply to the message with a template applied (the message menu's Quick Reply).
    case quickReply(messageID: String, templateID: String)
    /// Draft Reply with AI: a reply to the conversation's newest message sent to the user, whose
    /// composer starts Draft reply as it opens. `messageID` is any message of the conversation.
    case replyDraftingWithAI(messageID: String)
    case restore(ComposerRestoreSnapshot)
    /// A `mailto:` link opened with Plainpost as the default mail app: a new draft with its
    /// recipients, subject and body, from the default account.
    case mailto(MailtoLink)
    case undoLatestSend
    case restoreFailedSend
    /// Continue Draft on a draft the server holds for the conversation (another device's or app's): the reply
    /// it was, under the message it answers, taking its server copy over.
    case continueDraft(ComposerRestoreSnapshot, anchorMessageID: String)
}

/// How the platform should show the result of a `ComposeRequest`.
enum ComposePresentation: Equatable {
    /// Nothing to show (e.g. no source message).
    case none
    /// Show the composer in-app (iPhone sheet / Mac embedded).
    case embedded
    /// Mac: `openWindow(value:)`.
    case window(PlainpostComposerWindowRequest)
}

/// Turns compose requests (new, reply, reply all, forward, AI reply, restore, undo send) into a prepared
/// composer and a presentation, independent of any platform UI. It sets `isPresented`
/// itself when it answers `.embedded`; the platform opens a window for `.window`.
@MainActor
final class ComposeCoordinator: ObservableObject {
    @Published var isPresented: Bool {
        didSet {
            guard oldValue, !isPresented else { return }
            draftsReplyWithAIOnOpen = false
            inlineAnchorMessageID = nil
            inlineThreadKey = nil
            embeddedStyle = .sheet
            cardReply = nil
            opensSheetOnRecipients = false
            // Files still being read belong to the sheet that just closed.
            composer.cancelAttachmentImport()
            // Closing never asks: an autosaving composer (the iPhone's) saves what's unsaved,
            // or drops a draft left empty.
            composer.saveOnDismiss()
            if refreshesOfferWhenClosed { scheduleOfferRefresh() }
        }
    }
    let composer: ComposerViewModel
    /// The open composer's account was removed while it held text: the platform asks whether
    /// to discard it. Keeping it leaves it open with Send blocked and the reason shown.
    @Published var asksToDiscardRemovedAccountDraft = false
    /// `.inlineReplies`: the message the open reply sits under in the reader, and its thread.
    @Published private(set) var inlineAnchorMessageID: String?
    @Published private(set) var inlineThreadKey: String?
    /// `.inlineReplies`: replies set aside when their thread was left, by thread, offered as
    /// Continue Draft on return. In memory only; each is also saved in Drafts.
    @Published private(set) var parkedDrafts: [String: ParkedInlineDraft] = [:]

    struct ParkedInlineDraft: Equatable {
        let snapshot: ComposerRestoreSnapshot
        let anchorMessageID: String
        /// Its last save succeeded, so Drafts holds what it shows.
        var isSaved = true
    }

    /// The newest draft discarded (⌘⇧,, Discard Draft, a compose window's discard). In this window's memory only; its
    /// Undo is a host kind on the undo ledger (`undoLedger`), whose toast offers it back.
    @Published private(set) var discardedDraft: DiscardedDraft?
    /// The session's undo ledger. The session sets it, and `presentUndone`, which shows what Undo brought back (a
    /// window on the Mac, the page on the iPhone).
    weak var undoLedger: UndoLedger?
    var presentUndone: @MainActor (ComposePresentation) async -> Void = { _ in }

    struct DiscardedDraft: Equatable {
        let id = UUID()
        let madeAt = Date()
        let snapshot: ComposerRestoreSnapshot
        /// Where an inline reply sat, to reopen there; nil for a window's.
        let inline: (anchorMessageID: String, threadKey: String)?
        var toast: MailUndoToastModel { MailUndoToastModel(title: "Draft discarded") }

        static func == (lhs: DiscardedDraft, rhs: DiscardedDraft) -> Bool { lhs.id == rhs.id }
    }

    /// The composer just opened should start Draft reply; `takeAIDraftOnOpen()` reads it once.
    private var draftsReplyWithAIOnOpen = false

    /// The iPhone: how the open composer shows. A reply started from a conversation's bottom
    /// bar is a card docked under that conversation; ↗ makes it the full sheet.
    enum EmbeddedStyle: Equatable { case sheet, card }
    @Published private(set) var embeddedStyle: EmbeddedStyle = .sheet
    /// How the card (the iPhone) or the inline reply (the Mac) answers its message; their ↩ ▾
    /// switches it.
    enum ReplyMode: Equatable, CaseIterable {
        case reply, replyAll, forward

        var title: String {
            switch self {
            case .reply: "Reply"
            case .replyAll: "Reply All"
            case .forward: "Forward"
            }
        }

        var systemImage: String {
            switch self {
            case .reply: "arrowshape.turn.up.left"
            case .replyAll: "arrowshape.turn.up.left.2"
            case .forward: "arrowshape.turn.up.right"
            }
        }

        /// What ↩ ▾ offers: Reply All only when there's more than one person to answer.
        static func offered(offersReplyAll: Bool) -> [ReplyMode] {
            allCases.filter { $0 != .replyAll || offersReplyAll }
        }

        /// Whether ↩ ▾ lets `mode` be chosen on a reply in `current`: the mode it's in already
        /// is shown, not offered.
        static func isChoosable(_ mode: ReplyMode, current: ReplyMode) -> Bool { mode != current }
    }
    struct CardReply: Equatable {
        let messageID: String
        var mode: ReplyMode
    }
    /// The card's reply while one is open (as the card, or expanded into the sheet); on the Mac,
    /// the inline reply's.
    @Published private(set) var cardReply: CardReply?
    /// The style the request under way presents with; only `requestCard` asks for the card.
    private var requestedStyle: EmbeddedStyle = .sheet
    private var presentingStyle: EmbeddedStyle = .sheet
    /// The card was expanded from its "To:": the sheet opens on To. Read once.
    private var opensSheetOnRecipients = false
    /// The thread the reader shows. Settable so a view can connect it once its own state exists.
    var thread: @MainActor () -> ThreadDetailModel?
    /// A shown message's stored summary. The session connects it; Send Again reads it.
    var messageSummary: @MainActor (String) -> MessageSummary? = { _ in nil }
    /// Whether a message is filed in a Sent folder (an alias the account doesn't list). The
    /// session connects it.
    var isInSentFolder: @MainActor (String) -> Bool = { _ in false }

    /// The saved reply answering a conversation, given its thread ID and message IDs. The session
    /// connects it; Reply and Reply All resume what it returns.
    var savedReplyDraft: @MainActor ([String]) -> ComposerRestoreSnapshot? = { _ in nil }
    /// The card's ↩ ▾ is starting another draft: nothing resumes.
    private var startsNewReply = false

    private let undoSend: UndoSendCoordinator
    private let policy: ComposerPresentationPolicy
    private let ownAddresses: @MainActor () -> Set<String>
    private let loadForwardAttachments: (String) async -> (attachments: [DraftAttachment], unavailable: [String])
    /// Advances on every `request(_:)`. A request that awaits (Forward loading the original's
    /// files) re-checks it afterwards, so a newer request's draft is never overwritten.
    private var requestGeneration: UInt64 = 0

    init(
        composer: ComposerViewModel,
        undoSend: UndoSendCoordinator,
        policy: ComposerPresentationPolicy,
        thread: @escaping @MainActor () -> ThreadDetailModel?,
        ownAddresses: @escaping @MainActor () -> Set<String> = { [] },
        loadForwardAttachments: @escaping (String) async -> (attachments: [DraftAttachment], unavailable: [String]) = { _ in ([], []) }
    ) {
        self.isPresented = false
        self.composer = composer
        self.undoSend = undoSend
        self.policy = policy
        self.thread = thread
        self.ownAddresses = ownAddresses
        self.loadForwardAttachments = loadForwardAttachments
        draftEnded = NotificationCenter.default.publisher(for: ComposeDraftEvents.ended)
            .sink { [weak self] note in
                guard let draftID = note.userInfo?["draftID"] as? String else { return }
                MainActor.assumeIsolated { self?.draftEnded(draftID, by: note.object as AnyObject?) }
            }
        draftSaved = NotificationCenter.default.publisher(for: ComposeDraftEvents.saved)
            .sink { [weak self] _ in MainActor.assumeIsolated { self?.draftsChanged() } }
    }

    private var draftEnded: AnyCancellable?
    private var draftSaved: AnyCancellable?
    private var offerRefresh: Task<Void, Never>?
    /// A draft was saved or ended while the composer was open: the offer is read again once it closes.
    private var refreshesOfferWhenClosed = false

    /// A draft was saved or ended: the conversation's saved reply is read again, once (not on every autosave
    /// while the composer is open, where no offer shows).
    private func draftsChanged() {
        guard offerThread != nil else { return }
        if isPresented {
            refreshesOfferWhenClosed = true
            return
        }
        scheduleOfferRefresh()
    }

    private func scheduleOfferRefresh() {
        refreshesOfferWhenClosed = false
        guard offerRefresh == nil else { return }
        offerRefresh = Task { @MainActor [weak self] in
            guard let self else { return }
            self.offerRefresh = nil
            self.refreshDraftOffer(in: self.offerThread)
        }
    }
    private var serialTail: Task<Void, Never>?

    /// Runs `work` after every earlier serialized step has finished.
    private func serially<T: Sendable>(_ work: @escaping @MainActor () async -> T) async -> T {
        let previous = serialTail
        let task = Task { @MainActor in
            await previous?.value
            return await work()
        }
        serialTail = Task { _ = await task.value }
        return await task.value
    }

    /// The device's accounts changed. An open composer whose account was removed closes when
    /// it holds nothing, and asks first when it does.
    func accountsChanged() {
        guard isPresented, composer.fromAccountWasRemoved() else { return }
        if composer.hasDraftText {
            asksToDiscardRemovedAccountDraft = true
        } else {
            isPresented = false
        }
    }

    func discardRemovedAccountDraft() {
        asksToDiscardRemovedAccountDraft = false
        isPresented = false
    }

    /// Prepares `request`. A reply, reply all, forward, Send Again, Quick Reply or AI reply reads its source message
    /// from `sourceThread` when given (the Ask Mail source reader's conversation), otherwise
    /// from the reader's thread.
    func request(_ request: ComposeRequest, in sourceThread: ThreadDetailModel? = nil) async -> ComposePresentation {
        requestGeneration &+= 1
        draftsReplyWithAIOnOpen = false
        presentingStyle = requestedStyle
        requestedStyle = .sheet
        if isPresented, embeddedStyle == .card, presentingStyle == .sheet {
            // A sheet asked for while a reply card is open (Ask Mail's draft, Undo Send): the
            // card's reply is saved to Drafts and the card closes first.
            let generation = requestGeneration
            _ = await composer.saveBeforeClosing()
            guard generation == requestGeneration else { return .none }
            isPresented = false
        }
        // ↩ ▾ starting another draft has deleted the open one: nothing is set aside.
        if policy == .inlineReplies, isPresented, request.opensInline, !startsNewReply {
            // The open reply is saved before the composer takes the next one, and offered
            // again (Continue Draft) when it belongs to another thread. Setting aside runs one
            // at a time with the reader's own set-aside, Continue Draft and pop-out; a newer
            // request (its generation) makes this one stand down.
            let generation = requestGeneration
            await serially { await self.setAsideNow() }
            guard generation == requestGeneration else { return .none }
        }
        let presentation = await present(request, in: sourceThread)
        if policy == .inlineReplies, presentation == .embedded, request.opensInline, !startsNewReply {
            await noteInlineReplyMode(for: request)
        }
        return presentation
    }

    /// The Mac's inline reply: what it answers, for its ↩ ▾. Reply All on a conversation whose
    /// reply goes on (open, set aside or saved) answers everyone, as the card's ↩ ▾ would,
    /// instead of reopening the reply to one.
    private func noteInlineReplyMode(for request: ComposeRequest) async {
        guard let anchor = inlineAnchorMessageID else { return }
        let asksForAll = if case .replyAll = request { true } else { false }
        await noteReplyMode(answering: anchor, asksForAll: asksForAll)
    }

    /// The open reply's ↩ ▾ on both apps (the card, the Mac's inline reply): the mode the reply
    /// is in as recorded with it, a reply reopened from Drafts too (`Draft.repliesToAll`). Reply
    /// All asked for on a reply that goes on as Reply switches it, adding everyone.
    private func noteReplyMode(answering messageID: String, asksForAll: Bool) async {
        let mode = recordedReplyMode
        cardReply = CardReply(messageID: composer.replyContext?.sourceMessageID.rawValue ?? messageID, mode: mode)
        if asksForAll, mode == .reply {
            await switchCard(to: .replyAll)
        }
    }

    /// How the open composer answers its message, as recorded with it.
    private var recordedReplyMode: ReplyMode {
        if composer.forwardSourceMessageID != nil { return .forward }
        return composer.replyContext?.repliesToAll == true ? .replyAll : .reply
    }

    private func present(_ request: ComposeRequest, in sourceThread: ThreadDetailModel?) async -> ComposePresentation {
        switch request {
        case .new:
            return presentNewMessage()
        case let .mailto(link):
            return presentMailto(link)
        case let .reply(messageID):
            return presentReply(sourceMessageID: messageID, in: sourceThread ?? thread(), resumesSavedDraft: true)
        case let .replyDraftingWithAI(messageID):
            let thread = sourceThread ?? thread()
            let answered = thread.flatMap(aiReplySourceMessageID(in:)) ?? messageID
            if policy == .runtimeWindow {
                return .window(.replyDraftingWithAI(sourceMessageID: answered))
            }
            let presentation = presentReply(sourceMessageID: answered, in: thread)
            draftsReplyWithAIOnOpen = presentation == .embedded
            return presentation
        case let .replyAll(messageID):
            return presentReplyAll(sourceMessageID: messageID, in: sourceThread ?? thread())
        case let .forward(messageID):
            return await presentForward(sourceMessageID: messageID, in: sourceThread ?? thread())
        case let .sendAgain(messageID):
            return await presentSendAgain(sourceMessageID: messageID, in: sourceThread ?? thread())
        case let .aiDraftReply(messageID, bodyMarkdown, recipient):
            return presentAIDraftReply(
                sourceMessageID: messageID,
                bodyMarkdown: bodyMarkdown,
                recipient: recipient,
                in: sourceThread ?? thread()
            )
        case let .aiDraftReplyAll(messageID, bodyMarkdown):
            return presentReplyAll(sourceMessageID: messageID, in: sourceThread ?? thread(), aiBodyMarkdown: bodyMarkdown)
        case let .quickReply(messageID, templateID):
            return presentQuickReply(sourceMessageID: messageID, templateID: templateID, in: sourceThread ?? thread())
        case let .restore(snapshot):
            return await restoreComposer(from: snapshot)
        case .undoLatestSend:
            guard let snapshot = await undoSend.undo() else { return .none }
            return await restoreComposer(from: snapshot)
        case .restoreFailedSend:
            guard let snapshot = undoSend.restoreFailedSend() else { return .none }
            return await restoreComposer(from: snapshot)
        case let .continueDraft(snapshot, anchorMessageID):
            return await presentContinuedDraft(snapshot, anchorMessageID: anchorMessageID, in: sourceThread ?? thread())
        }
    }

    /// The message Draft Reply with AI answers: the newest one sent to the user (not from one of
    /// their addresses, not filed in Sent), as the AI service picks it. Nil when there is none.
    func aiReplySourceMessageID(in thread: ThreadDetailModel) -> String? {
        let own = ownAddresses()
        return thread.messages.last { message in
            !ReplyAddressPolicy.isOwnMessage(
                sender: EmailAddress(MailSenderDisplay.address(message.sender)), ownAddresses: own,
                inSentFolder: isInSentFolder(message.id)
            )
        }?.id
    }

    /// Whether the composer that just opened should start Draft reply. True once per request.
    func takeAIDraftOnOpen() -> Bool {
        defer { draftsReplyWithAIOnOpen = false }
        return draftsReplyWithAIOnOpen
    }

    /// The message a reply answers: the selected one when `thread` has it, else its last message.
    static func replySourceMessageID(selectedMessageID: String?, in thread: ThreadDetailModel) -> String? {
        let sourceMessage = selectedMessageID.flatMap { selectedID in
            thread.messages.first(where: { $0.id == selectedID })
        } ?? thread.messages.last
        return sourceMessage?.id
    }

    static func replyContext(
        for message: ThreadMessageModel,
        subject: String,
        recipient: String?,
        cc: [String] = []
    ) -> ComposerReplyContext? {
        guard let resolvedRecipient = recipient ?? SourceVerifiedReplyTarget.recipient(for: message) else {
            return nil
        }
        return ComposerReplyContext(
            sourceThreadID: message.sourceThreadID,
            sourceMessageID: MessageID(message.id),
            rfcMessageID: message.rfcMessageID,
            sourceInReplyTo: message.inReplyTo,
            references: message.references,
            recipient: resolvedRecipient,
            subject: subject,
            senderName: message.senderDisplayName ?? message.sender,
            dateLabel: message.dateLabel,
            quotedBody: EmailBodyRenderer.quotableText(message.safeBodyText),
            cc: cc
        )
    }

    /// The reply-all recipients for a message: the reply target (honouring
    /// `Reply-To`) as `to`, and everyone else on the message (`to` + `cc`,
    /// minus the sender, the primary recipient, and `ownAddresses`) as `cc`.
    /// Shared by the embedded coordinator (`ThreadMessageModel`) and the
    /// macOS runtime window path (`MessageSummary`), which both reduce to
    /// these primitives so the address algorithm lives in exactly one place.
    nonisolated static func replyAllRecipients(
        sender: String,
        replyTo: String?,
        to: [String],
        cc: [String],
        ownAddresses: Set<String>
    ) -> (to: String, cc: [String]) {
        let primary = ReplyAddressPolicy.recipient(
            replyTo: replyTo.map { EmailAddress($0) },
            from: EmailAddress(sender)
        )?.rawValue ?? sender
        var seen: Set<String> = [primary.lowercased(), sender.lowercased()]
        seen.formUnion(ownAddresses.map { $0.lowercased() })
        var result: [String] = []
        for address in to + cc {
            let key = MailSenderDisplay.address(address).lowercased()
            guard !key.isEmpty, seen.insert(key).inserted else { continue }
            result.append(MailSenderDisplay.address(address))
        }
        return (primary, result)
    }

    static func replyAllRecipients(message: ThreadMessageModel, ownAddresses: Set<String>) -> (to: String, cc: [String]) {
        replyAllRecipients(
            sender: message.sender,
            replyTo: message.replyTo,
            to: message.to,
            cc: message.cc,
            ownAddresses: ownAddresses
        )
    }

    /// Reply or Reply All recipients for the user's own message, which answer the people
    /// written to; nil for anyone else's message, which replies as before.
    static func ownMessageReplyRecipients(
        for message: ThreadMessageModel, replyAll: Bool, ownAddresses: Set<String>, inSentFolder: Bool
    ) -> (to: String, cc: [String])? {
        let own = Set(ownAddresses.map { $0.lowercased() })
        guard ReplyAddressPolicy.isOwnMessage(sender: EmailAddress(message.sender), ownAddresses: own, inSentFolder: inSentFolder),
              let recipients = ReplyAddressPolicy.ownMessageRecipients(
                  replyAll: replyAll,
                  to: message.to.map { EmailAddress($0) },
                  cc: message.cc.map { EmailAddress($0) },
                  ownAddresses: own
              )
        else { return nil }
        return (
            recipients.to.map { MailSenderDisplay.address($0.rawValue) }.joined(separator: ", "),
            recipients.cc.map { MailSenderDisplay.address($0.rawValue) }
        )
    }

    private func presentReplyAll(
        sourceMessageID: String, in thread: ThreadDetailModel?, aiBodyMarkdown: String? = nil
    ) -> ComposePresentation {
        if policy == .runtimeWindow {
            return .window(aiBodyMarkdown.map { .aiReplyAll(sourceMessageID: sourceMessageID, bodyMarkdown: $0) }
                ?? .replyAll(sourceMessageID: sourceMessageID))
        }
        guard let thread,
              let sourceMessage = thread.messages.first(where: { $0.id == sourceMessageID })
        else { return .none }
        if aiBodyMarkdown == nil, let resumed = resumeReply(answering: sourceMessage, in: thread) { return resumed }
        let recipients = Self.ownMessageReplyRecipients(
            for: sourceMessage, replyAll: true, ownAddresses: ownAddresses(), inSentFolder: isInSentFolder(sourceMessage.id)
        ) ?? Self.replyAllRecipients(message: sourceMessage, ownAddresses: ownAddresses())
        guard let context = Self.replyContext(
            for: sourceMessage,
            subject: thread.subject,
            recipient: recipients.to,
            cc: recipients.cc
        ) else { return .none }
        if let aiBodyMarkdown {
            composer.prepareAIDraftReplyAll(context: context, bodyMarkdown: aiBodyMarkdown)
        } else {
            composer.prepareReplyAll(context: context)
        }
        if let request = policy.windowRequest(
            runtimeRequest: aiBodyMarkdown.map { .aiReplyAll(sourceMessageID: sourceMessage.id, bodyMarkdown: $0) }
                ?? .replyAll(sourceMessageID: sourceMessage.id),
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        return presentEmbedded(anchor: sourceMessage.id, in: thread)
    }

    /// The forward context for a message. Shared by the embedded coordinator
    /// (`ThreadMessageModel`) and the macOS runtime window path (`MessageSummary`),
    /// which both reduce to these primitives so the two never quote differently.
    nonisolated static func forwardContext(
        sourceMessageID: String,
        subject: String,
        senderDisplayName: String?,
        sender: String,
        dateLabel: String,
        quotedBody: String
    ) -> ComposerForwardContext {
        ComposerForwardContext(
            sourceMessageID: MessageID(sourceMessageID),
            subject: subject,
            senderName: MailSenderDisplay.name(displayName: senderDisplayName, address: sender),
            senderAddress: MailSenderDisplay.address(sender),
            dateLabel: dateLabel,
            quotedBody: quotedBody
        )
    }

    static func forwardContext(for message: ThreadMessageModel, subject: String) -> ComposerForwardContext {
        forwardContext(
            sourceMessageID: message.id,
            subject: subject,
            senderDisplayName: message.senderDisplayName,
            sender: message.sender,
            dateLabel: message.dateLabel,
            quotedBody: EmailBodyRenderer.quotableText(message.safeBodyText)
        )
    }

    private func presentForward(sourceMessageID: String, in thread: ThreadDetailModel?) async -> ComposePresentation {
        if policy == .runtimeWindow {
            return .window(.forward(sourceMessageID: sourceMessageID))
        }
        guard let thread,
              let sourceMessage = thread.messages.first(where: { $0.id == sourceMessageID })
        else { return .none }
        let context = Self.forwardContext(for: sourceMessage, subject: thread.subject)
        let generation = requestGeneration
        let files = await loadForwardAttachments(sourceMessage.id)
        // Another compose request arrived while the files loaded: its draft wins. (The macOS
        // composer window drops late files the same way, through `attachForwardedFiles`.)
        guard generation == requestGeneration else { return .none }
        composer.prepareForward(context: context, attachments: files.attachments, unavailable: files.unavailable)
        if let request = policy.windowRequest(
            runtimeRequest: .forward(sourceMessageID: sourceMessage.id),
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        return presentEmbedded(anchor: sourceMessage.id, in: thread)
    }

    /// Send Again's draft for a message of the thread: its own subject and, when `isOwn`, its Bcc.
    /// Bcc is private to the sender, so it is copied only from the user's own messages.
    static func sendAgainContext(
        for message: ThreadMessageModel, summary: MessageSummary?, threadSubject: String, isOwn: Bool
    ) -> ComposerSendAgainContext {
        ComposerSendAgainContext(
            sourceMessageID: MessageID(message.id), to: message.to, cc: message.cc,
            bcc: isOwn ? summary?.bcc.map(\.rawValue) ?? [] : [],
            subject: summary?.subject ?? threadSubject, body: message.safeBodyText
        )
    }

    private func presentSendAgain(sourceMessageID: String, in thread: ThreadDetailModel?) async -> ComposePresentation {
        if policy == .runtimeWindow || policy == .inlineReplies {
            return .window(.sendAgain(sourceMessageID: sourceMessageID))
        }
        guard let thread,
              let sourceMessage = thread.messages.first(where: { $0.id == sourceMessageID })
        else { return .none }
        let isOwn = ReplyAddressPolicy.isOwnMessage(
            sender: EmailAddress(sourceMessage.sender), ownAddresses: Set(ownAddresses().map { $0.lowercased() }),
            inSentFolder: isInSentFolder(sourceMessage.id)
        )
        let context = Self.sendAgainContext(
            for: sourceMessage, summary: messageSummary(sourceMessageID), threadSubject: thread.subject, isOwn: isOwn
        )
        let generation = requestGeneration
        let files = await loadForwardAttachments(sourceMessage.id)
        // Another compose request arrived while the files loaded: its draft wins.
        guard generation == requestGeneration else { return .none }
        composer.prepareSendAgain(context: context, attachments: files.attachments, unavailable: files.unavailable)
        if let request = policy.windowRequest(
            runtimeRequest: .sendAgain(sourceMessageID: sourceMessage.id),
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        return presentEmbedded()
    }

    /// A mailto draft. Where new messages open a window (the Mac), it goes there as a draft
    /// of its own, leaving this composer (an inline reply) alone.
    private func presentMailto(_ link: MailtoLink) -> ComposePresentation {
        if policy.windowRequest(runtimeRequest: .newMessage, snapshot: composer.restorationSnapshot) != nil {
            return .window(.restore(ComposerRestoreSnapshot(
                to: link.to.joined(separator: ", "),
                cc: link.cc.joined(separator: ", "),
                bcc: link.bcc.joined(separator: ", "),
                subject: link.subject ?? "",
                bodyMarkdown: MarkdownEmailRenderer.canonicalize(link.body ?? ""),
                presentationMode: .newMessage,
                replyContext: nil,
                includesQuotedHistory: false,
                fromAccountID: composer.defaultFromAccountID,
                signatureWasChosen: false
            )))
        }
        composer.prepareMailto(link)
        return presentEmbedded()
    }

    private func presentNewMessage() -> ComposePresentation {
        if policy == .snapshotWindow {
            composer.prepareNewMessage()
        }
        if let request = policy.windowRequest(
            runtimeRequest: .newMessage,
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        composer.prepareNewMessage()
        return presentEmbedded()
    }

    private func restoreComposer(from snapshot: ComposerRestoreSnapshot) async -> ComposePresentation {
        if policy == .inlineReplies, let draftID = snapshot.draftID {
            // Never two composers on one draft: the inline reply (or its parked copy) holding
            // it hands it over to the window, with what was written since.
            if isPresented, composer.lastDraftID == draftID {
                let handed: ComposerRestoreSnapshot? = await serially {
                    guard self.isPresented, self.composer.lastDraftID == draftID else { return nil }
                    let saved = await self.composer.saveBeforeClosing()
                    // Text the save couldn't keep goes to the window as unsaved, so it autosaves
                    // and asks before closing rather than trusting the older saved copy.
                    let current = self.composer.restorationSnapshot.markingUnsavedEdits(!saved)
                    self.composer.relinquishDraft()
                    self.isPresented = false
                    return current
                }
                if let handed { return .window(.restore(handed)) }
            }
            if let key = parkedDrafts.first(where: { $0.value.snapshot.draftID == draftID })?.key,
               let parked = parkedDrafts.removeValue(forKey: key) {
                return .window(.restore(parked.isSaved ? snapshot : parked.snapshot.markingUnsavedEdits(true)))
            }
        }
        if policy == .snapshotWindow {
            composer.restore(from: snapshot)
        }
        if let request = policy.windowRequest(
            runtimeRequest: .restore(snapshot),
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        composer.restore(from: snapshot)
        return presentEmbedded()
    }

    /// Reply's context for `sourceMessage`: your own message answers the people you wrote to;
    /// anyone else's, its sender.
    private func replyContext(for sourceMessage: ThreadMessageModel, in thread: ThreadDetailModel) -> ComposerReplyContext? {
        let own = Self.ownMessageReplyRecipients(
            for: sourceMessage, replyAll: false, ownAddresses: ownAddresses(), inSentFolder: isInSentFolder(sourceMessage.id)
        )
        return Self.replyContext(for: sourceMessage, subject: thread.subject, recipient: own?.to)
    }

    private func presentReply(
        sourceMessageID: String, in thread: ThreadDetailModel?, resumesSavedDraft: Bool = false
    ) -> ComposePresentation {
        if policy == .runtimeWindow {
            return .window(.reply(sourceMessageID: sourceMessageID))
        }
        guard let thread,
              let sourceMessage = thread.messages.first(where: { $0.id == sourceMessageID }),
              let context = replyContext(for: sourceMessage, in: thread)
        else { return .none }
        if resumesSavedDraft, let resumed = resumeReply(answering: sourceMessage, in: thread) { return resumed }
        composer.prepareReply(context: context)
        if let request = policy.windowRequest(
            runtimeRequest: .reply(sourceMessageID: sourceMessage.id),
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        return presentEmbedded(anchor: sourceMessage.id, in: thread)
    }

    /// Quick Reply: the reply `presentReply` prepares, with the template applied. A template
    /// deleted since the menu opened still opens the reply, which says so. On the Mac the
    /// composer window prepares the reply and applies the template itself.
    private func presentQuickReply(
        sourceMessageID: String, templateID: String, in thread: ThreadDetailModel?
    ) -> ComposePresentation {
        if policy == .runtimeWindow {
            return .window(.quickReply(sourceMessageID: sourceMessageID, templateID: templateID))
        }
        guard let thread,
              let sourceMessage = thread.messages.first(where: { $0.id == sourceMessageID }),
              let context = replyContext(for: sourceMessage, in: thread)
        else { return .none }
        composer.prepareReply(context: context)
        composer.applyTemplate(id: templateID)
        if let request = policy.windowRequest(
            runtimeRequest: .quickReply(sourceMessageID: sourceMessage.id, templateID: templateID),
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        return presentEmbedded(anchor: sourceMessage.id, in: thread)
    }

    /// Opens an AI-written reply in the composer: a runtime window request, or the prepared
    /// composer for `thread` (which must contain the source message).
    private func presentAIDraftReply(
        sourceMessageID: String,
        bodyMarkdown: String,
        recipient: String,
        in thread: ThreadDetailModel?
    ) -> ComposePresentation {
        if policy == .runtimeWindow {
            return .window(
                .aiReply(
                    sourceMessageID: sourceMessageID,
                    bodyMarkdown: bodyMarkdown,
                    recipient: recipient
                )
            )
        }
        guard let thread,
              let sourceMessage = thread.messages.first(where: { $0.id == sourceMessageID }),
              let context = Self.replyContext(
                  for: sourceMessage,
                  subject: thread.subject,
                  recipient: recipient
              ) else { return .none }
        composer.prepareAIDraftReply(
            context: context,
            bodyMarkdown: bodyMarkdown
        )
        if let request = policy.windowRequest(
            runtimeRequest: .aiReply(
                sourceMessageID: sourceMessageID,
                bodyMarkdown: bodyMarkdown,
                recipient: recipient
            ),
            snapshot: composer.restorationSnapshot
        ) {
            return .window(request)
        }
        return presentEmbedded(anchor: sourceMessage.id, in: thread)
    }

    /// Reply and Reply All go on with the conversation's reply, so it has one draft: the one parked
    /// in this window, which may be newer than Drafts, else the saved one. Nil when it has none.
    private func resumeReply(answering message: ThreadMessageModel, in thread: ThreadDetailModel) -> ComposePresentation? {
        guard !startsNewReply else { return nil }
        // A forward parked in the conversation isn't its reply.
        if policy == .inlineReplies, let key = Self.threadKey(for: thread), parkedDrafts[key]?.snapshot.replyContext != nil,
           let parked = parkedDrafts.removeValue(forKey: key) {
            composer.restore(from: parked.snapshot)
            if parked.isSaved { composer.markOpened() } else { composer.reopenUnsaved() }
            placeCaretAfterWriting()
            isPresented = true
            embeddedStyle = presentingStyle
            cardReply = nil
            inlineAnchorMessageID = parked.anchorMessageID
            inlineThreadKey = key
            return .embedded
        }
        guard var saved = savedReplyDraft(Self.conversationIDs(of: thread)) else {
            return continueServerDraft(in: thread)
        }
        // Its body holds the signature and quote it was saved with: they go back to being the
        // signature and the quote, of the message it answers.
        let answered = thread.messages.first { $0.rfcMessageID != nil && $0.rfcMessageID == saved.replyContext?.rfcMessageID } ?? message
        if let context = replyContext(for: answered, in: thread) {
            saved = saved.reclaimingReplyParts(quoting: context, signatures: composer.signatures?.signatures ?? [])
        }
        composer.restore(from: saved)
        placeCaretAfterWriting()
        if policy != .inlineReplies, let request = policy.windowRequest(runtimeRequest: .restore(saved), snapshot: composer.restorationSnapshot) {
            return .window(request)
        }
        return presentEmbedded(anchor: message.id, in: thread)
    }

    /// Reply on a conversation whose only draft is on the server (another device's or app's) goes on with that
    /// draft, so the conversation keeps one. Nil when it has none.
    private func continueServerDraft(in thread: ThreadDetailModel) -> ComposePresentation? {
        guard let draft = thread.drafts.last(where: { $0.localDraftID == nil }),
              let continued = Self.continuingReply(to: draft, in: thread, signatures: composer.signatures?.signatures ?? [])
        else { return nil }
        composer.restore(from: continued.snapshot)
        placeCaretAfterWriting()
        if policy != .inlineReplies,
           let request = policy.windowRequest(runtimeRequest: .restore(continued.snapshot), snapshot: composer.restorationSnapshot) {
            return .window(request)
        }
        return presentEmbedded(anchor: continued.anchorMessageID, in: thread)
    }

    /// Back where the writing ended, above any quote.
    private func placeCaretAfterWriting() {
        let written = (MailQuoteParts.split(composer.bodyMarkdown).authored as NSString).length
        composer.body.selection = NSRange(location: written, length: 0)
    }

    /// Shows the prepared composer. `anchor` is the message a reply or forward answers, in
    /// `thread`: `.inlineReplies` shows it under that message.
    private func presentEmbedded(anchor: String? = nil, in thread: ThreadDetailModel? = nil) -> ComposePresentation {
        // What the composer opens with is the baseline: an untouched reply never becomes a draft.
        composer.markOpened()
        isPresented = true
        embeddedStyle = presentingStyle
        cardReply = nil
        if policy == .inlineReplies, let anchor {
            let key = thread.flatMap(Self.threadKey(for:)) ?? anchor
            inlineAnchorMessageID = anchor
            inlineThreadKey = key
            // A new reply in the thread replaces the one parked there when that one is safe in
            // Drafts; one whose save failed stays, offered as Continue Draft or Discard.
            if parkedDrafts[key]?.isSaved == true { parkedDrafts[key] = nil }
        }
        return .embedded
    }

    // MARK: - The reply card (the iPhone)

    /// Opens a reply to `messageID` as the card under its conversation: Reply, Reply All or
    /// Forward, or Draft Reply with AI (`draftingWithAI`), which answers the conversation's
    /// newest message sent to the user.
    @discardableResult
    func requestCard(_ mode: ReplyMode, messageID: String, draftingWithAI: Bool = false) async -> ComposePresentation {
        let request: ComposeRequest = switch mode {
        case .reply: draftingWithAI ? .replyDraftingWithAI(messageID: messageID) : .reply(messageID: messageID)
        case .replyAll: .replyAll(messageID: messageID)
        case .forward: .forward(messageID: messageID)
        }
        return await presentCard(request, messageID: messageID, mode: mode)
    }

    /// An Auto Draft's Edit: the reply card to `messageID`, holding the chosen text.
    func requestCard(autoDraft bodyMarkdown: String, messageID: String, recipient: String) async -> ComposePresentation {
        await presentCard(.aiDraftReply(messageID: messageID, bodyMarkdown: bodyMarkdown, recipient: recipient),
                          messageID: messageID, mode: .reply)
    }

    private func presentCard(_ request: ComposeRequest, messageID: String, mode: ReplyMode) async -> ComposePresentation {
        requestedStyle = .card
        let presentation = await self.request(request)
        if presentation == .embedded, embeddedStyle == .card {
            await noteReplyMode(answering: messageID, asksForAll: mode == .replyAll)
        }
        return presentation
    }

    /// The card's ↩ ▾. Reply and Reply All change who it goes to and keep everything else;
    /// Forward (or back from it) is another draft, which takes what was written so far, and
    /// the draft left behind is deleted.
    /// ↩ ▾ on both apps: off while the composer works (an AI rewrite, a send) or its send is
    /// scheduled, when switching would pull the draft out from under it.
    var switchesReplyMode: Bool { !composer.isWorking && !composer.isSendScheduled }

    /// The open reply's ↩ ▾, for the iPhone's card and the Mac's inline reply alike: its mode,
    /// what's offered (Reply All only when `offersReplyAll` says the answered message has more
    /// than one person to answer), and the switch. Nil with no such reply open.
    func replyModeControls(offersReplyAll: (_ messageID: String) -> Bool) -> ReplyModeControls? {
        guard let reply = cardReply else { return nil }
        return ReplyModeControls(
            mode: reply.mode,
            modes: ReplyMode.offered(offersReplyAll: offersReplyAll(reply.messageID)),
            isEnabled: switchesReplyMode,
            switchMode: { [weak self] mode in Task { await self?.switchCard(to: mode) } }
        )
    }

    /// Where `thread`'s Auto Draft card may show, on both apps: under its last message, with
    /// no reply open in it and no draft of it to continue (`draftOffer(in:)`).
    func autoDraftPlacement(in thread: ThreadDetailModel) -> AutoDraftCardPlacement {
        AutoDraftCardPlacement(
            lastMessageID: thread.messages.last?.id,
            composerOpen: isPresented,
            hasParkedDraft: draftOffer(in: thread) != nil
        )
    }

    // MARK: - The conversation's draft (both apps)

    /// A draft the conversation already has, which its reply offers as Continue Draft (the iPhone over its
    /// glass rows, the Mac where the inline reply goes) instead of a fresh reply or an Auto Draft.
    enum DraftOffer: Equatable {
        /// The reply set aside in this window when its thread was left (the Mac), maybe unsaved.
        case parked(ParkedInlineDraft, threadKey: String)
        /// The conversation's reply saved in Drafts on this device: the one Reply resumes, after a relaunch too.
        case saved(ComposerRestoreSnapshot)
        /// A draft the server holds for the conversation that no draft here owns: another device's or app's.
        case server(ThreadDraftModel)

        /// Its last save went through (only a parked reply's can have failed).
        var isSaved: Bool {
            if case let .parked(parked, _) = self { return parked.isSaved }
            return true
        }

        var title: String { isSaved ? "Your reply is waiting" : "Your reply wasn't saved" }

        /// Its first written line, else who it's to.
        var preview: String {
            switch self {
            case let .parked(parked, _): Self.preview(bodyMarkdown: parked.snapshot.bodyMarkdown, to: parked.snapshot.to)
            case let .saved(snapshot): Self.preview(bodyMarkdown: snapshot.bodyMarkdown, to: snapshot.to)
            case let .server(draft):
                Self.preview(bodyMarkdown: MarkdownEmailRenderer.canonicalize(draft.bodyText), to: draft.to.joined(separator: ", "))
            }
        }

        static func preview(bodyMarkdown: String, to: String) -> String {
            let authored = MailQuoteParts.split(bodyMarkdown).authored
            let line = authored.split(whereSeparator: \.isNewline).first.map(String.init)?
                .trimmingCharacters(in: .whitespaces)
            if let line, !line.isEmpty { return line }
            return to.isEmpty ? "No recipients yet" : "To \(to)"
        }
    }

    /// The conversations' replies saved in Drafts, by thread key, as `refreshDraftOffer(in:)` last read them.
    @Published private(set) var savedReplies: [String: ComposerRestoreSnapshot] = [:]
    /// The thread whose saved reply `savedReplies` holds, read again as drafts are saved and ended.
    private var offerThread: ThreadDetailModel?

    /// What `thread`'s reply offers to continue, on both apps; nil when it has no draft. The reply set aside here
    /// comes first, then the one saved in Drafts here, then a draft the server holds that no draft here owns (the
    /// newest). A draft of this device whose server copy is in the conversation is offered as that draft, never as
    /// the copy: on its way out (Undo Send) it isn't offered at all.
    func draftOffer(in thread: ThreadDetailModel) -> DraftOffer? {
        guard let key = Self.threadKey(for: thread) else { return nil }
        if let parked = parkedDrafts[key] { return .parked(parked, threadKey: key) }
        if let saved = savedReplies[key] { return .saved(saved) }
        return thread.drafts.last { $0.localDraftID == nil }.map(DraftOffer.server)
    }

    /// Reads `thread`'s saved reply (a store read, so not in a view's body): the shells call it as the thread
    /// shows and as its drafts change (`ThreadDraftOfferRefresh`); it is read again whenever a draft is saved or
    /// ended.
    func refreshDraftOffer(in thread: ThreadDetailModel?) {
        offerThread = thread
        guard let thread, let key = Self.threadKey(for: thread) else {
            if !savedReplies.isEmpty { savedReplies = [:] }
            return
        }
        let saved = savedReplyDraft(Self.conversationIDs(of: thread))
        let next = saved.map { [key: $0] } ?? [:]
        if next != savedReplies { savedReplies = next }
    }

    /// What a saved reply to `thread` names: its thread and message IDs, and the drafts here whose server copies
    /// are in it.
    static func conversationIDs(of thread: ThreadDetailModel) -> [String] {
        thread.messages.flatMap { [$0.sourceThreadID?.rawValue, $0.id].compactMap(\.self) }
            + thread.drafts.compactMap(\.localDraftID)
    }

    /// Continue Draft, on both apps: the draft opens in the reply (the iPhone's card, the Mac's inline reply) on
    /// its own draft, so editing and sending go on with it. A server draft's reply takes its copy over with its
    /// first save, so the copy is replaced, and erased once it is sent.
    @discardableResult
    func continueDraft(_ offer: DraftOffer, in thread: ThreadDetailModel) async -> ComposePresentation {
        switch offer {
        case let .parked(_, key):
            return await continueParkedDraft(threadKey: key) ? .embedded : .none
        case let .saved(snapshot):
            guard let anchor = Self.answeredMessage(rfcMessageID: snapshot.replyContext?.rfcMessageID, in: thread)
            else { return .none }
            return await presentInPlace(.reply(messageID: anchor.id), messageID: anchor.id)
        case let .server(draft):
            guard let continued = Self.continuingReply(
                to: draft, in: thread, signatures: composer.signatures?.signatures ?? []
            ) else { return .none }
            return await presentInPlace(
                .continueDraft(continued.snapshot, anchorMessageID: continued.anchorMessageID),
                messageID: continued.anchorMessageID
            )
        }
    }

    /// The Mac's reply shows inline; elsewhere (the iPhone) as the card under the conversation.
    private func presentInPlace(_ request: ComposeRequest, messageID: String) async -> ComposePresentation {
        guard policy != .inlineReplies else { return await self.request(request) }
        return await presentCard(request, messageID: messageID, mode: .reply)
    }

    /// The message a draft replying to `rfcMessageID` answers in `thread`: that one, else the conversation's last.
    static func answeredMessage(rfcMessageID: String?, in thread: ThreadDetailModel) -> ThreadMessageModel? {
        thread.messages.last { rfcMessageID != nil && $0.rfcMessageID == rfcMessageID } ?? thread.messages.last
    }

    /// The reply continuing a server draft: its recipients, subject and text, answering the message it replies to,
    /// with that message's quote back as the quote (and a signature from `signatures` ending it as the signature),
    /// unsaved so it saves at once, and naming the server copy it takes over. Nil when there's no message to answer.
    static func continuingReply(
        to draft: ThreadDraftModel, in thread: ThreadDetailModel, signatures: [MailSignature]
    ) -> (snapshot: ComposerRestoreSnapshot, anchorMessageID: String)? {
        guard let answered = answeredMessage(rfcMessageID: draft.inReplyTo, in: thread) else { return nil }
        let recipient = draft.to.first ?? SourceVerifiedReplyTarget.recipient(for: answered) ?? answered.sender
        guard let context = replyContext(for: answered, subject: draft.subject, recipient: recipient, cc: draft.cc)?
            .replying(toAll: draft.to.count + draft.cc.count > 1) else { return nil }
        let snapshot = ComposerRestoreSnapshot(
            to: draft.to.joined(separator: ", "),
            cc: draft.cc.joined(separator: ", "),
            bcc: draft.bcc.joined(separator: ", "),
            subject: draft.subject,
            bodyMarkdown: MarkdownEmailRenderer.canonicalize(draft.bodyText),
            presentationMode: .reply(recipient: context.recipient, subject: draft.subject),
            replyContext: context,
            includesQuotedHistory: false,
            fromAccountID: draft.accountID,
            hasUnsavedEdits: true,
            replacesServerDraft: draft.serverCopy
        )
        return (snapshot.reclaimingReplyParts(quoting: context, signatures: signatures), answered.id)
    }

    /// A server draft's reply, prepared as a restored draft never saved (it autosaves at once) and shown in the
    /// conversation; a window where replies open in windows.
    private func presentContinuedDraft(
        _ snapshot: ComposerRestoreSnapshot, anchorMessageID: String, in thread: ThreadDetailModel?
    ) async -> ComposePresentation {
        guard policy == .inlineReplies || policy == .embedded else { return await restoreComposer(from: snapshot) }
        composer.restore(from: snapshot)
        placeCaretAfterWriting()
        return presentEmbedded(anchor: anchorMessageID, in: thread)
    }

    func switchCard(to mode: ReplyMode) async {
        guard isPresented, switchesReplyMode, let card = cardReply, ReplyMode.isChoosable(mode, current: card.mode) else { return }
        if card.mode != .forward, mode != .forward {
            guard let thread = thread(), let message = thread.messages.first(where: { $0.id == card.messageID }) else { return }
            let own = ownAddresses()
            let inSent = isInSentFolder(message.id)
            let recipients: (to: String, cc: [String]) = if mode == .replyAll {
                Self.ownMessageReplyRecipients(for: message, replyAll: true, ownAddresses: own, inSentFolder: inSent)
                    ?? Self.replyAllRecipients(message: message, ownAddresses: own)
            } else {
                Self.ownMessageReplyRecipients(for: message, replyAll: false, ownAddresses: own, inSentFolder: inSent)
                    ?? (replyContext(for: message, in: thread)?.recipient ?? composer.to, [])
            }
            if mode == .replyAll {
                // Everyone it answers joins whoever the reply already goes to: a recipient the
                // user added stays.
                composer.to = Self.mergingRecipients(composer.to, adding: [recipients.to])
                composer.cc = Self.mergingRecipients(composer.cc, adding: recipients.cc, except: composer.to)
            } else {
                composer.to = recipients.to
                composer.cc = recipients.cc.joined(separator: ", ")
            }
            composer.noteReplyMode(toAll: mode == .replyAll)
            cardReply?.mode = mode
            return
        }
        // Only what the person wrote comes along: the forwarded message (or nothing, back to a
        // reply) is the new mode's own.
        let written = MailQuoteParts.split(composer.bodyMarkdown).authored
        let style = embeddedStyle
        if composer.lastDraftID != nil { try? await composer.discardDraft() }
        requestedStyle = style
        // The draft that was open has just been deleted, and what was written comes along.
        startsNewReply = true
        defer { startsNewReply = false }
        let next: ComposeRequest = switch mode {
        case .reply: .reply(messageID: card.messageID)
        case .replyAll: .replyAll(messageID: card.messageID)
        case .forward: .forward(messageID: card.messageID)
        }
        let presentation = await self.request(next)
        guard presentation == .embedded else { return }
        cardReply = CardReply(messageID: card.messageID, mode: mode)
        if !written.isEmpty { composer.bodyMarkdown = Self.carrying(written, into: composer.bodyMarkdown) }
    }

    /// `field`'s recipients, then each of `adding` (itself a list) not already in it or in
    /// `except`, compared by address.
    static func mergingRecipients(_ field: String, adding: [String], except: String = "") -> String {
        var entries = RecipientTokenModel.listParts(field).map { $0.trimmingCharacters(in: .whitespaces) }
        var seen = Set((entries + RecipientTokenModel.listParts(except)).map { MailSenderDisplay.address($0).lowercased() })
        for entry in adding.flatMap(RecipientTokenModel.listParts) {
            let trimmed = entry.trimmingCharacters(in: .whitespaces)
            let address = MailSenderDisplay.address(trimmed).lowercased()
            guard !address.isEmpty, seen.insert(address).inserted else { continue }
            entries.append(trimmed)
        }
        return entries.joined(separator: ", ")
    }

    /// `written` ahead of the body a freshly opened mode starts with (a forward's header and
    /// original, a signature), a blank line between them.
    static func carrying(_ written: String, into freshBody: String) -> String {
        let fresh = freshBody.trimmingCharacters(in: .whitespacesAndNewlines)
        return MailQuoteParts.joined(authored: written, quoted: fresh.isEmpty ? nil : fresh)
    }

    /// ↗: the card becomes the full sheet, on To when its "To:" was tapped.
    func expandCard(onRecipients: Bool = false) {
        guard isPresented, embeddedStyle == .card else { return }
        opensSheetOnRecipients = onRecipients
        embeddedStyle = .sheet
    }

    /// Leaving the conversation closes its card, saving what was written as a draft.
    func closeCard() {
        guard isPresented, embeddedStyle == .card else { return }
        isPresented = false
    }

    /// Whether the sheet just expanded from the card's "To:" should open on To. True once.
    func takeSheetOpensOnRecipients() -> Bool {
        defer { opensSheetOnRecipients = false }
        return opensSheetOnRecipients
    }

    // MARK: - Inline replies (the Mac)

    /// The key a thread's inline reply and parked draft are kept under: its thread ID, else its
    /// first message's.
    static func threadKey(for thread: ThreadDetailModel) -> String? {
        thread.messages.first.map { $0.sourceThreadID?.rawValue ?? $0.id }
    }

    /// What the reader showing `threadKey` means for an inline reply: that thread (`.some`),
    /// no thread at all (`.some(nil)`: the user cleared the selection), or nothing to act on
    /// (nil): the snapshot merely lacks the thread for a moment while the selection stands.
    static func readerChange(threadKey: String?, selectionCleared: Bool) -> String?? {
        if let threadKey { return .some(threadKey) }
        return selectionCleared ? .some(nil) : nil
    }

    /// The reader now shows `threadKey` (nil: no thread at all). The inline reply of another
    /// thread is saved, parked for Continue Draft, and collapsed. A request made since this was
    /// called wins: then nothing happens.
    func readerShowsThread(_ threadKey: String?) async {
        let generation = requestGeneration
        await serially {
            guard generation == self.requestGeneration, self.policy == .inlineReplies, self.isPresented,
                  self.inlineThreadKey != threadKey else { return }
            // Once started it finishes (park and let go) even if a request arrives meanwhile;
            // that request's own set-aside then has nothing to do, so the reply is saved once.
            await self.setAsideNow(standsDownForNewerRequests: false)
        }
    }

    /// Saves the open inline reply and closes it. One with something written is parked for its
    /// thread (marked unsaved when the save failed); an untouched one is simply dropped. When
    /// anything moved the composer on during the save (a new request, another draft, a close),
    /// nothing is parked or closed.
    func setAsideInlineDraft() async {
        await serially { await self.setAsideNow() }
    }

    private func setAsideNow(standsDownForNewerRequests: Bool = true) async {
        guard isPresented else { return }
        let key = inlineThreadKey
        let anchor = inlineAnchorMessageID
        let generation = requestGeneration
        let draft = composer.draftGeneration
        // Set aside on its own (no one pressed anything): text that just failed to save isn't
        // sent again at once.
        let saved = await composer.saveBeforeClosing(retryingRecentFailure: false)
        guard draft == composer.draftGeneration, isPresented,
              !standsDownForNewerRequests || generation == requestGeneration else { return }
        if let key, let anchor, composer.hasDraftContent, composer.hasEditsSinceOpen, !composer.isSendScheduled {
            parkedDrafts[key] = ParkedInlineDraft(snapshot: composer.restorationSnapshot, anchorMessageID: anchor,
                                                  isSaved: saved)
        }
        composer.relinquishDraft()
        isPresented = false
    }

    /// Continue Draft: reopens the reply parked for `threadKey` inline, on its own draft, so
    /// nothing is saved twice. The reply open meanwhile (if any) is set aside in its place.
    /// False when none is parked.
    @discardableResult
    func continueParkedDraft(threadKey: String) async -> Bool {
        await serially {
            self.requestGeneration &+= 1
            guard let parked = self.parkedDrafts.removeValue(forKey: threadKey) else { return false }
            if self.isPresented { await self.setAsideNow() }
            self.composer.restore(from: parked.snapshot)
            if parked.isSaved { self.composer.markOpened() } else { self.composer.reopenUnsaved() }
            self.isPresented = true
            self.inlineAnchorMessageID = parked.anchorMessageID
            self.inlineThreadKey = threadKey
            return true
        }
    }

    /// Discard on a parked reply whose save failed: what it held since its last save is
    /// dropped (anything saved stays in Drafts).
    func forgetParkedDraft(threadKey: String) {
        parkedDrafts[threadKey] = nil
    }

    /// ⌥⌘↩: moves the open inline reply into a window. The reply is saved first (waiting for
    /// a save already writing) and the window restores it on the same draft; the inline
    /// composer then lets the draft go and never writes it again. When the save fails on a
    /// draft that's already in Drafts, the reply stays inline and says so, since the window
    /// would reopen the older saved copy. Nil when nothing moved.
    func popOutInlineDraft() async -> PlainpostComposerWindowRequest? {
        await serially {
            guard self.isPresented else { return nil }
            self.requestGeneration &+= 1
            let saved = await self.composer.saveBeforeClosing()
            guard self.isPresented else { return nil }
            guard saved || self.composer.lastDraftID == nil else {
                self.composer.statusMessage = Self.popOutUnsavedStatus
                return nil
            }
            let snapshot = self.composer.restorationSnapshot
            self.composer.relinquishDraft()
            self.isPresented = false
            return .restore(snapshot)
        }
    }

    /// ⌘⇧, on the Mac's inline reply, and the iPhone's Discard Draft: the draft is deleted without
    /// asking and compose closes, with Undo offered while there was something to bring back. When
    /// the delete fails it stays open and says so.
    func discardWithUndo() async {
        await serially {
            guard self.isPresented else { return }
            self.requestGeneration &+= 1
            let anchor = self.inlineAnchorMessageID
            let key = self.inlineThreadKey
            guard let snapshot = try? await self.composer.discardWithUndo() else {
                if self.composer.statusMessage == nil { self.isPresented = false }
                return
            }
            self.offerUndo(of: DiscardedDraft(
                snapshot: snapshot, inline: anchor.flatMap { anchor in key.map { (anchor, $0) } }
            ))
            self.isPresented = false
        }
    }

    /// Dictated words whose draft is gone, kept here until they're copied or dismissed.
    @Published private(set) var savedDictation: String?

    func keepDictation(_ transcript: String) {
        savedDictation = savedDictation.map { $0 + "\n\n" + transcript } ?? transcript
    }

    func forgetDictation() {
        savedDictation = nil
    }

    /// A compose window's discard: this mailbox window shows its toast.
    func offerUndoOfWindowDiscard(_ snapshot: ComposerRestoreSnapshot) {
        offerUndo(of: DiscardedDraft(snapshot: snapshot, inline: nil))
    }

    /// The discard's Undo on the ledger, with its toast. The snapshot is all it needs, so it stays its ten minutes.
    private func offerUndo(of discarded: DiscardedDraft) {
        discardedDraft = discarded
        undoLedger?.registerHost(UndoLedger.HostAction(kind: .draftDiscard) { [weak self] in
            guard let self else { return false }
            await self.presentUndone(await self.undoDiscard(discarded))
            return true
        }, title: discarded.toast.title, toast: discarded.toast)
    }

    /// Undo of the newest discard (`discardedDraft`); `undoDiscard(_:)` for a given one.
    func undoDiscard() async -> ComposePresentation {
        guard let discarded = discardedDraft else { return .none }
        return await undoDiscard(discarded)
    }

    /// The toast's Undo, or Z: an inline reply reopens under its message while the reader still shows
    /// that conversation, setting aside any reply open there now. Otherwise it opens in a window,
    /// as a saved draft does. The draft saves again either way.
    func undoDiscard(_ discarded: DiscardedDraft) async -> ComposePresentation {
        await serially {
            if self.discardedDraft == discarded { self.discardedDraft = nil }
            self.requestGeneration &+= 1
            guard let inline = discarded.inline, self.thread().flatMap(Self.threadKey(for:)) == inline.threadKey else {
                return .window(.restore(discarded.snapshot))
            }
            if self.isPresented { await self.setAsideNow() }
            self.composer.restore(from: discarded.snapshot)
            self.composer.reopenUnsaved()
            self.placeCaretAfterWriting()
            self.isPresented = true
            self.inlineAnchorMessageID = inline.anchorMessageID
            self.inlineThreadKey = inline.threadKey
            return .embedded
        }
    }

    static let popOutUnsavedStatus = "This reply couldn't be saved, so it stays here. Try again."

    /// A draft was sent or deleted somewhere: a parked copy of it goes, and the inline reply
    /// lets it go when another composer (a window) ended it.
    private func draftEnded(_ draftID: String, by sender: AnyObject?) {
        for (key, parked) in parkedDrafts where parked.snapshot.draftID == draftID {
            parkedDrafts[key] = nil
        }
        if isPresented, sender !== composer, composer.lastDraftID == draftID {
            composer.relinquishDraft()
            isPresented = false
        }
        // A saved reply that went (sent, discarded) is no longer offered.
        if savedReplies.values.contains(where: { $0.draftID == draftID }) { savedReplies = savedReplies.filter { $0.value.draftID != draftID } }
        draftsChanged()
    }
}

extension ComposeRequest {
    /// Whether `.inlineReplies` shows this request in the thread.
    var opensInline: Bool {
        switch self {
        case .reply, .replyAll, .forward, .aiDraftReply, .aiDraftReplyAll, .quickReply, .replyDraftingWithAI, .continueDraft: true
        case .new, .mailto, .sendAgain, .restore, .undoLatestSend, .restoreFailedSend: false
        }
    }
}
