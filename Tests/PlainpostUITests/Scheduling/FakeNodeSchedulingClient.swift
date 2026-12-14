import Foundation
import PlainpostCore
@testable import PlainpostUI

/// An in-memory Sync Node scheduler behind the core's routed scheduling (`ScheduledMailClient`, CR-8) and the bulk
/// jobs (`NodeBulkMailScheduling`). `unreachable` makes every call answer like fallback (`nodeUnreachable`).
/// Like the Node, a repeated identical schedule replays (the core's idempotency key follows the operation), and
/// another schedule under a used job ID is refused. Jobs are kept as the Node keeps them, payload bytes included
/// (`stored`), so a test reads what the core would have written.
actor FakeNodeSchedulingClient: ScheduledMailClient, NodeBulkMailScheduling {
    struct Stored: Equatable {
        var accountID: AccountID
        var job: NodeScheduledJob
    }

    private(set) var stored: [String: Stored] = [:]
    private(set) var calls: [String] = []
    var unreachable = false
    var refuseUpdatesWhileRunning = true
    /// The next schedule is applied, then answers as unreachable (its answer was lost).
    private var loseNextScheduleAnswer = false
    /// Schedules of this kind are refused.
    private var refusedKind: NodeScheduledJobKind?
    /// Cancels are answered as unreachable.
    private var cancelUnreachable = false
    /// Like the Node, a send must stay before its pending reminder, checked against the other
    /// job's committed time on every schedule and update.
    var checksSendBeforeReminder = true

    func setUnreachable(_ value: Bool) { unreachable = value }
    /// A retry of a schedule whose answer was lost is refused, as when the broker had to sign
    /// it again (the Node answers 409 for the key with other bytes, relayed as `conflicted`).
    private var refusesReplays = false
    func refuseReplays() { refusesReplays = true }
    /// Listings fail as unreachable; writes still go.
    private var listingUnreachable = false
    func setListingUnreachable(_ value: Bool) { listingUnreachable = value }
    func loseTheNextScheduleAnswer() { loseNextScheduleAnswer = true }
    func refuseSchedules(of kind: NodeScheduledJobKind?) { refusedKind = kind }
    private var refusedJobs: Set<String> = []
    func refuseScheduling(ofJobs jobIDs: Set<String>) { refusedJobs = jobIDs }
    func removeJob(_ jobID: String) { stored[jobID] = nil }
    /// Schedules of this kind answer a hosted Node's daily sending cap.
    private var limitedKind: NodeScheduledJobKind?
    func limitSchedules(of kind: NodeScheduledJobKind?) { limitedKind = kind }
    private var paused = false
    func pauseSchedules() { paused = true }
    private var suspended = false
    func suspendSchedules() { suspended = true }
    func setCancelUnreachable(_ value: Bool) { cancelUnreachable = value }
    /// The next cancel is applied, then answers as unreachable (its answer was lost).
    private var loseNextCancelAnswer = false
    func loseTheNextCancelAnswer() { loseNextCancelAnswer = true }
    /// Cancels of this one job are answered as unreachable (the others are applied).
    private var failingCancels: Set<String> = []
    func failCancels(of jobID: String) { failingCancels.insert(jobID) }
    /// Like the Node's OnScheduled: a second active scheduled send for a draft is refused.
    private var refusesSecondJobForADraft = false
    func refuseASecondJobForADraft() { refusesSecondJobForADraft = true }

    func setState(_ jobID: String, _ state: String, lateBySeconds: Int? = nil, lastError: String? = nil) {
        guard var entry = stored[jobID] else { return }
        let job = entry.job
        entry.job = NodeScheduledJob(jobID: job.jobID, kind: job.kind, dueAt: job.dueAt, payload: job.payload,
                                     state: state, lateBySeconds: lateBySeconds, lastError: lastError)
        stored[jobID] = entry
    }

    func remove(_ jobID: String) { stored[jobID] = nil }

    func job(_ jobID: String) -> NodeScheduledJob? { stored[jobID]?.job }

    // MARK: ScheduledMailClient (the core's outcomes)

    func schedule(jobID: String, content: ScheduledMailContent, dueAt: Date, accountID: AccountID) async throws {
        try await routed { try await self.schedule(jobID: jobID, kind: content.kind, dueAt: dueAt, payload: Self.payload(content), accountID: accountID) }
    }

    func update(jobID: String, kind: NodeScheduledJobKind, dueAt: Date?, content: ScheduledMailContent?, accountID: AccountID) async throws {
        try await routed { try await self.update(jobID: jobID, dueAt: dueAt, payload: content.map(Self.payload), accountID: accountID) }
    }

    func cancel(jobID: String, kind: NodeScheduledJobKind, accountID: AccountID) async throws {
        try await routed { try await self.cancel(jobID: jobID, accountID: accountID) }
    }

    func jobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [ScheduledMailJob] {
        try await routed { try await self.nodeJobs(kind: kind, accountID: accountID) }.compactMap(Self.job)
    }

    // MARK: NodeBulkMailScheduling

    func scheduleBulkMail(jobID: String, dueAt: Date, payload: Data, accountID: AccountID) async throws {
        try await schedule(jobID: jobID, kind: .bulkMail, dueAt: dueAt, payload: payload, accountID: accountID)
    }

    func bulkMailJobs(accountID: AccountID) async throws -> [NodeScheduledJob] {
        try await nodeJobs(kind: .bulkMail, accountID: accountID)
    }

    /// The core's outcome for the Node's answer (`ScheduleMail`'s mapping).
    private func routed<T>(_ body: () async throws -> T) async throws -> T {
        do {
            return try await body()
        } catch let error as NodeSchedulingError {
            switch error {
            case .notNodeBacked: throw ScheduledMailError.needsSync
            case .nodeUnreachable: throw ScheduledMailError.nodeUnreachable
            case .rejected: throw ScheduledMailError.rejected
            case .sendingLimitReached: throw ScheduledMailError.sendingLimitReached
            case .hostedPaused: throw ScheduledMailError.hostedPaused
            case .hostedSuspended: throw ScheduledMailError.hostedSuspended
            case .invalid: throw ScheduledMailError.invalid
            }
        }
    }

    /// The bytes the core would build for `content` (the Node's payload).
    static func payload(_ content: ScheduledMailContent) -> Data {
        switch content {
        case let .snooze(payload): (try? ScheduledMailPayloadCodec.encode(payload)) ?? Data()
        case let .send(payload): (try? ScheduledMailPayloadCodec.encode(payload)) ?? Data()
        case let .followUp(payload): (try? ScheduledMailPayloadCodec.encode(payload)) ?? Data()
        }
    }

    /// A listed Node job as the core reads it back (`ScheduledMail`'s target); nil for a payload it can't read.
    static func job(_ job: NodeScheduledJob) -> ScheduledMailJob? {
        let content: ScheduledMailContent
        switch job.kind {
        case .snoozeReturn:
            guard let payload = ScheduledMailPayloadCodec.decode(SnoozePayload.self, from: job.payload) else { return nil }
            content = .snooze(payload)
        case .scheduledSend:
            guard let payload = ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: job.payload) else { return nil }
            content = .send(payload)
        case .followUp:
            guard let payload = ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: job.payload) else { return nil }
            content = .followUp(payload)
        case .bulkMail:
            return nil
        }
        return ScheduledMailJob(jobID: job.jobID, dueAt: job.dueAt, content: content, state: job.state,
                                lateBySeconds: job.lateBySeconds, lastError: job.lastError)
    }

    // MARK: The Node's own rules (payload bytes)

    func schedule(jobID: String, kind: NodeScheduledJobKind, dueAt: Date, payload: Data, accountID: AccountID) async throws {
        calls.append("schedule \(kind.rawValue) \(jobID)")
        guard !unreachable else { throw NodeSchedulingError.nodeUnreachable }
        guard refusedKind != kind, !refusedJobs.contains(jobID) else { throw NodeSchedulingError.rejected }
        guard limitedKind != kind else { throw NodeSchedulingError.sendingLimitReached }
        guard !paused else { throw NodeSchedulingError.hostedPaused }
        guard !suspended else { throw NodeSchedulingError.hostedSuspended }
        guard keepsSendBeforeReminder(kind: kind, dueAt: dueAt, payload: payload, accountID: accountID, excluding: jobID) else {
            throw NodeSchedulingError.rejected
        }
        if refusesSecondJobForADraft, kind == .scheduledSend, stored[jobID] == nil,
           let draftID = ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: payload)?.draftID,
           stored.values.contains(where: {
               $0.job.kind == .scheduledSend && $0.job.state == "scheduled"
                   && ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: $0.job.payload)?.draftID == draftID
           }) {
            throw NodeSchedulingError.rejected
        }
        if stored[jobID] != nil, refusesReplays { throw NodeSchedulingError.rejected }
        if let existing = stored[jobID] {
            // The same operation again replays its answer; anything else under that ID is refused.
            guard existing.accountID == accountID, existing.job.kind == kind, existing.job.dueAt == dueAt,
                  existing.job.payload == payload else { throw NodeSchedulingError.rejected }
            return
        }
        stored[jobID] = Stored(accountID: accountID,
                               job: NodeScheduledJob(jobID: jobID, kind: kind, dueAt: dueAt, payload: payload, state: "scheduled",
                                                     lateBySeconds: nil, lastError: nil))
        if loseNextScheduleAnswer {
            loseNextScheduleAnswer = false
            throw NodeSchedulingError.nodeUnreachable
        }
    }

    func update(jobID: String, dueAt: Date?, payload: Data?, accountID: AccountID) async throws {
        calls.append("update \(jobID)")
        guard !unreachable else { throw NodeSchedulingError.nodeUnreachable }
        guard let entry = stored[jobID], entry.accountID == accountID else { throw NodeSchedulingError.rejected }
        if refuseUpdatesWhileRunning, entry.job.state != "scheduled" {
            throw NodeSchedulingError.rejected // the Node changes only scheduled jobs
        }
        let job = entry.job
        guard keepsSendBeforeReminder(kind: job.kind, dueAt: dueAt ?? job.dueAt, payload: payload ?? job.payload,
                                      accountID: accountID, excluding: jobID) else { throw NodeSchedulingError.rejected }
        stored[jobID]?.job = NodeScheduledJob(jobID: jobID, kind: job.kind, dueAt: dueAt ?? job.dueAt,
                                              payload: payload ?? job.payload, state: job.state, lateBySeconds: nil, lastError: nil)
    }

    func cancel(jobID: String, accountID: AccountID) async throws {
        calls.append("cancel \(jobID)")
        guard !failingCancels.contains(jobID) else { throw NodeSchedulingError.nodeUnreachable }
        guard !unreachable, !cancelUnreachable else { throw NodeSchedulingError.nodeUnreachable }
        guard let entry = stored[jobID], entry.accountID == accountID, entry.job.state == "scheduled" else {
            throw NodeSchedulingError.rejected
        }
        setState(jobID, "cancelled")
        defer {
            if loseNextCancelAnswer { loseNextCancelAnswer = false }
        }
        // Like the Node, a cancelled send never starts its reminder's clock: that goes too.
        if entry.job.kind == .scheduledSend,
           let draftID = ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: entry.job.payload)?.draftID {
            for (id, other) in stored where other.job.kind == .followUp && other.job.state == "scheduled" {
                if let payload = ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: other.job.payload),
                   payload.draftID == draftID, !payload.sent, !payload.due {
                    setState(id, "cancelled")
                }
            }
        }
        if loseNextCancelAnswer { throw NodeSchedulingError.nodeUnreachable }
    }

    private func keepsSendBeforeReminder(kind: NodeScheduledJobKind, dueAt: Date, payload: Data, accountID: AccountID,
                                         excluding jobID: String) -> Bool {
        guard checksSendBeforeReminder else { return true }
        let others = stored.values.filter { $0.accountID == accountID && $0.job.jobID != jobID && $0.job.state == "scheduled" }
        switch kind {
        case .scheduledSend:
            guard let draftID = ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: payload)?.draftID else { return true }
            return !others.contains { other in
                guard other.job.kind == .followUp,
                      let reminder = ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: other.job.payload),
                      reminder.draftID == draftID, !reminder.sent, !reminder.due else { return false }
                return other.job.dueAt <= dueAt
            }
        case .followUp:
            guard let reminder = ScheduledMailPayloadCodec.decode(FollowUpPayload.self, from: payload),
                  !reminder.sent, !reminder.due else { return true }
            return !others.contains { other in
                other.job.kind == .scheduledSend
                    && ScheduledMailPayloadCodec.decode(ScheduledSendPayload.self, from: other.job.payload)?.draftID == reminder.draftID
                    && other.job.dueAt >= dueAt
            }
        case .snoozeReturn, .bulkMail:
            return true
        }
    }

    func nodeJobs(kind: NodeScheduledJobKind, accountID: AccountID) async throws -> [NodeScheduledJob] {
        guard !unreachable, !listingUnreachable else { throw NodeSchedulingError.nodeUnreachable }
        return stored.values.filter { $0.accountID == accountID && $0.job.kind == kind }.map(\.job).sorted { $0.dueAt < $1.dueAt }
    }
}

/// A Node draft upload that answers what the test sets. With `nodeRevision` set, it acts
/// like the Node's compare-and-set: a save at another base revision is refused.
final class FakeNodeDraftUploader: NodeDraftUploading, @unchecked Sendable {
    private let lock = NSLock()
    private var _outcome: NodeDraftUploadOutcome = .confirmed(pin: nil)
    private var _uploaded: [Draft] = []
    private var _bases: [String?] = []
    private var _nodeRevision: String?

    var outcome: NodeDraftUploadOutcome {
        get { lock.withLock { _outcome } }
        set { lock.withLock { _outcome = newValue } }
    }
    var nodeRevision: String? {
        get { lock.withLock { _nodeRevision } }
        set { lock.withLock { _nodeRevision = newValue } }
    }
    var uploaded: [Draft] { lock.withLock { _uploaded } }
    var bases: [String?] { lock.withLock { _bases } }

    func upload(_ draft: Draft, baseRevision: String?) async throws -> NodeDraftUploadOutcome {
        lock.withLock {
            _uploaded.append(draft)
            _bases.append(baseRevision)
            if let baseRevision, let node = _nodeRevision, baseRevision != node {
                return .failed("The draft changed on your server.")
            }
            return _outcome
        }
    }
}

extension ScheduledMailJob {
    /// The job's Node payload bytes, for tests that read what the core would have written.
    var payload: Data { FakeNodeSchedulingClient.payload(content) }
}

/// Held drafts the "Node" serves, by draft ID; a missing one is `.rejected` (not held).
actor FakeNodeHeldDraftReader: NodeHeldDraftReading {
    private var drafts: [DraftID: NodeHeldDraft] = [:]
    private(set) var reads: [DraftID] = []

    func hold(_ held: NodeHeldDraft) { drafts[held.draftID] = held }
    func release(_ draftID: DraftID) { drafts[draftID] = nil }

    /// Holds `draft` as a Send Later save would have stored it at `revision`, Markdown
    /// source included.
    func hold(_ draft: Draft, revision: String) throws {
        drafts[draft.id] = try NodeHeldDraft.saved(draft, revision: revision)
    }

    func heldDraft(_ draftID: DraftID, accountID: AccountID) async throws -> NodeHeldDraft {
        reads.append(draftID)
        guard let held = drafts[draftID] else { throw NodeSchedulingError.rejected }
        return held
    }
}
