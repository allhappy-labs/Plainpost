import Foundation

/// What the user learns about one change sent through a Sync Node.
public enum DeviceNodeMailOutcome: Equatable, Sendable {
    /// The Node applied it.
    case confirmed
    /// It is journaled and goes to the Node once the Node answers.
    case waitingForNode
    /// It may have taken effect; never resent automatically.
    case uncertain
    /// Refused before any provider effect.
    case failed(String)
}

/// How a Sync Node account is syncing on this device.
public enum DeviceNodeAccountState: Equatable, Sendable {
    case ready
    /// The Node did not answer the last mirror pass; mirrored mail stays readable.
    case unreachable
    /// The Node no longer lists the account: its mail on this device stays until the user
    /// removes the account here.
    case noLongerOnSyncNode
    /// The Node holds the account but can't describe or serve it now (its catalog names it as unavailable): the
    /// account stays here and gets no new mail until the Node can.
    case unavailableOnSyncNode
}

/// Sync Node mail on a device that runs its own mail runtime (the iPhone): a
/// mirror keeps every Node account's recent mail in the local database, and
/// each change to a Node account's message, draft or send goes to the Node
/// through a journal, so nothing is lost while the Node is away.
/// A device mirror's passes, as a notification open waits on them: a pass running now, and
/// how many have ended (a pass that ends without the message may still be followed by one).
public struct DeviceNodeMirrorPasses: Equatable, Sendable {
    public let inFlight: Bool
    public let finished: Int
    /// When the last pass that didn't fail ended: this device's last sync with its Node.
    public let lastSucceededAt: Date?

    public init(inFlight: Bool, finished: Int, lastSucceededAt: Date? = nil) {
        self.inFlight = inFlight
        self.finished = finished
        self.lastSucceededAt = lastSucceededAt
    }
}

/// The device's Sync Node mirror as Sync now, the account rows and the post-sync work see it:
/// the iPhone's in-app mirror (`DeviceNodeMailBridging`), or the Mac's, which its service runs
/// and the app reaches over XPC. One runtime path serves both.
public protocol DeviceNodeMirrorObserving: Sendable {
    /// Mirrors now and nothing else: no catalog read or journal drain goes ahead of the
    /// pass on the Node session (a notification tap or a Sync now waits on it).
    func wakeMirror() async
    /// The mirror's passes: whether one is running, and how many have ended.
    var mirrorPasses: DeviceNodeMirrorPasses { get async }
    /// The same, or nil when they couldn't be read just now (a mirror in another process that
    /// didn't answer, or a client that isn't running): unknown, never zero passes.
    var observedMirrorPasses: DeviceNodeMirrorPasses? { get async }
    /// Runs after each mirror pass that brought mail in, with the accounts it mirrored (empty
    /// when the mirror runs in another process and doesn't say): the runtime's post-sync work
    /// (Smart Inbox, search upkeep). Nil clears it.
    func setAfterMirroring(_ work: (@Sendable ([AccountID]) async -> Void)?) async
    /// Every account in Node mode, keyed by account, and every Node account the Node no
    /// longer lists.
    func accountStates() async -> [AccountID: DeviceNodeAccountState]
}

public extension DeviceNodeMirrorObserving {
    /// An in-process mirror always answers.
    var observedMirrorPasses: DeviceNodeMirrorPasses? { get async { await mirrorPasses } }

    /// Sync now: asks the mirror for a pass and waits (up to `timeout`) for one to end. True
    /// when a pass that started after the ask succeeded. A pass count that moves either way
    /// counts as a pass ending (a mirror in a restarted service counts from zero again). Only
    /// real readings count: one that couldn't be read is skipped, and with no reading from
    /// before the ask, the first one after it is the baseline.
    func syncNow(timeout: Duration = .seconds(60), poll: Duration = .milliseconds(250)) async -> Bool {
        var before = await observedMirrorPasses?.finished
        let started = Date()
        await wakeMirror()
        let deadline = ContinuousClock.now + timeout
        while ContinuousClock.now < deadline, !Task.isCancelled {
            try? await Task.sleep(for: poll)
            guard let passes = await observedMirrorPasses else { continue }
            let succeeded = (passes.lastSucceededAt ?? .distantPast) >= started
            if succeeded { return true }
            guard let baseline = before else { before = passes.finished; continue }
            if passes.finished != baseline { return false }
        }
        return false
    }
}

public protocol DeviceNodeMailBridging: DeviceNodeMirrorObserving {
    func start() async
    func stop() async
    /// Mirrors now, and sends the changes waiting for the Node.
    func wake() async
    /// `folder` names a move's destination (its path); no other kind takes one.
    func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> DeviceNodeMailOutcome
    func saveDraft(_ draft: Draft) async throws -> DeviceNodeMailOutcome
    /// A Send Later save: at `baseRevision` when given (a scheduled edit), else at the Node's
    /// current revision, and carrying the draft's Markdown source. `.confirmed` only when the
    /// Node itself took it.
    func saveDraft(_ draft: Draft, baseRevision: String?) async throws -> DeviceNodeMailOutcome
    /// The same Send Later save, with the content it saved and the Node revision it leaves
    /// the draft at once filed (its expected revision + 2) when taken: what a scheduled send
    /// pins, so it never sends another device's later save.
    func saveDraftForSchedule(_ draft: Draft, baseRevision: String?) async throws -> (outcome: DeviceNodeMailOutcome, pin: NodeDraftPin?)
    func send(_ draft: Draft) async throws -> DeviceNodeMailOutcome
    /// Mirrors the account's whole history from now on, not only its recent window.
    func downloadCompleteHistory(for accountID: AccountID) async throws
}

public extension DeviceNodeMailBridging {
    func wakeMirror() async { await wake() }

    var mirrorPasses: DeviceNodeMirrorPasses { get async { DeviceNodeMirrorPasses(inFlight: false, finished: 0) } }

    /// For conformers without a mirror (test doubles): no pass ever brings mail in.
    func setAfterMirroring(_ work: (@Sendable ([AccountID]) async -> Void)?) async {}

    /// For conformers without Send Later (test doubles): an ordinary save.
    func saveDraft(_ draft: Draft, baseRevision: String?) async throws -> DeviceNodeMailOutcome {
        try await saveDraft(draft)
    }

    /// For conformers that don't know the revision: no pin.
    func saveDraftForSchedule(_ draft: Draft, baseRevision: String?) async throws -> (outcome: DeviceNodeMailOutcome, pin: NodeDraftPin?) {
        (try await saveDraft(draft, baseRevision: baseRevision), nil)
    }
}

/// The core's Node client as the shells' shared code sees it (phase 6 plan, decision 18; P6-h0): one facade over the
/// writer core's client, in process (the iPhone) or over the Mac's XPC core channel. `CoreNodeClientFacade`
/// (PlainpostCoreNodeStore) is the one implementation; `CoreNodeClientBridge` (PlainpostUI) adapts it to
/// `DeviceNodeMailBridging` until the hosts switch (P6-h1/h2).
public protocol NodeClientFacade: Sendable {
    /// `NodeClientStart` with the shell's config (a second start with the same config changes nothing).
    func startClient() async throws
    /// `NodeClientStop`.
    func stopClient() async throws
    /// `NodeMirrorWake`: false while the client is stopped.
    @discardableResult
    func wakeMirror(urgent: Bool) async throws -> Bool
    /// `NodeMirrorPasses`: nil while the client is stopped.
    func mirrorPasses() async throws -> DeviceNodeMirrorPasses?
    /// The mirror rows' unreachable signal from the last `NodeClientState` (nil when unknown: no event yet, or the
    /// client runs in another process).
    func mirrorReportsUnreachable() async -> Bool?
    /// `PerformMailIntent` through the core's router.
    func perform(_ kind: MailIntentKind, messageID: MessageID, folder: String?) async throws -> NodeClientDispatch
    /// `SaveNodeDraft` of a stored draft; `sendLater` carries a Send Later save's base revision.
    func saveDraft(_ draftID: DraftID, sendLater: NodeClientSendLaterSave?) async throws -> NodeClientDispatch
    /// `SendMailIntent` of a stored draft.
    func send(_ draftID: DraftID) async throws -> NodeClientDispatch
    /// Runs after each mirror pass that committed or removed mail (`NodeMirrorCommitted`), with the Node's accounts
    /// in node mode; nil clears it. A facade over another process's client never calls it.
    func setMirrorCommitted(_ handler: (@Sendable ([AccountID]) async -> Void)?) async
    /// The Node-backed accounts the Node no longer lists (`NodeSwitchDiagnosis.unlisted`); empty when unknown.
    func unlistedAccounts() async -> Set<AccountID>
    /// The Node-backed accounts the Node names as unavailable (`NodeSwitchDiagnosis.unavailable`); empty when
    /// unknown.
    func unavailableAccounts() async -> Set<AccountID>
}

extension NodeClientFacade {
    /// A facade that can't ask the switcher (the Mac's XPC facade: its service answers the rows itself).
    public func unlistedAccounts() async -> Set<AccountID> { [] }
    public func unavailableAccounts() async -> Set<AccountID> { [] }
}

/// A Send Later save (`SaveNodeDraft.sendLater`): at `baseRevision` when given, carrying the draft's Markdown.
public struct NodeClientSendLaterSave: Equatable, Sendable {
    public let baseRevision: String?

    public init(baseRevision: String?) {
        self.baseRevision = baseRevision
    }
}

/// One routed change (the core's `MailIntentDispatch`).
public struct NodeClientDispatch: Equatable, Sendable {
    public let outcome: DeviceNodeMailOutcome
    /// It went Direct to the provider (fallback), not to the Node.
    public let direct: Bool
    /// The Node admitted it and hasn't finished.
    public let admitted: Bool
    /// A Node draft save's revision once filed.
    public let savedRevision: String?
    /// The content digest that save put on the Node (`MailIntentDispatch.savedDigest`): with `savedRevision`, the pin a
    /// scheduled send names so it sends exactly what was saved.
    public let savedDigest: String?
    /// A failed draft save's revision conflict (`MailIntentDispatch.draftConflict`, #37): another device saved the
    /// draft since, or its copy is gone. nil otherwise.
    public let draftConflict: DraftRevisionConflict?

    public init(outcome: DeviceNodeMailOutcome, direct: Bool, admitted: Bool, savedRevision: String?,
                savedDigest: String? = nil, draftConflict: DraftRevisionConflict? = nil) {
        self.outcome = outcome
        self.direct = direct
        self.admitted = admitted
        self.savedRevision = savedRevision
        self.savedDigest = savedDigest
        self.draftConflict = draftConflict
    }

    /// The pin a scheduled send names, once the save filed both its revision and its content digest.
    public var savedPin: NodeDraftPin? {
        guard let savedRevision, let savedDigest else { return nil }
        return NodeDraftPin(revision: savedRevision, digest: savedDigest)
    }
}
