import Foundation
import PlainpostAgent
import PlainpostAI
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// The agent's mail tools over the app runtime: the same search, store, AI and navigation paths
/// the mailbox UI uses, so the agent sees what the person sees in every account mode.
@MainActor
final class RuntimeMailAgentBackend: MailAgentBackend {
    private let runtime: PlainpostAppRuntime
    private weak var session: MailSession?
    /// The drafts made in this chat, by draft ID, each in the composer that saved it.
    private var drafts: [String: ChatDraft] = [:]
    /// Drafts from this chat it no longer acts on, with why: sent, sent or deleted elsewhere,
    /// or a remote draft handed to Compose.
    private var finishedDrafts: [String: AgentToolError] = [:]
    /// This device's stored copy of a draft; nil when there is none (a Sync Node's remote draft).
    private let storedDraft: @MainActor (DraftID) -> Draft?

    private struct ChatDraft {
        let composer: ComposerViewModel
        /// The stored draft's content hash as the chat last saved or loaded it; nil for a draft
        /// that isn't in this device's store (a Sync Node's remote draft).
        var storedHash: String?
    }

    private let calendarWriter: any AskMailCalendarWriting

    init(runtime: PlainpostAppRuntime, session: MailSession,
         calendarWriter: any AskMailCalendarWriting = EventKitAskMailCalendarWriter(),
         storedDraft: (@MainActor (DraftID) -> Draft?)? = nil) {
        self.runtime = runtime
        self.session = session
        self.calendarWriter = calendarWriter
        self.storedDraft = storedDraft ?? { [store = runtime.store] in try? store.draft(id: $0) }
    }

    /// The writer profile and writing style, read from the store for each new conversation.
    func writerVoice() -> MailAgentWriterVoice {
        MailAgentWriterVoice(
            profile: (try? runtime.store.writerProfile()) ?? nil,
            writingStyle: (try? runtime.store.writingStyle())?.text
        )
    }

    func search(_ request: MailSearchRequest) async throws -> MailSearchResponse {
        try await runtime.mailSearchService.search(request)
    }

    func message(_ id: MessageID) async throws -> MessageSummary? {
        if let local = try runtime.store.messageSummary(id: id) { return local }
        return try await runtime.mailMessageService?.message(id: id)
    }

    func thread(conversationKey: String, accountID: AccountID?) async throws -> [MessageSummary] {
        try runtime.store.conversationMessages(conversationKey: conversationKey, accountID: accountID)
    }

    func accountID(for messageID: MessageID) -> AccountID? {
        runtime.store.accountID(forMessageID: messageID)
    }

    func accounts() -> [Account] { runtime.store.accounts }

    func mailboxes(accountID: AccountID?) throws -> [Mailbox] {
        // The Sync Node's snooze folder is Snoozed's, as in the Mailboxes list.
        MailboxDirectoryModel.hidingSnoozeFolders(
            in: try runtime.store.mailboxes(limit: 500, accountID: accountID), for: runtime.snoozeFolderAccounts()
        )
    }

    func labels(accountID: AccountID?) throws -> [MailLabelDefinition] {
        try runtime.store.mailLabels(effectiveFor: accountID)
    }

    func summarize(_ messageID: MessageID) async throws -> String {
        let providerID = PlainpostAppRuntime.uiTestAIProviderID(
            AIProviderSelection.resolvedProviderID(UserDefaultsAIProviderPreferenceStore().selectedProviderID())
        )
        let provider = (try? LocalAIProviderResolver.resolve(LocalAIProviderSelection(providerID: providerID)))
            ?? DisabledAIProvider()
        let assistant = runtime.makeThreadAIAssistant(providerID: providerID, provider: provider)
        return try await assistant.summarize(messageID: messageID).summaryText
    }

    func open(_ messageID: MessageID) async {
        guard let session else { return }
        let path = (try? runtime.store.messageSummary(id: messageID))?.mailboxPath ?? "INBOX"
        session.showAskMailMessage(messageID.rawValue, mailboxPath: path)
        await session.inboxSnapshot.refresh(selectedMessageID: messageID.rawValue)
    }

    func presentationTarget(for id: MessageID) async -> PresentedSource? {
        guard let message = try? await self.message(id), !message.isDeleted else { return nil }
        return PresentedSource(messageID: id.rawValue, mailboxPath: message.mailboxPath)
    }

    func sourceThread(for id: MessageID) async -> ThreadDetailModel? {
        if let detail = await runtime.selectedThreadDetailAsync(messageID: id.rawValue),
           detail.messages.contains(where: { $0.id == id.rawValue }) {
            return detail
        }
        // A Sync Node runtime reads no thread on its own: build it from the messages it has.
        guard let anchor = try? await message(id) else { return nil }
        let messages = (try? await thread(conversationKey: MailThreading.listGroupKey(for: anchor),
                                          accountID: accountID(for: id))) ?? []
        return PlainpostAppRuntime.threadDetail(from: messages.contains(where: { $0.id == id }) ? messages : [anchor])
    }

    func markOpened(_ id: MessageID) async {
        guard let session else { return }
        // The mailbox's own open path, so the chat marks read exactly as opening it anywhere does.
        try? await session.humanMessageOpenCoordinator.openIfPresent(id.rawValue)
        session.refreshBus.bump()
    }

    func allowsMutations() -> Bool { session?.allowsMailboxMutations() ?? false }

    /// The session's store-first transport, which its undo stack reads and undoes through; nil without one.
    private var transport: (any MailIntentTransport)? { session?.actions.ledger.transport }

    /// Ask Mail's actions on the session's writer core, their undo on the session's ledger.
    func agentMailActions() -> (any AgentMailActions)? {
        guard let transport, let ledger = session?.actions.ledger else { return nil }
        return AskMailActions(actions: transport.mailActions, record: { [weak ledger] result, title in
            ledger?.recordAskMail(result, title: title)
        })
    }

    func actionCatalog() -> [MailActionsV1.ActionCatalogEntry] { AskMailActions.catalog(transport?.mailActions) }

    /// The source reader's action (iPhone), the person's own: one `PerformAction` as the person (agent-actions slice
    /// 9) through the session's action controller. The row restyles at once, an unrelated selection stays, and the
    /// mailbox refreshes once.
    func perform(_ action: InboxMailAction, messageID: MessageID, shownIn: String?) async throws -> InboxMailActionResult {
        guard let session else { throw AgentToolError.failed("Mailbox unavailable.") }
        switch await session.actions.performNamed(action, messageIDs: [messageID.rawValue], shownIn: shownIn)[messageID.rawValue] {
        case .succeeded(let result)?:
            return result
        case .failed(let message, _)?:
            throw AgentToolError.failed(message.isEmpty ? "The mail server didn’t accept the change." : message)
        case nil:
            throw AgentToolError.failed("The mail server didn’t accept the change.")
        }
    }

    /// Ask Mail's changes are in the store at once: the lists read it again.
    func actionsSettled() { session?.refreshBus.bump() }

    // MARK: Drafts

    func createReplyDraft(to messageID: MessageID, body: String) async throws -> MailAgentDraft {
        guard let context = runtime.makeComposerReplyContext(sourceMessageID: messageID.rawValue) else {
            throw AgentToolError.failed("That message can’t be replied to from here.")
        }
        let composer = runtime.makeComposerViewModel(sourceMessageID: messageID.rawValue)
        composer.prepareAIDraftReply(context: context, bodyMarkdown: body)
        return try await save(composer)
    }

    func createDraft(to: String, subject: String, body: String) async throws -> MailAgentDraft {
        let composer = runtime.makeComposerViewModel()
        composer.prepareNewMessage()
        composer.to = to
        composer.subject = subject
        composer.bodyMarkdown = MarkdownEmailRenderer.canonicalize(body)
        return try await save(composer)
    }

    func updateDraft(_ draftID: String, body: String) async throws -> MailAgentDraft {
        let composer = try current(draftID)
        composer.bodyMarkdown = MarkdownEmailRenderer.canonicalize(body)
        return try await save(composer)
    }

    /// Schedules the send through the mailbox's Undo Send, as the composer's Send does.
    func sendDraft(_ draftID: String) async throws {
        let composer = try current(draftID)
        let statusBefore = composer.statusMessage
        guard try await composer.send() else {
            // A send the composer refused without saying why (no recipients) keeps the old status.
            let status = composer.statusMessage
            throw AgentToolError.failed(status != statusBefore ? status ?? Self.notSent : Self.notSent)
        }
        drafts[draftID] = nil
        finishedDrafts[draftID] = Self.sentOrDeleted
    }

    func draft(_ id: String) -> MailAgentDraft? { (try? current(id)).map { Self.draft(from: $0, id: id) } }

    func openDraft(_ draftID: String) async {
        guard let composer = try? current(draftID), let session else { return }
        // Edits to a remote draft in Compose can't be seen from here, so the chat lets it go
        // rather than save or send an old copy over them.
        if drafts[draftID]?.storedHash == nil {
            drafts[draftID] = nil
            finishedDrafts[draftID] = Self.handedToCompose
        }
        await session.openAgentDraft(composer.restorationSnapshot)
    }

    /// Saves `composer` and keeps it, so the draft can be edited and sent from the chat.
    private func save(_ composer: ComposerViewModel) async throws -> MailAgentDraft {
        try await composer.saveDraft()
        // A refused save (validation) reports through the status and leaves the edit unsaved.
        guard let id = composer.lastDraftID, !composer.hasUnsavedChanges else {
            throw AgentToolError.failed(composer.statusMessage ?? "The draft wasn’t saved.")
        }
        drafts[id] = ChatDraft(composer: composer, storedHash: storedDraft(DraftID(id))?.contentHash)
        return Self.draft(from: composer, id: id)
    }

    /// The chat's composer for `draftID`, brought up to date with the stored draft: one saved
    /// meanwhile in Compose is loaded the way the Drafts list reopens it, and one that was sent
    /// or deleted is refused, so the chat never saves or sends an old copy over it.
    private func current(_ draftID: String) throws -> ComposerViewModel {
        if let reason = finishedDrafts[draftID] { throw reason }
        guard let entry = drafts[draftID] else { throw Self.draftGone }
        guard let hash = entry.storedHash else { return entry.composer }
        guard let stored = storedDraft(DraftID(draftID)) else {
            drafts[draftID] = nil
            finishedDrafts[draftID] = Self.sentOrDeleted
            throw Self.sentOrDeleted
        }
        if stored.contentHash != hash {
            entry.composer.restore(from: runtime.restoreSnapshot(forLocalDraft: stored))
            drafts[draftID]?.storedHash = stored.contentHash
        }
        return entry.composer
    }

    private static func draft(from composer: ComposerViewModel, id: String) -> MailAgentDraft {
        MailAgentDraft(
            id: id,
            // Addresses only, read as the chips read the field (a name may hold a comma).
            to: RecipientTokenModel.listEntries(composer.to).map(\.address),
            subject: composer.subject, body: composer.bodyMarkdown
        )
    }

    private static let notSent = "The draft couldn’t be sent. Open it in Compose to check the recipients."
    private static let handedToCompose = AgentToolError.failed("That draft is open in Compose now. Finish it there.")
    private static let sentOrDeleted = AgentToolError.failed("That draft was sent or deleted.")
    private static let draftGone = AgentToolError.failed("That draft isn’t open in this chat any more.")

    // MARK: Calendar and reminders

    func addEvent(_ item: AskMailCalendarItem) async throws {
        do { try await calendarWriter.addEvent(item) } catch { throw Self.calendarFailure(error, app: "Calendar") }
    }

    func eventRoute() async -> AskMailEventRoute { await calendarWriter.eventRoute() }

    func addEvent(_ item: AskMailCalendarItem, expecting route: AskMailEventRoute) async throws {
        do { try await calendarWriter.addEvent(item, expecting: route) } catch { throw Self.calendarFailure(error, app: "Calendar") }
    }

    func addReminder(_ item: AskMailReminderItem) async throws {
        do { try await calendarWriter.addReminder(item) } catch { throw Self.calendarFailure(error, app: "Reminders") }
    }

    /// What went wrong adding to `app`, in words the chat can show.
    private static func calendarFailure(_ error: Error, app: String) -> Error {
        switch error {
        case AskMailCalendarError.plainpostCalendar(let message):
            AgentToolError.failed(message)
        case AskMailCalendarError.routeChanged:
            AgentToolError.failed("Your calendars changed after you approved this, so it wasn’t added. Ask again to choose where it goes.")
        case AskMailCalendarError.accessDenied:
            AgentToolError.failed("Plainpost isn’t allowed to use \(app). Turn it on in Settings › Privacy.")
        case AskMailCalendarError.noDefaultList:
            AgentToolError.failed("There’s no default \(app == "Calendar" ? "calendar" : "Reminders list") to add it to.")
        default:
            error
        }
    }
}
