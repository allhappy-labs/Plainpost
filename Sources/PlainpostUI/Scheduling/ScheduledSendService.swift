import Foundation
import PlainpostCore

public struct ScheduledSendReceipt: Equatable, Sendable {
    public let accountID: AccountID
    public let jobID: String
    public let followUpJobID: String?
    public let draftID: DraftID
    public let dueAt: Date
    /// Set when the message is scheduled but its reminder could not be set (and the send
    /// could not be taken back either): the reason, for the toast.
    public let reminderProblem: String?

    public init(accountID: AccountID, jobID: String, followUpJobID: String?, draftID: DraftID, dueAt: Date,
                reminderProblem: String? = nil) {
        self.accountID = accountID
        self.jobID = jobID
        self.followUpJobID = followUpJobID
        self.draftID = draftID
        self.dueAt = dueAt
        self.reminderProblem = reminderProblem
    }
}

/// A scheduled message's pending reminder, as the Node lists it (or this device keeps it: `onDevice`, with the
/// recipients and subject its alert names).
public struct ScheduledReminder: Equatable, Sendable {
    public let jobID: String
    public let followUpID: String
    public let dueAt: Date
    public let alerts: Bool
    public var onDevice = false
    public var to: [String] = []
    public var subject = ""
}

public enum ScheduledSendError: Error, Equatable, Sendable {
    case timeHasPassed
    case reminderBeforeSend
    /// Change Time to at or after the message's pending reminder.
    case sendAfterReminder
    case nodeUnreachable
    case alreadySending
    /// Another device saved this scheduled message after this edit started.
    case changedElsewhere
    /// The draft is on the Node, but whether its send was scheduled is unknown (the Node
    /// didn't answer). It may be: never send the copy again without checking.
    case scheduleUncertain
    /// The scheduled send was cancelled (perhaps by an earlier try whose answer was lost).
    case noLongerScheduled
    /// The scheduled send failed; the Node says why in its push, and the message is in Drafts.
    case notSent
    /// To and Cc don't fit in a scheduled job (the Node takes 16 KiB).
    case tooManyRecipients
    case failed(String)

    public var message: String {
        switch self {
        case .timeHasPassed: "That time has passed. Pick another."
        case .reminderBeforeSend: "Pick a reminder time after the send time."
        case .sendAfterReminder: "Pick a send time before its reminder."
        case .nodeUnreachable: ScheduleAvailabilityCopy.message(for: .nodeUnreachable, feature: .sendLater)
        case .alreadySending: "Already sending"
        case .changedElsewhere: "This message was changed on another device"
        case .scheduleUncertain: "\(NodeWording.current.yourNameCapitalized) didn't answer. It may already be scheduled. Check Scheduled before sending it."
        case .noLongerScheduled: "This message is no longer scheduled. It's in Drafts."
        case .notSent: "Not sent. The message is back in Drafts."
        case .tooManyRecipients: "This message has too many recipients to send later."
        case let .failed(message): message
        }
    }
}

/// The reader for a session with no Sync Node: nothing is held there.
public struct UnavailableHeldDraftReader: NodeHeldDraftReading {
    public init() {}
    public func heldDraft(_ draftID: DraftID, accountID: AccountID) async throws -> NodeHeldDraft {
        throw NodeSchedulingError.notNodeBacked
    }
}

/// Send Later and reminders as the core routes them (`ScheduledMailClient`: `ScheduleMail` and its update, cancel
/// and read, CR-8), shared by iPhone and Mac. The core picks the account's Sync Node (or, for CR-12's Mac, this
/// device) and builds each job from its content. It never queues: an unreachable Node is an error the user sees (D3).
///
/// A scheduled message is never sent twice and never silently lost:
/// - The draft is uploaded first, then scheduled. A draft uploaded but not scheduled is an
///   ordinary draft: it neither sends now nor waits for a job.
/// - A schedule whose answer was lost is retried with the same job IDs, so the Node replays
///   it (the client's idempotency key follows the operation) instead of adding a second job.
/// - A send and its reminder both exist, or neither; when the send can't be taken back, the
///   receipt says the reminder wasn't set.
@MainActor
public final class ScheduledSendService {
    private let scheduling: any ScheduledMailClient
    private let uploader: any NodeDraftUploading
    private let heldDrafts: any NodeHeldDraftReading
    private let now: () -> Date
    private let makeID: () -> String

    /// Job IDs chosen for a draft's schedule that hasn't been confirmed yet. Reused on retry.
    private struct PendingSchedule {
        let sendJobID: String
        let followUpJobID: String
        let followUpID: String
    }
    private var pendingSchedules: [DraftID: PendingSchedule] = [:]

    static var refusedMessage: String { ScheduleAvailabilityCopy.scheduleRefused }

    public init(
        scheduling: any ScheduledMailClient,
        uploader: any NodeDraftUploading,
        heldDrafts: any NodeHeldDraftReading = UnavailableHeldDraftReader(),
        now: @escaping () -> Date = Date.init,
        makeID: @escaping () -> String = { UUID().uuidString.lowercased() }
    ) {
        self.scheduling = scheduling
        self.uploader = uploader
        self.heldDrafts = heldDrafts
        self.now = now
        self.makeID = makeID
    }

    /// A held draft's content and revision, from the Node, for editing on any device.
    /// The Node serves only a draft an active scheduled send holds. With `jobID`, a refusal
    /// says what became of the job: cancelled (`.noLongerScheduled`), failed (`.notSent`),
    /// else its send started ("Already sending").
    public func heldDraft(_ draftID: DraftID, accountID: AccountID, jobID: String? = nil) async throws -> NodeHeldDraft {
        do {
            return try await heldDrafts.heldDraft(draftID, accountID: accountID)
        } catch NodeSchedulingError.rejected {
            guard let jobID else { throw ScheduledSendError.alreadySending }
            switch try? await jobState(jobID, accountID: accountID)?.state {
            case "cancelled": throw ScheduledSendError.noLongerScheduled
            case "failed": throw ScheduledSendError.notSent
            default: throw ScheduledSendError.alreadySending
            }
        } catch {
            return try await call { throw error }
        }
    }

    // MARK: Send Later

    /// Puts the draft on the Node, then schedules its send and (if chosen) its reminder.
    /// When the Node doesn't answer the schedule after taking the draft, the outcome is
    /// unknown: `.scheduleUncertain` (the caller keeps the copy out of Drafts).
    ///
    /// `onDevice`: this device sends it (a Direct account on the Mac, CR-12). The draft is already stored here, where
    /// the core's job reads it at its hash, so nothing goes up; the rest is the same routed calls.
    public func schedule(_ draft: Draft, at dueAt: Date, onDevice: Bool = false) async throws -> ScheduledSendReceipt {
        guard dueAt > now() else { throw ScheduledSendError.timeHasPassed }
        if let followUpAt = draft.followUpAt, followUpAt <= dueAt { throw ScheduledSendError.reminderBeforeSend }
        let pending = pendingSchedules[draft.id] ?? PendingSchedule(sendJobID: makeID(), followUpJobID: makeID(), followUpID: makeID())
        // Checked before the draft goes up: the Node would take the draft and then refuse
        // its schedule.
        _ = try Self.sendPayload(for: draft)
        if draft.followUpAt != nil {
            try Self.checkFits(.followUp(FollowUpPayload(
                followUpID: pending.followUpID, draftID: draft.id.rawValue, alerts: draft.followUpAlerts ?? true, sent: false,
                to: (draft.to + draft.cc).map(\.rawValue), subject: draft.subject)))
        }
        // Pinned to the content this save put on the Node: the job never sends another
        // device's later save. A device job pins the stored draft's hash itself.
        let payload = try Self.sendPayload(for: draft, pin: onDevice ? nil : try await upload(draft))
        pendingSchedules[draft.id] = pending
        var jobID = pending.sendJobID
        var adopted = false
        do {
            try await call { try await self.scheduling.schedule(jobID: pending.sendJobID, content: .send(payload), dueAt: dueAt,
                                                                 accountID: draft.accountID) }
        } catch ScheduledSendError.nodeUnreachable {
            throw ScheduledSendError.scheduleUncertain
        } catch let error as ScheduledSendError {
            // A retry of a schedule the Node already took (its answer was lost), perhaps
            // with another time or content, or after a restart: adopt that job.
            guard case .failed = error,
                  let existing = try await adopt(pending.sendJobID, draft: draft, dueAt: dueAt, payload: payload) else { throw error }
            jobID = existing
            adopted = true
        }
        var followUpJobID: String?
        var reminderProblem: String?
        if adopted {
            // The first try may already have set a reminder: make the Node's match this one.
            do {
                try await setReminder(for: draft, sendAt: dueAt, followUpAt: draft.followUpAt, alerts: draft.followUpAlerts ?? true)
                followUpJobID = try await reminder(for: draft.id, accountID: draft.accountID)?.jobID
            } catch is CancellationError {
                throw CancellationError()
            } catch {
                if draft.followUpAt != nil { reminderProblem = Self.reminderProblem(error) }
            }
        } else if let followUpAt = draft.followUpAt {
            do {
                followUpJobID = try await scheduleFollowUp(
                    accountID: draft.accountID, draftID: draft.id, followUpID: pending.followUpID, jobID: pending.followUpJobID,
                    to: (draft.to + draft.cc).map(\.rawValue), subject: draft.subject,
                    alerts: draft.followUpAlerts ?? true, sent: false, at: followUpAt, from: draft.from.rawValue
                )
            } catch is CancellationError {
                throw CancellationError()
            } catch {
                do {
                    // Cancelling the send drops any reminder the Node took with it.
                    try await scheduling.cancel(jobID: jobID, kind: .scheduledSend, accountID: draft.accountID)
                } catch {
                    // The send stays scheduled and can't be taken back now: say so, never
                    // report it as not scheduled.
                    pendingSchedules[draft.id] = nil
                    return ScheduledSendReceipt(accountID: draft.accountID, jobID: jobID, followUpJobID: nil,
                                                draftID: draft.id, dueAt: dueAt, reminderProblem: Self.reminderProblem(error))
                }
                pendingSchedules[draft.id] = nil // the cancelled job ID is spent
                throw error
            }
        }
        pendingSchedules[draft.id] = nil
        return ScheduledSendReceipt(accountID: draft.accountID, jobID: jobID, followUpJobID: followUpJobID,
                                    draftID: draft.id, dueAt: dueAt, reminderProblem: reminderProblem)
    }

    /// The scheduled send's content; `.tooManyRecipients` when the Node couldn't take it.
    static func sendPayload(for draft: Draft, undoSend: Bool = false, pin: NodeDraftPin? = nil) throws -> ScheduledSendPayload {
        let payload = ScheduledSendPayload(draft: draft, undoSend: undoSend, pin: pin)
        try checkFits(.send(payload))
        return payload
    }

    // MARK: Undo Send on the Node

    /// An ordinary Send handed to the Node for its Undo window: the draft goes up, then a
    /// scheduled send due at `dueAt` (marked `undo_send`), with the draft's reminder when
    /// `withReminder`. `.notTaken` (the app sends it itself) only when no job can exist: the
    /// draft didn't go up, the account was already off its Node before a schedule left
    /// (`onNode`, read right before each try: a fallback account's schedule is refused before
    /// anything is sent), or the Node refused the first schedule it answered. A refusal after
    /// an unanswered try may be the Node turning down a re-signed retry of a schedule that
    /// landed, so the listing decides; with no listing, and with no answer at all, it is
    /// `.uncertain`. A reminder that can't be set doesn't stop the send: the job says none
    /// went with it.
    public func handOffUndoSend(_ draft: Draft, at dueAt: Date, withReminder: Bool,
                                onNode: () -> Bool = { true }) async -> UndoSendNodeHandoffResult {
        guard dueAt > now(), (try? Self.sendPayload(for: draft, undoSend: true)) != nil else { return .notTaken }
        let payload: ScheduledSendPayload
        do {
            payload = try Self.sendPayload(for: draft, undoSend: true, pin: try await upload(draft))
        } catch {
            return .notTaken
        }
        let jobID = makeID()
        var job = UndoSendNodeJob(accountID: draft.accountID, jobID: jobID, draftID: draft.id, setsReminder: false)
        var answered = false
        var unanswered = false
        // A second try is the same operation: the Node replays the first if it landed.
        for _ in 0..<2 where !answered {
            guard onNode() else {
                return unanswered ? .uncertain(job) : .notTaken
            }
            do {
                try await scheduling.schedule(jobID: jobID, content: .send(payload), dueAt: dueAt, accountID: draft.accountID)
                answered = true
            } catch ScheduledMailError.rejected, ScheduledMailError.sendingLimitReached, ScheduledMailError.hostedPaused,
                    ScheduledMailError.hostedSuspended, ScheduledMailError.invalid, ScheduledMailError.needsSync,
                    ScheduledMailError.nodeLacksFeature, ScheduledMailError.refused {
                guard unanswered else { return .notTaken } // the Node answered the first try: no job
                guard let jobs = try? await scheduling.jobs(kind: .scheduledSend, accountID: draft.accountID) else {
                    return .uncertain(job)
                }
                guard jobs.contains(where: { $0.jobID == jobID }) else { return .notTaken }
                answered = true
            } catch {
                unanswered = true
            }
        }
        guard answered else { return .uncertain(job) }
        if withReminder, let followUpAt = draft.followUpAt, followUpAt > dueAt {
            do {
                _ = try await scheduleFollowUp(
                    accountID: draft.accountID, draftID: draft.id, followUpID: makeID(),
                    to: (draft.to + draft.cc).map(\.rawValue), subject: draft.subject,
                    alerts: draft.followUpAlerts ?? true, sent: false, at: followUpAt)
                job = UndoSendNodeJob(accountID: draft.accountID, jobID: jobID, draftID: draft.id, setsReminder: true)
            } catch {
                // Set after the send instead (`ScheduledMailModel.followUpAfterSend`).
            }
        }
        return .handedOff(job)
    }

    /// Undo of a Send handed to the Node. A job the Node doesn't list (an uncertain hand-off
    /// whose schedule never landed) was never made, so nothing will send it.
    public func cancelUndoSend(_ job: UndoSendNodeJob) async -> UndoSendNodeCancel {
        do {
            try await cancel(jobID: job.jobID, accountID: job.accountID)
            return .cancelled
        } catch ScheduledSendError.alreadySending {
            return .alreadySending
        } catch ScheduledSendError.noLongerScheduled {
            return .notSent
        } catch ScheduledSendError.notSent {
            // Failed: only a reason proving it never left means not sent.
            return await undoSendState(job) == .notSent ? .notSent : .mayHaveBeenSent
        } catch ScheduledSendError.failed {
            guard let jobs = try? await scheduling.jobs(kind: .scheduledSend, accountID: job.accountID) else { return .unknown }
            return jobs.contains { $0.jobID == job.jobID } ? .unknown : .notSent
        } catch {
            return .unknown
        }
    }

    /// The Node's word on a Send handed to it. A failure whose reason proves the message never
    /// left is `.notSent`; any other failure may have sent it.
    public func undoSendState(_ job: UndoSendNodeJob) async -> UndoSendNodeState {
        guard let jobs = try? await scheduling.jobs(kind: .scheduledSend, accountID: job.accountID),
              let listed = jobs.first(where: { $0.jobID == job.jobID }) else { return .unknown }
        switch listed.state {
        case "scheduled", "running": return .waiting
        case "done": return .sent
        case "cancelled": return .notSent
        case "failed": return listed.lastError.map(Self.notSentReasons.contains) == true ? .notSent : .uncertain
        default: return .unknown
        }
    }

    /// The Node's reason for a send a pause held past its due time (`postgres.HeldSendReason`).
    nonisolated static let heldSendReason = "Plainpost Sync was paused."

    /// The Node's reasons for a scheduled send that provably never left
    /// (`internal/node/scheduledmail/text.go`). "It may have been sent", the scheduler's own
    /// texts and anything new are not among them.
    static let notSentReasons: Set<String> = [
        "It was still being saved. Open it in Drafts and send it again.",
        "Your mail provider couldn't be reached.",
        "It couldn't be sent.",
        "A recipient's address was refused.",
        "Your mail provider refused to send it.",
        "It's too large for your mail provider.",
        "It was changed on another device. Open it in Drafts and send it again.",
        "Your mail account's sign-in needs attention.",
        "It has no recipients.",
        "That message can't be scheduled.",
        heldSendReason,
    ]

    /// Whether the Node could take this job: it holds a payload of at most 16 KiB. Measured here, before the draft
    /// goes up, so the Node never takes a draft and then refuses its schedule; the core builds the bytes it sends.
    private static func checkFits(_ content: ScheduledMailContent) throws {
        let size: Int
        switch content {
        case let .send(payload): size = (try? ScheduledMailPayloadCodec.encode(payload).count) ?? .max
        case let .followUp(payload): size = (try? ScheduledMailPayloadCodec.encode(payload).count) ?? .max
        case let .snooze(payload): size = (try? ScheduledMailPayloadCodec.encode(payload).count) ?? .max
        }
        guard size <= ScheduledMailPayloadCodec.maximumPayloadBytes else { throw ScheduledSendError.tooManyRecipients }
    }

    /// What the toast says about a reminder that failed: one whose answer was lost may be
    /// set after all.
    static func reminderProblem(_ error: any Error) -> String {
        switch error as? ScheduledSendError {
        case .nodeUnreachable?: "The reminder may not be set: \(ScheduledSendError.nodeUnreachable.message)"
        case let error?: "Reminder not set: \(error.message)"
        case nil: "Reminder not set."
        }
    }

    /// This draft's active scheduled job on the Node, if there is one: the one under
    /// `jobID`, or any other naming the draft (a try from before a restart). It is moved to
    /// `dueAt` with `payload`, and its ID returned.
    private func adopt(_ jobID: String, draft: Draft, dueAt: Date, payload: ScheduledSendPayload) async throws -> String? {
        guard let jobs = try? await scheduling.jobs(kind: .scheduledSend, accountID: draft.accountID) else { return nil }
        let active = jobs.filter { $0.state == "scheduled" && $0.content.send?.draftID == draft.id.rawValue }
        guard let job = active.first(where: { $0.jobID == jobID }) ?? active.first else { return nil }
        if job.dueAt != dueAt || job.content.send != payload {
            try await update(jobID: job.jobID, accountID: draft.accountID, dueAt: dueAt, content: .send(payload))
        }
        return job.jobID
    }

    /// Why the Node refused the reminder of a message that just went out. Its time was checked
    /// here first and the Node sends no reason, so neither "Check the send and reminder
    /// times" nor a guessed cause (its message missing on the Node) would be true.
    static var reminderRefusedMessage: String { "\(NodeWording.current.yourNameCapitalized) refused it." }

    /// The reminder of a message that just went out; nil when none was chosen.
    public func scheduleFollowUp(after draft: Draft) async throws -> String? {
        guard let followUpAt = draft.followUpAt else { return nil }
        do {
            return try await scheduleFollowUp(
                accountID: draft.accountID, draftID: draft.id, followUpID: makeID(), jobID: makeID(),
                to: (draft.to + draft.cc).map(\.rawValue), subject: draft.subject,
                alerts: draft.followUpAlerts ?? true, sent: true, at: followUpAt, from: draft.from.rawValue
            )
        } catch ScheduledSendError.failed(Self.refusedMessage) {
            throw ScheduledSendError.failed(Self.reminderRefusedMessage)
        }
    }

    /// Schedules a follow_up job.
    public func scheduleFollowUp(
        accountID: AccountID, draftID: DraftID, followUpID: String, to: [String], subject: String,
        alerts: Bool, sent: Bool, at dueAt: Date
    ) async throws -> String {
        try await scheduleFollowUp(accountID: accountID, draftID: draftID, followUpID: followUpID, jobID: makeID(),
                                   to: to, subject: subject, alerts: alerts, sent: sent, at: dueAt)
    }

    private func scheduleFollowUp(
        accountID: AccountID, draftID: DraftID, followUpID: String, jobID: String, to: [String], subject: String,
        alerts: Bool, sent: Bool, at dueAt: Date, from: String? = nil
    ) async throws -> String {
        guard dueAt > now() else { throw ScheduledSendError.timeHasPassed }
        let payload = FollowUpPayload(followUpID: followUpID, draftID: draftID.rawValue, alerts: alerts, sent: sent, to: to, subject: subject,
                                      from: from)
        try await call { try await self.scheduling.schedule(jobID: jobID, content: .followUp(payload), dueAt: dueAt, accountID: accountID) }
        return jobID
    }

    /// Cancels a scheduled job (a send, or with `kind` `.followUp` a reminder). Retrying a cancel whose answer was
    /// lost succeeds: a job already cancelled counts. A send that started or finished can't be cancelled
    /// ("Already sending"); one that failed says so.
    public func cancel(jobID: String, accountID: AccountID, kind: NodeScheduledJobKind = .scheduledSend) async throws {
        do {
            try await call { try await self.scheduling.cancel(jobID: jobID, kind: kind, accountID: accountID) }
        } catch ScheduledSendError.failed(let message) {
            guard let job = try await jobState(jobID, accountID: accountID) else { throw ScheduledSendError.failed(message) }
            switch (job.kind, job.state) {
            case (_, "cancelled"): return
            case (.scheduledSend, "running"), (.scheduledSend, "done"): throw ScheduledSendError.alreadySending
            case (.scheduledSend, "failed"): throw ScheduledSendError.notSent
            default: throw ScheduledSendError.failed(message)
            }
        }
    }

    /// A job's kind and state as the Node lists it, among scheduled sends then follow-ups.
    private func jobState(_ jobID: String, accountID: AccountID) async throws -> (kind: NodeScheduledJobKind, state: String)? {
        for kind in [NodeScheduledJobKind.scheduledSend, .followUp] {
            if let job = try await jobs(kind: kind, accountID: accountID).first(where: { $0.jobID == jobID }) {
                return (kind, job.state)
            }
        }
        return nil
    }

    /// Send Now: the scheduled job is cancelled first, so the message then goes out through
    /// the ordinary send and its job is never left behind. Returns the reminder the job had
    /// (the Node drops it with the job), for the ordinary send to set again.
    public func releaseForSendNow(jobID: String, accountID: AccountID, draftID: DraftID) async throws -> ScheduledReminder? {
        let reminder = try await reminder(for: draftID, accountID: accountID)
        try await cancel(jobID: jobID, accountID: accountID, kind: .scheduledSend)
        return reminder
    }

    /// Remind Again on a due follow-up's parked job (`update_scheduled_job`). `payload` nil: a new time only (this
    /// device's parked job, #96, which the core makes pending again).
    public func remindAgain(jobID: String, accountID: AccountID, payload: FollowUpPayload?, at dueAt: Date) async throws {
        guard dueAt > now() else { throw ScheduledSendError.timeHasPassed }
        try await call { try await self.scheduling.update(jobID: jobID, kind: .followUp, dueAt: dueAt, content: payload.map { .followUp($0) },
                                                           accountID: accountID) }
    }

    /// Whether a scheduled send in the core's or the Node's job `state` can still be changed, by an edit in place or
    /// Change Time: only one nothing claimed (the Node's JobChangeable). A device Send Later waiting to retry after a
    /// failed attempt is listed `scheduled`, and the core takes its edit (#106) and its new time (#110, the new time
    /// replacing its backoff); `running` is a claim, sending now. The Scheduled row's Edit and Change Time and
    /// `requireEditable` all read it, so the row offers them exactly when the core would take them.
    public nonisolated static func isChangeable(state: String) -> Bool { state == "scheduled" }

    /// Edit in place of a Send Later this device runs (#96) needs its job unclaimed (`isChangeable`): else
    /// `.alreadySending` (a claim took it, or it went), `.notSent` (it failed) or `.noLongerScheduled` (cancelled or
    /// gone), as `cancel` and `heldDraft` say for a Node's.
    public func requireEditable(jobID: String, accountID: AccountID) async throws {
        let state = try await jobs(kind: .scheduledSend, accountID: accountID).first(where: { $0.jobID == jobID })?.state
        if let state, Self.isChangeable(state: state) { return }
        switch state {
        case "running"?, "done"?: throw ScheduledSendError.alreadySending
        case "failed"?: throw ScheduledSendError.notSent
        default: throw ScheduledSendError.noLongerScheduled
        }
    }

    /// Moves a scheduled send. It must stay before its pending reminder (the Node refuses
    /// otherwise, without a reason on the wire), so that is checked first and said plainly,
    /// and checked again when the Node refuses.
    public func changeTime(jobID: String, accountID: AccountID, to dueAt: Date) async throws {
        guard dueAt > now() else { throw ScheduledSendError.timeHasPassed }
        try await requireBeforeReminder(jobID: jobID, accountID: accountID, dueAt: dueAt)
        do {
            try await update(jobID: jobID, accountID: accountID, dueAt: dueAt, content: nil)
        } catch ScheduledSendError.failed(let message) {
            try await requireBeforeReminder(jobID: jobID, accountID: accountID, dueAt: dueAt)
            throw ScheduledSendError.failed(message)
        }
    }

    private func requireBeforeReminder(jobID: String, accountID: AccountID, dueAt: Date) async throws {
        let job = try await jobs(kind: .scheduledSend, accountID: accountID).first { $0.jobID == jobID }
        if let draftID = job?.content.send.map({ DraftID($0.draftID) }),
           let reminder = try await reminder(for: draftID, accountID: accountID), reminder.dueAt <= dueAt {
            throw ScheduledSendError.sendAfterReminder
        }
    }

    /// Moves a scheduled message's send and its reminder together. The Node checks each
    /// change against the other job's committed time, so they are applied in the order that
    /// keeps the send before the reminder at every step: the send first when its new time is
    /// still before the current reminder, else the reminder first. Times that would put the
    /// reminder at or before the send are refused here, before anything changes.
    public func reschedule(jobID: String, draft: Draft, sendAt: Date, followUpAt: Date?, alerts: Bool) async throws {
        guard sendAt > now() else { throw ScheduledSendError.timeHasPassed }
        if let followUpAt {
            guard followUpAt > sendAt else { throw ScheduledSendError.reminderBeforeSend }
            guard followUpAt > now() else { throw ScheduledSendError.timeHasPassed }
        }
        let current = try await reminder(for: draft.id, accountID: draft.accountID)
        if let current, sendAt >= current.dueAt {
            try await setReminder(for: draft, sendAt: sendAt, followUpAt: followUpAt, alerts: alerts)
            try await update(jobID: jobID, accountID: draft.accountID, dueAt: sendAt, content: nil)
        } else {
            try await update(jobID: jobID, accountID: draft.accountID, dueAt: sendAt, content: nil)
            try await setReminder(for: draft, sendAt: sendAt, followUpAt: followUpAt, alerts: alerts)
        }
    }

    /// Moves or removes a scheduled message's pending reminder, or adds one, so the Node
    /// matches `followUpAt` (nil removes it).
    public func setReminder(for draft: Draft, sendAt: Date, followUpAt: Date?, alerts: Bool) async throws {
        let current = try await reminder(for: draft.id, accountID: draft.accountID)
        switch (current, followUpAt) {
        case (nil, nil):
            return
        case let (current?, nil):
            try await cancel(jobID: current.jobID, accountID: draft.accountID, kind: .followUp)
        case let (current, followUpAt?):
            guard followUpAt > sendAt else { throw ScheduledSendError.reminderBeforeSend }
            if let current, current.onDevice {
                try await setDeviceReminder(current, for: draft, at: followUpAt, alerts: alerts)
            } else if let current {
                guard current.dueAt != followUpAt || current.alerts != alerts else { return }
                guard followUpAt > now() else { throw ScheduledSendError.timeHasPassed }
                let payload = FollowUpPayload(
                    followUpID: current.followUpID, draftID: draft.id.rawValue, alerts: alerts, sent: false,
                    to: (draft.to + draft.cc).map(\.rawValue), subject: draft.subject, from: draft.from.rawValue)
                try await call { try await self.scheduling.update(jobID: current.jobID, dueAt: followUpAt, content: .followUp(payload),
                                                                   accountID: draft.accountID) }
            } else {
                _ = try await scheduleFollowUp(
                    accountID: draft.accountID, draftID: draft.id, followUpID: makeID(), jobID: makeID(),
                    to: (draft.to + draft.cc).map(\.rawValue), subject: draft.subject, alerts: alerts, sent: false, at: followUpAt,
                    from: draft.from.rawValue)
            }
        }
    }

    /// This device's pending reminder made to match (#96): a new time alone moves it (the core changes only a device
    /// job's time); new alerts, recipients or subject (its alert's text) replace it: the new one is scheduled first,
    /// so a failure leaves the old one as it was.
    private func setDeviceReminder(_ current: ScheduledReminder, for draft: Draft, at followUpAt: Date, alerts: Bool) async throws {
        let to = (draft.to + draft.cc).map(\.rawValue)
        let sameContent = current.alerts == alerts && current.to == to && current.subject == draft.subject
        guard current.dueAt != followUpAt || !sameContent else { return }
        guard followUpAt > now() else { throw ScheduledSendError.timeHasPassed }
        if sameContent {
            try await call { try await self.scheduling.update(jobID: current.jobID, kind: .followUp, dueAt: followUpAt, content: nil,
                                                               accountID: draft.accountID) }
            return
        }
        _ = try await scheduleFollowUp(
            accountID: draft.accountID, draftID: draft.id, followUpID: makeID(), jobID: makeID(), to: to, subject: draft.subject,
            alerts: alerts, sent: false, at: followUpAt, from: draft.from.rawValue)
        try await cancel(jobID: current.jobID, accountID: draft.accountID, kind: .followUp)
    }

    /// The pending (not yet due) reminder of a scheduled message, as the Node lists it.
    public func reminder(for draftID: DraftID, accountID: AccountID) async throws -> ScheduledReminder? {
        try await jobs(kind: .followUp, accountID: accountID).lazy.compactMap { job -> ScheduledReminder? in
            guard job.state == "scheduled",
                  let payload = job.content.followUp,
                  payload.draftID == draftID.rawValue, !payload.due, !payload.sent else { return nil }
            return ScheduledReminder(jobID: job.jobID, followUpID: payload.followUpID, dueAt: job.dueAt, alerts: payload.alerts,
                                     onDevice: job.onDevice, to: payload.to, subject: payload.subject)
        }.first
    }

    // MARK: Editing in place

    /// Edit in place (D7), from any device: the Node replaces the held copy if it is still at
    /// `base`'s revision, then every device's row updates. A send that started wins
    /// ("Already sending"); another device's newer save wins too ("changed on another
    /// device"). Returns what the Node holds after the save: the next save's base.
    ///
    /// The Node also moves the revision by itself when it files a saved draft in the
    /// provider's Drafts (append_pending → appended). That is not another device's edit: the
    /// content is unchanged. So when the re-read shows the same content at a newer revision,
    /// the save is tried again there, up to twice. Different content is never accepted,
    /// except this very edit: a save that landed but whose answer said otherwise (or was
    /// lost) is confirmed, not reported as another device's change.
    @discardableResult
    public func saveEdit(_ draft: Draft, jobID: String, base: NodeHeldDraft) async throws -> NodeHeldDraft {
        _ = try Self.sendPayload(for: draft)
        var expected = base
        let mine = try? NodeHeldDraft.saved(draft, revision: base.revision)
        for _ in 0..<3 {
            var landed: NodeHeldDraft?
            // The job is pinned to what this edit's save put on the Node; unpinned when the
            // edit is known only as landed (its save's answer isn't).
            var pin: NodeDraftPin?
            do {
                pin = try await upload(draft, baseRevision: expected.revision)
            } catch ScheduledSendError.failed(let message) {
                try await throwIfNotScheduled(jobID: jobID, accountID: draft.accountID)
                let current: NodeHeldDraft
                do {
                    current = try await heldDraft(draft.id, accountID: draft.accountID, jobID: jobID)
                } catch ScheduledSendError.failed {
                    throw ScheduledSendError.failed(message)
                }
                guard current.revision != expected.revision else { throw ScheduledSendError.failed(message) }
                if let mine, current.sameContent(as: mine) {
                    landed = current // this edit is what the Node holds
                } else {
                    guard current.sameContent(as: expected) else { throw ScheduledSendError.changedElsewhere }
                    expected = current
                    continue
                }
            }
            try await update(jobID: jobID, accountID: draft.accountID, dueAt: nil,
                             content: .send(try Self.sendPayload(for: draft, pin: pin)))
            if let landed { return landed }
            // A confirmed save leaves the Node at the expected revision + 2: +1 when it is
            // taken, +1 when it is filed in Drafts. If filing hasn't finished, the next save's
            // same-content retry covers it.
            let next = UInt64(expected.revision).map { String($0 + 2) } ?? expected.revision
            return (try? NodeHeldDraft.saved(draft, revision: next)) ?? expected
        }
        throw ScheduledSendError.changedElsewhere
    }

    public func jobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [ScheduledMailJob] {
        try await call { try await self.scheduling.jobs(kind: kind, accountID: accountID) }
    }

    private func update(jobID: String, accountID: AccountID, dueAt: Date?, content: ScheduledMailContent?) async throws {
        do {
            try await call { try await self.scheduling.update(jobID: jobID, kind: .scheduledSend, dueAt: dueAt, content: content,
                                                               accountID: accountID) }
        } catch ScheduledSendError.failed(let message) {
            // The Node refuses an update once the job runs.
            try await throwIfNotScheduled(jobID: jobID, accountID: accountID)
            throw ScheduledSendError.failed(message)
        }
    }

    /// After the Node refused a change to a scheduled send: says why when the job is no
    /// longer scheduled, with the same mapping as `cancel` and `heldDraft`. Cancelled is no
    /// longer scheduled, running or done is already sending, failed is not sent. A job still
    /// scheduled (or not listed) is left to the caller's own error.
    private func throwIfNotScheduled(jobID: String, accountID: AccountID) async throws {
        let job = try await jobs(kind: .scheduledSend, accountID: accountID).first { $0.jobID == jobID }
        switch job?.state {
        case "cancelled"?: throw ScheduledSendError.noLongerScheduled
        case "failed"?: throw ScheduledSendError.notSent
        case let state? where state != "scheduled": throw ScheduledSendError.alreadySending
        default: return
        }
    }

    /// Puts the draft on the Node; what the scheduled send pins to it, when known.
    @discardableResult
    private func upload(_ draft: Draft, baseRevision: String? = nil) async throws -> NodeDraftPin? {
        let outcome: NodeDraftUploadOutcome
        do {
            outcome = try await uploader.upload(draft, baseRevision: baseRevision)
        } catch is CancellationError {
            throw CancellationError()
        } catch PlainpostError.validationFailed(let message) {
            throw ScheduledSendError.failed(message)
        } catch {
            throw ScheduledSendError.failed("The draft couldn't be saved to \(NodeWording.current.yourName).")
        }
        switch outcome {
        case let .confirmed(pin): return pin
        case .nodeUnreachable: throw ScheduledSendError.nodeUnreachable
        case let .failed(message): throw ScheduledSendError.failed(message)
        }
    }

    /// Every scheduling call's error as the service's: the core's outcome through the shared copy
    /// (`ScheduleAvailabilityCopy`), a held draft's read (`NodeSchedulingError`) as before.
    private func call<T>(_ body: @escaping () async throws -> T) async throws -> T {
        do {
            return try await body()
        } catch is CancellationError {
            throw CancellationError()
        } catch ScheduledMailError.nodeUnreachable, NodeSchedulingError.nodeUnreachable {
            throw ScheduledSendError.nodeUnreachable
        } catch let error as ScheduledMailError {
            throw ScheduledSendError.failed(ScheduleAvailabilityCopy.message(for: error, feature: .sendLater))
        } catch NodeSchedulingError.notNodeBacked {
            throw ScheduledSendError.failed(ScheduleAvailabilityCopy.message(for: .needsSync, feature: .sendLater))
        } catch NodeSchedulingError.rejected {
            // The Node sends no reason with a refusal; the times are checked here first.
            throw ScheduledSendError.failed(Self.refusedMessage)
        } catch NodeSchedulingError.sendingLimitReached {
            throw ScheduledSendError.failed(ScheduleAvailabilityCopy.message(for: .sendingLimitReached, feature: .sendLater))
        } catch NodeSchedulingError.hostedPaused {
            throw ScheduledSendError.failed(ScheduleAvailabilityCopy.message(for: .hostedPaused, feature: .sendLater))
        } catch NodeSchedulingError.hostedSuspended {
            throw ScheduledSendError.failed(ScheduleAvailabilityCopy.message(for: .hostedSuspended, feature: .sendLater))
        } catch NodeSchedulingError.invalid {
            throw ScheduledSendError.failed(ScheduleAvailabilityCopy.message(for: .invalid, feature: .sendLater))
        } catch let error as ScheduledSendError {
            throw error
        } catch PlainpostError.validationFailed(let message) {
            throw ScheduledSendError.failed(message)
        } catch {
            throw ScheduledSendError.failed(ScheduleAvailabilityCopy.message(for: .invalid, feature: .sendLater))
        }
    }
}
