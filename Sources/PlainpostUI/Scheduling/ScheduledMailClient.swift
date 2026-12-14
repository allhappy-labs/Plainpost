import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// What a scheduled mail job acts on, as the shells know it (CR-8): the core builds the job's payload from it, for
/// this device's job runner or the account's Sync Node, so no shell encodes one.
public enum ScheduledMailContent: Equatable, Sendable {
    /// A Remind Me: `mode` standard is a snooze, If no reply and Regardless a reminder. `manual` only on an update
    /// (Unsnooze: due now, no push).
    case snooze(SnoozePayload)
    case send(ScheduledSendPayload)
    case followUp(FollowUpPayload)

    public var kind: NodeScheduledJobKind {
        switch self {
        case .snooze: .snoozeReturn
        case .send: .scheduledSend
        case .followUp: .followUp
        }
    }

    public var snooze: SnoozePayload? { if case let .snooze(value) = self { value } else { nil } }
    public var send: ScheduledSendPayload? { if case let .send(value) = self { value } else { nil } }
    public var followUp: FollowUpPayload? { if case let .followUp(value) = self { value } else { nil } }
}

/// One scheduled mail job where it runs (`ScheduledMail`): on this device or the account's Node.
public struct ScheduledMailJob: Equatable, Sendable {
    public let jobID: String
    public let kind: NodeScheduledJobKind
    public let dueAt: Date
    public let content: ScheduledMailContent
    /// scheduled | running | done | failed | cancelled (a device job's own states read the same).
    public let state: String
    public let lateBySeconds: Int?
    public let lastError: String?
    /// This device runs it (a Direct account's job, CR-12), not the account's Node.
    public let onDevice: Bool
    /// A device job that ended without its effect: the core's reason (a Send Later's `missed`, `sendUncertain`, …).
    public let deviceFailure: CoreAPIV1.CoreJobFailure?

    public init(jobID: String, dueAt: Date, content: ScheduledMailContent, state: String, lateBySeconds: Int? = nil, lastError: String? = nil,
                onDevice: Bool = false, deviceFailure: CoreAPIV1.CoreJobFailure? = nil) {
        self.jobID = jobID
        self.kind = content.kind
        self.dueAt = dueAt
        self.content = content
        self.state = state
        self.lateBySeconds = lateBySeconds
        self.lastError = lastError
        self.onDevice = onDevice
        self.deviceFailure = deviceFailure
    }
}

/// Why a routed scheduling call did nothing (`mailScheduleOutcome`, and the core's refusals). Shared copy for each:
/// `ScheduleAvailabilityCopy`.
public enum ScheduledMailError: Error, Equatable, Sendable {
    /// A Direct account's Send Later or follow-up on a device that keeps no such job: Plainpost Sync runs it.
    case needsSync
    /// The account is in fallback, its Node has no reachable client, or no answer came: nothing is held, but a lost
    /// answer may have landed.
    case nodeUnreachable
    /// The Node's capabilities were read and don't list the feature: the server needs an update.
    case nodeLacksFeature
    /// The Node rejected or conflicted it (a job that already ran, a reused key), or a device job had already run.
    case rejected
    /// The time or order is refused; the core's copy.
    case refused(String)
    /// A hosted Node's sending cap; nothing was queued.
    case sendingLimitReached
    case hostedPaused
    case hostedSuspended
    /// The request itself was refused before anything was sent (a target missing what it needs, too large).
    case invalid
}

/// Send Later, follow-ups and Remind Me as the core routes them (CR-7's `ScheduleMail`, `UpdateScheduledMail`,
/// `CancelScheduledMail`, `ScheduledMail`), shared by iPhone and Mac. Each throws `ScheduledMailError` for an outcome
/// other than applied; a call that got no answer throws `.nodeUnreachable` (it may have landed: the core keeps the
/// signed request, and the same call again is the same request).
public protocol ScheduledMailClient: Sendable {
    func schedule(jobID: String, content: ScheduledMailContent, dueAt: Date, accountID: AccountID) async throws
    /// A new time, new content, or both. `kind` names the job when `content` is nil.
    func update(jobID: String, kind: NodeScheduledJobKind, dueAt: Date?, content: ScheduledMailContent?, accountID: AccountID) async throws
    func cancel(jobID: String, kind: NodeScheduledJobKind, accountID: AccountID) async throws
    /// The account's jobs of `kind`, in due order (`snoozeReturn`: snoozes and reminders together).
    func jobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [ScheduledMailJob]
}

extension ScheduledMailClient {
    public func update(jobID: String, dueAt: Date?, content: ScheduledMailContent, accountID: AccountID) async throws {
        try await update(jobID: jobID, kind: content.kind, dueAt: dueAt, content: content, accountID: accountID)
    }
}

/// `ScheduledMailClient` over the store's core writer: the iPhone's own core, the Mac app's service writer over its
/// core channel (the requests are app-admitted). The core picks device or Node, signs, keys and submits.
public struct CoreScheduledMailClient: ScheduledMailClient {
    private let request: @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result
    /// The core's finished jobs of an account (`Jobs`, done and failed: kept 7 days), read where a Send Later runs on
    /// this device: `ScheduledMail` lists only live device jobs, and a held copy settles by how its job ended.
    private let finishedJobs: @Sendable (AccountID) async throws -> [CoreAPIV1.CoreJob]

    public init(store: SQLiteMailStore) {
        request = { [store] request in
            guard let writer = store.coreMailWriter else { throw ScheduledMailError.nodeUnreachable }
            return try await writer.scheduledMailRequest(request)
        }
        finishedJobs = { [store] accountID in
            try store.coreReads().jobs(.init(accountID: accountID.rawValue, states: [.done, .failed]))
        }
    }

    /// Test seam: `request` answers as the core would.
    public init(request: @escaping @Sendable (CoreAPIV1.Request) async throws -> CoreAPIV1.Result,
                finishedJobs: @escaping @Sendable (AccountID) async throws -> [CoreAPIV1.CoreJob] = { _ in [] }) {
        self.request = request
        self.finishedJobs = finishedJobs
    }

    public func schedule(jobID: String, content: ScheduledMailContent, dueAt: Date, accountID: AccountID) async throws {
        let (kind, target) = Self.target(content)
        try Self.check(try await answer(.scheduleMail(.init(
            accountID: accountID.rawValue, scheduleKind: kind, jobID: jobID, dueAt: Self.seconds(dueAt), target: target))))
    }

    public func update(jobID: String, kind: NodeScheduledJobKind, dueAt: Date?, content: ScheduledMailContent?, accountID: AccountID) async throws {
        let target = content.map(Self.target)
        try Self.check(try await answer(.updateScheduledMail(.init(
            accountID: accountID.rawValue, scheduleKind: try target?.0 ?? Self.scheduleKind(kind), jobID: jobID,
            dueAt: dueAt.map(Self.seconds), target: target?.1))))
    }

    public func cancel(jobID: String, kind: NodeScheduledJobKind, accountID: AccountID) async throws {
        try Self.check(try await answer(.cancelScheduledMail(.init(
            accountID: accountID.rawValue, scheduleKind: try Self.scheduleKind(kind), jobID: jobID))))
    }

    public func jobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [ScheduledMailJob] {
        // Snoozes and reminders are one Node job kind and one list here; the core reads them as two.
        let kinds: [CoreAPIV1.MailScheduleKind] = kind == .snoozeReturn ? [.snooze, .remind] : [try Self.scheduleKind(kind)]
        var listed: [ScheduledMailJob] = []
        for scheduleKind in kinds {
            let result: CoreAPIV1.Result
            do {
                result = try await request(.scheduledMail(.init(accountID: accountID.rawValue, scheduleKind: scheduleKind)))
            } catch {
                throw Self.error(error)
            }
            guard case .scheduledMailResult(let read) = result else { throw ScheduledMailError.nodeUnreachable }
            if let failure = Self.failure(read.outcome, message: nil) { throw failure }
            listed += read.jobs.compactMap(Self.job)
            // This device's Send Laters that ended: how each went settles its held copy (sent, or back in Drafts).
            if scheduleKind == .sendLater, read.route == .device {
                listed += try await finishedJobs(accountID).compactMap(Self.finishedSend)
            }
        }
        return listed.sorted { $0.dueAt < $1.dueAt }
    }

    /// A finished device Send Later as a listed job: done, or failed with the core's reason.
    static func finishedSend(_ job: CoreAPIV1.CoreJob) -> ScheduledMailJob? {
        guard job.jobKind == .directSendLater, let send = job.undoSend,
              job.state == .done || job.state == .failed else { return nil }
        return ScheduledMailJob(
            jobID: job.jobID, dueAt: Date(timeIntervalSince1970: job.dueAt),
            content: .send(ScheduledSendPayload(draftID: send.draftID, to: [], subject: "", undoSend: false, pin: nil)),
            state: job.state.rawValue, lastError: job.failureMessage, onDevice: true,
            deviceFailure: job.state == .failed ? (job.failure ?? .unknown("")) : nil)
    }

    private func answer(_ call: CoreAPIV1.Request) async throws -> CoreAPIV1.ScheduleMailResult {
        let result: CoreAPIV1.Result
        do {
            result = try await request(call)
        } catch {
            throw Self.error(error)
        }
        guard case .scheduleMailResult(let answer) = result else { throw ScheduledMailError.nodeUnreachable }
        return answer
    }

    private static func check(_ answer: CoreAPIV1.ScheduleMailResult) throws {
        if let failure = failure(answer.outcome, message: answer.message) { throw failure }
    }

    /// The outcome as an error; nil for applied. An outcome this build doesn't know is read as no answer: it may
    /// have landed, so nothing is reported as not scheduled.
    static func failure(_ outcome: CoreAPIV1.MailScheduleOutcome, message: String?) -> ScheduledMailError? {
        switch outcome {
        case .applied: nil
        case .needsSync: .needsSync
        case .nodeUnreachable: .nodeUnreachable
        case .nodeLacksFeature: .nodeLacksFeature
        case .rejected: .rejected
        case .refused: .refused(message ?? "")
        case .sendingLimitReached: .sendingLimitReached
        case .hostedPaused: .hostedPaused
        case .hostedSuspended: .hostedSuspended
        case .unknown: .nodeUnreachable
        }
    }

    /// A thrown call: a definite refusal by the core (`validationFailed`, the store's mapping of invalid_request and
    /// the store refusals) is `.invalid`, cancellation stays, anything else (no writer, the channel down) is no answer.
    private static func error(_ error: Error) -> Error {
        switch error {
        case is CancellationError: error
        case let error as ScheduledMailError: error
        case PlainpostError.validationFailed, PlainpostError.permissionDenied: ScheduledMailError.invalid
        case let error as PlainpostError: error
        default: ScheduledMailError.nodeUnreachable
        }
    }

    static func scheduleKind(_ kind: NodeScheduledJobKind) throws -> CoreAPIV1.MailScheduleKind {
        switch kind {
        // A time-only change: snooze and Remind Me route alike and are one Node job kind.
        case .snoozeReturn: .snooze
        case .scheduledSend: .sendLater
        case .followUp: .followUp
        // Bulk jobs aren't routed scheduling: the core's bulk intents (#46) and the sweep (`NodeBulkMailScheduling`).
        case .bulkMail: throw ScheduledMailError.invalid
        }
    }

    static func target(_ content: ScheduledMailContent) -> (CoreAPIV1.MailScheduleKind, CoreAPIV1.MailScheduleTarget) {
        switch content {
        case let .snooze(snooze):
            return (snooze.mode == .standard ? .snooze : .remind, .init(snooze: .init(
                messageID: snooze.messageID, subject: snooze.subject, sender: snooze.sender,
                mode: CoreAPIV1.CoreReminderMode(rawValue: snooze.mode.rawValue), conversationKey: snooze.conversationKey,
                manual: snooze.manual ? true : nil)))
        case let .send(send):
            return (.sendLater, .init(send: .init(
                draftID: send.draftID, to: send.to, subject: send.subject, undoSend: send.undoSend ? true : nil,
                draftDigest: send.draftDigest, draftRevision: send.draftRevision)))
        case let .followUp(followUp):
            return (.followUp, .init(followUp: .init(
                draftID: followUp.draftID, followUpID: followUp.followUpID, alerts: followUp.alerts, sent: followUp.sent,
                to: followUp.to, subject: followUp.subject, from: followUp.from)))
        }
    }

    /// A listed job's content; nil for one this build can't read (the core already leaves out unreadable payloads).
    static func job(_ job: CoreAPIV1.ScheduledMailJob) -> ScheduledMailJob? {
        let content: ScheduledMailContent
        if let snooze = job.target.snooze {
            content = .snooze(SnoozePayload(
                messageID: snooze.messageID, subject: snooze.subject, sender: snooze.sender, manual: snooze.manual ?? false,
                mode: snooze.mode.flatMap { ReminderMode(rawValue: $0.rawValue) } ?? (job.scheduleKind == .remind ? .ifNoReply : .standard),
                conversationKey: snooze.conversationKey))
        } else if let send = job.target.send {
            content = .send(ScheduledSendPayload(
                draftID: send.draftID, to: send.to ?? [], subject: send.subject ?? "", undoSend: send.undoSend ?? false,
                pin: send.draftDigest.flatMap { digest in send.draftRevision.map { NodeDraftPin(revision: $0, digest: digest) } }))
        } else if let followUp = job.target.followUp {
            content = .followUp(FollowUpPayload(
                followUpID: followUp.followUpID ?? job.jobID, draftID: followUp.draftID, alerts: followUp.alerts,
                sent: followUp.sent ?? false, to: followUp.to ?? [], subject: followUp.subject ?? "", due: followUp.due ?? false))
        } else {
            return nil
        }
        return ScheduledMailJob(jobID: job.jobID, dueAt: Date(timeIntervalSince1970: job.dueAt), content: content, state: job.state,
                                lateBySeconds: job.lateBySeconds, lastError: job.lastError, onDevice: job.route == .device)
    }

    private static func seconds(_ date: Date) -> Double { date.timeIntervalSince1970.rounded(.down) }
}
