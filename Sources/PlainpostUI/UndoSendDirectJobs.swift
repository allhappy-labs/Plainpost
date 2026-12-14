import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// Undo Send on a Direct account (phase 6 plan, decision 13; P6-j2): the Send is a job in the device's mail core,
/// due when the 5-second window ends, so quitting the app (or the iPhone suspending it) no longer drops it. The
/// core sends it then through its outbox, in one transaction with the account's source check: an account that
/// moved to a Sync Node since Send fails the job (`sourceChanged`) and the draft stays in Drafts. The Mac service
/// runs it on time; the iPhone runs it at its next foreground or background window, however late.
///
/// The same calls on both apps: the store's core writer (`ScheduleJob`, `CancelJob`; the Mac app's over XPC to
/// the service's core) and its reader (`Jobs`).
@MainActor
public protocol UndoSendDirectJobs: AnyObject {
    /// The source generation `draft`'s account is at now, when this device's core sends for it (a Direct
    /// account); nil when it doesn't (a Sync Node account, in either mode), and the app sends it as before.
    func directSource(of draft: Draft) -> Int64?
    /// Saves `draft` as it is and schedules its send due at `dueAt`, fenced at `sourceGeneration`.
    /// `.notTaken`: nothing is scheduled (the app sends it itself); `.uncertain`: the job may exist.
    func schedule(_ draft: Draft, dueAt: Date, sourceGeneration: Int64) async -> UndoSendNodeHandoffResult
    func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel
    func outcome(of job: UndoSendNodeJob) async -> UndoSendDirectJobOutcome
    /// The Undo Send jobs an earlier run of the app scheduled that haven't ended (it quit during a window, or
    /// the iPhone hasn't run them yet), each with its draft for Open Draft when it fails.
    func unfinishedJobs() -> [(job: UndoSendNodeJob, draft: Draft?)]
}

extension UndoSendDirectJobs {
    public func unfinishedJobs() -> [(job: UndoSendNodeJob, draft: Draft?)] { [] }
}

/// How a Direct Undo Send job stands.
public enum UndoSendDirectJobOutcome: Equatable, Sendable {
    /// Scheduled, running, or waiting to try again (`attempts` sends so far didn't reach the server).
    case waiting(attempts: Int)
    /// Sent; `late` when it began more than `lateThreshold` after its due time (the iPhone was away).
    case sent(late: Bool)
    /// Not sent: the draft is still in Drafts.
    case notSent(UndoSendDirectJobFailure)
    /// It may have gone out: never sent again blindly.
    case uncertain
    /// The core doesn't list it (trimmed, or its account removed).
    case unknown
    /// The core's jobs couldn't be read just now (the Mac service unreachable): the job is kept and read again.
    case unreadable

    /// A job that began this long after its due time is late (`schedule.LateThreshold`, the core's `JobLate`).
    public nonisolated static let lateThreshold: TimeInterval = 120

    /// The outcome a core job row reads as.
    public nonisolated static func from(_ job: CoreAPIV1.CoreJob) -> UndoSendDirectJobOutcome {
        switch job.state {
        case .scheduled, .running:
            return .waiting(attempts: job.attempts)
        case .done:
            let began = job.claimedAt ?? job.finishedAt ?? job.dueAt
            return .sent(late: began - job.dueAt > lateThreshold)
        case .failed:
            switch job.failure {
            case .sendUncertain?: return .uncertain
            case let failure?: return .notSent(UndoSendDirectJobFailure(failure))
            case nil: return .notSent(.other)
            }
        }
    }
}

/// Why a Direct Undo Send job ended without sending. The draft stays in Drafts in every case but `draftMissing`.
public enum UndoSendDirectJobFailure: Equatable, Sendable {
    /// The account moved to a Sync Node (or was set up again) during the Undo window.
    case sourceChanged
    /// The draft was edited after Send, so the version sent isn't the one stored.
    case draftChanged
    /// The draft was deleted (on this device or another) before the core sent it: there's nothing in Drafts.
    case draftMissing
    /// The mail server refused the message (or the sign-in); retrying won't help.
    case refused
    /// Every attempt failed before the message reached the server.
    case sendFailed
    case other

    init(_ failure: CoreAPIV1.CoreJobFailure) {
        switch failure {
        case .sourceChanged: self = .sourceChanged
        case .draftChanged: self = .draftChanged
        case .draftMissing: self = .draftMissing
        case .refused: self = .refused
        case .sendFailed: self = .sendFailed
        case .sendUncertain, .unsupportedKind, .missed, .notHandedOff, .unknown: self = .other
        }
    }

    /// The snackbar's reason (`UndoSendSnackbarState.failed`), which reads "<reason> Draft saved." while the draft
    /// is kept (`keepsDraft`): the one copy both apps show. Nil keeps the plain "Couldn’t send. Draft saved."
    public var reason: String? {
        switch self {
        case .sourceChanged: "Not sent: this account moved to \(NodeWording.current.productName) during Undo."
        case .draftChanged: "Not sent: the draft changed after Send."
        case .draftMissing: "Not sent: the draft was deleted."
        case .refused: "Not sent: the mail server refused it."
        case .sendFailed: "Not sent: couldn’t reach the mail server."
        case .other: nil
        }
    }

    /// Whether the draft is still in Drafts, so the snackbar may say "Draft saved."
    public var keepsDraft: Bool { self != .draftMissing }
}

/// `UndoSendDirectJobs` over the app's mail store: both apps' runtimes install it (`PlainpostAppRuntime`).
@MainActor
public final class CoreUndoSendJobs: UndoSendDirectJobs {
    private let store: SQLiteMailStore
    private let makeJobID: @Sendable () -> String
    /// The core's jobs for an account (`Jobs`); a throw is a read that failed, not a job that's gone.
    private let readJobs: @MainActor (AccountID) throws -> [CoreAPIV1.CoreJob]

    public convenience init(store: SQLiteMailStore, makeJobID: @escaping @Sendable () -> String = { "undo-send-" + UUID().uuidString.lowercased() }) {
        self.init(store: store, makeJobID: makeJobID) { accountID in
            try store.coreReads().jobs(.init(accountID: accountID.rawValue))
        }
    }

    init(store: SQLiteMailStore, makeJobID: @escaping @Sendable () -> String = { "undo-send-" + UUID().uuidString.lowercased() },
         readJobs: @escaping @MainActor (AccountID) throws -> [CoreAPIV1.CoreJob]) {
        self.store = store
        self.makeJobID = makeJobID
        self.readJobs = readJobs
    }

    public func directSource(of draft: Draft) -> Int64? {
        guard store.coreMailWriter != nil, let source = try? store.mailSource(accountID: draft.accountID),
              source.kind == .direct, (try? store.requireDirectMailSource(accountID: draft.accountID)) != nil
        else { return nil }
        return source.generation
    }

    public func schedule(_ draft: Draft, dueAt: Date, sourceGeneration: Int64) async -> UndoSendNodeHandoffResult {
        guard let writer = store.coreMailWriter else { return .notTaken }
        let jobID = makeJobID()
        let job = UndoSendNodeJob(accountID: draft.accountID, jobID: jobID, draftID: draft.id, setsReminder: false)
        let sentMailbox = store.accounts.first { $0.id == draft.accountID }?.sentMailbox
        let hash: String
        do {
            // The draft as the user sent it, only while the account is still where it was at Send.
            hash = try await Self.detached { try writer.saveDraft(draft, expectedHash: nil, expectedSourceGeneration: sourceGeneration) }
        } catch {
            return .notTaken
        }
        let request = CoreAPIV1.ScheduleJob(
            jobID: jobID, jobKind: .undoSend, accountID: draft.accountID.rawValue,
            dueAt: dueAt.timeIntervalSince1970, expectedSourceGeneration: Int(sourceGeneration),
            undoSend: .init(draftID: draft.id.rawValue, expectedHash: hash,
                            sentMailbox: sentMailbox?.isEmpty == false ? sentMailbox : nil))
        do {
            _ = try await writer.scheduleJob(request)
            return .handedOff(job)
        } catch {
            // Refused (the account moved, the draft changed: nothing scheduled), or the channel failed after the
            // request may have landed: the core's list says which. A send the app then makes itself is still
            // sent at most once (the core's DirectSendIntent for the draft and hash).
            return listed(job) ? .handedOff(job) : .notTaken
        }
    }

    public func cancel(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel {
        guard let writer = store.coreMailWriter else { return .unknown }
        let answer: CoreAPIV1.CancelJobResult
        do {
            answer = try await writer.cancelJob(jobID: job.jobID)
        } catch {
            return .unknown
        }
        if answer.cancelled { return .cancelled }
        switch answer.state {
        case .running?, .done?:
            return .alreadySending
        case .scheduled?:
            // Not cancelled, yet scheduled: only a claim's race; its outcome is read next.
            return .alreadySending
        case .failed?:
            switch await outcome(of: job) {
            // Unread, the failure may be the one that may have sent it: never restored blindly.
            case .uncertain, .unreadable: return .mayHaveBeenSent
            default: return .notSent
            }
        case nil:
            return .notSent
        }
    }

    public func outcome(of job: UndoSendNodeJob) async -> UndoSendDirectJobOutcome {
        do {
            guard let row = try row(job) else { return .unknown }
            return UndoSendDirectJobOutcome.from(row)
        } catch {
            return .unreadable
        }
    }

    public func unfinishedJobs() -> [(job: UndoSendNodeJob, draft: Draft?)] {
        guard let rows = try? store.coreReads().jobs(.init(states: [.scheduled, .running])) else { return [] }
        return rows.compactMap { row in
            guard row.jobKind == .undoSend, let payload = row.undoSend else { return nil }
            let job = UndoSendNodeJob(accountID: AccountID(row.accountID), jobID: row.jobID,
                                      draftID: DraftID(payload.draftID), setsReminder: false)
            return (job, try? store.draft(id: job.draftID))
        }
    }

    /// `job`'s row; nil when the core doesn't list it, a throw when its jobs couldn't be read.
    private func row(_ job: UndoSendNodeJob) throws -> CoreAPIV1.CoreJob? {
        try readJobs(job.accountID).first { $0.jobID == job.jobID }
    }

    private func listed(_ job: UndoSendNodeJob) -> Bool {
        (try? row(job)) != nil
    }

    /// A blocking store write (the Mac app's goes over XPC), off the main actor.
    private static func detached<T: Sendable>(_ body: @escaping @Sendable () throws -> T) async throws -> T {
        try await Task.detached(priority: .userInitiated) { try body() }.value
    }
}
