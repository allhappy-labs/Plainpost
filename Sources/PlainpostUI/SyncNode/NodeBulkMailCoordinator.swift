import Foundation
import PlainpostCore
import PlainpostDB

/// Hands Get Me To Zero's sweep on Sync Node accounts to the Node as `bulk_mail` jobs carrying
/// its settings, and keeps the rows out of the lists from then until the Node finished (spec
/// 2026-11-03 Node bulk mail jobs). Only where the backend has no store-first route: there a
/// sweep, like a selection's Done, Trash or Move, is a `PerformAction`, which the core sends to
/// the Node as one bulk intent (#46, client-runtime design §19). The device doesn't wait on the
/// provider: once a job is scheduled the action is done here.
///
/// The hide rows are written before the job is scheduled, so a job whose schedule wasn't
/// answered (Node unreachable, app quit) is scheduled again later under the same job ID. A job
/// settles once the Node lists it finished and the mirror shows its moves (or `settleGrace`
/// after the Node finished): rows still in their mailbox come back, with a toast. Jobs an older
/// build scheduled for a selection (message IDs, Trash or Move) settle the same way.
@MainActor
final class NodeBulkMailCoordinator {
    /// How long a finished job waits for the mirror to show its moves before it settles anyway:
    /// 20 s, plus 10 ms a row (a large sweep's deltas take a while), at most 5 minutes.
    static func settleGrace(rows: Int) -> TimeInterval { min(20 + Double(rows) * 0.01, 300) }
    static let settleGrace: TimeInterval = settleGrace(rows: 0)
    /// A job the Node never reported finished stops hiding its rows after this.
    static let hideLimit: TimeInterval = 24 * 3_600
    static let pollInterval: Duration = .seconds(5)
    static let slowPollInterval: Duration = .seconds(30)

    var reportFailure: @MainActor (String) -> Void = { _ in }
    /// The lists read the store again (rows came back).
    var didChange: @MainActor () -> Void = {}
    /// Asks the mirror for a pass, so a finished job's moves arrive.
    var wakeMirror: @MainActor () async -> Void = {}

    private let store: SQLiteMailStore
    /// The jobs' writes to the moved tables: the core-backed writer (the iPhone's, P4-f1; the Mac
    /// service's through its channel, P4-f2), or `RefusingNodeHostMailWriter` without one (R4-F4).
    private let writer: any NodeHostMailWriting
    private let scheduling: any NodeBulkMailScheduling
    private let nodeAccounts: @MainActor () -> Set<AccountID>
    private let now: () -> Date
    private let makeJobID: () -> String
    private let polls: Bool
    /// When each job was first seen finished, for `settleGrace`.
    private var finishedAt: [String: Date] = [:]
    /// Jobs whose schedule is on its way: nothing schedules them again meanwhile.
    private var inFlight: Set<String> = []
    private var reconciling = false
    private var listingFailed = false
    private var poller: Task<Void, Never>?

    init(
        store: SQLiteMailStore,
        writer: any NodeHostMailWriting,
        scheduling: any NodeBulkMailScheduling,
        nodeAccounts: @escaping @MainActor () -> Set<AccountID>,
        now: @escaping () -> Date = Date.init,
        makeJobID: @escaping () -> String = { "bm-" + UUID().uuidString.lowercased() },
        polls: Bool = true
    ) {
        self.store = store
        self.writer = writer
        self.scheduling = scheduling
        self.nodeAccounts = nodeAccounts
        self.now = now
        self.makeJobID = makeJobID
        self.polls = polls
    }

    /// Takes Get Me To Zero's messages of Node accounts (whatever their links: the Node selects
    /// by the settings itself): hides them and schedules one job per account. Returns, for each
    /// message taken, whether it was handed over (true) or the Node refused it (false: it shows
    /// again). Messages not in the result (other accounts) aren't taken.
    func take(
        messageIDs: [String], shownIn mailboxPath: String?, sweep: NodeBulkMailPayload.Sweep, conversationKeys: [String: String]
    ) async -> [String: Bool] {
        let nodes = nodeAccounts()
        let local = messageIDs.map { MessageID($0) }
        guard !nodes.isEmpty, let accounts = try? store.accountIDs(ofMessages: local) else { return [:] }
        var byAccount: [AccountID: [String]] = [:]
        for id in messageIDs {
            guard let account = accounts[MessageID(id)], nodes.contains(account) else { continue }
            byAccount[account, default: []].append(id)
        }
        let path = mailboxPath ?? "INBOX"
        var taken: [String: Bool] = [:]
        for (account, ids) in byAccount.sorted(by: { $0.key.rawValue < $1.key.rawValue }) {
            let accepted = await hand(NodeBulkMailPayload(sweep: sweep), rows: ids, account: account, mailboxPath: path, conversationKeys: conversationKeys)
            for id in ids { taken[id] = accepted }
        }
        startPolling()
        return taken
    }

    /// Schedules what wasn't scheduled and settles what the Node finished. Runs on the poll,
    /// and on foreground.
    func reconcile() async {
        guard !reconciling else { return }
        reconciling = true
        defer { reconciling = false }
        guard let jobs = try? store.pendingNodeBulkJobs(), !jobs.isEmpty else { return }
        var changed = false
        var waitingOnMirror = false
        var failedListing = false
        let nodes = nodeAccounts()
        for account in Set(jobs.map(\.accountID)).sorted(by: { $0.rawValue < $1.rawValue }) {
            let accountJobs = jobs.filter { $0.accountID == account && !inFlight.contains($0.jobID) }
            // No longer a working Node account (moved to Direct, in fallback, removed), or
            // hidden for too long: the rows show again, whatever the Node does later.
            let stale = accountJobs.filter { !nodes.contains(account) || now().timeIntervalSince($0.createdAt) > Self.hideLimit }
            for job in stale {
                changed = true
                release(job, report: false)
            }
            let live = accountJobs.filter { job in !stale.contains { $0.jobID == job.jobID } }
            guard !live.isEmpty else { continue }
            guard let listed = try? await scheduling.bulkMailJobs(accountID: account) else {
                failedListing = true
                continue
            }
            let byID = Dictionary(listed.map { ($0.jobID, $0) }, uniquingKeysWith: { first, _ in first })
            for job in live {
                guard job.scheduled || byID[job.jobID] != nil else {
                    switch await schedule(job) {
                    case .scheduled: try? writer.markNodeBulkJobScheduled(jobID: job.jobID)
                    case .later: break
                    case .refused:
                        changed = true
                        release(job, report: true, failedRows: job.rows)
                    }
                    continue
                }
                if !job.scheduled { try? writer.markNodeBulkJobScheduled(jobID: job.jobID) }
                // A scheduled job no longer listed (pruned) has finished long ago.
                let state = byID[job.jobID]?.state ?? "done"
                guard ["done", "failed", "cancelled"].contains(state) else { continue }
                let left = (try? store.nodeBulkRowsStillInMailbox(jobID: job.jobID)) ?? []
                let finished = finishedAt[job.jobID] ?? now()
                finishedAt[job.jobID] = finished
                if !left.isEmpty, now().timeIntervalSince(finished) < Self.settleGrace(rows: job.rows.count) {
                    waitingOnMirror = true
                    continue
                }
                changed = true
                // Only the Node's own failure is said: rows a sweep kept (a new reply) or that
                // the mirror shows late aren't failures.
                release(job, report: state == "failed")
            }
        }
        listingFailed = failedListing
        if changed { didChange() }
        if waitingOnMirror { await wakeMirror() }
    }

    /// The app came back: the mirror was suspended too, so finished jobs wait their grace anew.
    func appBecameActive() {
        for key in finishedAt.keys { finishedAt[key] = now() }
    }

    private enum ScheduleResult { case scheduled, later, refused }

    private func hand(
        _ payload: NodeBulkMailPayload, rows: [String], account: AccountID, mailboxPath: String, conversationKeys: [String: String]
    ) async -> Bool {
        guard let bytes = try? payload.encoded() else { return false }
        let hidden = rows.map { NodeBulkHiddenRow(messageID: MessageID($0), conversationKey: conversationKeys[$0] ?? $0) }
        let job = NodeBulkHiddenJob(jobID: makeJobID(), accountID: account, mailboxPath: mailboxPath, payload: bytes, dueAt: now(),
                                    scheduled: false, rows: hidden)
        guard (try? writer.hideForNodeBulkJob(job)) != nil else { return false }
        switch await schedule(job) {
        case .scheduled:
            try? writer.markNodeBulkJobScheduled(jobID: job.jobID)
            return true
        case .later:
            return true
        case .refused:
            _ = try? writer.releaseNodeBulkJob(jobID: job.jobID)
            return false
        }
    }

    /// Schedules `job` under its own ID and due time, so a retry is the same request. A refusal
    /// of a retry is checked against the listing: the first try may have gone through.
    private func schedule(_ job: NodeBulkHiddenJob) async -> ScheduleResult {
        inFlight.insert(job.jobID)
        defer { inFlight.remove(job.jobID) }
        do {
            try await scheduling.scheduleBulkMail(jobID: job.jobID, dueAt: job.dueAt, payload: job.payload, accountID: job.accountID)
            return .scheduled
        } catch NodeSchedulingError.nodeUnreachable {
            return .later
        } catch is CancellationError {
            return .later
        } catch {
            guard let listed = try? await scheduling.bulkMailJobs(accountID: job.accountID) else { return .later }
            return listed.contains { $0.jobID == job.jobID } ? .scheduled : .refused
        }
    }

    /// Drops the job's hide rows. With `report`, the rows still in the mailbox (or
    /// `failedRows`, all of a refused job) are said, counted in conversations.
    private func release(_ job: NodeBulkHiddenJob, report: Bool, failedRows: [NodeBulkHiddenRow]? = nil) {
        finishedAt[job.jobID] = nil
        let left = (try? writer.releaseNodeBulkJob(jobID: job.jobID)) ?? []
        let failed = failedRows ?? left
        guard report, !failed.isEmpty, let action = Self.inboxAction(job.payload) else { return }
        reportFailure(BulkMailStatus.failureMessage(action, count: Set(failed.map(\.conversationKey)).count))
    }

    private func startPolling() {
        guard polls, poller == nil else { return }
        poller = Task { [weak self] in
            while let self, !Task.isCancelled {
                await self.reconcile()
                guard ((try? self.store.pendingNodeBulkJobs()) ?? []).isEmpty == false else { break }
                try? await Task.sleep(for: self.listingFailed ? Self.slowPollInterval : Self.pollInterval)
            }
            self?.poller = nil
        }
    }

    /// Polls while jobs are pending (after a relaunch too).
    func resume() {
        guard ((try? store.pendingNodeBulkJobs()) ?? []).isEmpty == false else { return }
        startPolling()
    }

    /// The action a stored payload carries, for its toast (an older build's selection jobs too).
    private static func inboxAction(_ payload: Data) -> InboxMailAction? {
        guard let object = try? JSONSerialization.jsonObject(with: payload) as? [String: Any], let action = object["action"] as? String else { return nil }
        switch action {
        case "archive": return .archive
        case "delete": return .delete
        case "move": return (object["destination_path"] as? String).map { .move(to: $0) }
        default: return nil
        }
    }
}
