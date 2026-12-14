import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

public struct ComposerRestoreSnapshot: Codable, Equatable, Hashable, Sendable {
    private enum CodingKeys: String, CodingKey {
        case to
        case cc
        case bcc
        case subject
        case bodyMarkdown
        case attachments
        case presentationMode
        case replyContext
        case includesQuotedHistory
        case draftID
        case fromAccountID
        case fanOutDraftIDs
        case sendsSeparately
        case hasUnsavedEdits
        case forwardSourceMessageID
        case signatureID
        case signatureWasChosen
        case followUpAt
        case followUpAlerts
        case aiGenerated
        case replacesServerDraft
    }

    public let to: String
    public let cc: String
    public let bcc: String
    public let subject: String
    public let bodyMarkdown: String
    public let attachments: [DraftAttachment]
    public let presentationMode: ComposerPresentationMode
    public let replyContext: ComposerReplyContext?
    public let includesQuotedHistory: Bool
    public let draftID: String?
    /// The account the draft goes out from, when the composer chose it.
    public let fromAccountID: AccountID?
    /// Send Separately: the drafts made for the other recipients (2..N). Restoring the snapshot
    /// discards them, so an undone or failed fan-out never leaves copies in Drafts.
    public let fanOutDraftIDs: [String]?
    /// The message was going out as Send Separately (one message per recipient). A composer
    /// restored from it sends that way again, rather than as one message to everyone left.
    /// Nil (absent from older snapshots) is an ordinary send.
    public let sendsSeparately: Bool?
    /// The text is newer than the saved draft `draftID` names (its last save failed): the
    /// composer restored from it treats it as unsaved, autosaves it and asks before closing.
    /// Nil (absent from older snapshots) means `draftID` holds it.
    public let hasUnsavedEdits: Bool?
    /// The message a forward quotes, so Send & Done still knows it after an undone send or a
    /// pop-out. Nil for anything else (and in older snapshots).
    public let forwardSourceMessageID: String?
    /// The composer's signature, which `bodyMarkdown` doesn't hold. Nil with
    /// `signatureWasChosen` nil is a saved draft: its body holds whatever signature it has.
    public let signatureID: String?
    /// The person picked `signatureID`. False means it is the account's default and still follows
    /// From.
    public let signatureWasChosen: Bool?
    /// The draft's reminder, which its body doesn't hold.
    public let followUpAt: Date?
    public let followUpAlerts: Bool?
    /// An AI wrote or rewrote the body. Nil is no.
    public let aiGenerated: Bool?
    /// The server copy of the draft this one continues (another device's or app's, in the account's Drafts):
    /// its first save takes the copy over, so it is replaced, not left beside it. Nil for anything else.
    public let replacesServerDraft: ServerDraftCopy?

    public init(
        to: String,
        cc: String,
        bcc: String,
        subject: String,
        bodyMarkdown: String,
        attachments: [DraftAttachment] = [],
        presentationMode: ComposerPresentationMode,
        replyContext: ComposerReplyContext?,
        includesQuotedHistory: Bool,
        draftID: String? = nil,
        fromAccountID: AccountID? = nil,
        fanOutDraftIDs: [String]? = nil,
        sendsSeparately: Bool? = nil,
        hasUnsavedEdits: Bool? = nil,
        forwardSourceMessageID: String? = nil,
        signatureID: String? = nil,
        signatureWasChosen: Bool? = nil,
        followUpAt: Date? = nil,
        followUpAlerts: Bool? = nil,
        aiGenerated: Bool? = nil,
        replacesServerDraft: ServerDraftCopy? = nil
    ) {
        self.aiGenerated = aiGenerated
        self.replacesServerDraft = replacesServerDraft
        self.to = to
        self.cc = cc
        self.bcc = bcc
        self.subject = subject
        self.bodyMarkdown = bodyMarkdown
        self.attachments = attachments
        self.presentationMode = presentationMode
        self.replyContext = replyContext
        self.includesQuotedHistory = includesQuotedHistory
        self.draftID = draftID
        self.fromAccountID = fromAccountID
        self.fanOutDraftIDs = fanOutDraftIDs
        self.sendsSeparately = sendsSeparately
        self.hasUnsavedEdits = hasUnsavedEdits
        self.forwardSourceMessageID = forwardSourceMessageID
        self.signatureID = signatureID
        self.signatureWasChosen = signatureWasChosen
        self.followUpAt = followUpAt
        self.followUpAlerts = followUpAlerts
    }

    /// The same snapshot, marked as holding text newer than its saved draft.
    /// The same content with no saved draft behind it (that draft was deleted).
    func withoutSavedDraft() -> ComposerRestoreSnapshot {
        ComposerRestoreSnapshot(
            to: to, cc: cc, bcc: bcc, subject: subject, bodyMarkdown: bodyMarkdown, attachments: attachments,
            presentationMode: presentationMode, replyContext: replyContext, includesQuotedHistory: includesQuotedHistory,
            draftID: nil, fromAccountID: fromAccountID, sendsSeparately: sendsSeparately,
            forwardSourceMessageID: forwardSourceMessageID, signatureID: signatureID, signatureWasChosen: signatureWasChosen,
            followUpAt: followUpAt, followUpAlerts: followUpAlerts, aiGenerated: aiGenerated,
            replacesServerDraft: replacesServerDraft
        )
    }

    func markingUnsavedEdits(_ unsaved: Bool) -> ComposerRestoreSnapshot {
        guard unsaved else { return self }
        return ComposerRestoreSnapshot(
            to: to, cc: cc, bcc: bcc, subject: subject, bodyMarkdown: bodyMarkdown, attachments: attachments,
            presentationMode: presentationMode, replyContext: replyContext, includesQuotedHistory: includesQuotedHistory,
            draftID: draftID, fromAccountID: fromAccountID, fanOutDraftIDs: fanOutDraftIDs,
            sendsSeparately: sendsSeparately, hasUnsavedEdits: true, forwardSourceMessageID: forwardSourceMessageID,
            signatureID: signatureID, signatureWasChosen: signatureWasChosen,
            followUpAt: followUpAt, followUpAlerts: followUpAlerts, aiGenerated: aiGenerated,
            replacesServerDraft: replacesServerDraft
        )
    }

    /// A reply saved to Drafts holds its signature and quote in its body, as it was saved. Takes
    /// them back out, so the reply reads as it was written: the quote at the end becomes the
    /// quote again (of `context`'s message, the one answered), and a signature from `signatures`
    /// ending what's left becomes the chosen one. A draft whose quote was left out stays as it is.
    func reclaimingReplyParts(quoting context: ComposerReplyContext, signatures: [MailSignature]) -> ComposerRestoreSnapshot {
        guard replyContext != nil, !includesQuotedHistory, signatureWasChosen == nil else { return self }
        let parts = MailQuoteParts.split(MarkdownEmailRenderer.canonicalize(bodyMarkdown))
        guard parts.quoted != nil else { return self }
        var authored = parts.authored.trimmingCharacters(in: .whitespacesAndNewlines)
        let signature = signatures.first { signature in
            let text = MarkdownEmailRenderer.canonicalize(signature.bodyMarkdown).trimmingCharacters(in: .whitespacesAndNewlines)
            return !text.isEmpty && authored.hasSuffix(text)
        }
        if let signature {
            let text = MarkdownEmailRenderer.canonicalize(signature.bodyMarkdown).trimmingCharacters(in: .whitespacesAndNewlines)
            authored = String(authored.dropLast(text.count)).trimmingCharacters(in: .whitespacesAndNewlines)
        }
        return ComposerRestoreSnapshot(
            to: to, cc: cc, bcc: bcc, subject: subject, bodyMarkdown: authored, attachments: attachments,
            // The quoted message's context, in the mode the reply was saved in.
            presentationMode: presentationMode, replyContext: context.replying(toAll: replyContext?.repliesToAll ?? false),
            includesQuotedHistory: true,
            draftID: draftID, fromAccountID: fromAccountID, fanOutDraftIDs: fanOutDraftIDs,
            sendsSeparately: sendsSeparately, hasUnsavedEdits: hasUnsavedEdits, forwardSourceMessageID: forwardSourceMessageID,
            signatureID: signature?.id, signatureWasChosen: signature == nil ? nil : true,
            followUpAt: followUpAt, followUpAlerts: followUpAlerts, aiGenerated: aiGenerated,
            replacesServerDraft: replacesServerDraft
        )
    }

    public init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        self.init(
            to: try container.decode(String.self, forKey: .to),
            cc: try container.decode(String.self, forKey: .cc),
            bcc: try container.decode(String.self, forKey: .bcc),
            subject: try container.decode(String.self, forKey: .subject),
            bodyMarkdown: try container.decode(String.self, forKey: .bodyMarkdown),
            attachments: try container.decodeIfPresent([DraftAttachment].self, forKey: .attachments) ?? [],
            presentationMode: try container.decode(ComposerPresentationMode.self, forKey: .presentationMode),
            replyContext: try container.decodeIfPresent(ComposerReplyContext.self, forKey: .replyContext),
            includesQuotedHistory: try container.decode(Bool.self, forKey: .includesQuotedHistory),
            draftID: try container.decodeIfPresent(String.self, forKey: .draftID),
            fromAccountID: try container.decodeIfPresent(AccountID.self, forKey: .fromAccountID),
            fanOutDraftIDs: try container.decodeIfPresent([String].self, forKey: .fanOutDraftIDs),
            sendsSeparately: try container.decodeIfPresent(Bool.self, forKey: .sendsSeparately),
            hasUnsavedEdits: try container.decodeIfPresent(Bool.self, forKey: .hasUnsavedEdits),
            forwardSourceMessageID: try container.decodeIfPresent(String.self, forKey: .forwardSourceMessageID),
            signatureID: try container.decodeIfPresent(String.self, forKey: .signatureID),
            signatureWasChosen: try container.decodeIfPresent(Bool.self, forKey: .signatureWasChosen),
            followUpAt: try container.decodeIfPresent(Date.self, forKey: .followUpAt),
            followUpAlerts: try container.decodeIfPresent(Bool.self, forKey: .followUpAlerts),
            aiGenerated: try container.decodeIfPresent(Bool.self, forKey: .aiGenerated),
            replacesServerDraft: try container.decodeIfPresent(ServerDraftCopy.self, forKey: .replacesServerDraft)
        )
    }

}

public enum UndoSendSnackbarState: Equatable {
    case pending(snapshot: ComposerRestoreSnapshot, deadline: Date)
    case sending
    case sent
    /// Accepted for the Sync Node but not sent yet ("Queued for Sync Node").
    case queuedForSyncNode
    case uncertain
    /// `reason`: why, when the Sync Node (or the device's core) said; nil otherwise. `draftSaved`: the draft is
    /// still in Drafts (false only when a Direct job found it deleted), so the copy says "Draft saved."
    case failed(snapshot: ComposerRestoreSnapshot, reason: String? = nil, draftSaved: Bool = true)
    /// Undo reached the Sync Node after it began sending, and the message went.
    case undoTooLate
    /// Undo couldn't reach the Sync Node: the message may still go.
    case undoUnconfirmed
    /// A Direct account's send (a job in the device's core, P6-j2) hasn't reached the server yet (or the core
    /// hasn't run it yet): the core keeps trying, and the snackbar says how it ends (`jobsChanged`).
    case sendingLater
    /// A Direct send went out, later than its window (the device couldn't run it on time).
    case sentLate
}

/// A Send handed to the Sync Node for its Undo window: a scheduled send due when the
/// window ends.
public struct UndoSendNodeJob: Equatable, Sendable {
    public let accountID: AccountID
    public let jobID: String
    public let draftID: DraftID
    /// The draft's reminder went to the Node with the job (its clock starts once sent), so
    /// nothing sets it again after the send.
    public let setsReminder: Bool

    public init(accountID: AccountID, jobID: String, draftID: DraftID, setsReminder: Bool) {
        self.accountID = accountID
        self.jobID = jobID
        self.draftID = draftID
        self.setsReminder = setsReminder
    }
}

public enum UndoSendNodeHandoffResult: Equatable, Sendable {
    /// The Node holds the job: it sends the message when the window ends, app or no app.
    case handedOff(UndoSendNodeJob)
    /// Nothing is scheduled on the Node: the app sends it when the window ends, as for any
    /// other account.
    case notTaken
    /// The schedule's answer was lost: the job may exist. The app never sends it itself.
    case uncertain(UndoSendNodeJob)
}

public enum UndoSendNodeCancel: Equatable, Sendable {
    case cancelled
    /// The Node already started the send.
    case alreadySending
    /// The job had already ended without sending (failed, cancelled elsewhere, never made).
    case notSent
    /// The job had already failed in a way that may have sent it.
    case mayHaveBeenSent
    /// The Node didn't answer.
    case unknown
}

public enum UndoSendNodeState: Equatable, Sendable {
    /// Scheduled or running.
    case waiting
    case sent
    case notSent
    /// Failed in a way that may have sent it.
    case uncertain
    /// The Node didn't answer, or doesn't list the job.
    case unknown
}

/// Sends on the Sync Node (`ScheduledMailModel`): an account following a reachable Node hands
/// its Send to the Node's scheduler at once, so closing the app during the Undo window
/// doesn't stop it. Each call settles this device's copy of the draft as it learns the
/// outcome: held out of Drafts while the Node has it, back in Drafts when it wasn't sent,
/// gone once sent.
@MainActor
public protocol UndoSendNodeHandoff: AnyObject {
    func takesSend(of draft: Draft) -> Bool
    func handOff(_ draft: Draft, dueAt: Date) async -> UndoSendNodeHandoffResult
    func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel
    func state(of job: UndoSendNodeJob) async -> UndoSendNodeState
}

@MainActor
public final class UndoSendCoordinator: ObservableObject {
    @Published public private(set) var snackbarState: UndoSendSnackbarState? {
        // A summary belongs to the batch the snackbar shows; nothing shown, nothing summed.
        didSet {
            followPendingUndo()
            if snackbarState == nil, batchSummary != nil { batchSummary = nil }
            // An uncertain Undo's job may replace only the "uncertain" it caused, while it shows.
            if oldValue == .uncertain, snackbarState != .uncertain { undoUncertainJobs = [] }
            settleDoneAfterSend()
            // Nothing went: the draft stays in Drafts, no longer on its way out.
            if case let .failed(snapshot, _, true) = snackbarState {
                for draftID in [snapshot.draftID].compactMap(\.self) + (snapshot.fanOutDraftIDs ?? []) {
                    ComposeDraftEvents.postSaved(draftID)
                }
            }
        }
    }
    /// Counts for the snackbar while it shows a Send Separately batch ("Sending 4 messages",
    /// "2 of 4 sent"). Nil for a single send, so its snackbar reads as it always has.
    @Published public private(set) var batchSummary: UndoSendBatchSummary?

    private let sender: any DirectComposerSending
    private let delay: Duration
    private let now: @Sendable () -> Date
    private let sleep: @Sendable (Duration) async throws -> Void
    private var deliveryTask: Task<Void, Never>?
    private var confirmationClearTask: Task<Void, Never>?
    private var uncertainDraftKeys: Set<String>
    /// Read when Send is tapped (the draft's account source as of then), and handed to
    /// `validateBeforeSend` when the Undo window ends.
    private let sourceAtSchedule: @MainActor (Draft) -> Int64?
    /// Checked when the Undo window ends, just before delivery: a failure keeps the draft for
    /// the user instead of sending it (its From account was removed or changed source since
    /// Send was tapped).
    private let validateBeforeSend: @Sendable (Draft, Int64?) throws -> Void
    private let didSend: @MainActor (Draft) -> Void
    /// Called after each delivered send, with its draft (the session schedules the draft's
    /// reminder here).
    public var onDelivered: (@MainActor (Draft) -> Void)?
    /// The Sync Node's scheduler, when the session reaches one (`MailSession.installScheduledMail`).
    /// A draft it takes is handed to the Node the moment Send is tapped, due when the Undo
    /// window ends, so the message goes out even if the app is closed meanwhile.
    public weak var nodeHandoff: (any UndoSendNodeHandoff)?
    /// A Direct account's Undo Send as a job in the device's core (decision 13, P6-j2; both runtimes install
    /// `CoreUndoSendJobs`): scheduled the moment Send is tapped, due when the window ends, with the account's
    /// source generation captured then; Undo cancels it. The core sends it even if the app quits meanwhile, and
    /// refuses it (the draft kept) when the account moved. Setting it adopts the jobs an earlier run left.
    public var directJobs: (any UndoSendDirectJobs)? {
        didSet { adoptUnfinishedDirectJobs() }
    }
    /// Direct jobs whose outcome is still to show: a send still waiting in the core after its window (it keeps
    /// trying), or one an earlier run of the app left. Read again on a signal, never on a timer (client-runtime
    /// B4h; they were read every 30 s): `jobsChanged()` (the core's `JobLate` and `JobFailed`) and a change naming
    /// an awaited job's draft (`observeDraftChanges`: the core deletes the draft as it records the send).
    private var awaitedDirectJobs: [String: AwaitedDirectJob] = [:]
    /// The one read a signal leaves to come: shortly after a draft's change (the core marks the job done just
    /// after it records the send), or `directJobRetryInterval` after a read failed (the Mac service unreachable).
    private var directJobFollowUp: Task<Void, Never>?
    private let directJobRetryInterval: Duration
    private var draftChanges: (monitor: MailStoreChangeMonitor, subscription: AnyCancellable)?
    /// Awaited jobs whose Undo ended uncertain: while that "uncertain" shows, their end replaces it.
    private var undoUncertainJobs: Set<String> = []
    private var jobsChangedObservation: (center: NotificationCenter, token: any NSObjectProtocol)?
    /// How often, and how far apart, a Send handed to the Node is read after its window ends
    /// before the snackbar settles on "Queued for Sync Node".
    private let nodeOutcomePolls: Int
    private let nodeOutcomeInterval: Duration
    /// The pending Send the Node took (or may have taken), until its outcome is shown.
    private var nodeSend: NodeSend?
    /// The pending Send Separately batch, until its outcome is shown.
    private var batchSend: BatchSend?
    /// Send & Done: how the pending send ends, for the Done held on it.
    private var doneGate: SendAndDoneGate?
    /// The pending Send & Done: its target, its account, and the arm with the send's job while that one runs.
    private var doneArm: (target: SendAndDoneTarget, accountID: AccountID, jobArm: Task<Void, Never>?)?
    /// The core's Send & Done (both apps): it marks the conversation Done once the send went out, after the window,
    /// even with the app closed (docs/plans/2026-11-29-parity-core-design.md). The coordinator only tells the core
    /// what it learns, as it learns it: the send's job once the hand-off answered (Undo Send cancels the job, and the
    /// core the Done), and that the send went once the snackbar says so. The core settles the rest (decision 14). Nil:
    /// the window showing the Done makes it (a store without a core writer).
    public var sendAndDone: (any SendAndDoneArming)?
    /// Shows a Send & Done conversation Done the moment its send is scheduled (the Mac's mailbox window). The Done is
    /// held on the gate: it commits once the core made it (or, without the core's Send & Done, once the send went
    /// out), and is taken back when the send is undone, fails or is uncertain.
    public var onSendAndDone: (@MainActor (SendAndDoneTarget, SendAndDoneGate) -> Void)?

    /// A Send handed to the Node. The hand-off runs to its end even when Undo is tapped
    /// meanwhile: Undo waits for it, so a cancel never reaches the Node before its job.
    @MainActor private final class NodeSend {
        let draft: Draft
        let snapshot: ComposerRestoreSnapshot
        let handoff: any UndoSendNodeHandoff
        let handOff: Task<UndoSendNodeHandoffResult, Never>
        /// Undo owns the send from here: the window's end leaves it alone.
        var undoing = false

        init(draft: Draft, snapshot: ComposerRestoreSnapshot, handoff: any UndoSendNodeHandoff,
             handOff: Task<UndoSendNodeHandoffResult, Never>) {
            self.draft = draft
            self.snapshot = snapshot
            self.handoff = handoff
            self.handOff = handOff
        }
    }

    public init(
        sender: any DirectComposerSending,
        uncertainIntents: [DirectSendIntent] = [],
        delay: Duration = UndoSendCoordinator.undoWindow,
        now: @escaping @Sendable () -> Date = Date.init,
        sleep: @escaping @Sendable (Duration) async throws -> Void = { try await Task.sleep(for: $0) },
        sourceAtSchedule: @escaping @MainActor (Draft) -> Int64? = { _ in nil },
        validateBeforeSend: @escaping @Sendable (Draft, Int64?) throws -> Void = { _, _ in },
        didSend: @escaping @MainActor (Draft) -> Void = { _ in },
        nodeOutcomePolls: Int = 10,
        nodeOutcomeInterval: Duration = .seconds(2),
        directJobRetryInterval: Duration = .seconds(30),
        intentState: (@Sendable (DirectSendIntent) -> DirectSendState?)? = nil,
        inFlightWindow: TimeInterval = UndoSendCoordinator.inFlightWindow,
        inFlightPollInterval: Duration = .seconds(1)
    ) {
        self.sourceAtSchedule = sourceAtSchedule
        self.validateBeforeSend = validateBeforeSend
        self.didSend = didSend
        self.sender = sender
        self.delay = delay
        self.now = now
        self.sleep = sleep
        self.nodeOutcomePolls = max(1, nodeOutcomePolls)
        self.nodeOutcomeInterval = nodeOutcomeInterval
        self.directJobRetryInterval = directJobRetryInterval
        // A send still `submitting` that changed state moments ago is most likely still going: an
        // earlier runtime (the Mac's runtime is rebuilt when the service hiccups; the iPhone's on a
        // mode change) handed it to the sender and is waiting for its answer. Calling it uncertain
        // here would warn about a send that is about to succeed, so it is followed until it settles.
        // One that has sat in `submitting` past the window, or with no way to follow it, is uncertain.
        let startedAt = now()
        let inFlight = intentState == nil ? [] : uncertainIntents.filter {
            Self.mayStillBeSending($0, now: startedAt, window: inFlightWindow)
        }
        let uncertain = uncertainIntents.filter { !inFlight.contains($0) }
        uncertainDraftKeys = Set(uncertain.map { Self.draftKey(id: $0.draftID, hash: $0.contentHash) })
        snackbarState = !uncertainDraftKeys.isEmpty ? .uncertain : (inFlight.isEmpty ? nil : .sending)
        if let intentState, !inFlight.isEmpty {
            followInFlight(inFlight, state: intentState, window: inFlightWindow, interval: inFlightPollInterval)
        }
    }

    /// How long a `submitting` send found at start is followed before it counts as uncertain: a
    /// sender's answer takes at most this long (the Mac service call's own limit is 300 s).
    public nonisolated static let inFlightWindow: TimeInterval = 300

    /// How long a Send waits for Undo before it goes out, and how long "Sent" then stays up.
    public nonisolated static let undoWindow: Duration = .seconds(5)
    /// `undoWindow` in whole seconds, for the copy ("Sending in 5s").
    public nonisolated static var undoWindowSeconds: Int { Int(undoWindow.components.seconds) }

    nonisolated static func mayStillBeSending(_ intent: DirectSendIntent, now: Date, window: TimeInterval) -> Bool {
        guard intent.state == .submitting, let updatedAt = intent.updatedAt else { return false }
        return now.timeIntervalSince(updatedAt) < window
    }

    /// Reads each in-flight send found at start until it settles, then shows the outcome: sent,
    /// uncertain (it said so, or it stayed `submitting` past the window), or nothing when its
    /// intent was released (refused before anything went; the draft is still in Drafts).
    private func followInFlight(_ intents: [DirectSendIntent], state: @escaping @Sendable (DirectSendIntent) -> DirectSendState?,
                                window: TimeInterval, interval: Duration) {
        deliveryTask = Task.detached { [weak self, sleep, now] in
            var pending = intents
            var sent = 0
            var uncertain: [DirectSendIntent] = []
            while !pending.isEmpty {
                pending = pending.filter { intent in
                    switch state(intent) {
                    case .sent?:
                        sent += 1
                        return false
                    case .uncertain?:
                        uncertain.append(intent)
                        return false
                    case nil:
                        return false
                    case .submitting?, .reserved?:
                        let expired = intent.updatedAt.map { now().timeIntervalSince($0) >= window } ?? true
                        if expired { uncertain.append(intent) }
                        return !expired
                    }
                }
                guard !pending.isEmpty else { break }
                do { try await sleep(interval) } catch { return }
                guard !Task.isCancelled else { return }
            }
            guard !Task.isCancelled, let self else { return }
            await self.settleInFlight(sent: sent, uncertain: uncertain)
        }
    }

    private func settleInFlight(sent: Int, uncertain: [DirectSendIntent]) {
        deliveryTask = nil
        for intent in uncertain {
            uncertainDraftKeys.insert(Self.draftKey(id: intent.draftID, hash: intent.contentHash))
        }
        // Only the follow's own "Sending…" is replaced; an uncertain send shown meanwhile stays.
        guard snackbarState == .sending else { return }
        if !uncertain.isEmpty {
            snackbarState = .uncertain
        } else if sent > 0 {
            snackbarState = .sent
            scheduleSentConfirmationClear()
        } else {
            snackbarState = nil
        }
    }

    /// Going away with a Send & Done armed (its window closed) takes that Done back, so it is
    /// never held for ever.
    isolated deinit {
        deliveryTask?.cancel()
        confirmationClearTask?.cancel()
        directJobFollowUp?.cancel()
        if let jobsChangedObservation { jobsChangedObservation.center.removeObserver(jobsChangedObservation.token) }
        doneGate?.resolve(sent: false)
    }

    public var isSendPending: Bool {
        Self.isSendPending(snackbarState)
    }

    /// Send & Done: schedules the send and shows `doneTarget` Done at once, held until the
    /// send ends. Without a target it is a plain send.
    @discardableResult
    public func schedule(
        draft: Draft, restoring snapshot: ComposerRestoreSnapshot, doneTarget: SendAndDoneTarget?
    ) -> Bool {
        guard schedule(draft: draft, restoring: snapshot) else { return false }
        armDone(doneTarget, accountID: draft.accountID)
        return true
    }

    /// Send Separately with Send & Done: the Done commits once the whole batch went out.
    @discardableResult
    public func schedule(
        drafts: [Draft], restoring snapshot: ComposerRestoreSnapshot, doneTarget: SendAndDoneTarget?
    ) -> Bool {
        guard schedule(drafts: drafts, restoring: snapshot), let accountID = drafts.first?.accountID else { return false }
        armDone(doneTarget, accountID: accountID)
        return true
    }

    private func armDone(_ target: SendAndDoneTarget?, accountID: AccountID) {
        guard let target, isSendPending else { return }
        let gate = SendAndDoneGate()
        doneGate = gate
        if let arming = sendAndDone { gate.coreEnd = { await arming.end(of: target.armID) } }
        // The window shows it Done first, and so says what the Done takes (`gate.reach`) before anything is armed.
        onSendAndDone?(target, gate)
        // A send handed to a job: the core holds the Done with the job from now, so it is made even if the app goes
        // away. The core tells the job's route.
        var jobArm: Task<Void, Never>?
        if let arming = sendAndDone, let send = nodeSend {
            jobArm = Task {
                switch await send.handOff.value {
                case let .handedOff(job), let .uncertain(job):
                    _ = await arming.arm(target, accountID: job.accountID, jobIDs: [job.jobID], reach: gate.reach)
                case .notTaken:
                    break
                }
            }
        }
        doneArm = (target, accountID, jobArm)
    }

    private func settleDoneAfterSend() {
        guard let gate = doneGate else { return }
        switch snackbarState {
        case .pending, .sending:
            return
        case .sent, .queuedForSyncNode, .undoTooLate, .sendingLater, .sentLate:
            doneGate = nil
            let arm = doneArm
            doneArm = nil
            guard let arm, let arming = sendAndDone else { return gate.resolve(sent: true) }
            // The send went (or a scheduler holds it): told after the job's arm, never before it, so the core always
            // knows the job first. An arm that holds the job keeps waiting for it (a later arm never drops a send);
            // one that never reached the core is made now.
            Task {
                await arm.jobArm?.value
                _ = await arming.arm(arm.target, accountID: arm.accountID, jobIDs: [], reach: gate.reach)
                gate.resolve(sent: true)
            }
        case .none, .uncertain, .failed, .undoUnconfirmed:
            doneGate = nil
            doneArm = nil
            gate.resolve(sent: false)
        }
    }

    public var hasUncertainSend: Bool {
        if case .uncertain = snackbarState { return true }
        return false
    }

    private nonisolated static func draftKey(id: DraftID, hash: String) -> String {
        "\(id.rawValue):\(hash)"
    }

    /// Publishes `isSendPending` whenever it changes, starting with the current
    /// value. Releasing the coordinator while a send is pending cancels that
    /// delivery, so owners observe this to keep it alive until it settles.
    public var sendPendingPublisher: AnyPublisher<Bool, Never> {
        $snackbarState.map(Self.isSendPending).removeDuplicates().eraseToAnyPublisher()
    }

    /// The session's undo ledger: a pending send is a host kind on it, open until the send leaves (its deadline), so
    /// ⌘Z undoes it when it is the newest entry. `undoPendingSend` is what that Undo does (the snackbar's Undo: the
    /// composer comes back). The session sets both.
    weak var undoLedger: UndoLedger?
    var undoPendingSend: @MainActor () async -> Void = {}
    private var pendingUndo: (entryID: String, deadline: Date)?

    /// Registers the pending send on the ledger, and ends its entry once it is no longer pending.
    private func followPendingUndo() {
        guard case let .pending(_, deadline) = snackbarState else {
            undoLedger?.endHost(pendingUndo?.entryID)
            pendingUndo = nil
            return
        }
        guard pendingUndo?.deadline != deadline else { return }
        undoLedger?.endHost(pendingUndo?.entryID)
        pendingUndo = nil
        guard let undoLedger else { return }
        let entryID = undoLedger.registerHost(
            UndoLedger.HostAction(kind: .undoSend, expiresAt: deadline) { [weak self] in
                guard let self, case .pending = self.snackbarState else { return false }
                await self.undoPendingSend()
                return true
            },
            title: "Sending"
        )
        pendingUndo = (entryID, deadline)
    }

    private nonisolated static func isSendPending(_ state: UndoSendSnackbarState?) -> Bool {
        switch state {
        case .pending, .sending:
            true
        case .none, .sent, .queuedForSyncNode, .uncertain, .failed, .undoTooLate, .undoUnconfirmed, .sendingLater, .sentLate:
            false
        }
    }

    @discardableResult
    public func schedule(draft: Draft, restoring snapshot: ComposerRestoreSnapshot) -> Bool {
        if uncertainDraftKeys.contains(Self.draftKey(id: draft.id, hash: draft.contentHash)) {
            batchSummary = nil
            snackbarState = .uncertain
            return false
        }
        guard !isSendPending else {
            return false
        }
        confirmationClearTask?.cancel()
        batchSend = nil
        batchSummary = nil
        let deadline = now().addingTimeInterval(delay.timeInterval)
        snackbarState = .pending(snapshot: snapshot, deadline: deadline)
        let scheduledSource = sourceAtSchedule(draft)
        if let nodeHandoff, nodeHandoff.takesSend(of: draft) {
            scheduleOnNode(draft, restoring: snapshot, deadline: deadline, handoff: nodeHandoff, scheduledSource: scheduledSource)
            return true
        }
        if let direct = directHandoff(for: draft, scheduledSource: scheduledSource) {
            scheduleOnNode(draft, restoring: snapshot, deadline: deadline, handoff: direct, scheduledSource: scheduledSource)
            return true
        }
        nodeSend = nil

        deliveryTask = Task.detached { [weak self, delay, sleep] in
            do {
                try await sleep(delay)
            } catch {
                return
            }
            guard !Task.isCancelled, let self else {
                return
            }
            guard await self.beginDelivery() else {
                return
            }
            await self.deliverInApp(draft, restoring: snapshot, scheduledSource: scheduledSource)
        }
        return true
    }

    /// Sends `draft` at once, with no Undo window and no snackbar, through the same account
    /// checks and sender as Send: Unsubscribe's email, which goes out only after its own
    /// confirmation.
    public func sendNow(_ draft: Draft) async throws -> DirectComposerSendResult {
        let scheduledSource = sourceAtSchedule(draft)
        try validateBeforeSend(draft, scheduledSource)
        return try await sender.send(draft: draft)
    }

    /// Sends `draft` from this app once its account still checks out, and shows how it went.
    private nonisolated func deliverInApp(_ draft: Draft, restoring snapshot: ComposerRestoreSnapshot,
                                          scheduledSource: Int64?) async {
        do {
            try validateBeforeSend(draft, scheduledSource)
            let result = try await sender.send(draft: draft)
            guard !Task.isCancelled else {
                return
            }
            await recordSuccessfulDelivery(queued: result.isQueuedForSyncNode, draft: draft)
        } catch {
            guard !Task.isCancelled else {
                return
            }
            await recordFailedDelivery(snapshot, draft: draft, error: error)
        }
    }

    // MARK: Sending on the Sync Node

    /// Hands the draft to the Node now, due just after the window ends: from here the Node
    /// sends it even if this app closes or is suspended. When the window ends here, the
    /// snackbar follows the Node's job; a hand-off the Node didn't take is sent by the app as
    /// before.
    private func scheduleOnNode(_ draft: Draft, restoring snapshot: ComposerRestoreSnapshot, deadline: Date,
                                handoff: any UndoSendNodeHandoff, scheduledSource: Int64?) {
        let dueAt = handoff is DirectJobHandoff ? Self.directDueAt(deadline) : Self.nodeDueAt(deadline)
        let handOff = Task { await handoff.handOff(draft, dueAt: dueAt) }
        let send = NodeSend(draft: draft, snapshot: snapshot, handoff: handoff, handOff: handOff)
        nodeSend = send
        deliveryTask = Task.detached { [weak self, delay, sleep] in
            do {
                try await sleep(delay)
            } catch {
                return
            }
            guard !Task.isCancelled, let self else {
                return
            }
            await self.finishNodeWindow(send, scheduledSource: scheduledSource)
        }
    }

    /// The Node keeps whole seconds and runs a due job up to a tick later; this device's clock
    /// may also be a little ahead of the Node's. So the job is due a margin after the window,
    /// rounded up, never inside it: an Undo tapped in the window reaches the Node in time.
    nonisolated static let nodeDueMargin: TimeInterval = 2

    nonisolated static func nodeDueAt(_ deadline: Date) -> Date {
        Date(timeIntervalSince1970: (deadline.timeIntervalSince1970 + nodeDueMargin).rounded(.up))
    }

    /// A Direct job runs in this device's core, on this device's clock: due a moment after the window, so an Undo
    /// tapped as the countdown ends still reaches it before a claim.
    nonisolated static let directDueMargin: TimeInterval = 1

    nonisolated static func directDueAt(_ deadline: Date) -> Date {
        deadline.addingTimeInterval(directDueMargin)
    }

    /// The Direct job path for `draft`, when the device's core sends for its account: the generation is the one
    /// read at Send (the runtime's `sourceAtSchedule`, or the core's when the runtime has none).
    private func directHandoff(for draft: Draft, scheduledSource: Int64?) -> DirectJobHandoff? {
        guard let directJobs, let current = directJobs.directSource(of: draft) else { return nil }
        return DirectJobHandoff(jobs: directJobs, generation: scheduledSource ?? current)
    }

    private func finishNodeWindow(_ send: NodeSend, scheduledSource: Int64?) async {
        guard nodeSend === send, !send.undoing, beginDelivery() else {
            return
        }
        let job: UndoSendNodeJob
        let handedOff: Bool
        switch await send.handOff.value {
        case .notTaken:
            nodeSend = nil
            await deliverInApp(send.draft, restoring: send.snapshot, scheduledSource: scheduledSource)
            return
        case let .handedOff(handed):
            (job, handedOff) = (handed, true)
        case let .uncertain(handed):
            (job, handedOff) = (handed, false)
        }
        // As for a send from the app: a From account removed, or whose source changed since
        // Send, doesn't send. The Node's job is taken back, like an Undo. A Direct job's core checks
        // the source itself, in the claim's transaction (`sourceChanged`).
        if !(send.handoff is DirectJobHandoff) {
            do {
                try validateBeforeSend(send.draft, scheduledSource)
            } catch {
                await withdraw(send, job: job)
                return
            }
        }
        settle(send, job: job, state: await follow(job, through: send.handoff), handedOff: handedOff)
    }

    /// Cancels the job of a send that must not go. Not sent: the draft comes back (Open Draft).
    /// Already going: its outcome is shown.
    private func withdraw(_ send: NodeSend, job: UndoSendNodeJob) async {
        switch await send.handoff.cancel(job) {
        case .cancelled, .notSent:
            guard nodeSend === send else { return }
            nodeSend = nil
            deliveryTask = nil
            snackbarState = .failed(snapshot: send.snapshot)
        case .mayHaveBeenSent, .unknown:
            guard nodeSend === send else { return }
            nodeSend = nil
            deliveryTask = nil
            markUncertain(send.draft)
        case .alreadySending:
            settle(send, job: job, state: await follow(job, through: send.handoff), handedOff: true)
        }
    }

    /// The job's state, read until it ends or `nodeOutcomePolls` reads have been made.
    private func follow(_ job: UndoSendNodeJob, through handoff: any UndoSendNodeHandoff) async -> UndoSendNodeState {
        var state = UndoSendNodeState.unknown
        for poll in 0..<nodeOutcomePolls {
            if poll > 0 {
                do {
                    try await sleep(nodeOutcomeInterval)
                } catch {
                    return state
                }
            }
            state = await handoff.state(of: job)
            switch state {
            case .sent, .notSent, .uncertain:
                return state
            case .waiting, .unknown:
                continue
            }
        }
        return state
    }

    /// Shows how a job the window's end followed went. One still waiting on the Node is
    /// queued there; one this app can't see is queued only if the Node surely took it. Only a
    /// job the Node finished counts as delivered (its reminder is set then); a queued one's
    /// reminder is set by Scheduled's reconcile once the Node lists it done.
    private func settle(_ send: NodeSend, job: UndoSendNodeJob, state: UndoSendNodeState, handedOff: Bool) {
        guard nodeSend === send else {
            return
        }
        nodeSend = nil
        deliveryTask = nil
        let direct = send.handoff as? DirectJobHandoff
        switch state {
        case .sent:
            recordNodeDelivery(send, job: job, as: .sent)
        case .waiting where direct != nil:
            // Still in the core (a send that didn't reach the server waits to try again): its end shows later.
            didSend(send.draft)
            awaitDirectJob(job, draft: send.draft, snapshot: send.snapshot, announcesSent: true)
            snackbarState = .sendingLater
            scheduleSentConfirmationClear()
        case .waiting:
            recordNodeQueued(send)
        case .unknown where handedOff && direct == nil:
            recordNodeQueued(send)
        case .notSent:
            let failure = direct?.failure(of: job)
            snackbarState = .failed(snapshot: send.snapshot, reason: failure?.reason, draftSaved: failure?.keepsDraft ?? true)
        case .uncertain, .unknown:
            markUncertain(send.draft)
        }
    }

    private func recordNodeDelivery(_ send: NodeSend, job: UndoSendNodeJob, as state: UndoSendSnackbarState) {
        didSend(send.draft)
        if !job.setsReminder {
            onDelivered?(send.draft)
        }
        snackbarState = state
        scheduleSentConfirmationClear()
    }

    private func recordNodeQueued(_ send: NodeSend) {
        didSend(send.draft)
        snackbarState = .queuedForSyncNode
        scheduleSentConfirmationClear()
    }

    private func markUncertain(_ draft: Draft) {
        uncertainDraftKeys.insert(Self.draftKey(id: draft.id, hash: draft.contentHash))
        snackbarState = .uncertain
    }

    /// Undo, whichever way the send goes. One the app holds is undone at once
    /// (`undoLatestSend`). One handed to the Sync Node is cancelled there first: the composer
    /// comes back only once the Node confirms the message won't go. If the Node had already
    /// begun sending, the outcome is exactly one of the two, and the snackbar says which:
    /// sent ("too late to undo"), or not sent (the composer comes back). A job that already
    /// failed in a way that may have sent it is uncertain. Nil when nothing was undone.
    public func undo() async -> ComposerRestoreSnapshot? {
        if let batch = batchSend {
            return await undoBatch(batch)
        }
        guard let send = nodeSend else {
            return undoLatestSend()
        }
        guard case let .pending(_, deadline) = snackbarState, now() < deadline, !send.undoing else {
            return nil
        }
        send.undoing = true
        deliveryTask?.cancel()
        deliveryTask = nil
        let job: UndoSendNodeJob
        switch await send.handOff.value {
        case .notTaken:
            return undone(send)
        case let .handedOff(handed), let .uncertain(handed):
            job = handed
        }
        switch await send.handoff.cancel(job) {
        case .cancelled, .notSent:
            return undone(send)
        case .mayHaveBeenSent:
            guard nodeSend === send else { return nil }
            nodeSend = nil
            markUncertain(send.draft)
            followAfterUndo(job, draft: send.draft, snapshot: send.snapshot, through: send.handoff)
            return nil
        case .unknown where send.handoff is DirectJobHandoff:
            // The device's core didn't answer (the Mac service unreachable): the job may still send. It's followed
            // to its end, which replaces "uncertain".
            guard nodeSend === send else { return nil }
            nodeSend = nil
            markUncertain(send.draft)
            followAfterUndo(job, draft: send.draft, snapshot: send.snapshot, through: send.handoff)
            return nil
        case .unknown:
            nodeSend = nil
            snackbarState = .undoUnconfirmed
            scheduleSentConfirmationClear()
            return nil
        case .alreadySending:
            snackbarState = .sending
            let state = await follow(job, through: send.handoff)
            guard nodeSend === send else {
                return nil
            }
            switch state {
            case .notSent:
                return undone(send)
            case .sent:
                nodeSend = nil
                recordNodeDelivery(send, job: job, as: .undoTooLate)
            case .waiting where send.handoff is DirectJobHandoff:
                // A Direct send that didn't reach the server waits in the core to try again: unclaimed, it
                // cancels now; else it is uncertain.
                if case .cancelled = await send.handoff.cancel(job) { return undone(send) }
                guard nodeSend === send else { return nil }
                nodeSend = nil
                markUncertain(send.draft)
                followAfterUndo(job, draft: send.draft, snapshot: send.snapshot, through: send.handoff)
            case .waiting, .uncertain, .unknown:
                nodeSend = nil
                markUncertain(send.draft)
            }
            return nil
        }
    }

    private func undone(_ send: NodeSend) -> ComposerRestoreSnapshot? {
        guard nodeSend === send else {
            return nil
        }
        nodeSend = nil
        confirmationClearTask?.cancel()
        confirmationClearTask = nil
        snackbarState = nil
        return send.snapshot
    }

    /// Undo for a send this app holds. A send handed to the Sync Node is undone only through
    /// `undo()`, which cancels it there first.
    public func undoLatestSend() -> ComposerRestoreSnapshot? {
        guard nodeSend == nil, batchSend?.hasNodeEntries != true,
              case let .pending(snapshot, deadline) = snackbarState, now() < deadline else {
            return nil
        }
        batchSend = nil
        deliveryTask?.cancel()
        deliveryTask = nil
        confirmationClearTask?.cancel()
        confirmationClearTask = nil
        snackbarState = nil
        return snapshot
    }

    /// True while a delivery failure waits for the user to reopen its draft
    /// or dismiss it.
    public var hasFailedSend: Bool {
        if case .failed = snackbarState { return true }
        return false
    }

    /// Acknowledges a delivery failure without reopening its draft.
    public func dismissFailedSend() {
        guard hasFailedSend else { return }
        snackbarState = nil
    }

    public func restoreFailedSend() -> ComposerRestoreSnapshot? {
        guard case let .failed(snapshot, _, _) = snackbarState else {
            return nil
        }
        snackbarState = nil
        return snapshot
    }

    public static func preview(state: UndoSendSnackbarState, batch: UndoSendBatchSummary? = nil) -> UndoSendCoordinator {
        let coordinator = UndoSendCoordinator(sender: UnconfiguredDirectComposerSender())
        coordinator.snackbarState = state
        coordinator.batchSummary = batch
        return coordinator
    }

    private func scheduleSentConfirmationClear() {
        confirmationClearTask?.cancel()
        confirmationClearTask = Task.detached { [weak self, delay, sleep] in
            do {
                try await sleep(delay)
            } catch {
                return
            }
            guard !Task.isCancelled, let self else {
                return
            }
            await self.clearSentConfirmation()
        }
    }

    private func beginDelivery() -> Bool {
        guard case .pending = snackbarState else {
            return false
        }
        snackbarState = .sending
        return true
    }

    private func recordSuccessfulDelivery(queued: Bool, draft: Draft) {
        guard !Task.isCancelled else {
            return
        }
        didSend(draft)
        onDelivered?(draft)
        deliveryTask = nil
        snackbarState = queued ? .queuedForSyncNode : .sent
        scheduleSentConfirmationClear()
    }

    private func recordFailedDelivery(_ snapshot: ComposerRestoreSnapshot, draft: Draft, error: Error) {
        guard !Task.isCancelled else {
            return
        }
        deliveryTask = nil
        if Self.leavesDeliveryUncertain(error) {
            markUncertain(draft)
        } else {
            snackbarState = .failed(snapshot: snapshot, reason: Self.failureReason(error))
        }
    }

    /// The words for a refusal the Sync Node gave a reason for (a hosted Node's sending cap);
    /// nil for any other failure, which keeps the snackbar's own text.
    nonisolated static func failureReason(_ error: Error) -> String? {
        guard case let .validationFailed(message)? = error as? PlainpostError,
              message == PlainpostSyncCopy.sendingLimitMessage(reason: PlainpostSyncCopy.sendingLimitReason, context: .sending)
                || MailActionRefusal(message: message) == .microsoftSMTPDisabledMessageTooLarge
        else { return nil }
        return message
    }

    /// Whether a failed send may still have gone out: it is never offered again blindly.
    nonisolated static func leavesDeliveryUncertain(_ error: Error) -> Bool {
        if case DirectSendIntentError.alreadySubmitted(.uncertain) = error { return true }
        if case DirectSendIntentError.alreadySubmitted(.submitting) = error { return true }
        return (error as? SMTPClientError) == .deliveryUncertain || error is PostSMTPPersistenceError
    }

    private func clearSentConfirmation() {
        guard !Task.isCancelled,
              [.sent, .queuedForSyncNode, .undoTooLate, .undoUnconfirmed, .sendingLater, .sentLate].contains(snackbarState) else {
            return
        }
        confirmationClearTask = nil
        snackbarState = nil
    }
}

// MARK: Direct jobs (P6-j2)

/// A Direct Undo Send job, through the hand-off machinery the Sync Node's sends use: `handOff` schedules it in
/// the device's core at the generation captured at Send; `state` reads it, keeping why it failed for the snackbar.
@MainActor
final class DirectJobHandoff: UndoSendNodeHandoff {
    let jobs: any UndoSendDirectJobs
    let generation: Int64
    private var failures: [String: UndoSendDirectJobFailure] = [:]

    init(jobs: any UndoSendDirectJobs, generation: Int64) {
        self.jobs = jobs
        self.generation = generation
    }

    func takesSend(of draft: Draft) -> Bool { true }

    func handOff(_ draft: Draft, dueAt: Date) async -> UndoSendNodeHandoffResult {
        await jobs.schedule(draft, dueAt: dueAt, sourceGeneration: generation)
    }

    func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel {
        await jobs.cancel(job)
    }

    func state(of job: UndoSendNodeJob) async -> UndoSendNodeState {
        let outcome = await jobs.outcome(of: job)
        if case let .notSent(failure) = outcome { failures[job.jobID] = failure }
        return Self.state(outcome)
    }

    /// Why `job` ended unsent, once `state(of:)` read it so.
    func failure(of job: UndoSendNodeJob) -> UndoSendDirectJobFailure? { failures[job.jobID] }

    nonisolated static func state(_ outcome: UndoSendDirectJobOutcome) -> UndoSendNodeState {
        switch outcome {
        case .waiting: .waiting
        case .sent: .sent
        case .notSent: .notSent
        case .uncertain: .uncertain
        case .unknown: .unknown
        // Not read this time: as one still waiting, read again (`follow`, then `checkAwaitedDirectJobs`).
        case .unreadable: .waiting
        }
    }
}

extension UndoSendCoordinator {
    /// A Direct job whose end is still to show.
    struct AwaitedDirectJob {
        let job: UndoSendNodeJob
        let draft: Draft
        let snapshot: ComposerRestoreSnapshot
        /// This run's own send (shown as "Sending later"): its going out is shown too. An earlier run's job
        /// shows only a failure, an uncertain end, or a late send.
        let announcesSent: Bool
        /// The user tried to undo it and Undo ended uncertain: its going out shows as "Too late to undo. Sent.",
        /// never a plain "Sent".
        var undoTried = false
    }

    /// A local job was reported late or failed (`CoreChangeSignal.jobsChanged`, both apps): re-reads the jobs
    /// still to show.
    public func jobsChanged() {
        Task { await checkAwaitedDirectJobs() }
    }

    /// Calls `jobsChanged()` on each `CoreChangeSignal.jobsChanged` posted to `center` (the Mac service's
    /// distributed one, the iPhone's own), for as long as this coordinator lives.
    public func observeJobsChanged(on center: NotificationCenter) {
        if let jobsChangedObservation { jobsChangedObservation.center.removeObserver(jobsChangedObservation.token) }
        let token = center.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] note in
            guard CoreChangeSignal.event(from: note) == .jobsChanged else { return }
            Task { @MainActor in self?.jobsChanged() }
        }
        jobsChangedObservation = (center, token)
    }

    /// Reads the awaited jobs again when a change names one of their drafts (a Direct send's draft leaves Drafts
    /// in the transaction that records it sent, `draftDeleted`), or reloads the mailbox without naming what changed.
    /// `monitor` is this coordinator's own store-change observer, kept for as long as it lives.
    func observeDraftChanges(_ monitor: MailStoreChangeMonitor) {
        let subscription = monitor.changes.sink { [weak self] changes in self?.draftsChanged(changes) }
        draftChanges = (monitor, subscription)
    }

    private func draftsChanged(_ changes: MailChangeSet) {
        guard !awaitedDirectJobs.isEmpty else { return }
        let drafts = Set(awaitedDirectJobs.values.map(\.draft.id))
        guard changes.reloads(.mailbox) || !changes.draftIDs.isDisjoint(with: drafts) else { return }
        Task {
            guard await checkAwaitedDirectJobs() else { return }
            // The draft left as the core recorded the send; it marks the job done a moment later.
            followUpDirectJobs(after: Self.sentToDoneGrace)
        }
    }

    /// How long after its draft leaves a sent job is read once more, if it still read as waiting.
    static let sentToDoneGrace: Duration = .seconds(1)

    private func followUpDirectJobs(after wait: Duration) {
        directJobFollowUp?.cancel()
        directJobFollowUp = Task { [weak self, sleep] in
            do { try await sleep(wait) } catch { return }
            guard !Task.isCancelled, let self else { return }
            self.directJobFollowUp = nil
            await self.checkAwaitedDirectJobs()
        }
    }

    func awaitDirectJob(_ job: UndoSendNodeJob, draft: Draft, snapshot: ComposerRestoreSnapshot, announcesSent: Bool,
                        undoTried: Bool = false) {
        awaitedDirectJobs[job.jobID] = AwaitedDirectJob(job: job, draft: draft, snapshot: snapshot,
                                                        announcesSent: announcesSent, undoTried: undoTried)
    }

    /// A Direct job whose Undo ended uncertain (the cancel unanswered, or the job already running) is followed:
    /// a later failure brings the draft back, a send shows as too late to undo. Its end replaces the "uncertain"
    /// it caused. Call once that "uncertain" shows. A Sync Node's job isn't followed here.
    func followAfterUndo(_ job: UndoSendNodeJob, draft: Draft, snapshot: ComposerRestoreSnapshot,
                         through handoff: any UndoSendNodeHandoff) {
        guard handoff is DirectJobHandoff, directJobs != nil else { return }
        if snackbarState == .uncertain { undoUncertainJobs.insert(job.jobID) }
        awaitDirectJob(job, draft: draft, snapshot: snapshot, announcesSent: false, undoTried: true)
    }

    /// The Undo Send jobs an earlier run left unfinished (the app quit during a window, or the iPhone hadn't run
    /// them yet): the core sends them; this run shows how they end.
    func adoptUnfinishedDirectJobs() {
        guard let directJobs else { return }
        for (job, draft) in directJobs.unfinishedJobs() where awaitedDirectJobs[job.jobID] == nil {
            // A job whose draft is gone already sent (or its draft was deleted): nothing to reopen.
            guard let draft else { continue }
            awaitDirectJob(job, draft: draft, snapshot: ComposerRestoreSnapshot(savedDraft: draft, sourceMessageID: nil),
                           announcesSent: false)
        }
        if !awaitedDirectJobs.isEmpty { jobsChanged() }
    }

    /// Reads each awaited job and shows the first one that ended, unless a send is on screen (pending, or an
    /// outcome the user hasn't seen): those wait for the next read. True while any job is still awaited.
    @discardableResult
    func checkAwaitedDirectJobs() async -> Bool {
        guard let directJobs else {
            awaitedDirectJobs = [:]
            directJobFollowUp?.cancel()
            directJobFollowUp = nil
            return false
        }
        var unreadable = false
        for awaited in awaitedDirectJobs.values.sorted(by: { $0.job.jobID < $1.job.jobID }) {
            guard mayShowEnd(of: awaited) else { continue }
            let outcome = await directJobs.outcome(of: awaited.job)
            guard awaitedDirectJobs[awaited.job.jobID] != nil, mayShowEnd(of: awaited) else { continue }
            switch outcome {
            case .waiting:
                continue
            case .unreadable:
                // Not read this time (the Mac service unreachable): kept, and read again a little later.
                unreadable = true
            case .sent where awaited.undoTried:
                awaitedDirectJobs[awaited.job.jobID] = nil
                uncertainDraftKeys.remove(Self.draftKey(id: awaited.draft.id, hash: awaited.draft.contentHash))
                didSend(awaited.draft)
                onDelivered?(awaited.draft)
                batchSummary = nil
                snackbarState = .undoTooLate
                scheduleSentConfirmationClear()
            case let .sent(late):
                awaitedDirectJobs[awaited.job.jobID] = nil
                if awaited.announcesSent { onDelivered?(awaited.draft) }
                if late || awaited.announcesSent {
                    snackbarState = late ? .sentLate : .sent
                    scheduleSentConfirmationClear()
                }
            case let .notSent(failure):
                awaitedDirectJobs[awaited.job.jobID] = nil
                // Surely not sent: the draft may be sent again.
                uncertainDraftKeys.remove(Self.draftKey(id: awaited.draft.id, hash: awaited.draft.contentHash))
                batchSummary = nil
                snackbarState = .failed(snapshot: awaited.snapshot, reason: failure.reason, draftSaved: failure.keepsDraft)
            case .uncertain:
                awaitedDirectJobs[awaited.job.jobID] = nil
                batchSummary = nil
                markUncertain(awaited.draft)
            case .unknown:
                // Gone from the core (trimmed, or its account removed): nothing to tell.
                awaitedDirectJobs[awaited.job.jobID] = nil
            }
        }
        if awaitedDirectJobs.isEmpty {
            directJobFollowUp?.cancel()
            directJobFollowUp = nil
            return false
        }
        if unreadable { followUpDirectJobs(after: directJobRetryInterval) }
        return true
    }

    /// Whether `awaited`'s end may show now: nothing else is on screen (a pending send, an outcome the user
    /// hasn't seen), or the "uncertain" its own Undo left.
    private func mayShowEnd(of awaited: AwaitedDirectJob) -> Bool {
        switch snackbarState {
        case nil, .sendingLater?, .sentLate?: true
        case .uncertain?: undoUncertainJobs.contains(awaited.job.jobID)
        default: false
        }
    }
}

/// Counts for a Send Separately batch's snackbar. `sent` counts every message that went out or
/// was taken by the Sync Node (`queued` of them are still waiting there); `notSent` the ones
/// that came back as a draft (failed, or undone); `uncertain` the ones that may have gone;
/// `tooLate` the ones an Undo reached after they were sent; `unconfirmed` the ones an Undo
/// couldn't reach the Node for.
public struct UndoSendBatchSummary: Equatable, Sendable {
    public let total: Int
    public let sent: Int
    public let queued: Int
    public let notSent: Int
    public let uncertain: Int
    public let tooLate: Int
    public let unconfirmed: Int
    /// Direct sends still waiting in the device's core after the window (P6-j2).
    public let later: Int

    public init(total: Int, sent: Int = 0, queued: Int = 0, notSent: Int = 0, uncertain: Int = 0,
                tooLate: Int = 0, unconfirmed: Int = 0, later: Int = 0) {
        self.later = later
        self.total = total
        self.sent = sent
        self.queued = queued
        self.notSent = notSent
        self.uncertain = uncertain
        self.tooLate = tooLate
        self.unconfirmed = unconfirmed
    }
}

public extension UndoSendBatchSummary {
    /// "4 messages", "1 message".
    static func messages(_ count: Int) -> String { count == 1 ? "1 message" : "\(count) messages" }

    /// The snackbar's text for `state` while it shows this batch. Nil for a pending state (its
    /// countdown is `UndoSendPendingPresentation`'s) and for states the batch doesn't change.
    func message(for state: UndoSendSnackbarState) -> String? {
        switch state {
        case .pending:
            return nil
        case .sending:
            return "Sending \(Self.messages(total))…"
        case .sent:
            return "Sent \(Self.messages(total))"
        case .queuedForSyncNode:
            let sentNow = sent - queued
            return sentNow > 0
                ? "\(sentNow) of \(total) sent. \(queued) queued for \(NodeWording.current.productName)"
                : "\(Self.messages(total)) queued for \(NodeWording.current.productName)"
        case .failed:
            let reached = sent == 0 ? "None of \(total) sent." : "\(sent) of \(total) sent."
            let missed = notSent == 1 ? "1 wasn’t" : "\(notSent) weren’t"
            let unsure = uncertain > 0 ? " \(uncertain) may have gone: check Sent mail." : ""
            return "\(reached) \(missed).\(unsure)"
        case .uncertain:
            let reached = sent > 0 ? "\(sent) of \(total) sent. " : ""
            let unsure = uncertain == 1 ? "1 may have gone" : "\(uncertain) may have gone"
            return "\(reached)\(unsure): check Sent mail before sending again."
        case .undoTooLate:
            return tooLate >= total
                ? "Too late to undo. All \(total) were sent."
                : "Too late to undo \(tooLate) of \(total): \(tooLate == 1 ? "it was" : "they were") sent."
        case .undoUnconfirmed:
            return "Couldn’t undo \(unconfirmed) of \(total): \(NodeWording.current.yourName) didn’t answer. "
                + "\(unconfirmed == 1 ? "It" : "They") may still send. Check Scheduled."
        case .sendingLater:
            let reached = sent > 0 ? "\(sent) of \(total) sent. " : ""
            return "\(reached)\(later == 1 ? "1 isn’t" : "\(later) aren’t") sent yet. Plainpost will keep trying."
        case .sentLate:
            return nil
        }
    }
}

// MARK: Send Separately: several drafts behind one Undo window

/// A batch has one Undo window, one snackbar and one restore snapshot (the original message,
/// all its recipients, `fanOutDraftIDs` naming the extra drafts). Each draft keeps its own
/// duplicate-send guard (`uncertainDraftKeys`) and its own path: handed to the Sync Node at
/// once when the Node takes it, else sent by the app when the window ends. Drafts deliver one
/// after another, in order.
///
/// How the outcomes combine into one snackbar, most pressing first:
/// 1. any draft not sent (failed, nothing went) → `.failed` with a snapshot addressed to those
///    recipients only, so Open Draft never mails anyone twice;
/// 2. else any draft whose delivery is uncertain → `.uncertain`;
/// 3. else any still queued on the Sync Node → `.queuedForSyncNode`;
/// 4. else `.sent`.
/// `batchSummary` carries the counts ("2 of 4 sent").
///
/// An Undo cancels every draft (waiting for each hand-off first). What it catches comes back
/// as the snapshot, addressed only to the recipients whose message was stopped. The rest, most
/// pressing first: any uncertain → `.uncertain`; else any the Node didn't answer for →
/// `.undoUnconfirmed`; else any already sent → `.undoTooLate`; else nothing is shown.
extension UndoSendCoordinator {
    @MainActor fileprivate final class BatchSend {
        let snapshot: ComposerRestoreSnapshot
        let entries: [BatchEntry]
        /// Undo owns the batch from here: the window's end leaves it alone.
        var undoing = false

        init(snapshot: ComposerRestoreSnapshot, entries: [BatchEntry]) {
            self.snapshot = snapshot
            self.entries = entries
        }

        /// Undo for a batch with a draft on the Node goes through `undo()`, which cancels there.
        var hasNodeEntries: Bool { entries.contains { $0.handOff != nil } }
    }

    @MainActor fileprivate final class BatchEntry {
        let index: Int
        let draft: Draft
        let scheduledSource: Int64?
        let handoff: (any UndoSendNodeHandoff)?
        let handOff: Task<UndoSendNodeHandoffResult, Never>?

        init(index: Int, draft: Draft, scheduledSource: Int64?, handoff: (any UndoSendNodeHandoff)?,
             handOff: Task<UndoSendNodeHandoffResult, Never>?) {
            self.index = index
            self.draft = draft
            self.scheduledSource = scheduledSource
            self.handoff = handoff
            self.handOff = handOff
        }
    }

    fileprivate enum BatchOutcome {
        case sent(queued: Bool)
        case notSent
        case uncertain
        /// A Direct job still waiting in the core after the window (it keeps trying).
        case later(UndoSendNodeJob)
    }

    /// Schedules `drafts` behind one Undo window: Send Separately's one message per recipient.
    /// `snapshot` is the message as composed (every recipient), with `fanOutDraftIDs` naming
    /// drafts 2..N. One draft is an ordinary send. False when nothing was scheduled: a send is
    /// already pending, or a draft's earlier send is uncertain (the snackbar says so).
    @discardableResult
    public func schedule(drafts: [Draft], restoring snapshot: ComposerRestoreSnapshot) -> Bool {
        guard drafts.count > 1 else {
            return drafts.first.map { schedule(draft: $0, restoring: snapshot) } ?? false
        }
        if drafts.contains(where: { uncertainDraftKeys.contains(Self.draftKey(id: $0.id, hash: $0.contentHash)) }) {
            batchSummary = nil
            snackbarState = .uncertain
            return false
        }
        guard !isSendPending else {
            return false
        }
        confirmationClearTask?.cancel()
        nodeSend = nil
        let deadline = now().addingTimeInterval(delay.timeInterval)
        batchSummary = UndoSendBatchSummary(total: drafts.count)
        snackbarState = .pending(snapshot: snapshot, deadline: deadline)
        let dueAt = Self.nodeDueAt(deadline)
        let entries = drafts.enumerated().map { index, draft in
            let source = sourceAtSchedule(draft)
            if let nodeHandoff, nodeHandoff.takesSend(of: draft) {
                let handoff = nodeHandoff
                return BatchEntry(index: index, draft: draft, scheduledSource: source, handoff: handoff,
                                  handOff: Task { await handoff.handOff(draft, dueAt: dueAt) })
            }
            if let direct = directHandoff(for: draft, scheduledSource: source) {
                let directDueAt = Self.directDueAt(deadline)
                return BatchEntry(index: index, draft: draft, scheduledSource: source, handoff: direct,
                                  handOff: Task { await direct.handOff(draft, dueAt: directDueAt) })
            }
            return BatchEntry(index: index, draft: draft, scheduledSource: source, handoff: nil, handOff: nil)
        }
        let batch = BatchSend(snapshot: snapshot, entries: entries)
        batchSend = batch
        deliveryTask = Task.detached { [weak self, delay, sleep] in
            do {
                try await sleep(delay)
            } catch {
                return
            }
            guard !Task.isCancelled, let self else {
                return
            }
            await self.finishBatchWindow(batch)
        }
        return true
    }

    private func finishBatchWindow(_ batch: BatchSend) async {
        guard batchSend === batch, !batch.undoing, beginDelivery() else {
            return
        }
        var outcomes: [BatchOutcome] = []
        for entry in batch.entries {
            outcomes.append(await deliver(entry))
        }
        guard batchSend === batch else {
            return
        }
        batchSend = nil
        deliveryTask = nil
        show(outcomes, of: batch)
    }

    /// One draft of the batch, the way a single send goes: the Node's job followed, or sent
    /// from the app (a hand-off the Node didn't take, or an account it doesn't serve).
    private func deliver(_ entry: BatchEntry) async -> BatchOutcome {
        guard let handOff = entry.handOff, let handoff = entry.handoff else {
            return await deliverInApp(entry)
        }
        let job: UndoSendNodeJob
        let handedOff: Bool
        switch await handOff.value {
        case .notTaken:
            return await deliverInApp(entry)
        case let .handedOff(handed):
            (job, handedOff) = (handed, true)
        case let .uncertain(handed):
            (job, handedOff) = (handed, false)
        }
        do {
            // A Direct job's core checks the source itself, in the claim's transaction.
            if !(handoff is DirectJobHandoff) { try validateBeforeSend(entry.draft, entry.scheduledSource) }
        } catch {
            switch await handoff.cancel(job) {
            case .cancelled, .notSent:
                return .notSent
            case .mayHaveBeenSent, .unknown:
                return markUncertainInBatch(entry.draft)
            case .alreadySending:
                return settle(entry, job: job, state: await follow(job, through: handoff), handedOff: true)
            }
        }
        return settle(entry, job: job, state: await follow(job, through: handoff), handedOff: handedOff)
    }

    private func deliverInApp(_ entry: BatchEntry) async -> BatchOutcome {
        do {
            try validateBeforeSend(entry.draft, entry.scheduledSource)
            let result = try await sender.send(draft: entry.draft)
            didSend(entry.draft)
            onDelivered?(entry.draft)
            return .sent(queued: result.isQueuedForSyncNode)
        } catch {
            return Self.leavesDeliveryUncertain(error) ? markUncertainInBatch(entry.draft) : .notSent
        }
    }

    private func settle(_ entry: BatchEntry, job: UndoSendNodeJob, state: UndoSendNodeState,
                        handedOff: Bool) -> BatchOutcome {
        if entry.handoff is DirectJobHandoff {
            switch state {
            case .waiting:
                didSend(entry.draft)
                return .later(job)
            case .unknown:
                return markUncertainInBatch(entry.draft)
            case .sent, .notSent, .uncertain:
                break
            }
        }
        switch state {
        case .sent:
            didSend(entry.draft)
            if !job.setsReminder {
                onDelivered?(entry.draft)
            }
            return .sent(queued: false)
        case .waiting:
            didSend(entry.draft)
            return .sent(queued: true)
        case .unknown where handedOff:
            didSend(entry.draft)
            return .sent(queued: true)
        case .notSent:
            return .notSent
        case .uncertain, .unknown:
            return markUncertainInBatch(entry.draft)
        }
    }

    /// Only this draft is guarded against a blind resend; the batch's snackbar is set once
    /// every draft has an outcome.
    private func markUncertainInBatch(_ draft: Draft) -> BatchOutcome {
        uncertainDraftKeys.insert(Self.draftKey(id: draft.id, hash: draft.contentHash))
        return .uncertain
    }

    private func show(_ outcomes: [BatchOutcome], of batch: BatchSend) {
        var sent = 0, queued = 0, uncertain = 0
        var notSent: [BatchEntry] = []
        var later: [(entry: BatchEntry, job: UndoSendNodeJob)] = []
        for (entry, outcome) in zip(batch.entries, outcomes) {
            switch outcome {
            case let .sent(isQueued):
                sent += 1
                if isQueued { queued += 1 }
            case .notSent:
                notSent.append(entry)
            case .uncertain:
                uncertain += 1
            case let .later(job):
                later.append((entry, job))
            }
        }
        // Each waiting Direct job shows its own end later, reopening only its recipient's message.
        for (entry, job) in later {
            awaitDirectJob(job, draft: entry.draft, snapshot: restoreSnapshot(for: [entry], of: batch), announcesSent: true)
        }
        batchSummary = UndoSendBatchSummary(total: batch.entries.count, sent: sent, queued: queued,
                                            notSent: notSent.count, uncertain: uncertain, later: later.count)
        if !notSent.isEmpty {
            snackbarState = .failed(snapshot: restoreSnapshot(for: notSent, of: batch))
        } else if uncertain > 0 {
            snackbarState = .uncertain
        } else if !later.isEmpty {
            snackbarState = .sendingLater
            scheduleSentConfirmationClear()
        } else {
            snackbarState = queued > 0 ? .queuedForSyncNode : .sent
            scheduleSentConfirmationClear()
        }
    }

    /// Undo for a batch. One the app holds entirely is undone at once, as a single send. One
    /// with drafts on the Node cancels each there (after its hand-off ends); the snapshot that
    /// comes back is addressed only to the recipients whose message was stopped.
    private func undoBatch(_ batch: BatchSend) async -> ComposerRestoreSnapshot? {
        guard case let .pending(_, deadline) = snackbarState, now() < deadline, !batch.undoing else {
            return nil
        }
        guard batch.hasNodeEntries else {
            return undoLatestSend()
        }
        batch.undoing = true
        deliveryTask?.cancel()
        deliveryTask = nil
        var stopped: [BatchEntry] = []
        var uncertain = 0, unconfirmed = 0, tooLate = 0
        // Every cancel goes to the Node at once: one after another, a late (but in-window)
        // Undo of a long batch would reach the later jobs after their send had started.
        // Main-actor tasks, all started before any is awaited: each awaits its own hand-off
        // and the Node's answer, so the cancels are in flight together.
        let cancels = batch.entries.map { entry in Task { await Self.cancel(entry) } }
        var answers: [BatchCancelAnswer] = []
        for cancel in cancels { answers.append(await cancel.value) }
        var going: [(entry: BatchEntry, job: UndoSendNodeJob, handoff: any UndoSendNodeHandoff)] = []
        // Direct jobs whose Undo ended uncertain: followed once the batch's snackbar shows.
        var following: [(entry: BatchEntry, job: UndoSendNodeJob, handoff: any UndoSendNodeHandoff)] = []
        for (entry, answer) in zip(batch.entries, answers) {
            switch answer {
            case .stopped:
                stopped.append(entry)
            case let .mayHaveBeenSent(job):
                _ = markUncertainInBatch(entry.draft)
                uncertain += 1
                if let handoff = entry.handoff { following.append((entry, job, handoff)) }
            case let .unknown(job) where entry.handoff is DirectJobHandoff:
                // The device's core didn't answer (the Mac service unreachable): no Sync Node to blame, and
                // the job may still send, as for a single send; it's followed to its end.
                _ = markUncertainInBatch(entry.draft)
                uncertain += 1
                if let handoff = entry.handoff { following.append((entry, job, handoff)) }
            case .unknown:
                unconfirmed += 1
            case let .alreadySending(job):
                if let handoff = entry.handoff { going.append((entry, job, handoff)) }
            }
        }
        if !going.isEmpty, batchSend === batch {
            snackbarState = .sending
        }
        let follows = going.map { item in Task { await self.follow(item.job, through: item.handoff) } }
        var followed: [UndoSendNodeState] = []
        for follow in follows { followed.append(await follow.value) }
        for ((entry, job, handoff), state) in zip(going, followed) {
            switch state {
            case .notSent:
                stopped.append(entry)
            case .waiting where handoff is DirectJobHandoff:
                // A Direct send that didn't reach the server waits in the core to try again: unclaimed, it
                // cancels now (as for a single send); else it is uncertain.
                switch await handoff.cancel(job) {
                case .cancelled, .notSent:
                    stopped.append(entry)
                case .alreadySending, .mayHaveBeenSent, .unknown:
                    _ = markUncertainInBatch(entry.draft)
                    uncertain += 1
                    following.append((entry, job, handoff))
                }
            case .sent:
                didSend(entry.draft)
                if !job.setsReminder {
                    onDelivered?(entry.draft)
                }
                tooLate += 1
            case .waiting, .uncertain, .unknown:
                _ = markUncertainInBatch(entry.draft)
                uncertain += 1
            }
        }
        guard batchSend === batch else {
            return nil
        }
        batchSend = nil
        stopped.sort { $0.index < $1.index }
        let restored = stopped.isEmpty ? nil : restoreSnapshot(for: stopped, of: batch)
        confirmationClearTask?.cancel()
        confirmationClearTask = nil
        guard uncertain + unconfirmed + tooLate > 0 else {
            snackbarState = nil
            return restored
        }
        batchSummary = UndoSendBatchSummary(total: batch.entries.count, sent: tooLate, notSent: stopped.count,
                                            uncertain: uncertain, tooLate: tooLate, unconfirmed: unconfirmed)
        if uncertain > 0 {
            snackbarState = .uncertain
            for (entry, job, handoff) in following {
                followAfterUndo(job, draft: entry.draft, snapshot: restoreSnapshot(for: [entry], of: batch), through: handoff)
            }
        } else if unconfirmed > 0 {
            snackbarState = .undoUnconfirmed
            scheduleSentConfirmationClear()
        } else {
            snackbarState = .undoTooLate
            scheduleSentConfirmationClear()
        }
        return restored
    }

    fileprivate enum BatchCancelAnswer: Sendable {
        case stopped
        case mayHaveBeenSent(UndoSendNodeJob)
        case unknown(UndoSendNodeJob)
        case alreadySending(UndoSendNodeJob)
    }

    /// One entry's cancel, after its hand-off settles: a draft the Node never took is stopped
    /// here (the app hadn't sent it).
    private static func cancel(_ entry: BatchEntry) async -> BatchCancelAnswer {
        guard let handOff = entry.handOff, let handoff = entry.handoff else {
            return .stopped
        }
        let job: UndoSendNodeJob
        switch await handOff.value {
        case .notTaken:
            return .stopped
        case let .handedOff(handed), let .uncertain(handed):
            job = handed
        }
        switch await handoff.cancel(job) {
        case .cancelled, .notSent:
            return .stopped
        case .mayHaveBeenSent:
            return .mayHaveBeenSent(job)
        case .unknown:
            return .unknown(job)
        case .alreadySending:
            return .alreadySending(job)
        }
    }

    /// The message to reopen for `entries` (in batch order). Every draft: the message as
    /// composed. Some: addressed to those recipients only (each draft's To), Cc empty, and the
    /// Bcc only if the first message (the one that carried it) is among them. The first of them
    /// keeps its draft identity; the rest are discarded on restore.
    private func restoreSnapshot(for entries: [BatchEntry], of batch: BatchSend) -> ComposerRestoreSnapshot {
        guard entries.count < batch.entries.count, let first = entries.first else {
            return batch.snapshot
        }
        let original = batch.snapshot
        let carriesBcc = first.index == 0
        let others = entries.dropFirst().map(\.draft.id.rawValue)
        return ComposerRestoreSnapshot(
            to: entries.flatMap { $0.draft.displayRecipients($0.draft.to) }.joined(separator: ", "),
            cc: "",
            bcc: carriesBcc ? first.draft.displayRecipients(first.draft.bcc).joined(separator: ", ") : "",
            subject: original.subject,
            bodyMarkdown: original.bodyMarkdown,
            attachments: original.attachments,
            presentationMode: original.presentationMode,
            replyContext: original.replyContext,
            includesQuotedHistory: original.includesQuotedHistory,
            draftID: first.draft.id.rawValue,
            fromAccountID: original.fromAccountID,
            fanOutDraftIDs: others.isEmpty ? nil : others,
            // Several recipients still to reach go out one message each again, never merged
            // into one To.
            sendsSeparately: entries.count > 1 ? true : nil,
            forwardSourceMessageID: original.forwardSourceMessageID,
            signatureID: original.signatureID,
            signatureWasChosen: original.signatureWasChosen,
            followUpAt: original.followUpAt, followUpAlerts: original.followUpAlerts,
            aiGenerated: original.aiGenerated
        )
    }
}

private extension Duration {
    var timeInterval: TimeInterval {
        let components = components
        return TimeInterval(components.seconds) + TimeInterval(components.attoseconds) / 1_000_000_000_000_000_000
    }
}

public extension ComposerRestoreSnapshot {
    /// Reopens a draft saved in the composer. Its body already holds the quote,
    /// so nothing is quoted again; a reply keeps its In-Reply-To and References.
    init(savedDraft draft: Draft, sourceMessageID: MessageID?) {
        // A reply to a message with no Message-ID has only its thread.
        let replyContext = (draft.inReplyTo != nil || draft.sourceThreadID != nil) ? (
            ComposerReplyContext(
                sourceThreadID: draft.sourceThreadID,
                sourceMessageID: sourceMessageID ?? MessageID(""),
                rfcMessageID: draft.inReplyTo,
                references: draft.references,
                recipient: draft.to.first?.rawValue ?? "",
                subject: draft.subject,
                senderName: "",
                dateLabel: "",
                quotedBody: ""
            ).replying(toAll: draft.repliesToAll)
        ) : nil
        self.init(
            // Named recipients come back as `Name <address>`, so their chips show the names.
            to: draft.displayRecipients(draft.to).joined(separator: ", "),
            cc: draft.displayRecipients(draft.cc).joined(separator: ", "),
            bcc: draft.displayRecipients(draft.bcc).joined(separator: ", "),
            subject: draft.subject,
            bodyMarkdown: draft.bodyMarkdown ?? MarkdownEmailRenderer.canonicalize(draft.bodyPlain),
            attachments: draft.attachments,
            presentationMode: replyContext.map { .reply(recipient: $0.recipient, subject: draft.subject) } ?? .newMessage,
            replyContext: replyContext,
            includesQuotedHistory: false,
            draftID: draft.id.rawValue,
            fromAccountID: draft.accountID,
            aiGenerated: draft.aiGenerated ? true : nil
        )
    }
}
