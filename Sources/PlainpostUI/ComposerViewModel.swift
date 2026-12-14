import Combine
import Foundation
import PlainpostCore
import PlainpostDB

public enum PlainpostComposerWindowRequest: Codable, Hashable, Sendable {
    case newMessage
    case reply(sourceMessageID: String)
    case replyAll(sourceMessageID: String)
    case forward(sourceMessageID: String)
    case sendAgain(sourceMessageID: String)
    case aiReply(sourceMessageID: String, bodyMarkdown: String, recipient: String)
    case aiReplyAll(sourceMessageID: String, bodyMarkdown: String)
    case quickReply(sourceMessageID: String, templateID: String)
    /// A reply whose window starts Draft reply as it opens (Draft Reply with AI).
    case replyDraftingWithAI(sourceMessageID: String)
    case restore(ComposerRestoreSnapshot)
}

/// A draft that ended (sent or deleted) in some composer, so other composers and parked copies
/// drop it.
@MainActor
enum ComposeDraftEvents {
    static let ended = Notification.Name("PlainpostComposeDraftEnded")
    /// A draft was saved, or came back (Undo Send).
    static let saved = Notification.Name("PlainpostComposeDraftSaved")

    static func postEnded(_ draftIDs: [String], by sender: AnyObject?, center: NotificationCenter = .default) {
        draftIDs.forEach { postEnded($0, by: sender, center: center) }
    }

    static func postEnded(_ draftID: String, by sender: AnyObject?, center: NotificationCenter = .default) {
        center.post(name: ended, object: sender, userInfo: ["draftID": draftID])
    }

    static func postSaved(_ draftID: String, center: NotificationCenter = .default) {
        center.post(name: saved, object: nil, userInfo: ["draftID": draftID])
    }
}

public enum ComposerPresentationPolicy: Equatable, Sendable {
    case embedded
    case runtimeWindow
    case snapshotWindow
    /// The Mac: Reply, Reply All, Forward, Quick Reply and AI replies open inline in the thread,
    /// under the message they answer; New Message, Send Again and a restored draft open a
    /// window of their own.
    case inlineReplies

    public func windowRequest(
        runtimeRequest: PlainpostComposerWindowRequest,
        snapshot: ComposerRestoreSnapshot
    ) -> PlainpostComposerWindowRequest? {
        switch self {
        case .embedded:
            nil
        case .runtimeWindow:
            runtimeRequest
        case .snapshotWindow:
            .restore(snapshot)
        case .inlineReplies:
            Self.opensInline(runtimeRequest) ? nil : runtimeRequest
        }
    }

    /// Whether `request` answers a message in the open thread, so `.inlineReplies` shows it
    /// there rather than in a window.
    public static func opensInline(_ request: PlainpostComposerWindowRequest) -> Bool {
        switch request {
        case .reply, .replyAll, .forward, .aiReply, .aiReplyAll, .quickReply, .replyDraftingWithAI: true
        case .newMessage, .sendAgain, .restore: false
        }
    }
}

public struct ComposerReplyContext: Codable, Equatable, Hashable, Sendable {
    public let sourceThreadID: ThreadID?
    public let sourceMessageID: MessageID
    public let rfcMessageID: String?
    public let sourceInReplyTo: String?
    public let references: [String]
    public let recipient: String
    public let subject: String
    public let senderName: String
    public let dateLabel: String
    public let quotedBody: String
    public let cc: [String]
    /// Reply All (true) or Reply: the mode the reply was opened in, kept with it (a parked or
    /// popped-out reply, and the saved draft: `Draft.repliesToAll`), so ↩ ▾ never has to guess
    /// it from who is on Cc.
    public var repliesToAll: Bool = false

    public init(
        sourceThreadID: ThreadID?,
        sourceMessageID: MessageID,
        rfcMessageID: String?,
        sourceInReplyTo: String? = nil,
        references: [String],
        recipient: String,
        subject: String,
        senderName: String,
        dateLabel: String,
        quotedBody: String,
        cc: [String] = []
    ) {
        self.sourceThreadID = sourceThreadID
        self.sourceMessageID = sourceMessageID
        self.rfcMessageID = rfcMessageID
        self.sourceInReplyTo = sourceInReplyTo
        self.references = references
        self.recipient = recipient
        self.subject = subject
        self.senderName = senderName
        self.dateLabel = dateLabel
        self.quotedBody = quotedBody
        self.cc = cc
    }

    private enum CodingKeys: String, CodingKey {
        case sourceThreadID
        case sourceMessageID
        case rfcMessageID
        case sourceInReplyTo
        case references
        case recipient
        case subject
        case senderName
        case dateLabel
        case quotedBody
        case cc
        case repliesToAll
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        sourceThreadID = try container.decodeIfPresent(ThreadID.self, forKey: .sourceThreadID)
        sourceMessageID = try container.decode(MessageID.self, forKey: .sourceMessageID)
        rfcMessageID = try container.decodeIfPresent(String.self, forKey: .rfcMessageID)
        sourceInReplyTo = try container.decodeIfPresent(String.self, forKey: .sourceInReplyTo)
        references = try container.decode([String].self, forKey: .references)
        recipient = try container.decode(String.self, forKey: .recipient)
        subject = try container.decode(String.self, forKey: .subject)
        senderName = try container.decode(String.self, forKey: .senderName)
        dateLabel = try container.decode(String.self, forKey: .dateLabel)
        quotedBody = try container.decode(String.self, forKey: .quotedBody)
        cc = try container.decodeIfPresent([String].self, forKey: .cc) ?? []
        repliesToAll = try container.decodeIfPresent(Bool.self, forKey: .repliesToAll) ?? false
    }

    /// The same context, opened as Reply All (true) or Reply.
    public func replying(toAll: Bool) -> ComposerReplyContext {
        var context = self
        context.repliesToAll = toAll
        return context
    }
}

/// What a forward quotes: the original's subject, sender, date, and body.
public struct ComposerForwardContext: Codable, Equatable, Hashable, Sendable {
    public let sourceMessageID: MessageID
    public let subject: String
    public let senderName: String
    public let senderAddress: String
    public let dateLabel: String
    public let quotedBody: String

    public init(
        sourceMessageID: MessageID,
        subject: String,
        senderName: String,
        senderAddress: String,
        dateLabel: String,
        quotedBody: String
    ) {
        self.sourceMessageID = sourceMessageID
        self.subject = subject
        self.senderName = senderName
        self.senderAddress = senderAddress
        self.dateLabel = dateLabel
        self.quotedBody = quotedBody
    }
}

/// What Send Again copies from a sent message into a new draft.
public struct ComposerSendAgainContext: Equatable, Hashable, Sendable {
    public let sourceMessageID: MessageID
    public let to: [String]
    public let cc: [String]
    /// Only ever the user's own Bcc: Send Again is offered on the user's own messages.
    public let bcc: [String]
    public let subject: String
    public let body: String

    public init(
        sourceMessageID: MessageID, to: [String], cc: [String], bcc: [String] = [], subject: String, body: String
    ) {
        self.sourceMessageID = sourceMessageID
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.body = body
    }
}

public protocol ComposerHandling: Sendable {
    func saveDraft(input: ComposerDraftInput) throws -> Draft
    /// Whether `saveDraft` (and a session's `discardDraft`) may run off the main actor: the
    /// handler touches no main-actor state, so the composer runs its write on a background task
    /// and the window never waits on it (R4 M3: the Mac's write is an XPC round trip to the
    /// service's core, up to 30 s). False by default: the write runs where the composer is.
    var writesOffMainActor: Bool { get }
}

public extension ComposerHandling {
    var writesOffMainActor: Bool { false }
}

public protocol ComposerDraftSessionHandling: ComposerHandling {
    func beginNewDraftSession()
    /// Rehydrates an existing draft identity (after an undo/failure restore, or a reopened draft). `revision` is the
    /// stored revision the draft is at (#77), which the session's first save names as its base; nil checks nothing.
    func restoreDraftSession(draftID: String, revision: Int64?)
    func discardDraft(draftID: String) throws
}

public struct UnavailableComposerDraftHandler: ComposerHandling {
    public init() {}
    public func saveDraft(input _: ComposerDraftInput) throws -> Draft {
        throw PlainpostError.validationFailed("No authenticated sender identity is available for this account.")
    }
}

public struct DirectComposerSendResult: Equatable, Sendable {
    public let messageID: String
    public let remoteSentCopyAppended: Bool
    /// The send is queued for, or admitted by, the Sync Node and has not gone
    /// out yet: the UI must not report it as sent.
    public let isQueuedForSyncNode: Bool

    public init(messageID: String, remoteSentCopyAppended: Bool, isQueuedForSyncNode: Bool = false) {
        self.messageID = messageID
        self.remoteSentCopyAppended = remoteSentCopyAppended
        self.isQueuedForSyncNode = isQueuedForSyncNode
    }
}

public protocol AsyncComposerHandling: Sendable {
    func saveDraft(input: ComposerDraftInput) async throws -> Draft
    func discardDraft(draftID: String) async throws
    /// Starts a new composer session and releases any remote draft identity.
    func beginNewDraftSession()
    /// Rehydrates an existing remote draft identity after undo/failure restore, at the stored `revision` its first
    /// save is checked against (#77; nil checks nothing).
    func restoreDraftSession(draftID: String, revision: Int64?)
}

public extension AsyncComposerHandling {
    func discardDraft(draftID _: String) async throws {
        throw PlainpostError.validationFailed("This saved draft cannot be deleted here.")
    }
    func beginNewDraftSession() {}
    func restoreDraftSession(draftID _: String, revision _: Int64?) {}
}

/// Delivers a message that the local user explicitly sent from the composer.
/// Agent/MCP sends intentionally use `SendRequestRepository` instead.
public protocol DirectComposerSending: Sendable {
    func send(draft: Draft) async throws -> DirectComposerSendResult
}

@MainActor
public protocol ComposerSendScheduling: AnyObject {
    var isSendPending: Bool { get }

    @discardableResult
    func schedule(draft: Draft, restoring snapshot: ComposerRestoreSnapshot) -> Bool

    /// Send Separately: `drafts` (one per recipient) behind one Undo window. `snapshot` is the
    /// message as composed, its `fanOutDraftIDs` naming drafts 2..N.
    @discardableResult
    func schedule(drafts: [Draft], restoring snapshot: ComposerRestoreSnapshot) -> Bool

    /// ⇧⌘↩ Send & Done: the send, with the conversation shown Done at once and held on it.
    @discardableResult
    func schedule(draft: Draft, restoring snapshot: ComposerRestoreSnapshot, doneTarget: SendAndDoneTarget?) -> Bool

    /// Send Separately under ⇧⌘↩.
    @discardableResult
    func schedule(drafts: [Draft], restoring snapshot: ComposerRestoreSnapshot, doneTarget: SendAndDoneTarget?) -> Bool
}

public extension ComposerSendScheduling {
    /// A scheduler without Send & Done just sends.
    @discardableResult
    func schedule(draft: Draft, restoring snapshot: ComposerRestoreSnapshot, doneTarget: SendAndDoneTarget?) -> Bool {
        schedule(draft: draft, restoring: snapshot)
    }

    @discardableResult
    func schedule(drafts: [Draft], restoring snapshot: ComposerRestoreSnapshot, doneTarget: SendAndDoneTarget?) -> Bool {
        schedule(drafts: drafts, restoring: snapshot)
    }

    /// A scheduler without batches takes one draft only.
    @discardableResult
    func schedule(drafts: [Draft], restoring snapshot: ComposerRestoreSnapshot) -> Bool {
        guard drafts.count == 1, let draft = drafts.first else { return false }
        return schedule(draft: draft, restoring: snapshot)
    }
}

public struct ComposerDraftInput: Equatable, Sendable {
    public let to: String
    public let cc: String
    public let bcc: String
    public let subject: String
    public let bodyPlain: String
    public let bodyMarkdown: String
    public let sourceThreadID: ThreadID?
    public let inReplyTo: String?
    public let references: [String]
    public let attachments: [DraftAttachment]
    public let scheduledSendAt: Date?
    public let followUpAt: Date?
    public let followUpAlerts: Bool?
    public let aiGenerated: Bool
    /// A reply's mode, Reply All (true) or Reply, saved with the draft.
    public let repliesToAll: Bool
    /// The server copy of the draft this one continues, which the save takes over (`Draft.serverDraftUID` in
    /// `serverDraftMailboxID`); nil for anything else.
    public var serverDraft: ServerDraftCopy?
    /// The Send Later on this device that holds the draft, while the composer edits it in place (#96): the save keeps
    /// that job and moves its pin to the edit (`DraftRevisionCheck.sendLaterJobID`). Nil for anything else.
    public var sendLaterJobID: String?

    public init(
        to: String,
        cc: String,
        bcc: String,
        subject: String,
        bodyPlain: String,
        bodyMarkdown: String? = nil,
        sourceThreadID: ThreadID? = nil,
        inReplyTo: String? = nil,
        references: [String] = [],
        attachments: [DraftAttachment] = [],
        scheduledSendAt: Date? = nil,
        followUpAt: Date? = nil,
        followUpAlerts: Bool? = nil,
        aiGenerated: Bool = false,
        repliesToAll: Bool = false
    ) {
        self.aiGenerated = aiGenerated
        self.repliesToAll = repliesToAll
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyPlain = bodyPlain
        self.bodyMarkdown = bodyMarkdown ?? MarkdownEmailRenderer.canonicalize(bodyPlain)
        self.sourceThreadID = sourceThreadID
        self.inReplyTo = inReplyTo
        self.references = references
        self.attachments = attachments
        self.scheduledSendAt = scheduledSendAt
        self.followUpAt = followUpAt
        self.followUpAlerts = followUpAlerts
    }
}

/// A draft's copy on the server: its folder and UID. A reply continuing another device's or app's draft names it,
/// and the core takes it over with the reply's first save.
public struct ServerDraftCopy: Codable, Equatable, Hashable, Sendable {
    public let mailboxPath: String
    public let uid: Int

    public init(mailboxPath: String, uid: Int) {
        self.mailboxPath = mailboxPath
        self.uid = uid
    }
}

public enum ComposerPresentationMode: Codable, Equatable, Hashable, Sendable {
    case newMessage
    case reply(recipient: String, subject: String)
}

public extension ComposerRestoreSnapshot {
    static func preview() -> ComposerRestoreSnapshot {
        ComposerRestoreSnapshot(
            to: "alice@example.com",
            cc: "",
            bcc: "",
            subject: "Undo send",
            bodyMarkdown: "Body",
            attachments: [],
            presentationMode: .newMessage,
            replyContext: nil,
            includesQuotedHistory: true
        )
    }
}

/// A picked-files import in progress: the file being read and how many are done.
public struct ComposerAttachmentImport: Equatable, Sendable {
    public let filename: String
    public let completed: Int
    public let total: Int
}

public protocol ComposerDraftStore: DraftRepository {}

#if DEBUG
extension InMemoryMailStore: ComposerDraftStore {}
#endif
extension SQLiteMailStore: ComposerDraftStore {}

enum ComposerDraftBuilder {
    static func makeDraft(
        input: ComposerDraftInput,
        id: DraftID,
        accountID: AccountID,
        from: EmailAddress,
        actor: Actor
    ) throws -> Draft {
        let to = parseRecipients(input.to)
        let cc = parseRecipients(input.cc)
        let bcc = parseRecipients(input.bcc)
        return Draft(
            id: id,
            accountID: accountID,
            from: from,
            to: to,
            cc: cc,
            bcc: bcc,
            subject: input.subject.trimmingCharacters(in: .whitespacesAndNewlines),
            bodyPlain: input.bodyPlain,
            bodyMarkdown: input.bodyMarkdown,
            createdBy: actor.id,
            aiGenerated: input.aiGenerated,
            sourceThreadID: input.sourceThreadID,
            inReplyTo: input.inReplyTo,
            references: input.references,
            attachments: input.attachments,
            serverDraftUID: input.serverDraft?.uid,
            serverDraftMailboxID: input.serverDraft?.mailboxPath,
            scheduledSendAt: input.scheduledSendAt,
            followUpAt: input.followUpAt,
            followUpAlerts: input.followUpAlerts,
            recipientNames: recipientNames(in: [input.to, input.cc, input.bcc]),
            repliesToAll: input.repliesToAll
        )
    }

    /// The names written in the fields (`Ann <ann@x>`, a chip picked with its name), keyed by
    /// the lowercased address; the first name given for an address wins.
    static func recipientNames(in fields: [String]) -> [String: String] {
        var names: [String: String] = [:]
        for token in fields.flatMap(RecipientTokenModel.listEntries) {
            guard let name = token.name, !name.isEmpty else { continue }
            let key = token.address.lowercased()
            if names[key] == nil { names[key] = name }
        }
        return names
    }

    static func recipientsAreSendable(to: String, cc: String, bcc: String) -> Bool {
        let recipients = [to, cc, bcc].flatMap(parseRecipients)
        return !recipients.isEmpty && recipients.allSatisfy { $0.rawValue.isPlausibleEmailAddress }
    }

    /// The recipients in a field's text, read exactly as the recipient chips read it
    /// (`RecipientTokenModel.listEntries`): it splits at commas, semicolons and line breaks
    /// outside quotes and angle brackets, and between addresses within a piece, and
    /// `Name <address>` becomes its address. The draft's recipients are envelope addresses
    /// (`RCPT TO`), and a reply, a restored draft or a paste can put named ones in the field.
    /// Nothing is dropped: text that isn't an address stays an entry of its own, which is not
    /// a plausible address, so Send waits for it to be fixed.
    static func parseRecipients(_ rawValue: String) -> [EmailAddress] {
        // Drafts may contain a name or partially typed address. Validation is
        // applied when sending, after the recipient has been completed.
        RecipientTokenModel.listEntries(rawValue).map { EmailAddress($0.address) }
    }
}

public final class ComposerDraftService<Store: ComposerDraftStore>: ComposerHandling, @unchecked Sendable {
    private let store: Store
    private let accountID: AccountID
    private let from: EmailAddress
    private let actor: Actor
    private let idGenerator: @Sendable () -> DraftID

    public init(
        store: Store,
        accountID: AccountID,
        from: EmailAddress,
        actor: Actor,
        idGenerator: @escaping @Sendable () -> DraftID = { DraftID("drf_\(UUID().uuidString.lowercased())") }
    ) {
        self.store = store
        self.accountID = accountID
        self.from = from
        self.actor = actor
        self.idGenerator = idGenerator
    }

    public func saveDraft(input: ComposerDraftInput) throws -> Draft {
        let draft = try makeDraft(input: input)
        _ = try draft.validated()
        return try store.createDraft(draft, actor: actor)
    }

    private func makeDraft(input: ComposerDraftInput) throws -> Draft {
        try ComposerDraftBuilder.makeDraft(
            input: input,
            id: idGenerator(),
            accountID: accountID,
            from: from,
            actor: actor
        )
    }
}

/// Where the iPhone header's save label stands: a fresh draft, edits not yet saved, a save
/// in flight, saved, or the last save failed.
public enum ComposerSaveState: Equatable, Sendable {
    case new, editing, saving, saved, failed
}

/// What the views show for one attachment: never its bytes, so a list or strip never copies
/// or compares the file itself.
public struct ComposeAttachmentItem: Equatable, Identifiable, Sendable {
    public let id: String
    public let filename: String
    public let mimeType: String
    public let byteCount: Int

    public init(_ attachment: DraftAttachment) {
        id = attachment.id
        filename = attachment.filename
        mimeType = attachment.mimeType
        byteCount = attachment.data.count
    }

    public var isImage: Bool { mimeType.lowercased().hasPrefix("image/") }

    /// "1.2 MB", for the strip's size badge.
    public var sizeText: String { ByteCountFormatter.string(fromByteCount: Int64(byteCount), countStyle: .file) }
}

/// The composer's state. It is `@Observable`, so a view redraws only for what it reads: typing
/// in the body changes `bodyMarkdown` and nothing a header or recipient row reads.
@MainActor
@Observable
public final class ComposerViewModel {
    public var to: String { didSet { if to != oldValue { draftDidChange(); recipientsDidChange() } } }
    public var cc: String { didSet { if cc != oldValue { draftDidChange(); recipientsDidChange() } } }
    public var bcc: String { didSet { if bcc != oldValue { draftDidChange(); recipientsDidChange() } } }
    public var subject: String { didSet { if subject != oldValue { draftDidChange() } } }
    /// The body's text, the editor's selection and AI ghost text. Views that draw the body
    /// read it; nothing else does, so typing redraws only the editor.
    public let body: ComposeBody
    /// The body's Markdown, a proxy over `body.text`. Every write goes through here, so an
    /// unchanged value is no edit and a change keeps the draft's bookkeeping in step.
    public var bodyMarkdown: String {
        get { body.text }
        set {
            guard newValue != body.text else { return }
            body.text = newValue
            let hasText = !newValue.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            if hasBodyText != hasText { hasBodyText = hasText }
            let authored = hasText && !MailQuoteParts.split(newValue).authored.isEmpty
            if hasAuthoredBodyText != authored { hasAuthoredBodyText = authored }
            draftDidChange()
        }
    }
    public var attachments: [DraftAttachment] {
        didSet {
            guard attachments != oldValue else { return }
            let items = attachments.map(ComposeAttachmentItem.init)
            if attachmentItems != items { attachmentItems = items }
            draftDidChange()
        }
    }
    /// The attachments as the views show them; kept in step with `attachments`.
    public private(set) var attachmentItems: [ComposeAttachmentItem] = []
    /// Whether the body has anything but white space. Send's state reads this, not the body,
    /// so typing doesn't redraw the header.
    public private(set) var hasBodyText = false
    /// Whether the body has text the person wrote above any quote: what AI rewrites need. Kept
    /// here so the AI button reads one flag instead of splitting the body on each render.
    public private(set) var hasAuthoredBodyText = false
    public private(set) var presentationMode: ComposerPresentationMode
    public internal(set) var isWorking: Bool
    /// What compose has to report, if anything. Setting it makes its kind neutral; a failure or a
    /// warning sets `statusKind` right after, so views colour it without reading its words.
    public internal(set) var statusMessage: String? {
        didSet { statusKind = .neutral }
    }
    /// What `statusMessage` says about the outcome.
    public internal(set) var statusKind: StatusKind = .neutral
    public internal(set) var lastDraftID: String?
    /// The stored revision of a saved draft (#77): what a restored draft session's first save is checked against, so a
    /// save elsewhere since is a conflict. Set by the runtime that owns the store; nil restores unchecked.
    @ObservationIgnored public var draftRevisionReader: (@Sendable (String) -> Int64?)?
    /// The message a forward quotes, for Send & Done; nil for anything else.
    public private(set) var forwardSourceMessageID: String?
    /// While ⇧⌘↩ sends: the conversation the scheduler shows Done with the send.
    @ObservationIgnored var sendAndDoneTarget: SendAndDoneTarget?
    public private(set) var lastSentMessageID: String?
    public private(set) var replyContext: ComposerReplyContext?
    public var includesQuotedHistory: Bool
    public internal(set) var isSendScheduled: Bool {
        didSet {
            // Its draft is on its way out: a parked or inline copy of it elsewhere is stale.
            if isSendScheduled, !oldValue, let lastDraftID { ComposeDraftEvents.postEnded(lastDraftID, by: self) }
        }
    }
    /// The composer holds edits that are neither saved nor sent. Content the
    /// composer was prepared with, or a restored saved draft, is not an edit.
    public private(set) var hasUnsavedChanges = false
    /// Original files a forward is still loading. The draft can't be sent until they arrive,
    /// so a forward never goes out silently without them.
    public private(set) var pendingForwardAttachmentCount = 0
    /// Why nothing can be sent right now, whatever the draft holds: the account is read-only.
    /// The composer shows it; nil lets Send follow the draft. Only the iPhone sheet sets it.
    public var sendBlockedReason: String?
    /// Draft with AI is writing this draft's body. Send waits, so the draft can't go out
    /// while its body is about to change.
    public internal(set) var isDraftingAIBody = false
    /// Picked files still being read into attachments. Send waits for them.
    public private(set) var attachmentImport: ComposerAttachmentImport?
    /// The reminder chosen in Remind Me, sent with the draft. Cleared when From moves to an
    /// account without reminders (D2).
    public var followUpAt: Date?
    /// Alert Me (D6): on unless the person turns it off.
    public var followUpAlerts = true
    /// Why a reminder was removed; shown where the status is.
    public private(set) var schedulingNotice: String?
    /// What a Send press said while there was nothing it could send ("Add a recipient first.").
    /// Send is always the lit accent (r7 panel, decided in r8): a press that can't send leaves
    /// this where the status shows instead. It follows the draft: each edit moves it to the next
    /// thing missing, and it goes once the message can be sent (`beginSend()`).
    public private(set) var sendNotice: String?
    /// Set while this composer edits a held scheduled message in place (D7).
    public private(set) var heldScheduledSend: ScheduledSendRow?
    /// Send Later and reminders for the From account, as the gate last answered. Cached, so a
    /// view reading them never makes the gate reload account sources mid-render; refreshed on
    /// the gate's changes, a From change, and `refreshSchedulingAvailability()`.
    public private(set) var sendLaterAvailability: SyncNodeFeatureAvailability = .hidden
    public private(set) var followUpAvailability: SyncNodeFeatureAvailability = .hidden
    /// A save the composer started itself (autosave, or saving on close) is in flight.
    public private(set) var isAutosaving = false
    /// The last save failed and nothing was saved since.
    public private(set) var lastSaveFailed = false
    /// The last save was refused by the draft's revision (#37): another device or window saved it since, or its copy
    /// is gone. Compose shows it with keep mine / keep both (`ComposeDraftConflictRow`, both apps) until a save
    /// lands or the person chooses.
    public private(set) var draftConflict: ComposeDraftConflict?
    @ObservationIgnored private var schedulingGate: (any SyncNodeFeatureGating)?
    /// Strong: the model never holds a composer, so there is no cycle.
    @ObservationIgnored private var scheduledMail: ScheduledMailModel?
    /// Remind Me's typed-time grammar for the follow-up picker: the Send Later model's (the core's).
    var reminderDateParser: (any ReminderDateParsing)? { scheduledMail?.reminderDateParser }
    @ObservationIgnored private var schedulingNow: () -> Date = Date.init
    /// Re-reads the cached availability when the gate's answers move (the Node going to fallback).
    @ObservationIgnored private var gateChanges: AnyCancellable?
    /// The runtime's snippet library: Insert Snippet lists it and `applyTemplate` records
    /// each use in it. Nil hides Insert Snippet.
    @ObservationIgnored public var templates: SnippetsViewModel?
    /// The runtime's signature library; nil means this composer adds no signature.
    @ObservationIgnored public var signatures: SignaturesViewModel?
    /// The signature that goes between what's written and the quote when the draft is built. The
    /// body never holds it, so changing it can't leave a copy behind.
    public private(set) var signatureID: String?
    /// The person picked `signatureID` in this draft (None counts), or the body already holds
    /// one: a From change leaves it alone.
    private(set) var signatureWasChosen = false
    /// An AI wrote or rewrote this draft's body; its saved draft says so.
    private(set) var aiGenerated = false
    /// The server copy of the draft this one continues (another device's or app's): saves carry it until one
    /// lands, which takes the copy over (the core replaces it with this draft's own, and erases it on send).
    @ObservationIgnored private(set) var replacesServerDraft: ServerDraftCopy?
    /// A reopened draft or Send Again: the body already holds whatever signature it has, so the
    /// picker is off and nothing can add a second copy.
    public private(set) var signatureIsInMessage = false
    /// The sender's address when the composer has no From choice (one account, or a Sync Node
    /// runtime). With a choice, the chosen account's address is used.
    @ObservationIgnored public var fixedSenderAddress: () -> String? = { nil }
    /// The sender's display name for `{{my.*}}` when the composer has no From choice (one
    /// account, or a Sync Node runtime). With a choice, the chosen account's name is used.
    @ObservationIgnored public var fixedSenderDisplayName: () -> String? = { nil }
    /// Names the app knows for an address, best first (recent correspondents, then Contacts).
    /// The view hosting the composer sets it.
    @ObservationIgnored public var recipientNameLookup: (String) -> [String] = { _ in [] }

    static let recipientNameUnknownStatus = "Recipient name unknown"
    static let templateUnavailableStatus = "That snippet was deleted, so the reply opened without it."

    public var isLoadingForwardAttachments: Bool { pendingForwardAttachmentCount > 0 }

    @ObservationIgnored var composer: ComposerHandling
    /// The accounts a new message can be sent from, when there's a choice; empty when the
    /// From account is fixed (a reply or forward, or only one account).
    public private(set) var fromAccounts: [Account] = []
    /// The account this draft is saved and sent through, when the composer chooses it.
    public private(set) var fromAccountID: AccountID? {
        didSet { if fromAccountID != oldValue { refreshSchedulingCache() } }
    }
    /// The address a reply or forward is sent from, shown (not offered) when there's more
    /// than one account.
    public private(set) var fixedFromAddress: String?
    @ObservationIgnored private let fromAccountSource: ComposerFromAccounts?
    /// Advances on every edit, so a save only settles the edits it read.
    @ObservationIgnored var editRevision: UInt64 = 0
    /// A `send()` has passed its checks and not yet returned.
    @ObservationIgnored var isSendInFlight = false
    /// Advances when an attachment import starts or is dropped, so a file read that finishes
    /// late never lands in a draft that was closed or replaced.
    @ObservationIgnored private var attachmentImportGeneration: UInt64 = 0
    /// Advances whenever the composer starts on another draft (new, reset, restore), so a
    /// save that finishes late never writes its draft ID into the next one.
    @ObservationIgnored var draftGeneration: UInt64 = 0
    /// What an AI body replaced, for `undoAIDraftBody`: the edit it was, and whether the draft
    /// had unsaved changes before it. Cleared by a save or send, after which Undo is an edit.
    @ObservationIgnored var aiBodyUndo: AIBodyUndo?

    /// Restored from a Send Separately that didn't reach everyone: Send sends separately again
    /// (`sendsAsSeparateMessages`) until the person chooses one message.
    public internal(set) var prefersSendingSeparately = false

    /// Which prepared draft the original files belong to, for the notice naming missing ones.
    private enum OriginalFilesPurpose { case forward, sendAgain }
    @ObservationIgnored private var originalFilesPurpose: OriginalFilesPurpose = .forward

    struct AIBodyUndo {
        let revision: UInt64
        let hadUnsavedChanges: Bool
        let wasAIGenerated: Bool
    }
    @ObservationIgnored let asyncComposer: (any AsyncComposerHandling)?
    @ObservationIgnored let sendScheduler: any ComposerSendScheduling
    /// Send Separately's extra drafts being discarded after a restore (Node drafts are a round
    /// trip). Tests wait on it.
    @ObservationIgnored var fanOutDiscard: Task<Void, Never>?

    /// Autosave: off until a host turns it on (`enableAutosave`). The iPhone sheet does.
    @ObservationIgnored public private(set) var autosavesDrafts = false
    @ObservationIgnored private var autosaveDelay: Duration = .seconds(2)
    @ObservationIgnored private var autosaveSleep: @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    /// The pending debounce, replaced by each edit.
    @ObservationIgnored private var autosaveDebounce: Task<Void, Never>?
    /// An autosave whose write has started. Send, Save and Delete wait for it first, so an
    /// older copy never lands after theirs.
    @ObservationIgnored private var autosaveWrite: Task<Void, Never>?
    /// The edit count when the composer was last shown (`markOpened`). What it was opened with
    /// (a reply's recipient and subject, a forward's quote) is the baseline: only edits after it
    /// are worth an autosave or a save on close.
    @ObservationIgnored private var openedRevision: UInt64 = 0
    /// A restored snapshot that was never saved: it is worth saving even untouched.
    @ObservationIgnored private var restoredUnsavedContent = false
    @ObservationIgnored private var opensWithUnsavedContent = false
    /// Content the person asked for went in before the composer opened (an AI-drafted body, a
    /// Quick Reply template): unlike quoted history or a reply-all Cc, it is worth a draft untouched.
    @ObservationIgnored private var holdsRequestedContent = false
    /// What the last successful save wrote, so an autosave of the same content is skipped.
    @ObservationIgnored var lastSavedInput: ComposerDraftInput?

    public init(
        composer: ComposerHandling,
        asyncComposer: (any AsyncComposerHandling)? = nil,
        directSender: any DirectComposerSending = UnconfiguredDirectComposerSender(),
        sendScheduler: (any ComposerSendScheduling)? = nil,
        to: String = "",
        cc: String = "",
        bcc: String = "",
        subject: String = "",
        bodyPlain: String = "",
        bodyMarkdown: String? = nil,
        attachments: [DraftAttachment] = [],
        presentationMode: ComposerPresentationMode = .newMessage,
        fromAccounts: ComposerFromAccounts? = nil
    ) {
        self.composer = composer
        self.fromAccountSource = fromAccounts
        self.asyncComposer = asyncComposer
        self.sendScheduler = sendScheduler ?? UndoSendCoordinator(sender: directSender)
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.body = ComposeBody(text: MarkdownEmailRenderer.canonicalize(bodyMarkdown ?? bodyPlain))
        self.attachments = attachments
        self.presentationMode = presentationMode
        self.isWorking = false
        self.replyContext = nil
        self.includesQuotedHistory = true
        self.isSendScheduled = false
        self.attachmentItems = attachments.map(ComposeAttachmentItem.init)
        self.hasBodyText = !(bodyMarkdown ?? bodyPlain).trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        self.hasAuthoredBodyText = !MailQuoteParts.split(MarkdownEmailRenderer.canonicalize(bodyMarkdown ?? bodyPlain)).authored.isEmpty
        if let fromAccounts { useFromAccount(fromAccounts.defaultAccountID(), offersChoice: true) }
    }

    /// Sends this draft from `accountID`, one of `fromAccounts`. A draft already saved through
    /// the previous account is deleted there, so it never lingers under the wrong account.
    public func selectFromAccount(_ accountID: AccountID) {
        guard fromAccountSource != nil, accountID != fromAccountID,
              fromAccounts.contains(where: { $0.id == accountID }) else { return }
        guard heldScheduledSend == nil else {
            // Moving it would delete the copy the Sync Node holds for its send.
            statusMessage = "A scheduled message keeps its From account. Cancel it in Scheduled to change it."
            statusKind = .warning
            return
        }
        if let lastDraftID, let session = composer as? any ComposerDraftSessionHandling {
            do {
                try session.discardDraft(draftID: lastDraftID)
            } catch {
                // Never leave the saved draft behind under the old account.
                statusMessage = "The draft couldn't be moved to that account. Delete it, then start again."
                statusKind = .error
                return
            }
            self.lastDraftID = nil
        }
        useFromAccount(accountID, offersChoice: true)
        hasUnsavedChanges = hasDraftContent
        if followUpAt != nil, followUpAvailability == .hidden {
            followUpAt = nil
            let address = fromAccounts.first { $0.id == accountID }?.email.rawValue ?? "this account"
            schedulingNotice = "Reminders aren't available from \(address), so the reminder was removed."
        }
    }

    /// Points the draft at `accountID` (else the first account), offering the others only for
    /// a new message.
    private func useFromAccount(_ accountID: AccountID?, offersChoice: Bool) {
        guard let source = fromAccountSource else { return }
        let accounts = source.accounts()
        // A reply or forward goes out only from its original's account: when that account is
        // gone, or no longer Direct, the draft is blocked instead of falling back to another.
        let requested = accounts.first(where: { $0.id == accountID })
        guard let account = requested ?? (offersChoice ? accounts.first : nil) else {
            composer = UnavailableComposerDraftHandler()
            fromAccountID = nil
            fromAccounts = []
            fixedFromAddress = nil
            sendBlockedReason = Self.missingFromAccountReason
            return
        }
        if sendBlockedReason == Self.missingFromAccountReason { sendBlockedReason = nil }
        if account.id != fromAccountID {
            composer = source.makeComposer(account)
            fromAccountID = account.id
        }
        let offered = offersChoice && accounts.count > 1 ? accounts : []
        if fromAccounts != offered { fromAccounts = offered }
        let fixed = !offersChoice && accounts.count > 1 ? account.email.rawValue : nil
        if fixedFromAddress != fixed { fixedFromAddress = fixed }
        applyDefaultSignature()
    }

    // MARK: Signature

    private var signatureMode: SignatureMode {
        if case .reply = presentationMode { return .replyOrForward }
        return forwardSourceMessageID == nil ? .newMail : .replyOrForward
    }

    private var signatureSenderAddress: String? {
        if let fromAccountID, let account = fromAccountSource?.accounts().first(where: { $0.id == fromAccountID }) {
            return account.email.rawValue
        }
        return fixedSenderAddress()
    }

    /// The From account's default for this kind of draft, unless the person picked one.
    private func applyDefaultSignature() {
        guard !signatureWasChosen, let signatures else { return }
        let id = signatureSenderAddress.flatMap { signatures.defaultSignature(accountAddress: $0, mode: signatureMode)?.id }
        if signatureID != id { signatureID = id }
    }

    /// The person picks a signature, or None. It counts as an edit, so the draft saves.
    func chooseSignature(_ id: String?) {
        guard !signatureIsInMessage else { return }
        signatureWasChosen = true
        guard signatureID != id else { return }
        signatureID = id
        draftDidChange()
    }

    /// ‹ ›: the previous or next of None and every signature, wrapping around.
    func cycleSignature(by offset: Int) {
        guard let signatures, !signatureIsInMessage else { return }
        let options: [String?] = [nil] + signatures.signatures.map(\.id)
        let current = options.firstIndex(of: signatureID) ?? 0
        chooseSignature(options[(current + offset + options.count) % options.count])
    }

    static let missingFromAccountReason =
        "The account this message was sent to isn't available on this device, so it can't be answered from here."

    static let removedFromAccountReason =
        "The account this message was being sent from was removed from this device, so it can't be sent."

    /// Whether the composer holds anything a close would lose.
    public var hasDraftText: Bool { hasDraftContent }

    /// Checks the From account against the accounts the composer may send from. When it is
    /// gone, Send is blocked with the reason and this returns true; it never moves the
    /// draft to another account.
    @discardableResult
    public func fromAccountWasRemoved() -> Bool {
        guard let source = fromAccountSource, let fromAccountID,
              !source.accounts().contains(where: { $0.id == fromAccountID }) else { return false }
        composer = UnavailableComposerDraftHandler()
        self.fromAccountID = nil
        fromAccounts = []
        fixedFromAddress = nil
        sendBlockedReason = Self.removedFromAccountReason
        return true
    }

    public var canSaveDraft: Bool {
        !isWorking && hasDraftContent && !isDraftingAIBody
    }

    /// Something to send: text in the body, or an attachment on its own. With sendable
    /// recipients and a subject this is what lights Send (the Mac capsule, the shared circle).
    public var hasSendableContent: Bool { hasBodyText || !attachmentItems.isEmpty }

    public var canSend: Bool {
        canSaveDraft
            && ComposerDraftBuilder.recipientsAreSendable(to: to, cc: cc, bcc: bcc)
            && !subject.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            && hasSendableContent
            && !isSendScheduled && lastSentMessageID == nil
            && !isLoadingForwardAttachments
            && !isPreparingContext
            && sendBlockedReason == nil
            && attachmentImport == nil
            && !isDraftingAIBody
            && body.ghost == nil
    }

    public var hasSavedDraft: Bool { lastDraftID != nil }

    /// The header's save label state. A prepared reply or forward nobody has touched is still new.
    public var saveState: ComposerSaveState {
        if isAutosaving || (isWorking && statusMessage == Self.savingStatus) { return .saving }
        if lastSaveFailed { return .failed }
        if hasUnsavedChanges, hasEditsSinceOpen { return .editing }
        return lastDraftID == nil ? .new : .saved
    }

    /// The composer is being shown with what it was just prepared or restored with: that is
    /// the baseline. The coordinator calls it as it presents the composer.
    public func markOpened() {
        openedRevision = editRevision
        opensWithUnsavedContent = restoredUnsavedContent || holdsRequestedContent
    }

    /// Closing would lose edits: the last save failed, or this composer has no way to save
    /// (its From account is gone). The sheet then asks instead of closing silently.
    public var closeNeedsConfirmation: Bool {
        autosavesDrafts && hasUnsavedChanges && hasEditsSinceOpen && (lastSaveFailed || !canPersistDrafts)
    }

    /// Whether a save can reach a store at all.
    var canPersistDrafts: Bool { asyncComposer != nil || !(composer is UnavailableComposerDraftHandler) }

    /// Saves now, for ✕ (and before an inline reply is set aside or popped out): true once
    /// nothing is left unsaved, so the composer can close. A save already writing is waited
    /// for first, so its draft ID is known, then the latest state is saved on top of it.
    public func saveBeforeClosing(retryingRecentFailure: Bool = true) async -> Bool {
        await settleAutosave()
        guard autosavesDrafts, hasUnsavedChanges, hasEditsSinceOpen, hasDraftContent else { return true }
        guard canPersistDrafts else { return false }
        await autosaveNow(retryingRecentFailure: retryingRecentFailure)
        return !hasUnsavedChanges && !lastSaveFailed
    }

    /// The composer gives its draft up (to a window, or to a parked copy): it starts on an
    /// empty new message and never writes the old draft again. A save already writing belongs
    /// to the old draft generation and is ignored when it lands.
    func relinquishDraft() {
        prepareNewMessage()
        markOpened()
    }

    /// Opened on content that may be newer than its saved draft (a parked reply whose save
    /// failed): it counts as unsaved and autosaves.
    func reopenUnsaved() {
        hasUnsavedChanges = hasDraftContent
        restoredUnsavedContent = hasUnsavedChanges
        markOpened()
        if hasUnsavedChanges { scheduleAutosave() }
    }

    /// The last save that failed, with its text: the same text isn't sent again right away.
    @ObservationIgnored var lastFailedSave: (input: ComposerDraftInput, at: Date)?
    @ObservationIgnored var saveClock: () -> Date = Date.init
    static let failedSaveRetryInterval: TimeInterval = 5

    /// The window's draft is being read in (`beginPreparingContext`): Send waits for it.
    public private(set) var isPreparingContext = false

    public func beginPreparingContext() {
        isPreparingContext = true
    }

    public func endPreparingContext() {
        isPreparingContext = false
    }

    static let preparingContextStatus = "Loading the message…"

    /// Whether anything changed since `markOpened`, or the composer opened on content worth
    /// keeping untouched (a restored snapshot never saved, an AI-drafted body, a Quick Reply
    /// template). What it fills in by itself (quote, reply-all Cc, forward body, "Re:") isn't.
    /// Autosave and save on close need it.
    var hasEditsSinceOpen: Bool { editRevision != openedRevision || opensWithUnsavedContent }

    /// Whether the host should treat the open composer as holding unfinished work (a
    /// notification tap, an account switch wait for it). An autosaving composer counts while it
    /// holds anything, since its content is only safe once it closes; otherwise only unsaved
    /// edits count.
    public var holdsUnfinishedDraft: Bool { autosavesDrafts ? hasDraftContent && hasEditsSinceOpen : hasUnsavedChanges }

    public var canDeleteSavedDraft: Bool {
        asyncComposer != nil || composer is any ComposerDraftSessionHandling
    }

    public var restorationSnapshot: ComposerRestoreSnapshot {
        ComposerRestoreSnapshot(
            to: to,
            cc: cc,
            bcc: bcc,
            subject: subject,
            bodyMarkdown: bodyMarkdown,
            attachments: attachments,
            presentationMode: presentationMode,
            replyContext: replyContext,
            includesQuotedHistory: includesQuotedHistory,
            draftID: lastDraftID,
            fromAccountID: fromAccountID,
            sendsSeparately: prefersSendingSeparately ? true : nil,
            forwardSourceMessageID: forwardSourceMessageID,
            signatureID: signatureID,
            signatureWasChosen: signatureIsInMessage ? nil : signatureWasChosen,
            followUpAt: followUpAt,
            followUpAlerts: followUpAt == nil ? nil : followUpAlerts,
            aiGenerated: aiGenerated ? true : nil,
            replacesServerDraft: replacesServerDraft
        )
    }

    /// The kind of `displayStatusMessage`: a failure or warning as reported; else the accent's
    /// info once the draft is saved or sent, and neutral grey while it is new.
    public var displayStatusKind: StatusKind {
        if statusMessage != nil, statusKind == .error || statusKind == .warning { return statusKind }
        return lastSentMessageID != nil || lastDraftID != nil ? .info : .neutral
    }

    /// `statusMessage` when it reports something: not the save's own progress, which the save
    /// state shows ("Saving…", "Saved").
    public var reportedStatusMessage: String? {
        guard let statusMessage, statusMessage != Self.savingStatus, statusMessage != Self.savedStatus else { return nil }
        return statusMessage
    }

    public var displayStatusMessage: String {
        if let statusMessage {
            return statusMessage
        }
        if let sendNotice {
            return sendNotice
        }
        if let schedulingNotice {
            return schedulingNotice
        }
        if isLoadingForwardAttachments {
            return Self.forwardLoadingStatus(count: pendingForwardAttachmentCount)
        }
        if hasDraftContent {
            return "Unsaved changes"
        }
        return "New local draft"
    }

    public func prepareNewMessage() {
        presentationMode = .newMessage
        replyContext = nil
        forwardSourceMessageID = nil
        useFromAccount(fromAccountSource?.defaultAccountID(), offersChoice: true)
        resetDraft(to: "", subject: "")
    }

    /// A `mailto:` link's new draft: its recipients, subject and body, from the default account.
    public func prepareMailto(_ link: MailtoLink) {
        prepareNewMessage()
        to = link.to.joined(separator: ", ")
        cc = link.cc.joined(separator: ", ")
        bcc = link.bcc.joined(separator: ", ")
        subject = link.subject ?? ""
        bodyMarkdown = MarkdownEmailRenderer.canonicalize(link.body ?? "")
    }

    /// The account a new message goes out from unless the user picks another.
    var defaultFromAccountID: AccountID? { fromAccountSource?.defaultAccountID() }

    public func prepareReply(to recipient: String, subject originalSubject: String) {
        replyContext = nil
        forwardSourceMessageID = nil
        prepareReplyFields(to: recipient, subject: originalSubject)
    }

    public func prepareReply(context: ComposerReplyContext) {
        replyContext = context
        forwardSourceMessageID = nil
        includesQuotedHistory = true
        // A reply goes out from the account the original was sent to.
        useFromAccount(fromAccountSource?.owner(context.sourceMessageID), offersChoice: false)
        prepareReplyFields(to: context.recipient, subject: context.subject)
    }

    public func prepareReplyAll(context: ComposerReplyContext) {
        prepareReply(context: context.replying(toAll: true))
        cc = context.cc.joined(separator: ", ")
    }

    /// ↩ ▾ switched the open reply between Reply and Reply All: the mode goes with the draft.
    public func noteReplyMode(toAll: Bool) {
        replyContext = replyContext?.replying(toAll: toAll)
    }

    private func prepareReplyFields(to recipient: String, subject originalSubject: String) {
        let trimmedSubject = originalSubject.trimmingCharacters(in: .whitespacesAndNewlines)
        let replySubject = trimmedSubject.range(of: "re:", options: [.anchored, .caseInsensitive]) != nil
            ? trimmedSubject
            : "Re: \(trimmedSubject)"
        presentationMode = .reply(recipient: recipient, subject: trimmedSubject)
        resetDraft(to: recipient, subject: replySubject)
    }

    public func prepareAIDraftReply(to recipient: String, subject: String, bodyMarkdown: String) {
        prepareReply(to: recipient, subject: subject)
        installAIReplyBody(bodyMarkdown, recipient: recipient)
    }

    public func prepareAIDraftReplyAll(context: ComposerReplyContext, bodyMarkdown: String) {
        prepareReplyAll(context: context)
        installAIReplyBody(bodyMarkdown, recipient: context.recipient)
    }

    /// An AI-written body in a reply just prepared: every such reply says so, offers Undo and
    /// saves as AI-written.
    private func installAIReplyBody(_ markdown: String, recipient: String) {
        _ = applyAIBodyEdit {
            self.bodyMarkdown = MarkdownEmailRenderer.canonicalize(markdown)
            return true
        }
        holdsRequestedContent = true
        statusMessage = aiDraftStatusMessage(recipient: recipient)
    }

    public func prepareAIDraftReply(context: ComposerReplyContext, bodyMarkdown: String) {
        prepareReply(context: context)
        installAIReplyBody(bodyMarkdown, recipient: context.recipient)
    }

    /// Puts an AI-written reply in the body of the open draft. Recipients, subject,
    /// attachments, the reply context and the saved draft stay as they are, and the new body
    /// counts as an edit to save.
    @discardableResult
    func applyAIDraftBody(_ markdown: String) -> Bool {
        applyAIBodyEdit {
            replaceBodyUndoably(with: MarkdownEmailRenderer.canonicalize(markdown))
            return true
        }
    }

    /// Sets the body as one step the editor's Undo takes back (a template, an AI body), rather
    /// than a fresh start of its history.
    func replaceBodyUndoably(with text: String) {
        guard text != bodyMarkdown else { return }
        if body.editor != nil { body.replacementIsUndoable = true }
        bodyMarkdown = text
    }

    /// Records an AI change to the body that `edit` makes, so `undoAIDraftBody` can put the
    /// draft back as it was. The edit either sets the body here, or goes through the Mac
    /// editor, whose change sets it. Returns false, and records nothing, when `edit` changed
    /// nothing.
    @discardableResult
    func applyAIBodyEdit(_ edit: () -> Bool) -> Bool {
        let hadUnsavedChanges = hasUnsavedChanges
        let wasAIGenerated = aiGenerated
        let revision = editRevision
        guard edit(), editRevision != revision else { return false }
        aiBodyUndo = AIBodyUndo(revision: editRevision, hadUnsavedChanges: hadUnsavedChanges, wasAIGenerated: wasAIGenerated)
        aiGenerated = true
        return true
    }

    /// Undo for an AI body: puts `previousBody` back. When nothing else changed or was saved
    /// since the AI wrote, the draft returns to the state it was in, so a saved draft isn't left
    /// looking unsaved.
    func undoAIDraftBody(_ previousBody: String) {
        let undo = aiBodyUndo
        replaceBodyUndoably(with: previousBody)
        if let undo, editRevision == undo.revision &+ 1 {
            hasUnsavedChanges = undo.hadUnsavedChanges
        }
        if let undo { aiGenerated = undo.wasAIGenerated }
        aiBodyUndo = nil
    }

    /// Applies `template` to this draft (spec D7). Its recipients are added when missing, its
    /// subject is used only when the subject is empty, and its body goes after what's written,
    /// above a forwarded message or a quote. Variables resolve now, from the From account's name
    /// and the first To recipient's; none is left as a marker. Applying twice adds the body twice.
    /// This is the only way a template enters a draft.
    public func applyTemplate(_ template: MailTemplate) {
        // The notice from an earlier apply is stale once another template goes in.
        if statusMessage == Self.recipientNameUnknownStatus { statusMessage = nil }
        let resolved = resolve(template)
        // The quote (a forward's message, a reopened reply's quote) is found the way the AI
        // menu finds it, so the template lands above it in every language it is written in.
        let parts = MailQuoteParts.split(bodyMarkdown)
        let authored = parts.quoted == nil ? bodyMarkdown : parts.authored
        let merged = TemplateResolver.merge(
            resolved,
            into: TemplateComposeFields(to: to, cc: cc, bcc: bcc, subject: subject, bodyMarkdown: authored)
        )
        if merged.to != to { to = merged.to }
        if merged.cc != cc { cc = merged.cc }
        if merged.bcc != bcc { bcc = merged.bcc }
        if merged.subject != subject { subject = merged.subject }
        if merged.bodyMarkdown != authored {
            replaceBodyUndoably(with: MarkdownEmailRenderer.canonicalize(
                MailQuoteParts.joined(authored: merged.bodyMarkdown, quoted: parts.quoted)
            ))
        }
        if resolved.unresolvedVariables.contains(where: \.isRecipient) {
            statusMessage = Self.recipientNameUnknownStatus
            statusKind = .warning
        }
        holdsRequestedContent = true
        templates?.markUsed(id: template.id)
    }

    /// A snippet (";" in the body, or the snippets button): `template`'s body goes in at the
    /// editor's caret, over `range` (the ";query" typed to find it) when given, else over the
    /// selection. To, Cc and Subject take the template's only when they are empty. Variables
    /// resolve as `applyTemplate` resolves them, and the use is recorded the same way.
    public func insertSnippet(_ template: MailTemplate, replacing range: NSRange?) {
        let resolved = resolve(template)
        let text = resolved.bodyMarkdown
        if let editor = body.editor {
            // Refused while an input method is composing, or AI text waits: nothing changes.
            guard editor.insertText(text, replacing: range) else { return }
        } else {
            let source = bodyMarkdown as NSString
            let wanted = range ?? body.selection
            let location = min(max(wanted.location, 0), source.length)
            let target = NSRange(location: location, length: min(max(wanted.length, 0), source.length - location))
            let inserted = source.replacingCharacters(in: target, with: text)
            bodyMarkdown = MarkdownEmailRenderer.canonicalize(inserted)
            let caret = min(target.location + (text as NSString).length, (bodyMarkdown as NSString).length)
            body.selection = NSRange(location: caret, length: 0)
        }
        if to.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, !resolved.to.isEmpty {
            to = resolved.to.joined(separator: ", ")
        }
        if cc.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, !resolved.cc.isEmpty {
            cc = resolved.cc.joined(separator: ", ")
        }
        if subject.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty, !resolved.subject.isEmpty {
            subject = resolved.subject
        }
        if statusMessage == Self.recipientNameUnknownStatus { statusMessage = nil }
        if resolved.unresolvedVariables.contains(where: \.isRecipient) {
            statusMessage = Self.recipientNameUnknownStatus
            statusKind = .warning
        }
        holdsRequestedContent = true
        templates?.markUsed(id: template.id)
    }

    /// `template` with its variables filled from the From account's name and the first To
    /// recipient's (else the template's own first To).
    private func resolve(_ template: MailTemplate) -> ResolvedTemplate {
        let firstTo = TemplateRecipientList.split(to).first
            ?? TemplateRecipientList.split(template.to).first { !$0.contains("{{") }
        let context = TemplateContext(sender: senderName(), recipient: firstTo.map(recipientName(for:)))
        return TemplateResolver.apply(template, context: context)
    }

    /// Quick Reply's second step, after the reply is prepared: applies template `id` from the
    /// library, or says it is gone and leaves the reply as it is.
    public func applyTemplate(id: String) {
        guard let template = templates?.template(id: id) else {
            statusMessage = Self.templateUnavailableStatus
            statusKind = .warning
            return
        }
        applyTemplate(template)
    }

    private func senderName() -> PersonName {
        if let fromAccountID, let account = fromAccountSource?.accounts().first(where: { $0.id == fromAccountID }) {
            return PersonName.parse(displayName: account.displayName, address: account.email.rawValue)
        }
        return PersonName.parse(displayName: fixedSenderDisplayName())
    }

    /// The name for a To entry: what's typed ("Maria Chen <maria@…>"), then the replied-to
    /// message's sender name, then names the app knows for the address.
    private func recipientName(for entry: String) -> PersonName {
        let address = TemplateRecipientList.address(entry)
        var candidates: [String?] = [entry]
        if let replyContext,
           TemplateRecipientList.addressKey(replyContext.recipient) == TemplateRecipientList.addressKey(entry) {
            candidates.append(replyContext.senderName)
        }
        candidates += recipientNameLookup(address).map(Optional.some)
        return PersonName.firstKnown(candidates, address: address)
    }

    /// A new message (no recipients, no reply threading) that quotes `context` and carries
    /// the original's files. `unavailable` names files that could not be loaded; they are
    /// reported in the status message rather than silently dropped.
    public func prepareForward(
        context: ComposerForwardContext,
        attachments: [DraftAttachment],
        unavailable: [String]
    ) {
        prepareNewMessage()
        forwardSourceMessageID = context.sourceMessageID.rawValue
        originalFilesPurpose = .forward
        // A forward goes out from the account the original was sent to.
        useFromAccount(fromAccountSource?.owner(context.sourceMessageID), offersChoice: false)
        let trimmed = context.subject.trimmingCharacters(in: .whitespacesAndNewlines)
        subject = trimmed.range(of: "fwd:", options: [.anchored, .caseInsensitive]) != nil
            ? trimmed
            : "Fwd: \(trimmed)"
        applyDefaultSignature()
        bodyMarkdown = """


        \(TemplateResolver.forwardedMessageHeader)
        From: \(context.senderName) <\(context.senderAddress)>
        Date: \(context.dateLabel)
        Subject: \(trimmed)

        \(context.quotedBody)
        """
        appendForwardedFiles(attachments, unavailable: unavailable)
    }

    /// Send Again: a new draft with a sent message's recipients, subject, body and files, for
    /// the user to review and send. `unavailable` names files that could no longer be loaded.
    public func prepareSendAgain(
        context: ComposerSendAgainContext,
        attachments: [DraftAttachment],
        unavailable: [String]
    ) {
        prepareNewMessage()
        originalFilesPurpose = .sendAgain
        // From the account that sent it; the From picker still offers the others.
        useFromAccount(fromAccountSource?.owner(context.sourceMessageID), offersChoice: true)
        // The sent body already holds the signature that went out.
        signatureID = nil
        signatureWasChosen = true
        signatureIsInMessage = true
        to = context.to.joined(separator: ", ")
        cc = context.cc.joined(separator: ", ")
        bcc = context.bcc.joined(separator: ", ")
        subject = context.subject
        bodyMarkdown = MarkdownEmailRenderer.canonicalize(context.body)
        appendForwardedFiles(attachments, unavailable: unavailable)
    }

    /// Marks a prepared forward as still loading `count` original files: it can't be sent
    /// until `attachForwardedFiles` delivers them. Used where the composer is shown before
    /// the files load (the macOS composer window).
    public func beginAttachingForwardedFiles(count: Int) {
        guard count > 0 else { return }
        pendingForwardAttachmentCount = count
        statusMessage = Self.forwardLoadingStatus(count: count)
    }

    /// Delivers the files `beginAttachingForwardedFiles` announced, keeping any edits made
    /// while they loaded. Ignored once the draft was replaced (a new message, a restore, a
    /// discard). Files that arrive after the draft was sent are reported, not attached, and
    /// files that arrive after a save leave the draft unsaved and say so.
    public func attachForwardedFiles(_ files: [DraftAttachment], unavailable: [String]) {
        guard isLoadingForwardAttachments else { return }
        pendingForwardAttachmentCount = 0
        if isSendScheduled || lastSentMessageID != nil || isSendInFlight {
            // Unreachable while `canSend` waits for the files; kept so a late arrival is never silent.
            let names = (files.map(\.filename) + unavailable).joined(separator: ", ")
            statusMessage = "Sent without the original files (\(names)). Forward again to include them."
            statusKind = .warning
            return
        }
        let arrivedAfterSave = lastDraftID != nil || isWorking
        appendForwardedFiles(files, unavailable: unavailable)
        if arrivedAfterSave, !files.isEmpty {
            let notice = "Original files attached after the draft was saved. Save again to keep them."
            statusMessage = [statusMessage, notice].compactMap { $0 }.joined(separator: " ")
            statusKind = .warning
        }
    }

    private func appendForwardedFiles(_ files: [DraftAttachment], unavailable: [String]) {
        if !files.isEmpty {
            attachments += files
        }
        if !unavailable.isEmpty {
            let pronoun = unavailable.count == 1 ? "it" : "them"
            let names = unavailable.joined(separator: ", ")
            statusMessage = switch originalFilesPurpose {
            case .forward: "Couldn't attach \(names). Forwarding without \(pronoun)."
            case .sendAgain: "Couldn't attach \(names). Sending this again without \(pronoun)."
            }
            statusKind = .warning
        }
    }

    /// Reads picked files into attachments one at a time, off the main actor, since a file can
    /// be large or still downloading from iCloud. Each is checked against the files already
    /// attached. Returns "name: reason" for each file that wasn't attached. Nothing lands when
    /// the draft is replaced or `cancelAttachmentImport()` runs first.
    func importAttachments(
        from urls: [URL],
        read: @escaping @Sendable (URL, [DraftAttachment]) throws -> DraftAttachment
    ) async -> [String] {
        guard !urls.isEmpty else { return [] }
        attachmentImportGeneration &+= 1
        let generation = attachmentImportGeneration
        var failures: [String] = []
        for (index, url) in urls.enumerated() {
            attachmentImport = ComposerAttachmentImport(filename: url.lastPathComponent, completed: index, total: urls.count)
            let existing = attachments
            let result = await Task.detached(priority: .userInitiated) {
                Result { try read(url, existing) }
            }.value
            guard generation == attachmentImportGeneration else { return [] }
            switch result {
            case let .success(attachment):
                attachments.append(attachment)
            case let .failure(failure as AttachmentImport.Failure):
                failures.append("\(url.lastPathComponent): \(failure.localizedDescription)")
            case .failure:
                failures.append("\(url.lastPathComponent): Plainpost couldn't read that file.")
            }
        }
        attachmentImport = nil
        return failures
    }

    /// The bytes of attachment `id`, for its thumbnail. Views call it from a task, never from
    /// a body, so a body never reads (or observes) the files themselves.
    func attachmentData(id: String) -> Data? {
        attachments.first { $0.id == id }?.data
    }

    /// Drops an attachment import in progress: files still being read are not attached.
    func cancelAttachmentImport() {
        attachmentImportGeneration &+= 1
        attachmentImport = nil
    }

    static func forwardLoadingStatus(count: Int) -> String {
        count == 1 ? "Attaching 1 original file..." : "Attaching \(count) original files..."
    }

    private func aiDraftStatusMessage(recipient: String) -> String {
        recipient.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
            ? "AI draft ready. Add a recipient before sending."
            : "AI draft ready for review"
    }

    public var quotedHistoryMarkdown: String? {
        guard includesQuotedHistory, let replyContext else { return nil }
        let attribution = replyContext.dateLabel.isEmpty
            ? "\(replyContext.senderName) wrote:"
            : "On \(replyContext.dateLabel), \(replyContext.senderName) wrote:"
        let quotedLines = replyContext.quotedBody
            .replacingOccurrences(of: "\r\n", with: "\n")
            .replacingOccurrences(of: "\r", with: "\n")
            .components(separatedBy: "\n")
            .map { $0.isEmpty ? ">" : "> \($0)" }
            .joined(separator: "\n")
        return "\(attribution)\n\(quotedLines)"
    }

    private var quotedHistoryPlainText: String? {
        guard includesQuotedHistory, let replyContext else { return nil }
        let attribution = replyContext.dateLabel.isEmpty
            ? "\(replyContext.senderName) wrote:"
            : "On \(replyContext.dateLabel), \(replyContext.senderName) wrote:"
        let quotedLines = replyContext.quotedBody
            .replacingOccurrences(of: "\r\n", with: "\n")
            .replacingOccurrences(of: "\r", with: "\n")
            .components(separatedBy: "\n")
            .map { $0.isEmpty ? ">" : "> \($0)" }
            .joined(separator: "\n")
        return "\(attribution)\n\(quotedLines)"
    }

    static let savingStatus = "Saving draft..."
    static let savedStatus = "Draft saved"

    public func saveDraft() async throws {
        await settleAutosave()
        let savedRevision = editRevision
        let generation = draftGeneration
        let saved = input
        isWorking = true
        statusMessage = Self.savingStatus
        defer { isWorking = false }
        do {
            let draft = try await writeDraft(saved)
            guard generation == draftGeneration else { return }
            lastDraftID = draft.id.rawValue
            lastSavedInput = saved
            lastSaveFailed = false
            draftConflict = nil
            statusMessage = Self.savedStatus
            aiBodyUndo = nil
            settleUnsavedChanges(savedRevision)
        } catch PlainpostError.validationFailed(let message) {
            statusMessage = message
            statusKind = .error
        } catch {
            if let conflict = error as? DraftRevisionConflict {
                draftConflict = ComposeDraftConflict(conflict)
                statusMessage = draftConflict?.title
            } else {
                statusMessage = "Draft could not be saved. Try again."
            }
            statusKind = .error
            lastSaveFailed = true
            throw error
        }
    }

    // MARK: Autosave

    /// Saves the draft by itself: 2 s after the last edit, and when the composer closes
    /// (`saveOnDismiss`). `sleep` is the debounce's clock, for tests.
    public func enableAutosave(
        delay: Duration = .seconds(2),
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
    ) {
        autosavesDrafts = true
        autosaveDelay = delay
        autosaveSleep = sleep
    }

    /// The composer closed (the iPhone sheet swiped down or ✕): saves what's unsaved, without
    /// asking. A draft emptied of everything is deleted instead; an empty new one, or a reply or
    /// forward nobody touched, is simply dropped. Only an autosaving composer does this.
    public func saveOnDismiss() {
        guard autosavesDrafts else { return }
        autosaveDebounce?.cancel()
        autosaveDebounce = nil
        if !hasDraftContent {
            guard lastDraftID != nil, canDeleteSavedDraft, heldScheduledSend == nil, !isSendScheduled else { return }
            Task { try? await discardDraft() }
            return
        }
        guard hasUnsavedChanges, hasEditsSinceOpen else { return }
        Task { await autosaveNow() }
    }

    /// Restarts the debounce after an edit.
    private func scheduleAutosave() {
        guard autosavesDrafts, hasEditsSinceOpen else { return }
        autosaveDebounce?.cancel()
        let sleep = autosaveSleep
        let delay = autosaveDelay
        autosaveDebounce = Task { [weak self] in
            do { try await sleep(delay) } catch { return }
            guard !Task.isCancelled else { return }
            await self?.autosaveNow(retryingRecentFailure: false)
        }
    }

    /// One autosave, when there's something new to save and nothing else owns the draft:
    /// not while a send, a save or AI writing is under way, not for a held scheduled message
    /// (its Save goes to the Node), and never an empty draft. A busy composer tries again
    /// after another delay. Failures show in the header and leave the edits unsaved.
    /// `retryingRecentFailure` false (the debounce, a reply set aside on its own): text whose
    /// save just failed isn't sent straight back to the network. A person's ✕ or Try Again
    /// retries at once.
    func autosaveNow(retryingRecentFailure: Bool = true) async {
        // Called directly (closing, leaving the app), it replaces the pause still waiting. The
        // write below runs in a task of its own, so this never cancels a save.
        autosaveDebounce?.cancel()
        autosaveDebounce = nil
        // Saving follows `canSaveDraft`'s rule, not Send's: a read-only account's draft still saves.
        guard hasUnsavedChanges, hasEditsSinceOpen, hasDraftContent, heldScheduledSend == nil, !isSendScheduled,
              lastSentMessageID == nil else { return }
        guard !isWorking, !isSendInFlight, !isDraftingAIBody, attachmentImport == nil, autosaveWrite == nil else {
            scheduleAutosave()
            return
        }
        let saved = input
        guard saved != lastSavedInput else {
            settleUnsavedChanges(editRevision)
            return
        }
        // The same text just failed to save (the Node offline): don't go straight back to the
        // network with it; the next edit, or a moment's wait, tries again.
        if !retryingRecentFailure, let failed = lastFailedSave, failed.input == saved,
           saveClock().timeIntervalSince(failed.at) < Self.failedSaveRetryInterval {
            return
        }
        let revision = editRevision
        let generation = draftGeneration
        isAutosaving = true
        let write = Task { [weak self] in
            guard let self, generation == draftGeneration else { return }
            do {
                let draft = try await writeDraft(saved)
                guard generation == draftGeneration else { return }
                lastDraftID = draft.id.rawValue
                ComposeDraftEvents.postSaved(draft.id.rawValue)
                lastSavedInput = saved
                lastFailedSave = nil
                if lastSaveFailed { lastSaveFailed = false }
                if draftConflict != nil { draftConflict = nil }
                aiBodyUndo = nil
                settleUnsavedChanges(revision)
            } catch {
                guard generation == draftGeneration else { return }
                lastSaveFailed = true
                lastFailedSave = (saved, saveClock())
                if let conflict = error as? DraftRevisionConflict { draftConflict = ComposeDraftConflict(conflict) }
            }
        }
        autosaveWrite = write
        await write.value
        // A waiter may have cleared it and started the next save already.
        if autosaveWrite == write {
            autosaveWrite = nil
            isAutosaving = false
        }
    }

    /// Saves `input` through the composer's handler. A synchronous handler that writes off the
    /// main actor (`writesOffMainActor`: the runtime's account handlers) runs on a background
    /// task: the Mac's write goes to the service's core over XPC (up to its 30 s deadline while
    /// the core holds its write lock or the service restarts), the iPhone's waits on its
    /// in-process core's write lock. The window never stalls on it (R4 M3).
    func writeDraft(_ input: ComposerDraftInput) async throws -> Draft {
        let draft = try await writeDraftThroughHandler(input)
        // The draft took the server copy it continues over: later saves have nothing more to take.
        if let copy = input.serverDraft, copy == replacesServerDraft { replacesServerDraft = nil }
        return draft
    }

    private func writeDraftThroughHandler(_ input: ComposerDraftInput) async throws -> Draft {
        if let asyncComposer { return try await asyncComposer.saveDraft(input: input) }
        let composer = self.composer
        guard composer.writesOffMainActor else { return try composer.saveDraft(input: input) }
        return try await Task.detached(priority: .userInitiated) { try composer.saveDraft(input: input) }.value
    }

    /// Deletes a saved draft through the composer's handler, off the main actor like `writeDraft`.
    func deleteSavedDraft(_ draftID: String) async throws {
        if let asyncComposer {
            try await asyncComposer.discardDraft(draftID: draftID)
            return
        }
        guard let session = composer as? any ComposerDraftSessionHandling else {
            throw PlainpostError.validationFailed("This saved draft cannot be deleted here.")
        }
        guard session.writesOffMainActor else { return try session.discardDraft(draftID: draftID) }
        try await Task.detached(priority: .userInitiated) { try session.discardDraft(draftID: draftID) }.value
    }

    /// Drops a pending autosave and waits for one already writing, before an explicit save,
    /// send or delete.
    func settleAutosave() async {
        autosaveDebounce?.cancel()
        autosaveDebounce = nil
        // The write's own caller clears it after it resumes; whoever waits first clears it here,
        // so a save started right after sees no write in flight.
        while let write = autosaveWrite {
            await write.value
            if autosaveWrite == write {
                autosaveWrite = nil
                isAutosaving = false
            }
        }
    }

    public func discardDraft() async throws {
        await settleAutosave()
        // A delete is a round trip on the Node: if another draft opens meanwhile, the reset at
        // the end must leave it alone.
        let generation = draftGeneration
        // A scheduled message's job is cancelled first; the Node won't delete a held draft.
        if let row = heldScheduledSend {
            guard let scheduledMail, await scheduledMail.releaseHeld(row) else {
                let message = scheduledMail?.errorMessage ?? "This scheduled message couldn't be cancelled. Try again."
                statusMessage = message
                statusKind = .error
                throw PlainpostError.validationFailed(message)
            }
            heldScheduledSend = nil
        }
        if let lastDraftID {
            do {
                try await deleteSavedDraft(lastDraftID)
            } catch PlainpostError.validationFailed(let message) {
                statusMessage = message
                statusKind = .error
                throw PlainpostError.validationFailed(message)
            } catch {
                statusMessage = "Draft could not be deleted. Try again."
                statusKind = .error
                throw error
            }
        }
        if let lastDraftID { ComposeDraftEvents.postEnded(lastDraftID, by: self) }
        guard generation == draftGeneration else { return }
        resetDraft(to: "", subject: "")
    }

    /// Where dictated words go: the caret, or the end of what's written when it sits in quoted
    /// mail, kept a space apart from the words around them and a paragraph above a quote. Returns
    /// the body with them in and their range there.
    func bodyInserting(_ words: String) -> (body: String, range: NSRange) {
        let source = bodyMarkdown as NSString
        let hasQuote = MailQuoteParts.quoteStart(in: bodyMarkdown) != nil
        let authoredEnd = hasQuote ? MailQuoteParts.split(bodyMarkdown).authored.utf16.count : source.length
        let selection = body.selection
        let target = NSMaxRange(selection) <= authoredEnd ? selection : NSRange(location: authoredEnd, length: 0)
        func isSpace(_ text: String) -> Bool { text.rangeOfCharacter(from: .whitespacesAndNewlines) != nil }
        let before = target.location > 0 ? source.substring(with: NSRange(location: target.location - 1, length: 1)) : ""
        let end = NSMaxRange(target)
        let after = end < source.length ? source.substring(with: NSRange(location: end, length: 1)) : ""
        let leading = before.isEmpty || isSpace(before) || words.first?.isWhitespace == true ? "" : " "
        let trailing = if after.isEmpty || isSpace(after) || words.last?.isWhitespace == true {
            ""
        } else {
            hasQuote && end == authoredEnd ? "\n\n" : " "
        }
        return (
            source.replacingCharacters(in: target, with: leading + words + trailing),
            NSRange(location: target.location + (leading as NSString).length, length: (words as NSString).length)
        )
    }

    /// The words go in as said, as one undoable edit.
    func insertDictation(_ words: String) {
        let (updated, range) = bodyInserting(words)
        replaceBodyUndoably(with: updated)
        body.selection = NSRange(location: NSMaxRange(range), length: 0)
    }

    /// ⌘⇧,: deletes the draft and starts over. Returns what Undo puts back, as a draft not yet
    /// saved (its old one is gone), or nil when nothing was written worth bringing back.
    func discardWithUndo() async throws -> ComposerRestoreSnapshot? {
        await settleAutosave()
        let worthKeeping = lastDraftID != nil || (hasDraftContent && hasEditsSinceOpen)
        let snapshot = restorationSnapshot.withoutSavedDraft()
        try await discardDraft()
        return worthKeeping ? snapshot : nil
    }

    @discardableResult
    public func send() async throws -> Bool {
        guard canSend else { return false }
        // Whether the reminder goes with it follows the Node as it is now.
        refreshSchedulingAvailability()
        isWorking = true
        isSendInFlight = true
        defer {
            isWorking = false
            isSendInFlight = false
        }
        await settleAutosave()
        let sentRevision = editRevision
        guard !sendScheduler.isSendPending else {
            statusMessage = "A send is already pending"
            statusKind = .warning
            return false
        }
        // Sending a scheduled message now: its job is cancelled first, so it is never left
        // behind to send it again.
        if let row = heldScheduledSend {
            guard let scheduledMail, await scheduledMail.releaseHeld(row) else {
                statusMessage = scheduledMail?.errorMessage ?? "This scheduled message couldn't be sent now. Try again."
                statusKind = .error
                return false
            }
            heldScheduledSend = nil
        }
        do {
            let draft = try await writeDraft(input)
            lastDraftID = draft.id.rawValue
            guard sendScheduler.schedule(draft: draft, restoring: restorationSnapshot, doneTarget: sendAndDoneTarget) else {
                statusMessage = "A send is already pending"
                statusKind = .warning
                return false
            }
            isSendScheduled = true
            statusMessage = "Sending in \(UndoSendCoordinator.undoWindowSeconds)s"
            if followUpAt != nil, case let .unavailable(reason) = followUpAvailability {
                statusMessage = "Sending in \(UndoSendCoordinator.undoWindowSeconds)s. The reminder wasn't set: \(reason)"
                statusKind = .warning
            }
            aiBodyUndo = nil
            settleUnsavedChanges(sentRevision)
            return true
        } catch PlainpostError.validationFailed(let message) {
            statusMessage = message
            statusKind = .error
            return false
        } catch {
            statusMessage = "Message could not be sent. Try again."
            statusKind = .error
            throw error
        }
    }

    // MARK: Send Later and reminders

    /// Hands the composer's handlers back a draft's identity, at the revision the store holds for it.
    func restoreHandlerSession(draftID: String) {
        let revision = draftRevisionReader?(draftID)
        asyncComposer?.restoreDraftSession(draftID: draftID, revision: revision)
        (composer as? any ComposerDraftSessionHandling)?.restoreDraftSession(draftID: draftID, revision: revision)
    }

    /// Connects Send Later and Remind Me. Without it both are hidden.
    public func configureScheduling(gate: any SyncNodeFeatureGating, scheduledMail: ScheduledMailModel,
                                    now: @escaping () -> Date = Date.init) {
        schedulingGate = gate
        self.scheduledMail = scheduledMail
        schedulingNow = now
        gateChanges = gate.changes.sink { [weak self] in
            MainActor.assumeIsolated { self?.refreshSchedulingCache() }
        }
        refreshSchedulingCache()
        adoptHeldScheduledSend()
    }

    /// Asks the gate again for the From account's Send Later and reminders (hidden for a
    /// Direct account or a Node without them, disabled with the reason while the Sync Node is
    /// unreachable, D1, D3). Writes only what moved.
    private func refreshSchedulingCache() {
        let sendLater = schedulingAvailability(.scheduledSend)
        let followUp = schedulingAvailability(.followUp)
        if sendLaterAvailability != sendLater { sendLaterAvailability = sendLater }
        if followUpAvailability != followUp { followUpAvailability = followUp }
    }

    private func schedulingAvailability(_ feature: SyncNodeFeature) -> SyncNodeFeatureAvailability {
        guard let schedulingGate, let fromAccountID, scheduledMail != nil else { return .hidden }
        return schedulingGate.availability(of: feature, for: fromAccountID)
    }

    /// Re-reads what Send Later and reminders depend on (the Node's reachability), so the menu
    /// follows a Node that went to fallback or came back while compose is open. The views call
    /// it when compose opens, when the app comes back to the foreground, and when the send
    /// options open; never from a body.
    public func refreshSchedulingAvailability() {
        schedulingGate?.refresh()
        refreshSchedulingCache()
    }

    /// On the Mac, Remind Me and Send Later stay listed on every account and this says what
    /// pressing them does. Nil keeps them hidden where the account can't run them.
    @ObservationIgnored public var schedulingRouter: ComposeSchedulingRouter?

    private func cachedAvailability(_ feature: RemindMeFeature) -> SyncNodeFeatureAvailability {
        feature == .sendLater ? sendLaterAvailability : followUpAvailability
    }

    private var routesScheduling: Bool { schedulingRouter != nil && fromAccountID != nil }

    /// Whether the + menu lists it.
    public func offersScheduling(_ feature: RemindMeFeature) -> Bool {
        routesScheduling || cachedAvailability(feature) != .hidden
    }

    /// Whether the palette and the shortcut run it: what can't run now still answers, with the
    /// sheet or a line; what can needs a message to schedule.
    public func canRunSchedulingCommand(_ feature: RemindMeFeature) -> Bool {
        let availability = cachedAvailability(feature)
        if routesScheduling, !availability.isUsable { return true }
        return availability != .hidden && (feature == .sendLater ? canSendLater : canRemindMe)
    }

    /// Before a Remind Me or Send Later picker opens: true to open it. False when the account
    /// can't run it now and the sheet or a line here said so. Nothing is queued; `resume` opens the
    /// picker if the flow the sheet offered made the account able to. `host` is compose's own
    /// window; nil puts the sheet on the mail window.
    @discardableResult
    public func requestScheduling(_ feature: RemindMeFeature, host: UUID? = nil, resume: @escaping () -> Void) -> Bool {
        guard let schedulingRouter, let fromAccountID else { return true }
        refreshSchedulingAvailability()
        schedulingNotice = nil
        let route = schedulingRouter.route(feature, fromAccountID)
        switch route {
        case .picker:
            return true
        // Here, not the mail window's toasts: a compose window may be in front of them.
        case let .toast(message):
            schedulingNotice = message
        case .checkFailed:
            schedulingNotice = RemindMeRoute.checkFailedToast
        case .serverNeedsUpdate, .needsSync, .accountNotOnSync:
            schedulingRouter.needsSync.present(
                route, for: .init(feature: feature, messageIDs: [], accountID: fromAccountID, host: host), resume: resume
            )
        }
        return false
    }

    /// Whether the schedule menu has anything to show for the From account.
    public var offersScheduleMenu: Bool { sendLaterAvailability != .hidden || followUpAvailability != .hidden }

    /// The schedule menu's icon: a bell once a reminder is chosen.
    public var scheduleMenuSymbol: String { followUpAt == nil ? "clock" : "bell.badge" }

    // MARK: The Send button

    /// Editing a scheduled message in place, Send becomes Save.
    public var sendActionTitle: String {
        if heldScheduledSend != nil { return "Save" }
        return sendsAsSeparateMessages ? "Send Separately" : "Send"
    }

    public func sendActionSymbol(sending: String) -> String { heldScheduledSend == nil ? sending : "checkmark" }

    public var canPerformSendAction: Bool { heldScheduledSend == nil ? canSend : canSaveDraft }

    /// Send, or Save for an in-place edit of a scheduled message. True when the composer is
    /// done (sent with its Undo window, or saved) and can close. The reason a failure leaves
    /// compose open is in the status message.
    @discardableResult
    public func performSendAction() async -> Bool {
        if heldScheduledSend != nil { return await saveScheduledEdit() }
        if sendsAsSeparateMessages { return await sendSeparately() }
        return (try? await send()) ?? false
    }

    /// The conversation ⇧⌘↩ marks Done: the message a reply or forward answers. Nil for a new
    /// message, which Send & Done just sends.
    public var sendAndDoneMessageID: String? {
        replyContext?.sourceMessageID.rawValue ?? forwardSourceMessageID
    }

    /// Whether Send & Done is offered now, on both apps (⇧⌘↩ and the palette on the Mac, the send options and the
    /// palette on the iPhone): a reply or forward, with something to send, that isn't a scheduled message's edit.
    public var offersSendAndDone: Bool {
        sendAndDoneMessageID != nil && canPerformSendAction && heldScheduledSend == nil
    }

    /// ⇧⌘↩ Send & Done: sends as Send does, and the conversation answered shows Done at once
    /// (`ComposerSendScheduling.schedule(…doneTarget:)`). It commits once the send went out;
    /// undoing the send, or a send that fails, brings it back. `originWindowID` is the mailbox
    /// window of an inline reply. Nothing happens for a new message or a scheduled message's edit.
    @discardableResult
    public func performSendAndDone(originWindowID: UUID?) async -> Bool {
        guard heldScheduledSend == nil, let messageID = sendAndDoneMessageID else { return false }
        sendAndDoneTarget = SendAndDoneTarget(messageID: messageID, originWindowID: originWindowID)
        defer { sendAndDoneTarget = nil }
        return await performSendAction()
    }

    /// At least one address in To, Cc or Bcc that can be sent to.
    public var hasValidRecipient: Bool {
        [to, cc, bcc].flatMap(ComposerDraftBuilder.parseRecipients).contains { $0.rawValue.isPlausibleEmailAddress }
    }

    /// Whether the Send later and Remind me buttons (the Mac footer, the iPhone + menu) are
    /// enabled. Like Send, every send variant waits for someone to send to; with a recipient,
    /// pressing one opens its choices, or the sheet saying why the account can't run it.
    public var enablesScheduleButtons: Bool { hasValidRecipient && !isWorking }

    /// Whether the Mac footer's Send later and Remind me take a press: always, unless work is
    /// under way. They read as clearly enabled secondary actions (r6 panel: dimmed beside a
    /// disabled Send they looked broken); a press with no one to send to says so instead of
    /// opening (`beginScheduling()`).
    public var takesSchedulePress: Bool { !isWorking }

    /// What a Send later or Remind me press says while there is no one to send to.
    public static let scheduleNeedsRecipientNotice = "Add a recipient first."

    /// A press of Send later or Remind me: true opens its choices; with no valid recipient it
    /// leaves the choices shut and says why where the status shows (the notice goes once a
    /// recipient is added).
    public func beginScheduling() -> Bool {
        guard hasValidRecipient else {
            schedulingNotice = Self.scheduleNeedsRecipientNotice
            return false
        }
        if schedulingNotice == Self.scheduleNeedsRecipientNotice { schedulingNotice = nil }
        return true
    }

    /// What Send is waiting for, as a short line for the footer; nil when it can send, or when
    /// what holds it is work under way (a save, files loading, AI writing), which a press just waits out.
    public var sendBlockedNotice: String? {
        if canPerformSendAction { return nil }
        if let sendBlockedReason { return sendBlockedReason }
        if heldScheduledSend != nil || isWorking { return nil }
        if !hasValidRecipient { return Self.scheduleNeedsRecipientNotice }
        if !ComposerDraftBuilder.recipientsAreSendable(to: to, cc: cc, bcc: bcc) { return Self.sendNeedsValidAddressesNotice }
        if subject.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty { return Self.sendNeedsSubjectNotice }
        if !hasSendableContent { return Self.sendNeedsContentNotice }
        return nil
    }

    public static let sendNeedsValidAddressesNotice = "Check the recipients' addresses."
    public static let sendNeedsSubjectNotice = "Add a subject first."
    public static let sendNeedsContentNotice = "Write a message first."

    /// A press of Send (the Mac capsule or circle, the iPhone circle, ⌘↩): true when it can
    /// send now. Otherwise nothing is sent and `sendNotice` says what's missing.
    public func beginSend() -> Bool {
        if canPerformSendAction {
            if sendNotice != nil { sendNotice = nil }
            return true
        }
        sendNotice = sendBlockedNotice
        return false
    }

    private func recipientsDidChange() {
        if schedulingNotice == Self.scheduleNeedsRecipientNotice, hasValidRecipient { schedulingNotice = nil }
    }

    /// Remind Me needs a message the composer could send, or save while it edits a scheduled one.
    public var canRemindMe: Bool { canPerformSendAction }

    public var canSendLater: Bool { canSend && sendLaterAvailability.isUsable && heldScheduledSend == nil }

    /// "Mon 09:00" for the chosen reminder.
    public var followUpSummary: String? { followUpAt.map { scheduledMail?.timeText($0) ?? "\($0)" } }

    /// Remind Me's choice; nil is Remove Reminder.
    public func setFollowUp(_ date: Date?) {
        followUpAt = date
        schedulingNotice = nil
    }

    /// Hands the message to the Sync Node to send at `date` (no Undo window, D10; the
    /// toast's Undo is the way back). Nothing is queued when the Node can't take it.
    @discardableResult
    public func sendLater(at date: Date) async -> Bool {
        guard let scheduledMail else { return false }
        refreshSchedulingAvailability()
        if case let .unavailable(reason) = sendLaterAvailability {
            statusMessage = reason
            statusKind = .warning
            return false
        }
        guard canSendLater else { return false }
        guard date > schedulingNow() else {
            statusMessage = ScheduledSendError.timeHasPassed.message
            statusKind = .error
            return false
        }
        if followUpAvailability.isUsable, let followUpAt, followUpAt <= date {
            statusMessage = ScheduledSendError.reminderBeforeSend.message
            statusKind = .error
            return false
        }
        isWorking = true
        isSendInFlight = true
        defer {
            isWorking = false
            isSendInFlight = false
        }
        await settleAutosave()
        let revision = editRevision
        do {
            let draft = try await writeDraft(input)
            lastDraftID = draft.id.rawValue
            let receipt = try await scheduledMail.schedule(draft, at: date)
            statusMessage = "Scheduled for \(scheduledMail.timeText(receipt.dueAt))"
            isSendScheduled = true
            aiBodyUndo = nil
            settleUnsavedChanges(revision)
            return true
        } catch is CancellationError {
            statusMessage = nil
            return false
        } catch ScheduledSendError.scheduleUncertain {
            // It may be scheduled: this composer must not send it a second time.
            statusMessage = ScheduledSendError.scheduleUncertain.message
            statusKind = .warning
            isSendScheduled = true
            settleUnsavedChanges(revision)
            return false
        } catch let error as ScheduledSendError {
            statusMessage = error.message
            statusKind = .error
            return false
        } catch PlainpostError.validationFailed(let message) {
            statusMessage = message
            statusKind = .error
            return false
        } catch {
            statusMessage = "Message could not be scheduled. Try again."
            statusKind = .error
            return false
        }
    }

    /// Marks this composer as editing a held scheduled message: Save replaces the Node's copy.
    /// A no-op, with a notice, for a row the Sync Node hasn't confirmed.
    public func beginEditingScheduledSend(_ row: ScheduledSendRow) {
        guard scheduledMail?.confirmed(row) ?? row.isConfirmed else { return }
        heldScheduledSend = row
    }

    /// A composer reopened on a held draft edits it in place. The Scheduled row first
    /// fetches it (`ScheduledMailModel.editSnapshot`), then opens it the ordinary way
    /// (iPhone `request(.restore(…))`, Mac composer window
    /// `PlainpostComposerWindowRequest.restore`), so neither platform needs a new request
    /// kind. Only a draft opened that way (it has a base revision) enters edit mode, with the
    /// reminder the Node listed.
    func adoptHeldScheduledSend() {
        guard heldScheduledSend == nil, let lastDraftID, let scheduledMail,
              scheduledMail.isOpenForEdit(DraftID(lastDraftID)),
              let row = scheduledMail.scheduled.first(where: { $0.draftID.rawValue == lastDraftID && $0.canEdit })
        else { return }
        heldScheduledSend = row
        let copy = scheduledMail.heldLocalCopy(row.draftID)
        followUpAt = copy?.followUpAt
        followUpAlerts = copy?.followUpAlerts ?? true
    }

    /// Saves an in-place edit of a scheduled message to the Node at the revision it was
    /// opened at. Another device's newer save wins: the composer shows that version. One this
    /// device sends (a Direct account's on the Mac) is saved here with its job kept (#96).
    @discardableResult
    public func saveScheduledEdit() async -> Bool {
        guard let row = heldScheduledSend, let scheduledMail, canSaveDraft else { return false }
        if followUpAvailability.isUsable, let followUpAt, followUpAt <= row.dueAt {
            statusMessage = ScheduledSendError.reminderBeforeSend.message
            statusKind = .error
            return false
        }
        isWorking = true
        defer { isWorking = false }
        await settleAutosave()
        let revision = editRevision
        do {
            // One this device sends holds the stored draft itself: the save names its job (`heldInput`).
            let draft = try await writeDraft(heldInput(scheduledSendAt: row.dueAt))
            try await scheduledMail.saveEdit(draft, jobID: row.jobID, updatesReminder: followUpAvailability.isUsable)
            statusMessage = "Saved. Still scheduled for \(scheduledMail.timeText(row.dueAt))"
            isSendScheduled = true
            settleUnsavedChanges(revision)
            return true
        } catch ScheduledSendError.changedElsewhere {
            // Show the other device's version; this edit is dropped, as the message says.
            let generation = draftGeneration
            if let latest = try? await scheduledMail.editSnapshot(row), generation == draftGeneration {
                restore(from: latest)
            }
            statusMessage = ScheduledSendError.changedElsewhere.message
            statusKind = .error
            return false
        } catch is CancellationError {
            return false
        } catch let error as ScheduledSendError {
            statusMessage = error.message
            statusKind = .error
            return false
        } catch PlainpostError.validationFailed(let message) {
            statusMessage = message
            statusKind = .error
            return false
        } catch {
            statusMessage = "Draft could not be saved. Try again."
            statusKind = .error
            return false
        }
    }

    /// Test seam: the draft the composer would save now.
    func draftForSchedulingTests() throws -> Draft {
        try ComposerDraftBuilder.makeDraft(input: input, id: DraftID("drf_test"), accountID: fromAccountID ?? AccountID("acc"),
                                           from: EmailAddress("me@x.test"),
                                           actor: Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser))
    }

    public func restore(from snapshot: ComposerRestoreSnapshot) {
        // Another draft brings its own reminder (none until a held copy says so); the same
        // draft (an undone send) keeps the one chosen.
        if snapshot.draftID == nil || snapshot.draftID != lastDraftID {
            followUpAt = nil
            followUpAlerts = true
        }
        // What it was composed with comes back with it (a discard undone, a pop-out).
        if let reminder = snapshot.followUpAt {
            followUpAt = reminder
            followUpAlerts = snapshot.followUpAlerts ?? true
        }
        schedulingNotice = nil
        heldScheduledSend = nil
        // Back to the account it was going out from: fixed for a reply, a choice for a new message.
        if fromAccountSource != nil, snapshot.fromAccountID != nil {
            useFromAccount(snapshot.fromAccountID, offersChoice: snapshot.replyContext == nil)
        }
        startAnotherDraft()
        if let draftID = snapshot.draftID {
            restoreHandlerSession(draftID: draftID)
        } else {
            asyncComposer?.beginNewDraftSession()
            (composer as? any ComposerDraftSessionHandling)?.beginNewDraftSession()
        }
        // Send Separately's other drafts never linger in Drafts once their send is undone.
        let fanOut = snapshot.fanOutDraftIDs ?? []
        if !fanOut.isEmpty { discardFanOutDrafts(fanOut, keeping: snapshot.draftID) }
        prefersSendingSeparately = snapshot.sendsSeparately == true
        to = snapshot.to
        cc = snapshot.cc
        bcc = snapshot.bcc
        subject = snapshot.subject
        bodyMarkdown = snapshot.bodyMarkdown
        attachments = snapshot.attachments
        presentationMode = snapshot.presentationMode
        replyContext = snapshot.replyContext
        forwardSourceMessageID = snapshot.forwardSourceMessageID
        includesQuotedHistory = snapshot.includesQuotedHistory
        // A saved draft's snapshot says nothing of a signature: its body already holds it.
        signatureID = snapshot.signatureID
        signatureWasChosen = snapshot.signatureWasChosen ?? true
        signatureIsInMessage = snapshot.signatureWasChosen == nil
        aiGenerated = snapshot.aiGenerated ?? false
        replacesServerDraft = snapshot.replacesServerDraft
        // Not picked: the account's default (an untouched default, or a mailto's new draft).
        if snapshot.signatureWasChosen == false { applyDefaultSignature() }
        lastDraftID = snapshot.draftID
        if let draftID = snapshot.draftID { ComposeDraftEvents.postSaved(draftID) }
        lastSentMessageID = nil
        isSendScheduled = false
        pendingForwardAttachmentCount = 0
        cancelAttachmentImport()
        aiBodyUndo = nil
        statusMessage = nil
        // A snapshot with a draft identity was saved before it was scheduled. A fan-out's draft
        // was saved for one recipient only, so the restored recipients still need saving.
        // So does text newer than its saved draft (a save that failed before the hand-over).
        hasUnsavedChanges = (snapshot.draftID == nil || !fanOut.isEmpty || snapshot.hasUnsavedEdits == true)
            && hasDraftContent
        restoredUnsavedContent = hasUnsavedChanges
        autosaveDebounce?.cancel()
        autosaveDebounce = nil
        if hasUnsavedChanges { scheduleAutosave() }
        adoptHeldScheduledSend()
    }

    public static func preview() -> ComposerViewModel {
        ComposerViewModel(
            composer: PreviewComposer(),
            to: "Jessica Sun <jessica@bbb.vc>",
            subject: "Re: Intro Emily <> Max",
            bodyMarkdown: """
            Hi Jessica,

            Thanks so much for the introduction.

            I'd love to connect with Max and learn more about BB8's vision and how AAA Capital can be most helpful. I'm generally available early next week - please suggest a couple of times that work for you both.

            Best,
            Emily
            """,
            presentationMode: .reply(
                recipient: "Jessica Sun <jessica@bbb.vc>",
                subject: "Intro Emily <> Max"
            )
        )
    }

    var hasDraftContent: Bool {
        hasBodyText || !attachmentItems.isEmpty || [to, cc, bcc, subject].contains {
            !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        }
    }

    /// The composer moves to another draft: a save still in flight for the last one keeps
    /// out of it, and the last one's pending autosave is dropped.
    private func startAnotherDraft() {
        draftGeneration &+= 1
        prefersSendingSeparately = false
        body.ghost = nil
        restoredUnsavedContent = false
        holdsRequestedContent = false
        autosaveDebounce?.cancel()
        autosaveDebounce = nil
        lastSavedInput = nil
        lastSaveFailed = false
        draftConflict = nil
    }

    // MARK: Draft revision conflicts (#37)

    /// The handler that can save this version over another (keep mine), when the composer's has it.
    private var conflictResolver: (any ComposerDraftConflictResolving)? {
        (asyncComposer as? any ComposerDraftConflictResolving) ?? (composer as? any ComposerDraftConflictResolving)
    }

    /// Keep mine is on offer: the handler can do it and the draft was saved before (it has an ID to keep).
    public var canKeepMyDraftVersion: Bool { conflictResolver != nil && lastDraftID != nil }

    /// The person's answer to `draftConflict`. Keep mine saves this version over the one the conflict found (a newer
    /// save elsewhere since conflicts again); keep both saves it as a new draft and leaves the other as it is.
    public func resolveDraftConflict(_ choice: ComposeDraftConflict.Choice) async {
        guard let pending = draftConflict else { return }
        await settleAutosave()
        switch choice {
        case .keepMine:
            guard pending.conflict.location != .local, let resolver = conflictResolver, let draftID = lastDraftID else { return }
            let savedRevision = editRevision
            let generation = draftGeneration
            let saved = input
            isWorking = true
            statusMessage = Self.savingStatus
            defer { isWorking = false }
            do {
                let draft = try await resolver.keepMyVersion(input: saved, draftID: draftID, over: pending.conflict.current)
                guard generation == draftGeneration else { return }
                draftConflict = nil
                lastDraftID = draft.id.rawValue
                lastSavedInput = saved
                lastSaveFailed = false
                lastFailedSave = nil
                statusMessage = Self.savedStatus
                settleUnsavedChanges(savedRevision)
            } catch let conflict as DraftRevisionConflict {
                // It moved on again since: the newer version is what keep mine would replace now.
                draftConflict = ComposeDraftConflict(conflict)
                statusMessage = draftConflict?.title
                statusKind = .error
            } catch {
                statusMessage = "Draft could not be saved. Try again."
                statusKind = .error
                lastSaveFailed = true
            }
        case .keepBoth:
            draftConflict = nil
            asyncComposer?.beginNewDraftSession()
            (composer as? any ComposerDraftSessionHandling)?.beginNewDraftSession()
            lastDraftID = nil
            lastSavedInput = nil
            lastFailedSave = nil
            try? await saveDraft()
        }
    }

    private func resetDraft(to recipient: String, subject: String) {
        startAnotherDraft()
        asyncComposer?.beginNewDraftSession()
        (composer as? any ComposerDraftSessionHandling)?.beginNewDraftSession()
        to = recipient
        cc = ""
        bcc = ""
        self.subject = subject
        bodyMarkdown = ""
        attachments = []
        statusMessage = nil
        lastDraftID = nil
        lastSentMessageID = nil
        isSendScheduled = false
        pendingForwardAttachmentCount = 0
        cancelAttachmentImport()
        aiBodyUndo = nil
        hasUnsavedChanges = false
        autosaveDebounce?.cancel()
        autosaveDebounce = nil
        followUpAt = nil
        followUpAlerts = true
        schedulingNotice = nil
        heldScheduledSend = nil
        signatureID = nil
        signatureWasChosen = false
        signatureIsInMessage = false
        aiGenerated = false
        replacesServerDraft = nil
        applyDefaultSignature()
    }

    func settleUnsavedChanges(_ revision: UInt64) {
        guard editRevision == revision, hasUnsavedChanges else { return }
        hasUnsavedChanges = false
    }

    /// An edit. Each write is skipped when the value is already right, so a keystroke in the
    /// body changes nothing else the views read.
    private func draftDidChange() {
        editRevision &+= 1
        if sendNotice != nil {
            let next = sendBlockedNotice
            if next != sendNotice { sendNotice = next }
        }
        let unsaved = hasDraftContent
        if hasUnsavedChanges != unsaved { hasUnsavedChanges = unsaved }
        if unsaved { scheduleAutosave() }
        guard !isWorking else {
            return
        }
        if statusMessage != nil { statusMessage = nil }
        if lastSentMessageID != nil { lastSentMessageID = nil }
        if isSendScheduled { isSendScheduled = false }
    }

    /// What a save writes. While this composer edits a scheduled message in place, the local
    /// copy stays held (out of Drafts), and one this device sends names its job: every save of
    /// it (Save, Save Draft, Keep Draft on close) keeps the job and moves its pin, or is refused
    /// once the send started (#96).
    var input: ComposerDraftInput { heldInput(scheduledSendAt: heldScheduledSend?.dueAt) }

    private func heldInput(scheduledSendAt: Date?) -> ComposerDraftInput {
        var input = makeInput(scheduledSendAt: scheduledSendAt)
        if let held = heldScheduledSend, held.isOnDevice { input.sendLaterJobID = held.jobID }
        return input
    }

    private func makeInput(scheduledSendAt: Date?) -> ComposerDraftInput {
        var authoredMarkdown = MarkdownEmailRenderer.canonicalize(bodyMarkdown)
        // A forward's quote is in the body: the signature goes above it, as it does above a
        // reply's quote. Elsewhere a quote in the body is the author's own, mid-message.
        var quotedInBody: String?
        let signature = signatures?.signature(id: signatureID)
        if signature != nil, forwardSourceMessageID != nil {
            let parts = MailQuoteParts.split(authoredMarkdown)
            if parts.quoted != nil {
                authoredMarkdown = parts.authored
                quotedInBody = parts.quoted
            }
        }
        // An unclosed fence would turn everything after it into code.
        if signature != nil { authoredMarkdown = Self.closingCodeFence(authoredMarkdown) }
        let signatureMarkdown = signature.map { Self.closingCodeFence(MarkdownEmailRenderer.canonicalize($0.bodyMarkdown)) }
        let markdown = [authoredMarkdown, signatureMarkdown, quotedInBody, quotedHistoryMarkdown]
            .compactMap { $0?.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
            .joined(separator: "\n\n")
        let replyReferences = orderedUnique(
            (replyContext?.references ?? [])
                + [replyContext?.sourceInReplyTo, replyContext?.rfcMessageID].compactMap { $0 }
        )
        let plainText = [
            MarkdownEmailRenderer.plainText(from: authoredMarkdown),
            signatureMarkdown.map(MarkdownEmailRenderer.plainText(from:)),
            quotedInBody.map(MarkdownEmailRenderer.plainText(from:)),
            quotedHistoryPlainText,
        ]
            .compactMap { $0?.trimmingCharacters(in: .whitespacesAndNewlines) }
            .filter { !$0.isEmpty }
            .joined(separator: "\n\n")
        var input = ComposerDraftInput(
            to: to,
            cc: cc,
            bcc: bcc,
            subject: subject,
            bodyPlain: plainText,
            bodyMarkdown: markdown,
            sourceThreadID: replyContext?.sourceThreadID,
            inReplyTo: replyContext?.rfcMessageID,
            references: replyReferences,
            attachments: attachments,
            scheduledSendAt: scheduledSendAt,
            followUpAt: followUpAvailability.isUsable ? followUpAt : nil,
            followUpAlerts: followUpAvailability.isUsable && followUpAt != nil ? followUpAlerts : nil,
            aiGenerated: aiGenerated,
            repliesToAll: replyContext?.repliesToAll ?? false
        )
        input.serverDraft = replacesServerDraft
        return input
    }

    /// `markdown`, with a closing ``` when it leaves a code block open. Canonical Markdown has
    /// its lines trimmed, so a fence is any line that starts with ```.
    private static func closingCodeFence(_ markdown: String) -> String {
        let fences = markdown.split(separator: "\n").filter { $0.hasPrefix("```") }.count
        return fences % 2 == 0 ? markdown : markdown + "\n```"
    }

    private func orderedUnique(_ values: [String]) -> [String] {
        var seen = Set<String>()
        return values.filter { seen.insert($0.lowercased()).inserted }
    }

    /// Compatibility bridge for clients that still provide plain text.
    public var bodyPlain: String {
        get { MarkdownEmailRenderer.plainText(from: bodyMarkdown) }
        set { bodyMarkdown = MarkdownEmailRenderer.canonicalize(newValue) }
    }
}

extension UndoSendCoordinator: ComposerSendScheduling {}

/// Whether a runtime's embedded composer is open with unsaved changes. The
/// root view reports it; an owner that would discard the composer, such as an
/// iOS account switch, reads it first.
@MainActor
public final class PlainpostComposerActivity: ObservableObject {
    @Published public private(set) var hasUnsavedOpenComposer = false

    public init() {}

    public func update(hasUnsavedOpenComposer value: Bool) {
        guard hasUnsavedOpenComposer != value else { return }
        hasUnsavedOpenComposer = value
    }

    /// Publishes the current value, then every change.
    public var unsavedOpenComposerPublisher: AnyPublisher<Bool, Never> {
        $hasUnsavedOpenComposer.removeDuplicates().eraseToAnyPublisher()
    }
}

private struct PreviewComposer: ComposerHandling {
    func saveDraft(input: ComposerDraftInput) throws -> Draft {
        Draft(
            id: DraftID("drf_preview"),
            accountID: AccountID("acc_personal"),
            from: EmailAddress("me@example.com"),
            to: [EmailAddress("alice@example.com")],
            cc: [],
            bcc: [],
            subject: input.subject,
            bodyPlain: input.bodyPlain,
            createdBy: "preview",
            aiGenerated: input.aiGenerated,
            sourceThreadID: input.sourceThreadID,
            inReplyTo: input.inReplyTo,
            references: input.references,
            attachments: input.attachments
        )
    }

}

public struct UnconfiguredDirectComposerSender: DirectComposerSending {
    public init() {}

    public func send(draft: Draft) async throws -> DirectComposerSendResult {
        throw PlainpostError.validationFailed("Set up an account before sending mail.")
    }
}

/// A Node account must send through its signed Node operation capability. Do
/// not silently send a Node draft through the legacy provider/service path.
public struct NodeAuthorityDirectComposerSender: DirectComposerSending {
    private let mutations: (any MailMutationServing)?

    public init() { mutations = nil }

    public init(mutations: any MailMutationServing) {
        self.mutations = mutations
    }

    public func send(draft: Draft) async throws -> DirectComposerSendResult {
        guard let mutations else {
            throw PlainpostError.validationFailed("Node mail sending requires an authenticated Node operation.")
        }
        let result = try await mutations.perform(.send(draft))
        return DirectComposerSendResult(
            messageID: result.idempotencyKey,
            remoteSentCopyAppended: result.state == "applied"
        )
    }
}

public struct NodeAuthorityComposerDraftHandler: AsyncComposerHandling {
    private let accountID: AccountID
    private let from: EmailAddress?
    private let senderProvider: (@Sendable () -> EmailAddress?)?
    private let actor: Actor
    private let mutations: any MailMutationServing
    private let idGenerator: @Sendable () -> DraftID
    private let draftIdentity: ComposerDraftIdentity

    public init(
        accountID: AccountID,
        from: EmailAddress,
        actor: Actor,
        mutations: any MailMutationServing,
        senderProvider: (@Sendable () -> EmailAddress?)? = nil,
        idGenerator: @escaping @Sendable () -> DraftID = { DraftID("drf_\(UUID().uuidString.lowercased())") }
    ) {
        self.accountID = accountID
        self.from = from
        self.senderProvider = senderProvider
        self.actor = actor
        self.mutations = mutations
        self.idGenerator = idGenerator
        self.draftIdentity = ComposerDraftIdentity()
    }

    /// Builds a Node composer whose sender is resolved only when the draft is
    /// submitted. This keeps a first-time status refresh from leaving a
    /// retained composer bound to a stale or placeholder identity.
    public init(
        accountID: AccountID,
        actor: Actor,
        mutations: any MailMutationServing,
        senderProvider: @escaping @Sendable () -> EmailAddress?
    ) {
        self.accountID = accountID
        self.from = nil
        self.senderProvider = senderProvider
        self.actor = actor
        self.mutations = mutations
        self.idGenerator = { DraftID("drf_\(UUID().uuidString.lowercased())") }
        self.draftIdentity = ComposerDraftIdentity()
    }

    public func saveDraft(input: ComposerDraftInput) async throws -> Draft {
        guard let sender = senderProvider?() ?? from else {
            throw PlainpostError.validationFailed("No authenticated sender identity is available for this account.")
        }
        let draft = try ComposerDraftBuilder.makeDraft(
            input: input,
            id: draftIdentity.current(orCreate: idGenerator),
            accountID: accountID,
            from: sender,
            actor: actor
        )
        _ = try draft.validated()
        _ = try await mutations.perform(.saveDraft(draft))
        return draft
    }

    public func discardDraft(draftID: String) async throws {
        guard !draftID.isEmpty else { return }
        let result = try await mutations.perform(.deleteDraft(DraftID(draftID)))
        guard result.state == "applied" else {
            throw PlainpostError.validationFailed("The Node could not confirm draft deletion.")
        }
        draftIdentity.reset(ifCurrent: DraftID(draftID))
    }

    public func beginNewDraftSession() {
        draftIdentity.reset()
    }

    public func restoreDraftSession(draftID: String, revision: Int64?) {
        guard !draftID.isEmpty else { return }
        draftIdentity.restore(DraftID(draftID), revision: revision)
    }
}

/// The composer session's draft: its ID, and the revision its last save left (#37), which the next save names as its
/// base so a save by anyone else since (another window, Ask Mail, the CLI) is refused as a conflict rather than
/// overwritten. A new draft's first save expects none stored (0); a restored one's expects the revision it was restored
/// at (the Drafts read names it, #77), and checks nothing when none was named, as do saves through a writer that
/// keeps no revisions.
final class ComposerDraftIdentity: @unchecked Sendable {
    private let lock = NSLock()
    private var value: DraftID?
    private var revision: Int64?

    func current(orCreate generator: @Sendable () -> DraftID) -> DraftID {
        lock.lock(); defer { lock.unlock() }
        if let value { return value }
        let generated = generator()
        value = generated
        revision = 0
        return generated
    }

    /// The session's draft and the base its next save names (nil: no check).
    func currentForSave(orCreate generator: @Sendable () -> DraftID) -> (id: DraftID, baseRevision: Int64?) {
        let id = current(orCreate: generator)
        lock.lock(); defer { lock.unlock() }
        return (id, value == id ? revision : nil)
    }

    /// What a save of `draftID` left: its next save expects it. A save that answered no revision checks nothing next.
    func record(revision saved: Int64?, for draftID: DraftID) {
        lock.lock(); if value == draftID { revision = saved }; lock.unlock()
    }

    func reset() {
        lock.lock(); value = nil; revision = nil; lock.unlock()
    }

    /// Forgets `draftID` only when it is the session's draft: discarding another one (a Send
    /// Separately copy) leaves the session on its own draft.
    func reset(ifCurrent draftID: DraftID) {
        lock.lock(); if value == draftID { value = nil; revision = nil }; lock.unlock()
    }

    func restore(_ draftID: DraftID, revision restored: Int64?) {
        lock.lock(); value = draftID; revision = restored; lock.unlock()
    }
}

private extension String {
    var isPlausibleEmailAddress: Bool {
        let parts = split(separator: "@", omittingEmptySubsequences: false)
        guard parts.count == 2,
              let local = parts.first,
              let domain = parts.last,
              !local.isEmpty,
              domain.contains("."),
              !contains(" ")
        else {
            return false
        }
        return true
    }
}

/// Where a composer that chooses its From account gets its choices: the accounts it can send
/// from, the default for a new message, the account a message was sent to (for replies and
/// forwards), and a draft handler bound to one account.
public struct ComposerFromAccounts {
    let accounts: () -> [Account]
    /// Read each time a new message starts, so it follows the account the user is in.
    let defaultAccountID: @MainActor () -> AccountID?
    let owner: (MessageID) -> AccountID?
    let makeComposer: (Account) -> ComposerHandling
}
