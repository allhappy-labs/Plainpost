import Foundation
import Parley
import ParleyCore
import PlainpostAI
import PlainpostAgent
import PlainpostCore
import Combine

/// The state behind Ask Mail: the transcript, the draft, the scope, and one running turn at a time.
@MainActor
final class AgentChatModel: ObservableObject {
    @Published private(set) var transcript = ParleyTranscript()
    @Published var draft = ""
    @Published private(set) var scope: AgentScope?
    /// Whether the calendar is the screen beside the chat (the Mac's panel over Calendar): the
    /// empty chat then asks about the week, not the conversation still selected behind it.
    @Published var isBesideCalendar = false
    /// The last finished answer's follow-up prompts, validated. They show as chips while no
    /// turn runs, and are saved with the chat.
    @Published private(set) var followUps: [String] = []
    /// What suggest_followups offered during the running turn; it becomes `followUps` when
    /// the turn finishes.
    private var turnFollowUps: [String] = []
    /// Message rows the agent showed whose message has left the folder it was shown in: what
    /// each row says instead, by message ID.
    @Published private(set) var movedRows: [String: String] = [:]
    /// Rows moved from the chat itself; a store that hasn't caught up yet doesn't take their
    /// label away.
    private var movedHere: Set<String> = []
    /// The message shown over the chat (iPhone), or nil. Set by a row tap; cleared when the
    /// reader closes.
    @Published var presentedSource: PresentedSource?
    /// The messages a waiting change would make and which are ticked: in the mail list while
    /// its card waits (`reviewsInList`), on the card itself otherwise. Nil while none waits.
    @Published private(set) var review: AskMailReview?
    /// Messages Ask Mail showed, for the mail list to show in place of the folder; nil while
    /// none show or the chat doesn't use the mail list.
    @Published private(set) var shownList: AskMailShownList?
    /// Bumped when the composer should take the cursor: after New chat.
    @Published private(set) var composerFocusRequest = 0
    /// Whether a change's messages are reviewed in the mail list, and shown messages go there
    /// (Ask Mail on the Mac).
    var reviewsInList = false
    /// Set by a host that shows sources over the chat (the iPhone Ask Mail sheet). Otherwise a
    /// row opens its message in the mailbox, as the Mac inspector does.
    var presentsSourcesOverChat = false
    /// A Reply, Reply All or Forward from the reader, waiting for the reader to close.
    private(set) var composeAfterSource: SourceCompose?
    /// A Show in Mailbox from the reader over the chat, waiting for the reader to close. A
    /// message opened under a sheet that is still closing leaves the mailbox list's bottom bar
    /// behind, empty, under the conversation's own on iPhone.
    private(set) var mailboxAfterSource: PresentedSource?
    /// A host's own Show in Mailbox. The ✦ conversation chat closes itself, then selects the
    /// message in its thread or opens it in the mailbox. Nil opens it under the chat.
    var showSourceInMailbox: (@MainActor (PresentedSource) -> Void)?
    /// Follow-up chips' ID prefix: their title is sent as written.
    static let followUpPrefix = "followup:"
    /// The sheet's title: the chat's own name while it follows a conversation, "Ask Mail"
    /// once it covers all mail (its scope chip removed).
    var title: String { scope == nil ? "Ask Mail" : scopedTitle }
    private let scopedTitle: String
    var openSettings: (() -> Void)?
    /// The language Translate asks for, by English name: the app's translation language.
    var translationLanguageName: @MainActor () -> String = { "English" }
    /// Translates the open conversation's mail in place, in the reader. The host sets it and
    /// returns false when it can't; the Translate suggestion then asks the chat model.
    var translateConversation: (@MainActor () -> Bool)?
    /// Extra tools added by Build D (actions, drafts, calendar).
    var extraTools: (any MailAgentBackend) -> [any AgentTool] = { _ in [] }
    /// Takes an entry of the session's undo stack back as the person who pressed the chat's Undo (O2 A): Ask Mail's
    /// changes are on the one stack, and only the person undoes them. Says whether it was taken back. The session
    /// sets it on both apps.
    var undoEntry: @MainActor (String) async -> Bool = { _ in false }

    private let makeModel: @MainActor () -> Result<any AgentModel, AgentSetupProblem>
    private let aiIsOff: @MainActor () -> Bool
    /// The user turned AI off: the panel says so instead of offering a chat.
    var isAIOff: Bool { aiIsOff() }
    private var backend: (any MailAgentBackend)?
    private var conversation: AgentConversation?
    /// The provider identity `conversation` was made with; another one starts a new conversation.
    private var conversationIdentity: String?
    /// This chat's undo offers, shared by every model conversation it goes through, so an
    /// offer outlives a provider change, a retry and a carried-on reply.
    private var undoOffers = AgentUndoRegistry()
    private var task: Task<Void, Never>?
    private var pendingText = PendingText()
    private var flushTask: Task<Void, Never>?
    private var confirmations: [String: CheckedContinuation<AgentConfirmationAnswer, Never>] = [:]
    /// The question being answered and how its tries went, from the send until a turn
    /// finishes or the transcript is replaced. Everything a retry needs is here and nowhere else.
    private var pending: PendingQuestion?
    /// Bumped by New chat so a stopped turn's late events never reach the fresh transcript.
    private var generation = 0
    /// Set before the turn's Task starts, so a second send in the same main-actor turn is refused
    /// even though `transcript.isResponding` only flips once the first event arrives.
    private var isSending = false
    /// Which send owns `isSending`, so a finished turn's Task can't clear a newer turn's flag.
    private var sendToken = 0
    /// Set by Stop; a confirmation the stopped turn asks for afterwards is declined at once.
    private var isStopped = false
    /// The live conversation taking a same-key scope's new messages; later steps wait for it.
    private var scopeUpdate: Task<Void, Never>?
    /// Which update `scopeUpdate` is, so a finished one clears only itself.
    private var scopeUpdateToken = 0
    let store: AgentChatStore
    private let activity: AgentAppActivity
    private let backgroundTask: AgentTurnBackgroundTask
    /// Whether the app left the foreground at any point of the running turn.
    private var wasInactiveThisTurn = false
    /// Whether the all-mail scope saves to the global chat. The conversation chat leaves that
    /// file to Ask Mail: widened, it is a temporary chat that saves nothing.
    private let keepsGlobalChat: Bool
    /// The file this transcript saves to; nil saves nothing.
    private var storeKey: String?
    /// The reopened chat's history and known IDs, which the next model conversation starts from.
    private var savedHistory: [AgentMessage] = []
    private(set) var restoredKnownIDs: Set<String> = []
    private var restoredAliases = AgentIDAliases()
    /// Set once the chat follows the reader (the Mac): its scope is context for one chat, not
    /// a chat of its own per conversation.
    private(set) var scopeIsContext = false
    /// The conversation whose scope chip was removed; the Mac chat stays on all mail while it is open.
    private var dismissedScopeKey: String?
    /// The selection that came while a turn ran (`.some(nil)` for none); applied after it.
    private var awaitedSelection: AgentScope??
    /// Counts selection changes, so an older one's late work does nothing.
    private var selectionToken = 0
    /// Widens the chat to all mail once no conversation has stayed open for a moment.
    private var widenTask: Task<Void, Never>?
    /// Saves in order, so an older turn's save never lands after a newer one.
    private var persistTask: Task<Void, Never>?
    /// The replaced conversation's history and IDs (widening, retry), which the next model
    /// conversation carries on from before its first turn.
    private var carriedState: Task<(history: [AgentMessage], knownIDs: Set<String>, aliases: AgentIDAliases), Never>?

    init(title: String, makeModel: @escaping @MainActor () -> Result<any AgentModel, AgentSetupProblem> = { AgentModelFactory.make() },
         aiIsOff: @escaping @MainActor () -> Bool = { AIProviderSelection.isOff(UserDefaultsAIProviderPreferenceStore()) },
         store: AgentChatStore = .scratch, keepsGlobalChat: Bool = true,
         activity: AgentAppActivity? = nil, backgroundTask: AgentTurnBackgroundTask = .system) {
        self.scopedTitle = title
        self.makeModel = makeModel
        self.aiIsOff = aiIsOff
        self.store = store
        self.keepsGlobalChat = keepsGlobalChat
        self.activity = activity ?? .system()
        self.backgroundTask = backgroundTask
        self.activity.onChange = { [weak self] isActive in self?.appBecame(active: isActive) }
    }

    /// The first attach reopens the saved all-mail chat, unless a scope already chose one.
    func attach(backend: any MailAgentBackend) {
        let isFirst = self.backend == nil
        self.backend = backend
        // The Mac chat is one chat whatever conversation is open: it reopens the same file.
        if isFirst, keepsGlobalChat, scope == nil || scopeIsContext, storeKey == nil, transcript.items.isEmpty {
            _ = restore(key: AgentChatStore.key(for: nil))
        } else if isFirst, !transcript.items.isEmpty {
            scheduleSourceRowRefresh()   // a chat restored before the backend was there
        }
    }

    /// Scopes the chat. The key names the conversation: the same key with other messages or
    /// title updates the scope in place, and the running model conversation takes the new
    /// messages. Another conversation is its own chat: its saved chat if it has one, otherwise
    /// an empty one. Widening to all mail keeps the transcript, under a divider.
    func setScope(_ newScope: AgentScope?) {
        guard newScope != scope else { return }
        if let newScope, newScope.key == scope?.key {
            updateLiveScope(newScope)
            return
        }
        let hadItems = !transcript.items.isEmpty
        followUps = []   // another scope's chips would answer the wrong conversation
        let previous = conversation
        scope = newScope
        conversation = nil   // a new scope starts a new model conversation
        scopeUpdate = nil
        carriedState = nil
        if newScope == nil, !keepsGlobalChat {
            // The conversation chat widened: a temporary all-mail chat that saves nothing and
            // leaves the conversation's file as it was, but keeps what the model knew.
            storeKey = nil
            if let previous { carryOver(from: previous) }
            if hadItems { transcript.apply(.scopeChanged(id: "scope-\(UUID().uuidString.prefix(6))", title: "All mail")) }
            return
        }
        savedHistory = []
        restoredKnownIDs = []
        restoredAliases = AgentIDAliases()
        if restore(key: AgentChatStore.key(for: newScope?.key)) { return }
        if newScope != nil {
            // Another conversation with nothing saved: nothing carries across.
            endTurn()
            transcript = ParleyTranscript()
            movedRows = [:]
            movedHere = []
        } else if hadItems {
            transcript.apply(.scopeChanged(id: "scope-\(UUID().uuidString.prefix(6))", title: "All mail"))
        }
    }

    /// The scope changes in place: the transcript stays, and the running model conversation
    /// takes the new scope and prompt before its next step.
    private func updateLiveScope(_ newScope: AgentScope?) {
        scope = newScope
        guard let conversation else { return }
        let prompt = backend.map {
            MailAgentPrompt.builder(accounts: $0.accounts(), scope: newScope, now: Date(), timeZone: .current,
                                    reviewsInList: reviewsInList, voice: $0.writerVoice())
        }
        let previous = scopeUpdate
        scopeUpdateToken += 1
        let token = scopeUpdateToken
        scopeUpdate = Task { [weak self] in
            await previous?.value
            await conversation.updateScope(newScope, systemPrompt: prompt, contextMessage: MailAgentPrompt.contextBuilder(scope: newScope))
            // Done: later approvals needn't wait.
            if self?.scopeUpdateToken == token { self?.scopeUpdate = nil }
        }
    }

    /// The next model conversation starts from `previous`'s history and known IDs.
    private func carryOver(from previous: AgentConversation) {
        savedHistory = []
        restoredKnownIDs = []
        restoredAliases = AgentIDAliases()
        carriedState = Task { await previous.savedState }
    }

    /// Removes a note to carry on that got no answer, from the end of the history, with any
    /// empty assistant message after it. A note that was answered by tool calls or text stays
    /// where it is, and so does everything when the history doesn't end in such a note.
    nonisolated static func dropUnanswered(from history: inout [AgentMessage]) {
        var end = history.count
        var keep = end
        while end > 0 {
            let message = history[end - 1]
            if message == .user(continuation) {
                keep = end - 1
            } else if case let .assistant(text, calls) = message, text.isEmpty, calls.isEmpty {
                // Empty: goes only if an unanswered note lies beneath it.
            } else {
                break
            }
            end -= 1
        }
        history.removeSubrange(keep...)
    }

    /// Gets a history whose last turn failed ready for another try at `question`, and says
    /// how to try: true to carry on with the note, false to ask the question again.
    ///
    /// It looks only at how the history ends and who asked last, never at an earlier place
    /// the question's text appears: the same question may have been asked, and answered
    /// with tools, before.
    /// - Unanswered notes go first.
    /// - If the question itself is then last, the failed try did nothing after it. It is
    ///   removed and asked again, so the model gets it once.
    /// - Otherwise the failed try got further. If the last question in the history is this
    ///   one and the history ends inside a turn (a tool
    ///   result, or tool calls still waiting for one), the model carries on from there;
    ///   asking again would invite it to repeat a finished action. If it ends in a text
    ///   reply, the last turn there finished and the question never reached the history
    ///   (the app was closed mid-reply): it is asked.
    nonisolated static func prepareRetry(of question: String, in history: inout [AgentMessage]) -> Bool {
        dropUnanswered(from: &history)
        if history.last == .user(question) {
            history.removeLast()
            return false
        }
        // The unfinished turn must be this question's own. A history can end on a tool result
        // after a turn that is over (stopped mid-tool, or cut at the round limit), and a
        // question that never reached the model (no provider was set up) is not in it at all.
        let lastAsked = history.last { if case let .user(text) = $0 { text != continuation } else { false } }
        guard lastAsked == .user(question) else { return false }
        switch history.last {
        case .tool: return true
        case let .assistant(_, calls): return !calls.isEmpty
        default: return false
        }
    }

    /// Saves to `key` from now on, and shows its saved chat if there is one. A saved chat
    /// replaces the transcript, so whatever turn was running no longer reaches it.
    private func restore(key: String) -> Bool {
        storeKey = key
        guard let saved = store.load(key: key) else { return false }
        endTurn()   // Retry then asks the reopened chat's own last question
        transcript = Self.reopened(saved.transcript)
        savedHistory = saved.history
        restoredKnownIDs = saved.knownIDs
        restoredAliases = saved.aliases
        followUps = saved.followUps
        movedRows = [:]
        movedHere = []
        scheduleSourceRowRefresh()
        return true
    }

    /// A saved transcript as shown again. One saved while its last question was still being
    /// answered (the app was closed mid-reply, or while a lost reply waited to carry on)
    /// would reopen as a question with no reply and no way to try again: it gets a card
    /// saying so, with Retry. A turn that finished without text (only steps, an undo bar or
    /// a confirmation) was answered and gets none.
    static func reopened(_ saved: ParleyTranscript) -> ParleyTranscript {
        var transcript = saved.restoredForDisplay()
        guard let asked = saved.items.lastIndex(where: { if case .user = $0 { true } else { false } }) else { return transcript }
        let after = saved.items[(asked + 1)...]
        if after.contains(where: { if case .error = $0 { true } else { false } }) { return transcript }
        let isUnfinished = saved.isResponding || after.isEmpty
            || after.contains { if case .tool(_, .running) = $0 { true } else { false } }
        guard isUnfinished else { return transcript }
        transcript.apply(.failed(ParleyError(id: "interrupted-\(UUID().uuidString.prefix(6))", title: "This reply was interrupted.", detail: "",
                                             actions: [ParleyAction(id: "retry", title: "Retry")])))
        return transcript
    }

    /// The open conversation as the chat's scope: its key, subject and messages.
    static func scope(for context: ConversationAIContext) -> AgentScope {
        AgentScope(key: context.conversationKey, title: context.askMail.subject,
                   messageIDs: Set(context.askMail.messageIDs.map(\.rawValue)))
    }

    /// Follows the host's selection to `newScope`. A turn still running for another
    /// conversation stops first, so a pending confirmation can't run under the new scope.
    /// No conversation (the thread reloading, or the selected message just archived) changes
    /// nothing: closing the host stops the chat, and only removing the scope chip widens it.
    func follow(_ newScope: AgentScope?) {
        guard let newScope else { return }
        if newScope.key != scope?.key { stop() }
        setScope(newScope)
    }

    /// Removes the scope chip: the chat covers all mail. While the same conversation stays
    /// open, `followSelection` leaves it that way.
    func removeScope() {
        dismissedScopeKey = scope?.key
        if scopeIsContext { updateLiveScope(nil) } else { setScope(nil) }
    }

    /// Ask Mail's one chat follows the screen: the open conversation is its scope, shown as the
    /// composer's chip; with none open, the mail list on screen; with neither, all mail. It
    /// stays one chat throughout:
    /// another conversation only changes the chip and what the model is told from its next
    /// turn, never the transcript. A turn that is running finishes first, under the scope it
    /// started with (the agent may well have moved the open message itself); the latest
    /// selection applies once its reply is saved. No conversation can be a moment between two
    /// (the thread reloading, a message just archived), so the chat widens only if it stays so.
    func followSelection(_ newScope: AgentScope?) {
        scopeIsContext = true
        selectionToken += 1
        widenTask?.cancel()
        widenTask = nil
        if newScope?.key != dismissedScopeKey { dismissedScopeKey = nil }
        // The conversation whose chip was removed stays out while it is open.
        let target = newScope != nil && newScope?.key == dismissedScopeKey ? nil : newScope
        guard !isSending, !transcript.isResponding else {
            awaitedSelection = .some(target)
            return
        }
        // Leaving a conversation for the list (or nothing) waits: it may be a moment between two.
        guard target?.kind != .conversation, scope?.kind == .conversation else { return applySelection(target) }
        let token = selectionToken
        widenTask = Task { [weak self] in
            try? await Task.sleep(for: Self.widenDelay)
            guard !Task.isCancelled, let self, self.selectionToken == token else { return }
            self.applySelection(target)
        }
    }

    /// How long no conversation must stay open before the Mac chat widens to all mail.
    static let widenDelay: Duration = .milliseconds(400)

    private func applySelection(_ target: AgentScope?) {
        guard !isSending, !transcript.isResponding else {
            awaitedSelection = .some(target)
            return
        }
        awaitedSelection = nil
        guard target != scope else { return }
        updateLiveScope(target)
    }

    /// The selection that came while a turn ran, once the turn is over and its reply saved.
    private func applyAwaitedSelection() {
        guard let awaited = awaitedSelection else { return }
        awaitedSelection = nil
        let token = selectionToken
        let save = persistTask
        Task { [weak self] in
            await save?.value
            guard let self, self.selectionToken == token else { return }
            self.applySelection(awaited)
        }
    }

    /// Open AI settings from a chat shown over the mail: the chat closes, then Settings opens.
    static func settingsAction(closeChat: @escaping () -> Void, openSettings: @escaping () -> Void) -> () -> Void {
        { closeChat(); openSettings() }
    }

    var suggestions: [ParleySuggestion] {
        guard transcript.items.isEmpty else {
            // After an answer: its follow-ups, never while a turn runs.
            guard !isSending, !transcript.isResponding else { return [] }
            return followUps.enumerated().map { index, title in
                ParleySuggestion(id: "\(Self.followUpPrefix)\(index)", title: title, systemImage: "arrow.turn.down.right")
            }
        }
        return contextCopy.suggestions
    }

    /// The screen the chat sits beside, for its empty state's copy and suggestions.
    var screen: AskMailScreen { AskMailScreen.make(isCalendar: isBesideCalendar, scopeKind: scope?.kind) }

    /// The empty chat's question, placeholder and starter suggestions for `screen`.
    var contextCopy: AskMailContextCopy {
        AskMailContextCopy.make(screen, translationLanguage: translationLanguageName())
    }

    func select(_ suggestion: ParleySuggestion) {
        // A follow-up is a pre-typed message: its text goes as written, with no special authority.
        if suggestion.id.hasPrefix(Self.followUpPrefix) { return send(suggestion.title) }
        switch suggestion.id {
        case AskMailContextCopy.summarizeID: send("Summarize this conversation.")
        case AskMailContextCopy.translateID:
            // The suggestion changes the mail itself; a typed request is answered in the chat.
            if translateConversation?() != true {
                send("Translate this conversation to \(translationLanguageName()).")
            }
        default: send(suggestion.title)
        }
    }

    /// I, or the line under the subject: asks for the open conversation's full summary, through
    /// the Summarize suggestion. With AI off the panel says so and nothing is sent.
    func askForSummary() {
        guard !isAIOff else { return }
        select(ParleySuggestion(id: AskMailContextCopy.summarizeID, title: "Summarize this conversation", systemImage: "sparkles", isPrimary: true))
    }

    /// suggest_followups ran in the running turn. The prompts wait for the turn to finish, and
    /// a later call replaces an earlier one. Ignored once no turn is running.
    func offerFollowUps(_ prompts: [String]) {
        guard isSending || transcript.isResponding, !isStopped else { return }
        turnFollowUps = MailAgentFollowUps.validated(prompts, lastUserMessage: pending?.question ?? lastQuestionInTranscript)
    }

    func send(_ text: String) {
        let trimmed = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty, backend != nil else { return }
        if isAwaitingApproval { return reply(trimmed) }
        guard canSend else { return }
        draft = ""
        pending = PendingQuestion(question: trimmed)
        start(.ask(trimmed))
    }

    /// Whether the running turn waits for the user to answer a card. Writing then is an answer
    /// too: `send` replies instead of approving. It follows the transcript, as the composer's
    /// Send does; a card shown but not yet waited on is answered as replied to once it is.
    var isAwaitingApproval: Bool { transcript.isAwaitingConfirmation && !isReplying }

    /// Set while a message sent over a waiting card waits for that card's turn to end.
    private var isReplying = false

    /// A message written while a card waits, e.g. a correction to the messages it lists. The
    /// card is declined as replied to (the model hears that nothing changed and why), its turn
    /// ends there without a reply, and the message is asked as the next turn.
    private func reply(_ text: String) {
        draft = ""
        let waiting = confirmations.values
        confirmations = [:]
        review = nil
        for continuation in waiting { continuation.resume(returning: .replied) }
        stop()
        isReplying = true
        let previous = task
        let generation = generation
        Task { [weak self] in
            // The ended turn's events, its history and its save come first.
            await previous?.value
            guard let self else { return }
            self.isReplying = false
            // New chat meanwhile: the message goes with the chat it was written in.
            guard self.generation == generation, self.canSend else { return }
            self.pending = PendingQuestion(question: text)
            self.start(.ask(text))
        }
    }

    /// What a turn sets out to do.
    private enum TurnPlan {
        /// Ask a new question.
        case ask(String)
        /// Try a failed question again. Whether it is asked again or carried on from is
        /// decided from the history the model is about to get. Either way it shows nothing
        /// new: the transcript already has the question.
        case again(String)

        var question: String {
            switch self {
            case let .ask(question), let .again(question): question
            }
        }
    }

    private func start(_ plan: TurnPlan) {
        guard let backend else { return }
        if pending?.question != plan.question { pending = PendingQuestion(question: plan.question) }
        // A new turn: the last answer's follow-ups go until this one offers its own.
        followUps = []
        turnFollowUps = []
        if case .again = plan, !transcript.isResponding {
            // The question is in the transcript already; the turn shows as running at once.
            transcript = ParleyTranscript(items: transcript.items, isResponding: true)
        }
        // The provider is read before every turn: a change in Settings reaches this chat now.
        let conversation: AgentConversation
        switch makeModel() {
        case let .failure(problem):
            // Nothing is sent. What the chat said so far carries on once a provider works.
            if let existing = self.conversation { carryOver(from: existing) }
            self.conversation = nil
            conversationIdentity = nil
            if case let .ask(question) = plan { transcript.apply(.userMessage(id: "u-\(UUID().uuidString.prefix(6))", text: question)) }
            transcript.apply(.failed(Self.setupError(problem)))
            return
        case let .success(model):
            if let existing = self.conversation, conversationIdentity == model.identity {
                conversation = existing
            } else {
                // Another provider, model or key: a new model conversation carrying on from this one.
                if let existing = self.conversation { carryOver(from: existing) }
                let followUpTool = MailAgentFollowUps.tool { [weak self] prompts in await self?.offerFollowUps(prompts) }
                let tools = MailAgentReadTools.make(backend: backend) + extraTools(backend) + [followUpTool]
                conversation = AgentConversation(
                    model: model, tools: tools,
                    systemPrompt: MailAgentPrompt.builder(accounts: backend.accounts(), scope: scope, now: Date(), timeZone: .current,
                                                         reviewsInList: reviewsInList, voice: backend.writerVoice()),
                    contextMessage: MailAgentPrompt.contextBuilder(scope: scope),
                    scope: scope, history: savedHistory, knownIDs: restoredKnownIDs, aliases: restoredAliases,
                    undos: undoOffers, citations: MailAgentCitations.make(backend: backend),
                    accountScope: { scope in await MailAgentAccountScope.accountID(for: scope, backend: backend) }
                )
                self.conversation = conversation
                conversationIdentity = model.identity
            }
        }
        let carried = carriedState
        carriedState = nil
        let generation = generation
        isSending = true
        isStopped = false
        sendToken += 1
        let token = sendToken
        let emit: @Sendable (ParleyEvent) async -> Void = { [weak self] event in
            await self?.receive(event, generation: generation, from: conversation)
        }
        let confirm: @Sendable (ParleyConfirmation) async -> AgentConfirmationAnswer = { [weak self] card in
            await self?.awaitConfirmation(card, generation: generation) ?? .declined
        }
        let onFailure: @Sendable (AgentTurnFailure) async -> Void = { [weak self] failure in
            await self?.turnFailed(failure, generation: generation, from: conversation)
        }
        let scopeUpdate = scopeUpdate
        wasInactiveThisTurn = !activity.isActive
        let background = beginBackgroundTask()
        task = Task { [weak self] in
            if let state = await carried?.value { await conversation.carryOver(history: state.history, knownIDs: state.knownIDs, aliases: state.aliases) }
            await scopeUpdate?.value
            // Decided here, from the history this turn sends: the one place that knows what the
            // earlier tries did, whichever conversation or saved chat it came from.
            let text: String, showsUserMessage: Bool
            switch plan {
            case let .ask(question):
                // A stopped try may have left its note unanswered at the end: it goes first.
                await conversation.rewriteHistory { Self.dropUnanswered(from: &$0) }
                (text, showsUserMessage) = (question, true)
            case let .again(question):
                let continues = await conversation.rewriteHistory { Self.prepareRetry(of: question, in: &$0) }
                (text, showsUserMessage) = (continues ? Self.continuation : question, false)
            }
            await conversation.send(text, showsUserMessage: showsUserMessage, emit: emit, confirm: confirm, onFailure: onFailure)
            self?.finishSending(token: token)
            // Held by the task itself, so it is given back even if the chat is gone by now.
            background.finish()
        }
    }

    // MARK: - A reply while the app is in the background

    /// Asks iOS for time to finish the turn after the app leaves the foreground. Out of time,
    /// the assertion just ends; the turn then fails or finishes as the network allows.
    private func beginBackgroundTask() -> HeldBackgroundTask {
        let held = HeldBackgroundTask(end: backgroundTask.end)
        held.began(backgroundTask.begin("Ask Mail reply") { held.finish() })
        return held
    }

    private func appBecame(active: Bool) {
        if active {
            carryOnIfPaused()
        } else if isSending || transcript.isResponding {
            wasInactiveThisTurn = true
        }
    }

    /// A failed turn. A connection lost while the app was away is no news to the user: iOS
    /// suspended the app and the request died. The turn stays open with no error card and the
    /// question is asked again once the app is active. Anything else, a failure in the
    /// foreground, or a second failure of the same question shows the card.
    private func turnFailed(_ failure: AgentTurnFailure, generation: Int, from source: AgentConversation) {
        guard generation == self.generation else { return }
        guard failure.isTransient, let asked = pending, !asked.carriedOn, wasInactiveThisTurn || !activity.isActive else {
            return receive(.failed(failure.error), generation: generation, from: source)
        }
        // The lost attempt's half-written reply and unfinished steps go; the model never kept
        // them. Steps it finished stay, in the transcript and in the model's history.
        flushTask?.cancel()
        flushTask = nil
        pendingText = PendingText()
        let kept = transcript.items.filter { item in
            switch item {
            case .assistant(_, _, true), .tool(_, .running), .confirmation(_, .pending): false
            default: true
            }
        }
        transcript = ParleyTranscript(items: kept, isResponding: true)
        isSending = false
        pending?.isPaused = true
        if activity.isActive {
            carryOnIfPaused()
        } else {
            // Saved as it waits: if the app is closed meanwhile, the reopened chat still has
            // the question and the steps that ran.
            persist(source)
        }
    }

    private func carryOnIfPaused() {
        guard activity.isActive, let asked = pending, asked.isPaused else { return }
        pending?.isPaused = false
        pending?.carriedOn = true   // once only: if this try fails too, the card shows
        startAgain(asked.question)
    }

    /// Tries `question` again in a fresh model conversation that carries on from this one.
    /// How it tries (asking again, or carrying on from tools that already ran) is decided in
    /// `start`, by `prepareRetry`, from the history that conversation ends up with.
    private func startAgain(_ question: String) {
        if pending?.question != question { pending = PendingQuestion(question: question) }
        if let conversation { carryOver(from: conversation) }
        conversation = nil
        start(.again(question))
    }

    /// Waits for the last turn, stopped or not, and the save it asked for.
    func settled() async {
        await task?.value
        await persistTask?.value
    }

    private var canSend: Bool { !isSending && !transcript.isResponding }

    private func finishSending(token: Int) {
        if token == sendToken { isSending = false }
    }

    func stop() {
        isStopped = true
        if let asked = pending, asked.isPaused {
            // Waiting to carry on: the turn ends here and nothing is asked later.
            pending = nil
            transcript.apply(.turnFinished)
            putBackTheCard(of: asked)
            if let conversation { persist(conversation) }
            applyAwaitedSelection()
        }
        task?.cancel()
        for continuation in confirmations.values { continuation.resume(returning: .declined) }
        confirmations = [:]
        review = nil
    }

    /// Starts over: the saved chat for this scope is deleted too.
    func newChat() {
        endTurn()
        conversation = nil
        scopeUpdate = nil
        transcript = ParleyTranscript()
        draft = ""
        followUps = []
        movedRows = [:]
        movedHere = []
        shownList = nil
        composerFocusRequest += 1
        closeSource()
        if let storeKey { store.delete(key: storeKey) }
        carriedState = nil
        savedHistory = []
        restoredKnownIDs = []
        restoredAliases = AgentIDAliases()
    }

    /// Stops the turn and drops its late events, before the transcript is replaced.
    private func endTurn() {
        stop()
        generation += 1
        undoOffers = AgentUndoRegistry()   // the old transcript's offers go with it
        pending = nil                      // and so does the question it was trying
        turnFollowUps = []
        isSending = false
        flushTask?.cancel()
        flushTask = nil
        pendingText = PendingText()
    }

    func handle(errorAction: ParleyAction) {
        switch errorAction.id {
        case "settings": openSettings?()
        case "retry":
            // Only the newest failure can be retried: a card left above a later turn does nothing.
            // After a reopen there is no remembered question: the transcript's last one is it.
            guard canSend, endsInAnError, let question = pending?.question ?? lastQuestionInTranscript else { return }
            pending?.carriedOn = false
            // The failed try's card goes: the reply will follow the question it answers.
            var retried = pending ?? PendingQuestion(question: question)
            if let index = transcript.items.lastIndex(where: { if case .error = $0 { true } else { false } }),
               case let .error(card) = transcript.items[index] {
                var items = transcript.items
                items.remove(at: index)
                transcript = ParleyTranscript(items: items, isResponding: transcript.isResponding)
                retried.retriedCard = card
                retried.itemsWhenRetried = items.count
            }
            pending = retried
            startAgain(question)
        case "new-chat": newChat()
        default: break
        }
    }

    /// A retry that ended having shown nothing (stopped at once, or the model said and did
    /// nothing) leaves the chat as it was before Retry was tapped: the question, the failed
    /// try's card, and Retry.
    private func putBackTheCard(of asked: PendingQuestion) {
        guard let card = asked.retriedCard, transcript.items.count == asked.itemsWhenRetried else { return }
        transcript.apply(.failed(card))
    }

    /// Whether the transcript's last turn failed: its last item, but for scope dividers, is an error card.
    private var endsInAnError: Bool {
        let last = transcript.items.last { if case .scopeDivider = $0 { false } else { true } }
        if case .error = last { return true }
        return false
    }

    private var lastQuestionInTranscript: String? {
        transcript.items.lazy.reversed().compactMap { if case let .user(_, text) = $0 { text } else { nil } }.first
    }

    func resolveConfirmation(_ id: String, approved: Bool) {
        guard let continuation = confirmations.removeValue(forKey: id) else { return }
        let reviewed = review?.confirmationID == id ? review : nil
        // The answered card counts what it was approved for.
        if approved, let reviewed { transcript.narrowConfirmation(id: id, to: reviewed.orderedSelection) }
        if reviewed != nil {
            review = nil
            // The change is made: the list it was made from has served its turn.
            if approved { shownList = nil }
        }
        // A plain card with no scope update pending answers at once.
        guard scopeUpdate != nil || (approved && reviewed != nil) else {
            return continuation.resume(returning: AgentConfirmationAnswer(approved: approved))
        }
        let scopeUpdate = scopeUpdate
        let backend = backend
        let generation = generation
        let token = sendToken
        Task { [weak self] in
            var answer = AgentConfirmationAnswer(approved: approved)
            // A review card approves the messages left ticked that are still where they were:
            // one filed elsewhere while the card waited is never changed.
            if approved, var reviewed, let backend {
                reviewed.keep(only: await Self.stillInPlace(reviewed, backend: backend))
                answer = .approved(selection: reviewed.orderedSelection)
                // Less, if some left their folder meanwhile.
                self?.transcript.narrowConfirmation(id: id, to: reviewed.orderedSelection)
            }
            // An approved write runs under the newest scope: wait for it to reach the conversation.
            await scopeUpdate?.value
            // Stopped, or a new chat or turn began meanwhile: the old turn's write doesn't run.
            guard let self, !self.isStopped, self.generation == generation, self.sendToken == token else {
                return continuation.resume(returning: .declined)
            }
            continuation.resume(returning: answer)
        }
    }

    /// Ticks or unticks a message under review.
    func toggleReview(_ id: String) { review?.toggle(id) }

    /// Declines the change under review: Back in the mail list, or another folder chosen.
    func cancelReview() {
        guard let review else { return }
        resolveConfirmation(review.confirmationID, approved: false)
    }

    /// The messages of `block` to show in the mail list: a list of two or more that isn't a
    /// reply's sources, when the chat uses the mail list.
    static func listForMail(_ block: ParleyBlock, reviewsInList: Bool) -> MailMessagesBlock? {
        guard block.kind == MailMessagesBlock.kind,
              let list = try? JSONDecoder().decode(MailMessagesBlock.self, from: block.payload),
              AgentChatView.listsInMail(list, reviewsInList: reviewsInList) else { return nil }
        return list
    }

    /// Shows `list`'s messages in the mail list, once they are read.
    func showInList(_ list: MailMessagesBlock) {
        guard let backend else { return }
        let generation = generation
        Task { [weak self] in
            var rows: [MessageRowModel] = []
            var paths: [String: String] = [:]
            for row in list.rows where paths[row.id] == nil {
                guard let message = try? await backend.message(MessageID(row.id)) else { continue }
                rows.append(MessageRowModel(message: message))
                paths[row.id] = message.mailboxPath
            }
            guard let self, self.generation == generation, !rows.isEmpty else { return }
            self.shownList = AskMailShownList(title: list.title, rows: rows, mailboxPaths: paths)
        }
    }

    /// Ticks or unticks a message Ask Mail showed.
    func toggleShown(_ id: String) { shownList?.toggle(id) }

    /// Back from Ask Mail's list in the mail list, or another folder chosen.
    func closeShownList() { shownList = nil }

    /// The review the mail list shows (the Mac's Ask Mail); nil while none waits, and always
    /// on a chat that reviews in its card.
    var reviewInList: AskMailReview? { reviewsInList ? review : nil }

    /// Whether `messageID` is ticked on waiting review card `confirmationID`; nil when that card
    /// isn't under review or no longer has the message.
    func isTicked(_ messageID: String, onCard confirmationID: String) -> Bool? {
        guard let review, review.confirmationID == confirmationID, review.rows.contains(where: { $0.id == messageID }) else { return nil }
        return review.selected.contains(messageID)
    }

    /// The ticked count a waiting review card shows; nil for any other card.
    func confirmationSelection(_ id: String) -> ParleyConfirmationSelection? {
        review?.confirmationID == id ? review?.selection : nil
    }

    /// Returns the task that runs the undo and marks its bar used or expired.
    @discardableResult
    func undo(_ id: String) -> Task<Void, Never> {
        let offers = undoOffers
        let generation = generation
        return Task { [weak self] in
            var done = false
            if let offered = await offers.take(id) { done = await self?.undoEntry(offered.entryID) ?? false }
            self?.receive(.undoResolved(id: id, state: done ? .used : .expired), generation: generation)
            // Undo may have put a listed message back where it was.
            await self?.refreshSourceRows()
        }
    }

    /// Opens a message row the agent showed. On iPhone (`presentsSourcesOverChat`) it shows over
    /// the chat, which stays as it is; elsewhere it opens in the mailbox. A row whose message
    /// has moved opens nothing.
    @discardableResult
    func open(_ messageID: String) -> Task<Void, Never>? {
        guard let backend, movedRows[messageID] == nil else { return nil }
        let id = MessageID(messageID)
        guard presentsSourcesOverChat else { return Task { await backend.open(id) } }
        let generation = generation
        return Task { [weak self] in
            let target = await backend.presentationTarget(for: id)
            // New chat meanwhile: the old chat's row presents nothing over the fresh one.
            guard let self, self.generation == generation else { return }
            self.composeAfterSource = nil
            self.mailboxAfterSource = nil
            self.presentedSource = target ?? PresentedSource(messageID: messageID, mailboxPath: nil)
        }
    }

    /// Closes the source reader; `next` (Reply, Reply All or Forward) opens Compose once it has closed.
    func closeSource(thenCompose next: SourceCompose? = nil) {
        composeAfterSource = next
        mailboxAfterSource = nil
        presentedSource = nil
    }

    /// The compose request the closed reader left, once.
    func takeComposeAfterSource() -> SourceCompose? {
        defer { composeAfterSource = nil }
        return composeAfterSource
    }

    /// Show in Mailbox: the reader closes. A host with its own Show in Mailbox (the ✦ chat) takes
    /// over from there. Otherwise the message opens in the mailbox under the chat, the way a row
    /// opens on Mac; on iPhone, once the reader has closed (`openMailboxAfterSource()`), and the
    /// Ask Mail chat then drops to half height to show it.
    @discardableResult
    func showInMailbox(_ source: PresentedSource) -> Task<Void, Never>? {
        closeSource()
        if let showSourceInMailbox {
            showSourceInMailbox(source)
            return nil
        }
        guard presentsSourcesOverChat else { return openInMailbox(source) }
        mailboxAfterSource = source
        return nil
    }

    /// Opens the message Show in Mailbox left, once the reader over the chat has closed.
    @discardableResult
    func openMailboxAfterSource() -> Task<Void, Never>? {
        guard let source = mailboxAfterSource else { return nil }
        mailboxAfterSource = nil
        return openInMailbox(source)
    }

    private func openInMailbox(_ source: PresentedSource) -> Task<Void, Never>? {
        guard let backend else { return nil }
        return Task { await backend.open(MessageID(source.messageID)) }
    }

    /// The reader for `source`, over this chat's mail services.
    func makeSourceReader(for source: PresentedSource) -> SourceReaderModel {
        SourceReaderModel(source: source, backend: backend ?? PreviewMailAgentBackend(), chat: self)
    }

    func openDraft(_ draftID: String) {
        guard let backend else { return }
        Task { await backend.openDraft(draftID) }
    }

    // MARK: - Message rows the agent showed

    /// Looks up where every message row the agent showed is now, and marks the ones that left
    /// the folder they were shown in. Rows from lists saved before rows kept their folder are
    /// never marked.
    func refreshSourceRows() async {
        guard let backend else { return }
        let generation = generation
        var labels: [String: String] = [:]
        for row in Self.sourceRows(in: transcript) {
            guard let shownIn = row.mailboxPath else { continue }
            let now = try? await backend.message(MessageID(row.id))
            guard self.generation == generation else { return }   // New chat or another scope meanwhile
            if let label = MailSourceRowState.label(shownIn: shownIn, now: now, backend: backend) { labels[row.id] = label }
        }
        for id in movedHere where labels[id] == nil { labels[id] = movedRows[id] }
        movedRows = labels
        await refreshReview()
    }

    /// Drops the messages under review that have gone from where they were.
    func refreshReview() async {
        guard let backend, let current = review else { return }
        let existing = await Self.stillInPlace(current, backend: backend)
        guard review?.confirmationID == current.confirmationID else { return }   // Resolved meanwhile
        review?.keep(only: existing)
    }

    /// The messages of `review` still in the folder they were in when it began.
    private static func stillInPlace(_ review: AskMailReview, backend: any MailAgentBackend) async -> Set<String> {
        var existing: Set<String> = []
        for row in review.rows {
            guard let now = try? await backend.message(MessageID(row.id)) else { continue }
            if let path = review.mailboxPaths[row.id], MailSourceRowState.label(shownIn: path, now: now, backend: backend) != nil { continue }
            existing.insert(row.id)
        }
        return existing
    }

    /// The source reader moved `messageID`: its row says `label` at once.
    func noteMoved(_ messageID: String, label: String) {
        movedHere.insert(messageID)
        movedRows[messageID] = label
    }

    /// Every message row in the transcript's message lists, steps' details included, in order.
    static func sourceRows(in transcript: ParleyTranscript) -> [MailMessagesBlock.Row] {
        transcript.items.flatMap { item -> [MailMessagesBlock.Row] in
            let block: ParleyBlock? = switch item {
            case let .block(block): block
            case let .tool(call, _): call.detailBlock
            default: nil
            }
            guard let block, block.kind == MailMessagesBlock.kind,
                  let decoded = try? JSONDecoder().decode(MailMessagesBlock.self, from: block.payload) else { return [] }
            return decoded.rows
        }
    }

    private func scheduleSourceRowRefresh() {
        Task { [weak self] in await self?.refreshSourceRows() }
    }

    private func awaitConfirmation(_ card: ParleyConfirmation, generation: Int) async -> AgentConfirmationAnswer {
        guard generation == self.generation, !isStopped else { return isReplying ? .replied : .declined }
        if let ids = card.reviewMessageIDs, let backend {
            // Messages the user unticked in Ask Mail's shown list stay unticked in the review.
            let unticked = Set(shownList?.rows.map(\.id) ?? []).subtracting(shownList?.selected ?? [])
            // The card answers taps at once; its list shows once its messages are read.
            Task { [weak self] in
                let started = await Self.review(of: card, ids: ids, backend: backend, unticked: unticked)
                guard let self, generation == self.generation, self.confirmations[card.id] != nil else { return }
                self.review = started
            }
        }
        return await withCheckedContinuation { continuation in confirmations[card.id] = continuation }
    }

    /// The review of `card`'s messages: each once, in order, the ones that can be read.
    private static func review(of card: ParleyConfirmation, ids: [String], backend: any MailAgentBackend,
                               unticked: Set<String> = []) async -> AskMailReview {
        var rows: [MessageRowModel] = []
        var paths: [String: String] = [:]
        for id in ids where paths[id] == nil {
            guard let message = try? await backend.message(MessageID(id)) else { continue }
            rows.append(MessageRowModel(message: message))
            paths[id] = message.mailboxPath
        }
        return AskMailReview(confirmationID: card.id, approveTitle: card.approveTitle, rows: rows, mailboxPaths: paths, unticked: unticked)
    }

    /// Text arrives in small pieces; batch it to about 30 updates a second.
    private func receive(_ event: ParleyEvent, generation: Int, from source: AgentConversation? = nil) {
        guard generation == self.generation else { return }
        if case let .textDelta(id, text) = event {
            pendingText.add(id: id, text: text)
            if flushTask == nil {
                flushTask = Task { [weak self] in
                    try? await Task.sleep(for: .milliseconds(33))
                    self?.flushText()
                }
            }
            return
        }
        flushText()
        transcript.apply(event)
        if case let .block(block) = event, let list = Self.listForMail(block, reviewsInList: reviewsInList) { showInList(list) }
        switch event {
        case .turnFinished:
            if let asked = pending { putBackTheCard(of: asked) }
            // The answer is in: its follow-ups show now, unless it was stopped or ends in an error.
            followUps = isStopped || endsInAnError ? [] : turnFollowUps
            turnFollowUps = []
            pending = nil   // answered or stopped: nothing more is kept about the question
            isSending = false
            if let source { persist(source) }
            // The agent may have moved a listed message: its row says so.
            scheduleSourceRowRefresh()
            applyAwaitedSelection()
        case .failed:
            followUps = []
            turnFollowUps = []
            isSending = false
            if let source { persist(source) }
            applyAwaitedSelection()
        default: break
        }
    }

    /// Saves the chat after a turn of the live conversation. A turn whose conversation was
    /// replaced (another scope, a retry) saves nothing: its file may now be another scope's.
    private func persist(_ source: AgentConversation) {
        guard source === conversation, let key = storeKey else { return }
        let transcript = transcript
        let followUps = followUps
        let generation = generation
        let previous = persistTask
        persistTask = Task { [weak self, store] in
            await previous?.value
            let state = await source.savedState
            // New chat or another scope meanwhile: this file isn't the chat's anymore.
            guard let self, self.generation == generation, self.storeKey == key else { return }
            store.save(SavedAgentChat(transcript: transcript, history: state.history, knownIDs: state.knownIDs,
                                      aliases: state.aliases, followUps: followUps), key: key)
        }
    }

    private func flushText() {
        flushTask = nil
        for piece in pendingText.drain() { transcript.apply(.textDelta(id: piece.id, text: piece.text)) }
    }

    /// What the model is told in place of the question when the failed attempt had already
    /// run tools. It is never shown as a message.
    nonisolated static let continuation = "The previous attempt was interrupted. Continue from the results above and finish the request. Do not repeat actions that already completed."

    static func setupError(_ problem: AgentSetupProblem) -> ParleyError {
        let id = "setup-\(UUID().uuidString.prefix(6))"
        switch problem {
        case .aiOff:
            return ParleyError(id: id, title: AIProviderSelection.offTitle, detail: AIProviderSelection.offReason,
                               actions: [ParleyAction(id: "settings", title: AIProviderSelection.turnOnTitle)])
        case let .notConfigured(vendor):
            return ParleyError(id: id, title: AIProviderFailure.notConfigured.message(for: vendor), detail: "",
                               actions: [ParleyAction(id: "settings", title: "Open AI settings")])
        case let .onDeviceUnavailable(reason):
            return ParleyError(id: id, title: "The on-device model isn’t available",
                               detail: "Ask Mail can’t use it because \(reason). Choose a provider with your own API key in Settings to use Ask Mail now.",
                               actions: [ParleyAction(id: "settings", title: "Open AI settings")])
        case let .unsupportedProvider(provider):
            return ParleyError(id: id, title: "Ask Mail can’t use \(provider)",
                               detail: "Choose Apple Intelligence or a provider with your own API key in Settings.",
                               actions: [ParleyAction(id: "settings", title: "Open AI settings")])
        }
    }
}

/// The question a chat is answering, across its tries. What those tries did (whether a tool
/// ran) is not kept here: the model's history says so, and that is what a retry reads.
struct PendingQuestion: Equatable {
    /// What the user asked. It is the only thing ever shown or asked again as a question.
    var question: String
    /// Whether the question was already tried again by itself after the app came back.
    var carriedOn = false
    /// Whether its turn is open with no error card, waiting for the app to be active again.
    var isPaused = false
    /// The failed try's card that Retry took away, and how many items the transcript had
    /// then: if the retry ends without adding any, the card comes back.
    var retriedCard: ParleyError?
    var itemsWhenRetried = 0
}

/// Streamed text waiting for the next flush, per assistant segment, in the order the segments
/// first arrived, so a later segment is never shown above an earlier one.
struct PendingText {
    private var pieces: [(id: String, text: String)] = []

    mutating func add(id: String, text: String) {
        if let index = pieces.firstIndex(where: { $0.id == id }) { pieces[index].text += text } else { pieces.append((id, text)) }
    }

    /// Everything waiting, in arrival order; nothing is left waiting.
    mutating func drain() -> [(id: String, text: String)] {
        defer { pieces = [] }
        return pieces
    }
}

/// One background-execution assertion, ended once: by the turn finishing or by iOS running
/// out of patience, whichever comes first. It keeps its own way to end, so whoever holds it
/// can give it back without the chat.
@MainActor
private final class HeldBackgroundTask {
    private let end: AgentTurnBackgroundTask.End
    private var id: Int?
    private var isFinished = false

    init(end: @escaping AgentTurnBackgroundTask.End) { self.end = end }

    /// `begin` returned the assertion's ID. If it expired before that, it ends now.
    func began(_ id: Int) {
        if isFinished { end(id) } else { self.id = id }
    }

    func finish() {
        isFinished = true
        guard let id else { return }
        self.id = nil
        end(id)
    }
}
