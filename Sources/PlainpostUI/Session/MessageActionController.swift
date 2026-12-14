import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// How far a removal (Done, Trash, Spam, Move, Not done) reaches. The caller says, from what it
/// shows: a threaded list's row and the reader are a conversation; a per-message list's row (an
/// account's folder, its Inbox under an account scope, Unsubscribe's and Ask Mail's named
/// messages) is that message.
enum MailActionScope: Equatable, Sendable {
    case message, threadedList, reader
}

extension MailActionScope {
    /// A Mac list's rows: conversations, except an account folder's (its Inbox too) and Ask
    /// Mail's list, which name messages.
    static func ofList(showsOneFolder: Bool, showsAskMailList: Bool) -> MailActionScope {
        showsOneFolder || showsAskMailList ? .message : .threadedList
    }

    /// The reader shows the conversation, except a message opened from Ask Mail's list.
    static func ofReader(showsAskMailList: Bool) -> MailActionScope {
        showsAskMailList ? .message : .reader
    }
}

/// A message a removal takes along, and the copy of it that was matched: the one to name.
struct MailSibling: Equatable, Sendable {
    let id: String
    let mailboxPath: String?
}

/// Which of a conversation's messages a removal takes along with the one it names. Drafts are
/// never taken.
indirect enum MailConversationReach: Equatable, Sendable {
    /// Those in this mailbox. `requireMember`: a row that isn't in it itself takes nothing along.
    case mailbox(String, requireMember: Bool)
    /// Those in the mailbox the message itself is in: a list that isn't one mailbox (Starred).
    case ownMailbox
    /// The Done ones. `includingSent: false` is Not done: sent mail filed in the archive never
    /// was in the Inbox.
    case done(includingSent: Bool)
    /// Spam: as `reach`, without Sent copies or mail from the user's own addresses.
    case notOwnMail(MailConversationReach)

    /// The copies asked for, without `notOwnMail`.
    var copies: MailConversationReach {
        if case let .notOwnMail(reach) = self { return reach }
        return self
    }

    var leavesOutOwnMail: Bool {
        if case .notOwnMail = self { return true }
        return false
    }

    /// What `action`, shown from `mailboxPath` under `scope`, takes along; nil for only the
    /// message itself. Read state and stars stay per message, and so does an erase.
    static func of(
        _ action: InboxMailAction, scope: MailActionScope, shownIn mailboxPath: String?,
        rowsSource: FolderRowsModel.Source?, isNotDone: Bool
    ) -> MailConversationReach? {
        guard scope != .message else { return nil }
        let requireMember = scope == .threadedList
        let shown: MailConversationReach = if isNotDone {
            .done(includingSent: false)
        } else if let mailboxPath {
            .mailbox(mailboxPath, requireMember: requireMember)
        } else if case .done? = rowsSource {
            .done(includingSent: true)
        } else {
            .ownMailbox
        }
        switch action {
        case .archive: return .mailbox("INBOX", requireMember: requireMember)
        case .delete, .move, .markNotJunk: return shown
        case .markAsJunk: return .notOwnMail(shown)
        case .deletePermanently, .markRead, .markUnread, .flag, .unflag: return nil
        }
    }
}

/// A mailbox removal's undo window (client-runtime O2 b), read as each action starts, so a change of setting
/// (VoiceOver turning on) holds for the next action. The change is in the store at once; the core sends it to the
/// provider or the Node once the window is over, and Undo cancels it inside the window (inverts it after).
struct MailCommitDelay: Sendable {
    let resolve: @MainActor @Sendable () -> Duration

    init(_ resolve: @escaping @MainActor @Sendable () -> Duration) {
        self.resolve = resolve
    }

    static let zero = fixed(.zero)

    static func fixed(_ delay: Duration) -> MailCommitDelay { MailCommitDelay { delay } }

    static func seconds(_ seconds: Int) -> MailCommitDelay { fixed(.seconds(seconds)) }

    /// The Mac's mail window: as long as its Undo toast shows (`ToastTiming`), longer while
    /// VoiceOver runs.
    static func macUndoToast(
        voiceOverRunning: @escaping @MainActor @Sendable () -> Bool = { MailAnnouncement.isVoiceOverRunning }
    ) -> MailCommitDelay {
        MailCommitDelay { MessageActionController.macCommitDelay(voiceOverRunning: voiceOverRunning()) }
    }
}

/// What a bulk action did: the messages the backend took, and the ones it refused (their rows
/// came back).
struct BatchOutcome: Equatable {
    let succeeded: [String]
    let failed: [String]
    /// What each message did (the rows and what they took along).
    var outcomes: [String: InboxMailActionOutcome] = [:]

    /// Equal when the same messages went and came back.
    static func == (lhs: BatchOutcome, rhs: BatchOutcome) -> Bool {
        lhs.succeeded == rhs.succeeded && lhs.failed == rhs.failed
    }
}

/// The optimistic row overlays the inbox projection reads. `revision` changes on every
/// replacement so the projector can tell a new overlay set from an unchanged one.
final class MailboxOverlayProjectionState: ObservableObject {
    @Published var overlays: [String: OptimisticMailboxOverlay] = [:]
    /// Rows an Undo brought back that the list hasn't read from the store yet.
    @Published var revealed: [String: RevealedMailboxRow] = [:]
    @Published private(set) var revision: UInt64 = 0

    func replaceOverlays(with overlays: [String: OptimisticMailboxOverlay]) {
        self.overlays = overlays
        revision &+= 1
    }

    func replaceRevealed(with revealed: [String: RevealedMailboxRow]) {
        self.revealed = revealed
        revision &+= 1
    }
}

/// Runs mailbox actions (archive, delete, read state), independent of any platform UI: it hides or
/// restyles the row at once, leaves the reader when its message goes away, and settles when the backend
/// answers. Removals and stars go store first (client-runtime design §2.2, A5): the core journals the change
/// and shows it in one write, so the store is the truth from the first moment; the overlay is only a local
/// patch until the list reads the store again. A removal made from a mailbox carries an undo window
/// (`commitDelay`: the iPhone's 4 s, the Mac's toast lifetime) and goes on the undo ledger, whose Undo
/// cancels it inside the window and inverts it after. Nothing waits in memory, so nothing is lost or has to
/// be committed when the app goes to the background or quits.
@MainActor
final class MessageActionController: ObservableObject {
    /// The session's undo stack: this controller's removals go on it, its toast is theirs.
    let ledger: UndoLedger
    /// This session's changes that haven't settled: the status line's "Waiting to sync" (O5).
    let queued: QueuedMailChanges

    /// "Marking 1,240 Done…" while a large Done batch is journaled; the
    /// hint strip's status line shows it (spec §5.8). Nil otherwise.
    @Published private(set) var bulkCommitStatus: String?
    /// The batches committing now that show a status, oldest first; the newest one shows.
    private var bulkCommits: [(id: UUID, status: String)] = [] {
        didSet {
            let status = bulkCommits.last?.status
            if bulkCommitStatus != status { bulkCommitStatus = status }
            holdShownStatus(status)
        }
    }
    /// `bulkCommitStatus` as both apps' status lines show it: a commit's line stays at least
    /// `bulkCommitStatusMinimumShown`, so one that finishes at once can still be read.
    @Published private(set) var shownBulkCommitStatus: String?
    static let bulkCommitStatusMinimumShown: Duration = .seconds(2)
    /// The clock and the wait the hold uses; tests set them.
    var statusHoldClock: () -> ContinuousClock.Instant = { ContinuousClock.now }
    var statusHoldSleep: @Sendable (Duration) async -> Void = { try? await Task.sleep(for: $0) }
    private var shownStatusSince: ContinuousClock.Instant?
    private var shownStatusRelease: Task<Void, Never>?

    /// Every change, also a status set and cleared at once: a new line shows now; a cleared one
    /// goes once it has shown for the minimum time.
    private func holdShownStatus(_ status: String?) {
        shownStatusRelease?.cancel()
        shownStatusRelease = nil
        if let status {
            // Each new line is held from when it showed, not from the first line's start.
            if shownBulkCommitStatus != status || shownStatusSince == nil { shownStatusSince = statusHoldClock() }
            if shownBulkCommitStatus != status { shownBulkCommitStatus = status }
            return
        }
        guard shownBulkCommitStatus != nil, let since = shownStatusSince else { return }
        let remaining = Self.bulkCommitStatusMinimumShown - (statusHoldClock() - since)
        guard remaining > .zero else {
            shownBulkCommitStatus = nil
            shownStatusSince = nil
            return
        }
        let sleep = statusHoldSleep
        shownStatusRelease = Task { [weak self] in
            await sleep(remaining)
            guard !Task.isCancelled, let self else { return }
            self.shownBulkCommitStatus = nil
            self.shownStatusSince = nil
        }
    }
    let overlayState: MailboxOverlayProjectionState
    let mutations: OptimisticMutationCoordinator<String>
    /// Reprojects the inbox after an overlay change. Settable so a view can connect it once
    /// its own state exists.
    var reproject: @MainActor () -> Void
    /// Shows a mailbox action's failure. Settable for the same reason as `reproject`.
    var reportFailure: @MainActor (String) -> Void
    /// Runs when an action has reached the backend, before its overlay clears; never for an
    /// undone, superseded or rolled-back one. A list that isn't the inbox projection (an
    /// iPhone folder) applies the change here so the row doesn't flash back before it reloads.
    var didCommit: @MainActor (String, InboxMailAction) -> Void = { _, _ in }
    /// The row the list shows for a message now, and its place: what an Undo puts back at once, before the list
    /// reads the store again. Nil where the list isn't the inbox projection.
    var shownRow: @MainActor (_ messageID: String) -> RevealedMailboxRow? = { _ in nil }
    /// Rows the actions took, as they showed, until each is undone or the list no longer needs them.
    private var takenRows: [String: RevealedMailboxRow] = [:]
    /// A move's destination by its folder's name, for its toast ("Moved to Work"); nil names it by the path.
    var folderName: @MainActor (_ messageID: String, _ path: String) -> String? = { _, _ in nil }
    /// The same moment for the session itself, whatever list a view connected to `didCommit`.
    var sessionDidCommit: @MainActor (String, InboxMailAction) -> Void = { _, _ in }

    func notifyCommit(_ messageID: String, _ action: InboxMailAction) {
        sessionDidCommit(messageID, action)
        didCommit(messageID, action)
    }

    /// A large Done in as few backend calls as it allows (`InboxMailBatchArchiving`): every
    /// message journaled at once, then archived in chunks, reporting each as it settles. Nil
    /// where the backend has no batch: such a batch goes message by message.
    var performArchiveBatch: (@MainActor (
        _ messageIDs: [String], _ shownIn: String?,
        _ settled: @escaping @MainActor ([String]) -> Void
    ) async -> [String: InboxMailActionOutcome])?
    /// Get Me To Zero's sweep on Sync Node accounts, handed to the Node as `bulk_mail` jobs
    /// carrying its settings (`NodeBulkMailCoordinator.take`), where the backend has no
    /// store-first route: for each message it took, whether the Node took it. Messages it didn't
    /// take go the usual way. A selection's Done, Trash or Move never comes here: with a
    /// store-first route it is a `PerformAction`, which the core sends to the Node as one bulk
    /// intent (#46). Nil without Node accounts.
    var performNodeBulk: (@MainActor (
        _ messageIDs: [String], _ shownIn: String?,
        _ sweep: NodeBulkMailPayload.Sweep, _ conversationKeys: [String: String]
    ) async -> [String: Bool])?
    /// The same for a large Trash, Spam or Move, where the backend takes them in one call (the
    /// Sync Node authority); nil where it doesn't: they go message by message.
    var performRemovalBatch: (@MainActor (
        _ action: InboxMailAction, _ messageIDs: [String],
        _ settled: @escaping @MainActor ([String]) -> Void
    ) async -> [String: InboxMailActionOutcome])?
    /// Starts reading the other messages `reach` names of each message's conversation, off the
    /// main thread. Started as the action starts, so a reply arriving meanwhile goes along.
    var conversationSiblings: @MainActor (_ messageIDs: [String], _ reach: MailConversationReach) -> Task<[String: [MailSibling]], Never> = { _, _ in
        Task { [:] }
    }
    /// The siblings hidden with each pending row; they go or come back with it.
    private var heldSiblings: [String: [String]] = [:]
    /// Runs its argument once the inbox list has read the mail again after now. A committed
    /// action's overlay stays until then: the list's rows are from before the action, so the
    /// row would show again until the reload lands. Immediate by default.
    var afterListRefresh: @MainActor (@escaping @MainActor () -> Void) -> Void = { $0() }

    private let mailbox: MailboxController
    var mailboxForTesting: MailboxController { mailbox }
    private let refreshBus: MailboxRefreshBus
    private let commitDelay: MailCommitDelay
    /// Runs an action on the handler: the action, the message, the mailbox it was taken in (nil when the view isn't
    /// one mailbox). Every action without the person's route (`person`), and an erase with it.
    private let performAction: @MainActor (InboxMailAction, String, String?) async -> InboxMailActionOutcome
    /// Whether the backend takes intents (`InboxMailActionHandling.intents`): only then do removals carry an undo
    /// window and go on the ledger.
    let storeFirst: Bool
    /// The person's route into the core (`PerformAction`), where the backend has one: every change but an erase
    /// goes through it.
    private let person: PersonMailActions?
    /// The surface a person's action reports when its caller names none (`PerformAction`'s actor): `ui`, or
    /// `shortcut` inside `byShortcut` (a key, ⌘K), so the activity and undo attribution say a key did it (#75).
    private(set) var actingSurface: CoreAPIV1.ActionActorSurface = .ui

    /// Runs `body` (a key's or ⌘K's command) with every action it starts reported as surface `shortcut`. An action
    /// started later, from a task `body` leaves behind, reads `actingSurface` then: capture it before such a task.
    func byShortcut(_ body: () -> Void) {
        let prior = actingSurface
        actingSurface = .shortcut
        defer { actingSurface = prior }
        body()
    }
    private var overlays: [String: OptimisticMailboxOverlay] = [:]
    /// The settle tasks `perform` started, until each finishes.
    private var settles: [UUID: Task<Void, Never>] = [:]
    private var forwarded: [AnyCancellable] = []

    /// Why an awaited action that was undone before it reached the backend didn't run.
    nonisolated static let cancelledMessage = "The change was undone before it reached the mail server."

    /// The undo window of the Mac's mail window: as long as its Undo toast shows.
    static func macCommitDelay(voiceOverRunning: Bool = MailAnnouncement.isVoiceOverRunning) -> Duration {
        ToastTiming.dismissDelay(hasUndo: true, voiceOverRunning: voiceOverRunning)
    }

    /// The undo window a mail window's root session uses: the Mac's Undo toast lifetime;
    /// none on iPad, which has no Undo toast for mail actions.
    static var rootCommitDelay: MailCommitDelay {
        #if os(macOS)
        .macUndoToast()
        #else
        .zero
        #endif
    }

    convenience init(
        mailbox: MailboxController,
        refreshBus: MailboxRefreshBus,
        commitDelay: MailCommitDelay,
        perform: @escaping @MainActor (InboxMailAction, String) async -> InboxMailActionOutcome,
        reproject: @escaping @MainActor () -> Void,
        reportFailure: @escaping @MainActor (String) -> Void
    ) {
        self.init(
            mailbox: mailbox, refreshBus: refreshBus, commitDelay: commitDelay,
            performInMailbox: { action, id, _ in await perform(action, id) },
            reproject: reproject, reportFailure: reportFailure
        )
    }

    /// A backend without a store-first route: every action runs as before, with no undo.
    convenience init(
        mailbox: MailboxController,
        refreshBus: MailboxRefreshBus,
        commitDelay: MailCommitDelay,
        performInMailbox perform: @escaping @MainActor (InboxMailAction, String, String?) async -> InboxMailActionOutcome,
        reproject: @escaping @MainActor () -> Void,
        reportFailure: @escaping @MainActor (String) -> Void
    ) {
        self.init(
            mailbox: mailbox, refreshBus: refreshBus, commitDelay: commitDelay,
            performInMailbox: perform, intents: nil, reproject: reproject, reportFailure: reportFailure
        )
    }

    /// `intents` is the person's route into the core: with it every action but an erase is one `PerformAction` as
    /// the person (agent-actions slice 9), and the ledger sends Undo and cancel there. `source` names the generation the
    /// list read each message's account at, which the core checks (#75); a message it throws for fails alone.
    init(
        mailbox: MailboxController,
        refreshBus: MailboxRefreshBus,
        commitDelay: MailCommitDelay,
        performInMailbox perform: @escaping @MainActor (InboxMailAction, String, String?) async -> InboxMailActionOutcome,
        intents: (any MailIntentTransport)?,
        source: (@Sendable (String) throws -> PersonActionSource?)? = nil,
        reproject: @escaping @MainActor () -> Void,
        reportFailure: @escaping @MainActor (String) -> Void
    ) {
        self.mailbox = mailbox
        self.refreshBus = refreshBus
        self.commitDelay = commitDelay
        self.performAction = perform
        self.storeFirst = intents != nil
        self.person = intents.map { PersonMailActions(actions: $0.mailActions, source: source) }
        self.reproject = reproject
        self.reportFailure = reportFailure
        self.overlayState = MailboxOverlayProjectionState()
        self.mutations = OptimisticMutationCoordinator<String>()
        self.ledger = UndoLedger(transport: intents)
        self.queued = QueuedMailChanges(transport: intents)
        ledger.reportFailure = { [weak self] in self?.reportFailure($0) }
        // The views observe the controller: the ledger's toast and the queued status change it too.
        forwarded = [
            ledger.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() },
            queued.objectWillChange.sink { [weak self] _ in self?.objectWillChange.send() },
        ]
        queued.reportFailure = { [weak self] message in
            self?.reportFailure(message)
            self?.refreshBus.bump()
        }
    }

    /// True until every started action has an answer from the backend.
    var hasUnsettledActions: Bool { !settles.isEmpty }

    /// Send & Done's Done, on both apps (a Mac mailbox window, the iPhone's session): the conversation shows Done at
    /// once, held on `gate`. Where the core makes it (`SendAndDoneGate.makesDoneInCore`) this only shows it, and
    /// commits once the core's end came (Done's toast, its Undo the core's undo entry) or takes it back; else it makes
    /// it once the send went out. `scope` is what it hides, and so what the core takes (`gate.reach`).
    func performSendAndDone(
        messageID: String, gate: SendAndDoneGate, scope: MailActionScope, navigateAfter: (@MainActor () -> Void)? = nil
    ) {
        gate.reach = .of(scope: scope)
        if gate.makesDoneInCore {
            perform(.archive, messageID: messageID, madeByCore: { @MainActor in await gate.coreDone() },
                    navigateAfter: navigateAfter, scope: scope)
        } else {
            perform(.archive, messageID: messageID, heldUntil: { @MainActor in await gate.wait() },
                    navigateAfter: navigateAfter, scope: scope)
        }
    }

    /// Whether an action on `messageID` is still to settle.
    func isPending(messageID: String) -> Bool { mutations.isPending(messageID) }

    /// Fire-and-forget mailbox action for rows, the reader and keyboard commands.
    /// `shownIn` is the mailbox the row or conversation was shown in, so an
    /// archive or delete acts on that copy of the message.
    /// `isNotDone` marks a move back to the Inbox made as Not done, for its toast; `isMute` a
    /// Done made by Mute. `onUndo` runs if Undo takes the action back.
    /// `heldUntil` (Send & Done) shows the action at once but holds it, with no Undo toast,
    /// until it answers: false takes it back (the row and the place it left return), true
    /// makes it, with its toast. `navigateAfter` moves on (AfterDone) as part
    /// of the action, so taking it back returns to where the user was before it. `scope` says
    /// whether a removal takes the conversation along (`MailConversationReach`).
    /// `madeByCore` (Send & Done in the core) shows the action at once and leaves making it to the core: it answers
    /// once the core made it (its toast shows then, its Undo the core's entry) or didn't (it is taken back).
    func perform(
        _ action: InboxMailAction, messageID: String, shownIn mailboxPath: String? = nil, isNotDone: Bool = false,
        isMute: Bool = false, onUndo: (@MainActor () -> Void)? = nil,
        heldUntil: (@MainActor () async -> Bool)? = nil, madeByCore: (@MainActor () async -> CoreMadeAction)? = nil,
        navigateAfter: (@MainActor () -> Void)? = nil,
        scope: MailActionScope = .message, surface: CoreAPIV1.ActionActorSurface? = nil
    ) {
        let surface = surface ?? actingSurface
        let settle = beginMessageAction(
            action, messageID: messageID, shownIn: mailboxPath, isNotDone: isNotDone,
            isMute: isMute, onUndo: onUndo, heldUntil: heldUntil, madeByCore: madeByCore, navigateAfter: navigateAfter,
            scope: scope, surface: surface
        )
        let id = UUID()
        settles[id] = Task { [weak self] in
            _ = await settle()
            self?.settles[id] = nil
        }
    }

    /// The same action as `perform`, awaited: returns `true` only when it succeeded.
    func performReturningOutcome(
        _ action: InboxMailAction, messageID: String, shownIn mailboxPath: String? = nil
    ) async -> Bool {
        if case .succeeded = await performReturningResult(action, messageID: messageID, shownIn: mailboxPath) {
            return true
        }
        return false
    }

    /// The same action as `perform`, awaited, with what the backend reported: where the
    /// message went on success, or why it failed.
    func performReturningResult(
        _ action: InboxMailAction, messageID: String, shownIn mailboxPath: String? = nil
    ) async -> InboxMailActionOutcome {
        await beginMessageAction(action, messageID: messageID, shownIn: mailboxPath)()
    }

    /// Undoes the newest of this session's open entries (the toast's Undo; ⌘Z goes to `ledger.undoNewest()`,
    /// which also sees other windows' and Ask Mail's). Returns whether there was one.
    @discardableResult
    func undo() -> Bool {
        guard let toast = ledger.toast else { return ledger.undoNewest() }
        ledger.undo(toast.id)
        return true
    }

    /// Waits until every action `perform` has started so far has settled.
    func waitForStartedActions() async {
        for task in Array(settles.values) {
            await task.value
        }
    }

    /// How many of a batch's messages the backend works on at once.
    static let batchConcurrency = 4
    /// A Done batch this large shows `bulkCommitStatus` while it commits.
    static let bulkCommitStatusThreshold = 50
    /// A message the Node refused to take in a bulk job (a paused hosted Node): it comes back.
    static let nodeBulkRefusedMessage = "Couldn’t make this change right now."

    /// "Marking 1,240 Done…"
    static func bulkCommitStatusText(count: Int, locale: Locale = .current) -> String {
        "Marking \(count.formatted(.number.locale(locale))) Done…"
    }

    /// "Marking 312 of 1,240 Done…" once some are done.
    static func bulkCommitStatusText(completed: Int, total: Int, locale: Locale = .current) -> String {
        guard completed > 0 else { return bulkCommitStatusText(count: total, locale: locale) }
        return "Marking \(completed.formatted(.number.locale(locale))) of \(total.formatted(.number.locale(locale))) Done…"
    }

    /// A large removal's status line, by what it does; nil counts nothing done yet.
    static func bulkStatusText(
        _ action: InboxMailAction, isNotDone: Bool, folderName: String?, completed: Int, total: Int, locale: Locale = .current
    ) -> String {
        let count = total.formatted(.number.locale(locale))
        let counted = completed > 0 ? "\(completed.formatted(.number.locale(locale))) of \(count)" : count
        if isNotDone { return "Moving \(counted) back to the Inbox…" }
        switch action {
        case .delete, .deletePermanently: return "Moving \(counted) to Trash…"
        case .markAsJunk: return "Marking \(counted) as spam…"
        case .markNotJunk: return "Moving \(counted) to Inbox…"
        case .move(let path):
            return "Moving \(counted) to \(folderName ?? path.split(separator: "/").last.map(String.init) ?? path)…"
        default: return bulkCommitStatusText(completed: completed, total: total, locale: locale)
        }
    }

    /// A committing batch's progress, in what it counts (conversations for Get Me To Zero):
    /// a unit is done once all its messages have settled.
    private struct BulkProgress {
        var unitOf: [String: String]
        var remaining: [String: Int]
        let total: Int
        var completed = 0

        init(messageIDs: [String], unitOf: [String: String]) {
            self.unitOf = unitOf
            var remaining: [String: Int] = [:]
            for messageID in messageIDs { remaining[unitOf[messageID] ?? messageID, default: 0] += 1 }
            self.remaining = remaining
            total = remaining.count
        }

        mutating func settle(_ messageID: String) {
            let unit = unitOf[messageID] ?? messageID
            guard let left = remaining[unit] else { return }
            if left <= 1 {
                remaining[unit] = nil
                completed += 1
            } else {
                remaining[unit] = left - 1
            }
        }
    }
    private var bulkProgress: [UUID: BulkProgress] = [:]

    private func showBulkProgress(_ id: UUID, status text: (_ completed: Int, _ total: Int) -> String) {
        guard let progress = bulkProgress[id], let index = bulkCommits.firstIndex(where: { $0.id == id }) else { return }
        let status = text(progress.completed, progress.total)
        if bulkCommits[index].status != status { bulkCommits[index].status = status }
    }
    /// This controller's limit (`batchConcurrency`); tests narrow it.
    var batchConcurrencyLimit = MessageActionController.batchConcurrency


    /// A bulk action on the list's selection: every row changes at once, one Undo covers a removal of all of them
    /// (each message goes store first with the batch's window; the ledger cancels them while it is open), and the
    /// backend takes them up to `batchConcurrency` at a time. Rows it refuses come back, and one status line counts
    /// them ("1 couldn't be marked Done"; a move names `folderName`). A removal takes its rows out of the selection;
    /// its Undo restores the selection with the focused row. `navigateAfter` moves the focus as part of the action,
    /// so Undo moves it back. `delay` replaces the window's undo window for this batch (Get Me To Zero's 30 s);
    /// `conversationKeys` (a message's conversation) makes its toast, status and failure line count conversations
    /// when its messages aren't what it counts. `scope` says whether each row takes its conversation along, which
    /// its counts then cover; `isNotDone` is a Not done's toast and status.
    func performBatch(
        _ action: InboxMailAction, messageIDs: [String], shownIn mailboxPath: String? = nil,
        folderName: String? = nil, navigateAfter: (@MainActor () -> Void)? = nil,
        delay: Duration? = nil, conversationKeys: [String: String]? = nil, scope: MailActionScope = .message,
        isNotDone: Bool = false, sweep: NodeBulkMailPayload.Sweep? = nil, surface: CoreAPIV1.ActionActorSurface? = nil,
        reportsFailures: Bool = true
    ) async -> BatchOutcome {
        let surface = surface ?? actingSurface
        let run = beginBatch(
            action, messageIDs: messageIDs, shownIn: mailboxPath, folderName: folderName, navigateAfter: navigateAfter,
            delay: delay, conversationKeys: conversationKeys, scope: scope, isNotDone: isNotDone, sweep: sweep,
            surface: surface, reportsFailures: reportsFailures
        )
        let task = Task { await run() }
        let id = UUID()
        settles[id] = Task { [weak self] in
            _ = await task.value
            self?.settles[id] = nil
        }
        return await task.value
    }

    private func beginBatch(
        _ action: InboxMailAction, messageIDs: [String], shownIn mailboxPath: String?, folderName: String?,
        navigateAfter: (@MainActor () -> Void)?, delay delayOverride: Duration?, conversationKeys: [String: String]?,
        scope: MailActionScope, isNotDone: Bool, sweep: NodeBulkMailPayload.Sweep? = nil,
        surface: CoreAPIV1.ActionActorSurface = .ui, reportsFailures: Bool = true
    ) -> @MainActor () async -> BatchOutcome {
        let mailboxPath = mailboxPath ?? mailbox.selectedFolder?.path
        var seen = Set<String>()
        let ids = messageIDs.filter { seen.insert($0).inserted }
        guard !ids.isEmpty else { return { BatchOutcome(succeeded: [], failed: []) } }
        var tokens: [String: OptimisticMutationToken<String>] = [:]
        for messageID in ids { tokens[messageID] = mutations.begin(for: messageID) }
        let priorFocus = mailbox.selectedMessageID
        let priorNavigation = mailbox.mailboxNavigation
        let priorScrollItems = mailbox.currentMailboxScrollItems
        let priorSelection = mailbox.selection
        if storeFirst, action.removesMessage {
            for messageID in ids { if let shown = shownRow(messageID) { keepTaken(messageID, shown) } }
        }
        for messageID in ids { overlays[messageID] = .init(rowID: messageID, action: action) }
        overlayState.replaceOverlays(with: overlays)
        if action.removesMessage {
            if case let .reader(openMessageID, _) = mailbox.mailboxNavigation.route, ids.contains(openMessageID) {
                mailbox.currentMailboxScrollItems = mailbox.currentMailboxScrollItems.filter {
                    $0.id != MailboxScrollID.message(openMessageID)
                }
                mailbox.mailboxNavigation.returnFromReader()
            }
            if let focus = mailbox.selectedMessageID, ids.contains(focus) { mailbox.selectedMessageID = nil }
            // The rows left the list; rows the action skipped stay selected.
            mailbox.selection.deselect(ids)
        }
        navigateAfter?()
        let optimisticNavigation = MailboxOptimisticNavigationTransition(optimisticIntent: mailbox.currentNavigationIntent())
        reproject()
        let reach = MailConversationReach.of(
            action, scope: scope, shownIn: mailboxPath, rowsSource: mailbox.selectedRowsSource, isNotDone: isNotDone
        )
        let siblingsRead = readConversationSiblings(ids, action: action, reach: reach)

        // The place the user was, with the selection, while they haven't moved since.
        let restore: () -> Void = { [weak self] in
            guard let self,
                  optimisticNavigation.shouldRestoreNavigation(currentIntent: self.mailbox.currentNavigationIntent())
            else { return }
            self.mailbox.selectedMessageID = priorFocus
            self.mailbox.mailboxNavigation = priorNavigation
            self.mailbox.currentMailboxScrollItems = priorScrollItems
            self.mailbox.restoreSelection(priorSelection)
        }
        let window = action.removesMessage ? (delayOverride ?? commitDelay.resolve()) : .zero
        let offersUndo = storeFirst && window > .zero && action.removesMessage
        var ledgerID: String?
        let made = UndoLedger.MadeSignal()
        var taken: [String] = []
        let count = conversationKeys.map { keys in Set(ids.map { keys[$0] ?? $0 }).count } ?? ids.count
        let toastModel = MailUndoToastModel.make(action: action, count: count, folderName: folderName, notDone: isNotDone)
        if offersUndo {
            // One entry for the whole batch: its changes and the core's entries join it once the core answered.
            ledgerID = ledger.register(
                UndoLedger.LocalAction(
                    operationIDs: [],
                    windowEndsAt: ledger.now().addingTimeInterval(Self.seconds(window)),
                    made: Task { await made.wait() },
                    undone: { [weak self] succeeded in
                        self?.undone(succeeded, messageIDs: ids + taken, restore: restore, action: action, count: ids.count)
                    }
                ),
                title: toastModel, toastLifetime: window
            )
        }

        return { [self] in
            defer { made.fire() }
            let proceeding = ids
            // The rows first, then what each takes along (siblings of rows that went on).
            let found = await siblingsRead?.value ?? [:]
            var unit = conversationKeys ?? [:]
            var companions: [String] = []
            var siblingCopy: [String: String?] = [:]
            for row in proceeding {
                for sibling in found[row] ?? [] where unit[sibling.id] == nil && !seen.contains(sibling.id) {
                    unit[sibling.id] = row
                    siblingCopy[sibling.id] = sibling.mailboxPath
                    companions.append(sibling.id)
                }
            }
            taken = companions
            let all = proceeding + companions
            // Still pending (not taken over by a newer action) as it leaves.
            let stillPending: (String) -> Bool = { [self] messageID in
                guard let token = tokens[messageID] else { return true }
                return mutations.isPending(messageID) && !mutations.isSuperseded(token)
            }
            // Without a store-first route, a large sweep on Sync Node accounts goes to the Node as a job.
            var nodeOutcomes: [String: InboxMailActionOutcome] = [:]
            var sending = all
            if !storeFirst, action == .archive, let sweep, all.count >= Self.bulkCommitStatusThreshold, let nodeBulk = performNodeBulk {
                let taken = await nodeBulk(all.filter(stillPending), mailboxPath, sweep, unit)
                for (messageID, accepted) in taken {
                    nodeOutcomes[messageID] = accepted
                        ? .succeeded(InboxMailActionResult(
                            messageID: MessageID(messageID), action: action,
                            mailboxPath: action.moveDestination, deleted: action == .delete
                        ))
                        : .failed(message: Self.nodeBulkRefusedMessage)
                }
                sending = all.filter { taken[$0] == nil }
            }
            // A large Done says so in the hint strip while the backend works through it.
            // "Marking 312 of 1,240 Done…", counting as the toast did.
            let large = action.removesMessage && sending.count >= Self.bulkCommitStatusThreshold
            let statusText: (Int, Int) -> String = { completed, total in
                Self.bulkStatusText(action, isNotDone: isNotDone, folderName: folderName, completed: completed, total: total)
            }
            let progressID = UUID()
            if large {
                let progress = BulkProgress(messageIDs: sending, unitOf: unit)
                bulkProgress[progressID] = progress
                bulkCommits.append((progressID, statusText(0, progress.total)))
            }
            let settled: @MainActor ([String]) -> Void = { [weak self] messageIDs in
                guard let self, large else { return }
                for messageID in messageIDs { bulkProgress[progressID]?.settle(messageID) }
                showBulkProgress(progressID, status: statusText)
            }
            var outcomes: [String: InboxMailActionOutcome]
            if sending.isEmpty {
                outcomes = [:]
            } else if !storeFirst, large, action == .archive, let archiveBatch = performArchiveBatch {
                outcomes = await archiveBatch(sending.filter(stillPending), mailboxPath, settled)
            } else if !storeFirst, large, action != .archive, let removalBatch = performRemovalBatch {
                outcomes = await removalBatch(action, sending.filter(stillPending), settled)
            } else if let person, action != .deletePermanently {
                outcomes = await performAsPerson(
                    person, action, rows: sending.filter(stillPending), shownIn: mailboxPath, isNotDone: isNotDone,
                    surface: surface, window: window, title: offersUndo ? toastModel.title : nil, ledgerID: ledgerID,
                    settled: settled
                )
            } else {
                outcomes = await performConcurrently(
                    action, messageIDs: sending, tokens: tokens,
                    mailboxPath: { siblingCopy[$0] ?? mailboxPath }, settled: settled
                )
            }
            outcomes.merge(nodeOutcomes) { _, node in node }
            if large {
                bulkCommits.removeAll { $0.id == progressID }
                bulkProgress[progressID] = nil
            }
            var succeeded: [String] = []
            var failed: [String] = []
            var committed: Set<String> = []
            for messageID in proceeding {
                guard let token = tokens[messageID], let outcome = outcomes[messageID] else { continue }
                switch outcome {
                case .succeeded:
                    succeeded.append(messageID)
                    guard mutations.resolve(token, as: .committed) == .committed else { continue }
                    notifyCommit(messageID, action)
                    committed.insert(messageID)
                case .failed:
                    failed.append(messageID)
                    guard mutations.resolve(token, as: .rolledBack) == .rolledBack else { continue }
                    overlays[messageID] = nil
                }
            }
            // A sibling that failed stays in the Inbox, and comes back as the row, counted.
            for sibling in companions {
                switch outcomes[sibling] {
                case .succeeded?:
                    succeeded.append(sibling)
                    notifyCommit(sibling, action)
                    committed.insert(sibling)
                case .failed?:
                    failed.append(sibling)
                    overlays[sibling] = nil
                case nil:
                    overlays[sibling] = nil
                }
            }
            for row in proceeding { heldSiblings[row] = nil }
            if succeeded.isEmpty, let ledgerID { ledger.withdraw(ledgerID) }
            if !failed.isEmpty {
                overlayState.replaceOverlays(with: overlays)
                // Nothing went through: back to where the user was, as one failed action does.
                if succeeded.isEmpty { restore() }
                // Counted as the toast counted (conversations for Get Me To Zero).
                let failedCount = Set(failed.map { unit[$0] ?? $0 }).count
                if reportsFailures {
                    reportFailure(BulkMailStatus.failureMessage(action, count: failedCount, folderName: folderName))
                }
                reproject()
                if succeeded.isEmpty { mailbox.listReprojected() }
            }
            if !committed.isEmpty {
                retireOverlaysAfterListRefresh(committed)
                refreshBus.bump()
            } else if outcomes.values.contains(where: \.reloadsList) {
                // Read before the account's source moved on: reload before a retry.
                refreshBus.bump()
            }
            return BatchOutcome(succeeded: succeeded, failed: failed, outcomes: outcomes)
        }
    }

    /// Undo took an action back (or couldn't): its rows' local patch goes and the list reads the store again, which
    /// has them back; the place the user was comes back while they haven't moved since.
    private func undone(
        _ succeeded: Bool, messageIDs: [String], restore: () -> Void, action: InboxMailAction, count: Int,
        onUndo: (@MainActor () -> Void)? = nil
    ) {
        guard succeeded else { return }
        // §7.1 item 2: Undo until the rows are back on screen (the ledger's request is in the interval).
        let feedback = InteractionSignposts.begin(.undoFeedback, "action=\(action.signpostName) rows=\(count)")
        onUndo?()
        var cleared = false
        for messageID in messageIDs {
            for sibling in heldSiblings.removeValue(forKey: messageID) ?? [] where overlays[sibling] != nil {
                overlays[sibling] = nil
                cleared = true
            }
            if overlays[messageID] != nil, !mutations.isPending(messageID) {
                overlays[messageID] = nil
                cleared = true
            }
        }
        if cleared { overlayState.replaceOverlays(with: overlays) }
        // The rows as they showed, back at once; the list's next read from the store (which has them back) takes
        // over from them.
        var revealed = overlayState.revealed
        for messageID in messageIDs { if let shown = takenRows.removeValue(forKey: messageID) { revealed[messageID] = shown } }
        let revealedNow = Set(revealed.keys).subtracting(overlayState.revealed.keys)
        if !revealedNow.isEmpty { overlayState.replaceRevealed(with: revealed) }
        restore()
        reproject()
        mailbox.listReprojected()
        if revealedNow.isEmpty {
            afterListRefresh { InteractionSignposts.endAfterCommit(feedback) }
        } else {
            InteractionSignposts.endAfterCommit(feedback)
        }
        afterListRefresh { [weak self] in
            guard let self, !revealedNow.isEmpty else { return }
            var left = self.overlayState.revealed
            for messageID in revealedNow { left[messageID] = nil }
            self.overlayState.replaceRevealed(with: left)
            self.reproject()
        }
        refreshBus.bump()
    }

    /// Keeps a taken row for its Undo. Bounded: past a few thousand (a Get Me To Zero or two) the oldest go, and an
    /// Undo of theirs waits for the list's read instead.
    private func keepTaken(_ messageID: String, _ shown: RevealedMailboxRow) {
        if takenRows.count >= Self.takenRowsLimit { takenRows.removeAll(keepingCapacity: true) }
        takenRows[messageID] = shown
    }
    static let takenRowsLimit = 5_000

    private static func seconds(_ duration: Duration) -> TimeInterval {
        let (seconds, attoseconds) = duration.components
        return TimeInterval(seconds) + TimeInterval(attoseconds) / 1e18
    }

    /// A removal of conversations starts reading their siblings. As they arrive they are hidden
    /// with their rows, whichever message of the conversation was acted on (the row may be the
    /// newest, when an older one was opened from search), and the split counts follow.
    private func readConversationSiblings(
        _ rows: [String], action: InboxMailAction, reach: MailConversationReach?
    ) -> Task<[String: [MailSibling]], Never>? {
        guard let reach else { return nil }
        let read = conversationSiblings(rows, reach)
        Task { [weak self] in
            let found = await read.value
            guard let self else { return }
            var changed = false
            // While the row is still hidden: it is in the core at once, so its mutation may have settled already;
            // a rolled-back row has no overlay and takes nothing along.
            for (row, siblings) in found where overlays[row] != nil {
                heldSiblings[row] = siblings.map(\.id)
                for sibling in siblings where storeFirst && action.removesMessage {
                    if let shown = shownRow(sibling.id) { keepTaken(sibling.id, shown) }
                }
                for sibling in siblings {
                    overlays[sibling.id] = .init(rowID: sibling.id, action: action)
                    changed = true
                }
            }
            guard changed else { return }
            overlayState.replaceOverlays(with: overlays)
            reproject()
        }
        return read
    }

    private func dropHeldSiblings(of row: String) {
        guard let siblings = heldSiblings.removeValue(forKey: row) else { return }
        for sibling in siblings { overlays[sibling] = nil }
        overlayState.replaceOverlays(with: overlays)
    }

    /// Runs `action` on each message, up to `batchConcurrencyLimit` at a time. A message is
    /// checked again as its turn comes: one a newer action took over (or that settled) while
    /// it waited is skipped, so it never reaches the backend.
    private func performConcurrently(
        _ action: InboxMailAction, messageIDs: [String], tokens: [String: OptimisticMutationToken<String>],
        mailboxPath: @escaping (String) -> String?,
        settled: @escaping @MainActor ([String]) -> Void = { _ in }
    ) async -> [String: InboxMailActionOutcome] {
        let queue = BatchQueue(messageIDs)
        let workers = (0..<min(max(batchConcurrencyLimit, 1), messageIDs.count)).map { _ in
            Task { [self] in
                while let messageID = queue.next() {
                    // A row's sibling has no token of its own: it goes with its row.
                    if let token = tokens[messageID], !mutations.isPending(messageID) || mutations.isSuperseded(token) {
                        continue
                    }
                    queue.outcomes[messageID] = await performAction(action, messageID, mailboxPath(messageID))
                    settled([messageID])
                }
            }
        }
        for worker in workers { await worker.value }
        return queue.outcomes
    }

    /// The messages a batch's workers take in turn, and what the backend said for each.
    private final class BatchQueue {
        private var remaining: ArraySlice<String>
        var outcomes: [String: InboxMailActionOutcome] = [:]

        init(_ messageIDs: [String]) { remaining = messageIDs[...] }

        func next() -> String? { remaining.popFirst() }
    }

    /// Marks every listed message read as one batch: one `PerformAction`, one reprojection and one mailbox
    /// refresh. Returns how many succeeded.
    @discardableResult
    func markAllRead(_ messageIDs: [String]) async -> Int {
        await performBatch(.markRead, messageIDs: messageIDs).succeeded.count
    }

    /// A person's action from outside the mailbox's own controls (the source reader in Ask Mail, an Ask Mail answer
    /// card's button) on the messages it names: a batch with no undo window, which leaves an unrelated selection
    /// alone and refreshes once, and whose failures the caller shows. What each message did.
    func performNamed(
        _ action: InboxMailAction, messageIDs: [String], shownIn mailboxPath: String? = nil
    ) async -> [String: InboxMailActionOutcome] {
        await performBatch(action, messageIDs: messageIDs, shownIn: mailboxPath, delay: .zero, reportsFailures: false).outcomes
    }


    /// Applies the overlay (and leaves the reader for a removal) synchronously, then returns the step that makes
    /// the change and settles it: committed on success, rolled back with navigation restored on failure. A
    /// removal made from a mailbox shows its toast at once and goes on the ledger with its undo window.
    private func beginMessageAction(
        _ action: InboxMailAction,
        messageID: String,
        shownIn mailboxPath: String?,
        isNotDone: Bool = false,
        isMute: Bool = false,
        onUndo: (@MainActor () -> Void)? = nil,
        heldUntil: (@MainActor () async -> Bool)? = nil,
        madeByCore: (@MainActor () async -> CoreMadeAction)? = nil,
        navigateAfter: (@MainActor () -> Void)? = nil,
        scope: MailActionScope = .message,
        surface: CoreAPIV1.ActionActorSurface = .ui
    ) -> @MainActor () async -> InboxMailActionOutcome {
        // §7.1 item 1: the tap until its row is gone or restyled on screen.
        let feedback = InteractionSignposts.begin(.actionFeedback, "action=\(action.signpostName)")
        // A list action in an open account folder acts on that folder's copy.
        let mailboxPath = mailboxPath ?? mailbox.selectedFolder?.path
        let token = mutations.begin(for: messageID)
        let priorSelection = mailbox.selectedMessageID
        let priorNavigation = mailbox.mailboxNavigation
        let priorScrollItems = mailbox.currentMailboxScrollItems
        if storeFirst, action.removesMessage, let shown = shownRow(messageID) { keepTaken(messageID, shown) }
        setOverlay(.init(rowID: messageID, action: action), for: messageID)
        if action.removesMessage {
            if case let .reader(openMessageID, _) = mailbox.mailboxNavigation.route,
               openMessageID == messageID {
                let survivingScrollItems = mailbox.currentMailboxScrollItems.filter {
                    $0.id != MailboxScrollID.message(openMessageID)
                }
                mailbox.currentMailboxScrollItems = survivingScrollItems
                mailbox.mailboxNavigation.returnFromReader()
            }
            // A removal from the mailbox always clears the selection, as it always has.
            mailbox.selectedMessageID = nil
            mailbox.listRowsRemoving(messageID)
        }
        navigateAfter?()
        let optimisticNavigation = MailboxOptimisticNavigationTransition(
            optimisticIntent: mailbox.currentNavigationIntent()
        )
        reproject()
        InteractionSignposts.endAfterCommit(feedback)
        let reach = MailConversationReach.of(
            action, scope: scope, shownIn: mailboxPath, rowsSource: mailbox.selectedRowsSource, isNotDone: isNotDone
        )
        let siblingsRead = readConversationSiblings([messageID], action: action, reach: reach)
        let restoreNavigation: () -> Void = { [weak self] in
            guard let self, optimisticNavigation.shouldRestoreNavigation(currentIntent: self.mailbox.currentNavigationIntent())
            else { return }
            self.mailbox.selectedMessageID = priorSelection
            self.mailbox.mailboxNavigation = priorNavigation
            self.mailbox.currentMailboxScrollItems = priorScrollItems
        }

        let window = action.removesMessage ? commitDelay.resolve() : .zero
        let offersUndo = storeFirst && window > .zero
        let toastModel = isMute
            ? MailUndoToastModel(title: "Muted")
            : MailUndoToastModel.make(
                action: action, count: 1, folderName: action.moveDestination.flatMap { folderName(messageID, $0) },
                notDone: isNotDone
            )
        // On the ledger at once (its toast shows now), unless held: a held one goes on once let go. Its changes and
        // core entry join it once the core answered; Undo waits for that.
        var ledgerID: String?
        let made = UndoLedger.MadeSignal()
        // The conversation's other messages the action took, once found: Undo brings them back too.
        var taken: [String] = []
        let register: () -> Void = { [self] in
            guard offersUndo else { return }
            ledgerID = ledger.register(
                UndoLedger.LocalAction(
                    operationIDs: [],
                    windowEndsAt: ledger.now().addingTimeInterval(Self.seconds(window)),
                    made: Task { await made.wait() },
                    undone: { [weak self] succeeded in
                        self?.undone(
                            succeeded, messageIDs: [messageID] + taken, restore: restoreNavigation, action: action,
                            count: 1, onUndo: onUndo
                        )
                    }
                ),
                title: toastModel, toastLifetime: window
            )
        }
        if heldUntil == nil, madeByCore == nil { register() }

        return { [self] in
            defer { made.fire() }
            if let madeByCore {
                let outcome = await madeByCore()
                let siblings = (await siblingsRead?.value[messageID] ?? []).map(\.id)
                guard case let .made(undoEntryID) = outcome, mutations.isPending(messageID), !mutations.isSuperseded(token) else {
                    // Made after all, but taken over meanwhile (a newer action on the message): that one stands, and
                    // the lists read the core's change.
                    if case .made = outcome { refreshBus.bump() }
                    guard mutations.resolve(token, as: .rolledBack) == .rolledBack else {
                        return .failed(message: Self.cancelledMessage)
                    }
                    setOverlay(nil, for: messageID)
                    dropHeldSiblings(of: messageID)
                    restoreNavigation()
                    reproject()
                    return .failed(message: Self.cancelledMessage)
                }
                taken = siblings
                register()
                if let ledgerID, let undoEntryID { ledger.attach(coreEntryID: undoEntryID, to: ledgerID) }
                guard mutations.resolve(token, as: .committed) == .committed else { return .failed(message: Self.cancelledMessage) }
                notifyCommit(messageID, action)
                for sibling in siblings { notifyCommit(sibling, action) }
                heldSiblings[messageID] = nil
                retireOverlaysAfterListRefresh(Set([messageID] + siblings))
                refreshBus.bump()
                return .succeeded(InboxMailActionResult(messageID: MessageID(messageID), action: action))
            }
            if let heldUntil {
                let proceeds = await heldUntil()
                guard proceeds, mutations.isPending(messageID), !mutations.isSuperseded(token) else {
                    guard mutations.resolve(token, as: .rolledBack) == .rolledBack else {
                        return .failed(message: Self.cancelledMessage)
                    }
                    setOverlay(nil, for: messageID)
                    dropHeldSiblings(of: messageID)
                    restoreNavigation()
                    reproject()
                    return .failed(message: Self.cancelledMessage)
                }
                register()
            }
            let found = await siblingsRead?.value[messageID] ?? []
            let siblings = found.map(\.id)
            taken = siblings
            let outcomes = await make(
                action, rows: siblings + [messageID], shownIn: { [found] id in
                    found.first { $0.id == id }?.mailboxPath ?? mailboxPath
                }, isNotDone: isNotDone, surface: surface, window: window,
                title: offersUndo ? toastModel.title : nil, ledgerID: ledgerID
            )
            // The siblings first, the row's own message last: a failure on the way leaves the row as it was.
            let moved = siblings.filter { if case .succeeded? = outcomes[$0] { true } else { false } }
            let finalOutcome = outcomes[messageID] ?? .failed(message: MailActionFailure.genericMessage)
            switch finalOutcome {
            case .succeeded:
                guard mutations.resolve(token, as: .committed) == .committed else { return finalOutcome }
                notifyCommit(messageID, action)
                for sibling in moved { notifyCommit(sibling, action) }
                // A sibling the core refused stays where it was, and shows again.
                let refused = siblings.filter { !moved.contains($0) }
                if !refused.isEmpty {
                    for sibling in refused { overlays[sibling] = nil }
                    overlayState.replaceOverlays(with: overlays)
                }
                heldSiblings[messageID] = nil
                retireOverlaysAfterListRefresh(Set([messageID] + moved))
                refreshAfterCommit(finalOutcome)
                return finalOutcome
            case .failed(let message, _):
                if moved.isEmpty, let ledgerID { ledger.withdraw(ledgerID) }
                // The siblings that went stay gone, as a batch's do; the others come back with the row.
                let movedSet = Set(moved)
                for sibling in siblings where !movedSet.contains(sibling) { overlays[sibling] = nil }
                heldSiblings[messageID] = nil
                overlayState.replaceOverlays(with: overlays)
                for sibling in moved { notifyCommit(sibling, action) }
                if !moved.isEmpty {
                    retireOverlaysAfterListRefresh(movedSet)
                    refreshBus.bump()
                } else if finalOutcome.reloadsList {
                    // The list was read before the account's source moved on: reload it, as the
                    // failure says, so a retry acts on what the account holds now.
                    refreshBus.bump()
                }
                guard mutations.resolve(token, as: .rolledBack) == .rolledBack else { return finalOutcome }
                setOverlay(nil, for: messageID)
                restoreNavigation()
                reportFailure(message)
                reproject()
                return finalOutcome
            }
        }
    }

    /// The lists read the mail again after a change. A store-first one (its result has an intent) is in the core's
    /// change log, whose signal refreshes them: bumping as well was one more update of the whole window, and one more
    /// read, inside the tap's first 100 ms (#47). Only if no refresh came by `signalFallback` does it bump.
    private func refreshAfterCommit(_ outcome: InboxMailActionOutcome) {
        guard case .succeeded(let result) = outcome, result.intent != nil else { return refreshBus.bump() }
        let revision = refreshBus.revision
        let fallback = signalFallback
        Task { [weak self] in
            try? await Task.sleep(for: fallback)
            guard let self, refreshBus.revision == revision else { return }
            refreshBus.bump()
        }
    }

    /// How long a store-first change waits for the core's change signal to refresh the lists before it bumps them.
    var signalFallback: Duration = .seconds(1)

    /// `action` on `rows`, in order, as one `PerformAction` by the person (`PersonMailActions`): the changes and the
    /// core's entries join the action's ledger entry, and the status line follows them.
    private func performAsPerson(
        _ person: PersonMailActions, _ action: InboxMailAction, rows: [String], shownIn: String?, isNotDone: Bool,
        surface: CoreAPIV1.ActionActorSurface, window: Duration, title: String?, ledgerID: String?,
        settled: @escaping @MainActor ([String]) -> Void = { _ in }
    ) async -> [String: InboxMailActionOutcome] {
        let made = await person.perform(
            action, messageIDs: rows, shownIn: shownIn, isNotDone: isNotDone, surface: surface, undoWindow: window,
            undoTitle: title, settled: settled
        )
        var operationIDs: [String] = []
        for row in rows {
            guard case .succeeded(let result)? = made.outcomes[row], let receipt = result.intent else { continue }
            operationIDs.append(receipt.operationID)
            queued.track(receipt)
        }
        if let ledgerID {
            ledger.addOperations(operationIDs, to: ledgerID)
            for entryID in made.undoEntryIDs { ledger.attach(coreEntryID: entryID, to: ledgerID) }
        }
        return made.outcomes
    }

    /// A conversation's action: its other messages and then the row (`rows` ends with it). With the person's route,
    /// one `PerformAction`; without it (and for an erase, which stays provider first), message by message on the
    /// handler, stopping at the first failure so the row stays as it was.
    private func make(
        _ action: InboxMailAction, rows: [String], shownIn: (String) -> String?, isNotDone: Bool,
        surface: CoreAPIV1.ActionActorSurface, window: Duration, title: String?, ledgerID: String?
    ) async -> [String: InboxMailActionOutcome] {
        if let person, action != .deletePermanently, let row = rows.last {
            return await performAsPerson(
                person, action, rows: rows, shownIn: shownIn(row), isNotDone: isNotDone, surface: surface,
                window: window, title: title, ledgerID: ledgerID
            )
        }
        var outcomes: [String: InboxMailActionOutcome] = [:]
        for id in rows {
            let outcome = await performAction(action, id, shownIn(id))
            outcomes[id] = outcome
            if case .failed = outcome, let row = rows.last, id != row {
                outcomes[row] = outcome
                break
            }
        }
        return outcomes
    }

    /// Drops committed overlays once the list has read the mail again, unless a newer action
    /// on the row is pending.
    private func retireOverlaysAfterListRefresh(_ messageIDs: Set<String>) {
        guard !messageIDs.isEmpty else { return }
        afterListRefresh { [weak self] in
            guard let self else { return }
            let retired = messageIDs.filter { !self.mutations.isPending($0) && self.overlays[$0] != nil }
            guard !retired.isEmpty else { return }
            for messageID in retired { self.overlays[messageID] = nil }
            self.overlayState.replaceOverlays(with: self.overlays)
            self.reproject()
        }
    }

    private func setOverlay(_ overlay: OptimisticMailboxOverlay?, for messageID: String) {
        overlays[messageID] = overlay
        overlayState.replaceOverlays(with: overlays)
    }
}

/// How the core's own making of an action the shell showed at once ended (Send & Done in the core): made, with the
/// core's undo entry, or not made, so the shell takes it back.
public enum CoreMadeAction: Equatable, Sendable {
    case made(undoEntryID: String?)
    case notMade
}
