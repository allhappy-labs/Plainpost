import Combine
import Foundation
import PlainpostCore

/// This device's drafts held for Send Later. The local copy carries `scheduledSendAt` and
/// stays out of Drafts until the send happens, fails or is cancelled.
public struct HeldLocalDrafts: Sendable {
    let draft: @MainActor @Sendable (DraftID) -> Draft?
    let held: @MainActor @Sendable () -> [Draft]
    let save: @MainActor @Sendable (Draft) throws -> Void
    let discard: @MainActor @Sendable (Draft) throws -> Void
    let snapshot: @MainActor @Sendable (Draft) -> ComposerRestoreSnapshot

    public init(
        draft: @escaping @MainActor @Sendable (DraftID) -> Draft?,
        held: @escaping @MainActor @Sendable () -> [Draft],
        save: @escaping @MainActor @Sendable (Draft) throws -> Void,
        discard: @escaping @MainActor @Sendable (Draft) throws -> Void,
        snapshot: @escaping @MainActor @Sendable (Draft) -> ComposerRestoreSnapshot
    ) {
        self.draft = draft
        self.held = held
        self.save = save
        self.discard = discard
        self.snapshot = snapshot
    }

    @MainActor public func localDraft(_ id: DraftID) -> Draft? { draft(id) }

    @MainActor public static let none = HeldLocalDrafts(
        draft: { _ in nil }, held: { [] }, save: { _ in }, discard: { _ in },
        snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }
    )
}

public struct ScheduledSendRow: Identifiable, Equatable, Sendable {
    public var id: String { jobID }
    public let jobID: String
    public let accountID: AccountID
    public let draftID: DraftID
    public let recipients: String
    public let subject: String
    public let dueAt: Date
    public let isSending: Bool
    /// Any device can open a scheduled (not yet sending) message: its content comes from
    /// the Node (Task 8b).
    public let canEdit: Bool
    /// False for a copy this device holds that the Sync Node hasn't confirmed (it is
    /// unreachable, or its schedule's answer was lost). Such a row offers only Return to
    /// Drafts; `jobID` is a stand-in.
    public let isConfirmed: Bool
    /// This device sends it (a Direct account's Send Later on the Mac, CR-12): no other device will.
    public let isOnDevice: Bool
    /// Change Time, Send Now and Cancel still apply: nothing claimed it (`ScheduledSendService.isChangeable`, the
    /// state Edit reads), so a device Send Later waiting to retry offers them as the core takes them (#110).
    public var canChange: Bool { !isSending }

    public init(jobID: String, accountID: AccountID, draftID: DraftID, recipients: String, subject: String, dueAt: Date,
                isSending: Bool, canEdit: Bool, isConfirmed: Bool = true, isOnDevice: Bool = false) {
        self.jobID = jobID
        self.accountID = accountID
        self.draftID = draftID
        self.recipients = recipients
        self.subject = subject
        self.dueAt = dueAt
        self.isSending = isSending
        self.canEdit = canEdit
        self.isConfirmed = isConfirmed
        self.isOnDevice = isOnDevice
    }

    /// The row's "From this Mac" line, for one this device sends (`ScheduleAvailabilityCopy.scheduledOrigin`).
    public var origin: String? { ScheduleAvailabilityCopy.scheduledOrigin(onDevice: isOnDevice) }
}

/// The actions the Scheduled views offer for a row. A row the Sync Node has not confirmed
/// offers only Return to Drafts: every other action would send its stand-in job ID to the Node.
public struct ScheduledRowActionsState: Equatable, Sendable {
    public enum Action: Equatable, Sendable { case edit, changeTime, sendNow, cancel, returnToDrafts }
    public struct Entry: Equatable, Sendable {
        public let action: Action
        public let isEnabled: Bool
    }

    public let entries: [Entry]
    public var actions: [Action] { entries.map(\.action) }

    public init(row: ScheduledSendRow) {
        guard row.isConfirmed else {
            entries = [Entry(action: .returnToDrafts, isEnabled: true)]
            return
        }
        var entries: [Entry] = []
        if row.canEdit { entries.append(Entry(action: .edit, isEnabled: true)) }
        // A message that started sending can no longer be moved, sent or cancelled.
        for action in [Action.changeTime, .sendNow, .cancel] {
            entries.append(Entry(action: action, isEnabled: row.canChange))
        }
        self.entries = entries
    }

    public func isEnabled(_ action: Action) -> Bool { entries.first { $0.action == action }?.isEnabled ?? false }
}

public struct FollowUpRow: Identifiable, Equatable, Sendable {
    public var id: String { jobID }
    public let jobID: String
    public let accountID: AccountID
    public let followUpID: String
    public let draftID: DraftID
    public let recipients: String
    public let subject: String
    public let to: [String]
    public let alerts: Bool
    public let dueAt: Date
    /// Its time came with no reply; otherwise it is still waiting for its time.
    public var isDue = true
    /// This device keeps it (a Direct account's follow-up on the Mac, #96), parked by the core once due.
    public var isOnDevice = false
}

public struct ScheduledMailNotice: Identifiable, Equatable {
    public enum Undo: Equatable {
        case cancelScheduledSend(ScheduledSendReceipt)
        /// A reminder batch's Undo (`SnoozedMailModel`): only the jobs the Node took.
        case unsnooze([ReminderJob])
    }

    public let id = UUID()
    public let title: String
    public let undo: Undo?

    public init(title: String, undo: Undo?) {
        self.title = title
        self.undo = undo
    }

    public static func == (lhs: Self, rhs: Self) -> Bool { lhs.title == rhs.title && lhs.undo == rhs.undo }
}

/// The Scheduled and Follow-ups mailboxes, and the toasts around them, for every Node
/// account. Every device reads the same jobs from the Node (D4). iPhone and Mac share it;
/// their views only render it.
@MainActor
public final class ScheduledMailModel: ObservableObject {
    @Published public private(set) var scheduled: [ScheduledSendRow] = []
    @Published public private(set) var followUps: [FollowUpRow] = []
    /// Sent mail whose reminder time hasn't come, for the Mac's Reminders view.
    @Published public private(set) var pendingFollowUps: [FollowUpRow] = []
    @Published public private(set) var notice: ScheduledMailNotice?
    @Published public private(set) var errorMessage: String?
    /// What each draft's newest scheduled send (Send Later, or a Send handed to the Node) came
    /// to on the Node: a failed one is back in Drafts, its row saying "Not sent" (or "May have
    /// been sent") unless a newer Send says otherwise (`MailSession.draftSendProblems`).
    @Published public private(set) var sendOutcomes: [DraftID: DraftSendOutcome] = [:]

    public let service: ScheduledSendService
    /// The ordinary send (the session's Undo Send coordinator): Send Now hands the message to
    /// it once its job is cancelled. Nil leaves Send Now unavailable, and nothing is cancelled.
    public var sendThroughOrdinaryPath: (@MainActor (Draft, ComposerRestoreSnapshot) -> Bool)?

    private let gate: any SyncNodeFeatureGating
    private let accounts: () -> [AccountID]
    let localDrafts: HeldLocalDrafts
    /// Drafts whose Send is being handed to the Node right now (`UndoSendNodeHandoff`): held
    /// already, with no job listed yet, so a reload must not return them to Drafts.
    var handingOff: Set<DraftID> = []
    /// What each open edit is based on. A Node's held copy: what the Node held when the edit was read (or last
    /// saved), whose revision a save expects and whose content a conflict compares against. One this device sends:
    /// the stored draft its job holds, which the save replaces in the core's transaction (#96). Memory only.
    private enum EditBase {
        case node(NodeHeldDraft)
        case device
    }
    private var editBases: [DraftID: EditBase] = [:]
    /// The reminder the Node had when each open edit was read (or last saved), for a save made
    /// while reminders are unavailable: the composer has by then dropped it from the local copy.
    private var editReminders: [DraftID: (followUpAt: Date?, followUpAlerts: Bool?)] = [:]
    /// Drafts this model began a Send Now for. Only these may fall back to the local copy when
    /// the job turns out to be cancelled already (an earlier try of the same Send Now).
    private var sendNowStarted: Set<DraftID> = []
    /// Drafts whose send was running at the last reload: if their job then vanishes, they may
    /// have gone out.
    private var lastSeenSending: Set<DraftID> = []
    /// Drafts Send Now handed to the ordinary send, until that send ends.
    private var sentNow: Set<DraftID> = []
    private let sentMessageID: (AccountID, DraftID) -> MessageID?
    private let now: () -> Date
    private let calendar: Calendar
    private let locale: Locale
    /// Remind Me's typed-time grammar (the core's), set by the runtime that installs this model.
    public var reminderDateParser: (any ReminderDateParsing)?

    static let returnedToDraftsNotice = "A scheduled message went back to Drafts."
    static let mayHaveBeenSentNotice =
        "A scheduled message went back to Drafts. It may already have been sent. Check Sent before sending it again."
    static var genericFailure: String { "\(NodeWording.current.yourNameCapitalized) couldn't do that. Try again." }
    static var sendLaterHiddenNotice: String {
        "A scheduled message is back in Drafts because Send Later isn't available for its account now. It may still be scheduled on \(NodeWording.current.yourName)."
    }
    static let sendNowUndoneNotice = "Send Now was undone. The message is in Drafts and no longer scheduled."
    static let noLongerScheduledMessage = "This message is no longer scheduled."
    static var unconfirmedReturnedNotice: String { "It may still be scheduled on \(NodeWording.current.yourName). Check Scheduled before sending it." }
    static var unconfirmedActionNotice: String {
        "\(NodeWording.current.yourNameCapitalized) hasn't confirmed this message. Return it to Drafts, or try again once it answers."
    }
    static let sendNowUncertainNotice = "Send Now may not have finished. Check Sent before sending it again."

    public init(
        service: ScheduledSendService,
        gate: any SyncNodeFeatureGating,
        accounts: @escaping () -> [AccountID],
        localDrafts: HeldLocalDrafts,
        sentMessageID: @escaping (AccountID, DraftID) -> MessageID?,
        now: @escaping () -> Date = Date.init,
        calendar: Calendar = .autoupdatingCurrent,
        locale: Locale = .autoupdatingCurrent
    ) {
        self.service = service
        self.gate = gate
        self.accounts = accounts
        self.localDrafts = localDrafts
        self.sentMessageID = sentMessageID
        self.now = now
        self.calendar = calendar
        self.locale = locale
    }

    public func availability(_ feature: SyncNodeFeature, for accountID: AccountID) -> SyncNodeFeatureAvailability {
        gate.availability(of: feature, for: accountID)
    }

    public var showsScheduled: Bool { accounts().contains { availability(.scheduledSend, for: $0) != .hidden } }

    public func timeText(_ date: Date) -> String {
        TimePresetResolver.trailingText(for: date, now: now(), calendar: calendar, locale: locale)
    }

    public func show(_ notice: ScheduledMailNotice) { self.notice = notice }
    public func dismissNotice() { notice = nil }

    /// This device's held copy of a scheduled message, if it has one.
    public func heldLocalCopy(_ draftID: DraftID) -> Draft? { localDrafts.draft(draftID) }

    // MARK: Loading

    public func reload() async {
        var scheduledRows: [ScheduledSendRow] = []
        var followUpRows: [FollowUpRow] = []
        var pendingFollowUpRows: [FollowUpRow] = []
        var unreachable = false
        var returned: ReturnedToDrafts = .none
        var reconciledAccounts: Set<AccountID> = []
        var outcomes: [DraftID: DraftSendOutcome] = [:]
        for accountID in accounts() {
            // Only a definite hide returns held copies: an account whose source or feature list
            // simply couldn't be read right now keeps them held (the send could still happen).
            if gate.isDefinitelyHidden(.scheduledSend, for: accountID), returnHeldCopies(of: accountID) {
                // Never invisible: a held copy for an account without Send Later is in Drafts.
                returned = returned.combined(with: .sendLaterHidden)
            }
            if availability(.scheduledSend, for: accountID) != .hidden {
                do {
                    let jobs = try await service.jobs(kind: .scheduledSend, accountID: accountID)
                    scheduledRows += jobs.compactMap { scheduledRow($0, accountID: accountID) }
                    let unwatched = undoSendsDoneUnwatched(jobs, accountID: accountID)
                    returned = returned.combined(with: reconcile(jobs, accountID: accountID))
                    reconciledAccounts.insert(accountID)
                    outcomes.merge(Self.sendOutcomes(jobs, timeText: timeText)) { first, _ in first }
                    await setMissingReminders(after: unwatched, accountID: accountID)
                } catch is CancellationError {
                    return
                } catch {
                    unreachable = true
                }
            }
            if availability(.followUp, for: accountID) != .hidden {
                do {
                    let jobs = try await service.jobs(kind: .followUp, accountID: accountID)
                    followUpRows += jobs.compactMap { followUpRow($0, accountID: accountID) }
                    pendingFollowUpRows += jobs.compactMap { pendingFollowUpRow($0, accountID: accountID) }
                } catch is CancellationError {
                    return
                } catch {
                    unreachable = true
                }
            }
        }
        // A held copy no listing confirmed this time (the Node is unreachable, or the gate
        // can't tell yet) stays visible, so it can always be returned to Drafts.
        for accountID in accounts() where !reconciledAccounts.contains(accountID) {
            scheduledRows += localDrafts.held().filter { $0.accountID == accountID }.map(unconfirmedRow)
        }
        scheduled = scheduledRows.sorted { $0.dueAt < $1.dueAt }
        followUps = followUpRows.sorted { $0.dueAt > $1.dueAt }
        pendingFollowUps = pendingFollowUpRows.sorted { $0.dueAt < $1.dueAt }
        // Only accounts read this time say what is sending now.
        lastSeenSending = lastSeenSending.filter { id in
            !reconciledAccounts.contains { account in localDrafts.draft(id)?.accountID == account }
        }.union(scheduledRows.filter(\.isSending).map(\.draftID))
        errorMessage = unreachable ? ScheduledSendError.nodeUnreachable.message : nil
        listingUnreachable = unreachable
        // An account not read this time keeps what it said last.
        sendOutcomes = unreachable ? sendOutcomes.merging(outcomes) { $1 } : outcomes
        switch returned {
        case .none: break
        case .returned: notice = ScheduledMailNotice(title: Self.returnedToDraftsNotice, undo: nil)
        case .mayHaveBeenSent: notice = ScheduledMailNotice(title: Self.mayHaveBeenSentNotice, undo: nil)
        case .sendLaterHidden: notice = ScheduledMailNotice(title: Self.sendLaterHiddenNotice, undo: nil)
        }
    }

    private enum ReturnedToDrafts: Comparable {
        case none, returned, sendLaterHidden, mayHaveBeenSent
        func combined(with other: Self) -> Self { max(self, other) }
    }

    /// Puts an account's held copies back in Drafts; true when there were any.
    private func returnHeldCopies(of accountID: AccountID) -> Bool {
        let held = localDrafts.held().filter { $0.accountID == accountID }
        for draft in held {
            closeEdit(draft.id)
            try? localDrafts.save(draft.scheduling(sendAt: nil, followUpAt: draft.followUpAt, followUpAlerts: draft.followUpAlerts))
        }
        return !held.isEmpty
    }

    private func unconfirmedRow(_ draft: Draft) -> ScheduledSendRow {
        ScheduledSendRow(
            jobID: "unconfirmed-\(draft.id.rawValue)", accountID: draft.accountID, draftID: draft.id,
            recipients: ScheduledMailRecipients.label((draft.to + draft.cc).map(\.rawValue)), subject: draft.subject,
            dueAt: draft.scheduledSendAt ?? now(), isSending: false, canEdit: false, isConfirmed: false)
    }

    /// False, with a notice, for a row the Node has not confirmed. Its `jobID` is a stand-in
    /// that no Node call may ever carry.
    func confirmed(_ row: ScheduledSendRow) -> Bool {
        guard row.isConfirmed else {
            notice = ScheduledMailNotice(title: Self.unconfirmedActionNotice, undo: nil)
            return false
        }
        return true
    }

    /// Return to Drafts for an unconfirmed row: the person's way out when the Node can't be
    /// asked. The message may still be scheduled there, which the notice says.
    public func returnToDrafts(_ row: ScheduledSendRow) {
        guard !row.isConfirmed else { return }
        returnToDrafts(row.draftID)
        scheduled.removeAll { $0.id == row.id }
        notice = ScheduledMailNotice(title: Self.unconfirmedReturnedNotice, undo: nil)
    }

    private func scheduledRow(_ job: ScheduledMailJob, accountID: AccountID) -> ScheduledSendRow? {
        guard job.state == "scheduled" || job.state == "running",
              let payload = job.content.send else { return nil }
        let draftID = DraftID(payload.draftID)
        guard job.onDevice else {
            return ScheduledSendRow(
                jobID: job.jobID, accountID: accountID, draftID: draftID,
                recipients: ScheduledMailRecipients.label(payload.to), subject: payload.subject, dueAt: job.dueAt,
                isSending: !ScheduledSendService.isChangeable(state: job.state), canEdit: ScheduledSendService.isChangeable(state: job.state)
            )
        }
        // This device's job holds the stored draft at its hash, so the row reads it from that draft. Edit saves the
        // draft with the job named, which moves its pin in the same transaction (#96), also while it waits to retry
        // after a failed attempt (#106: listed scheduled), and Change Time moves it then too (#110); once a claim took
        // it, it is sending and can't be edited or moved.
        let copy = localDrafts.draft(draftID)
        return ScheduledSendRow(
            jobID: job.jobID, accountID: accountID, draftID: draftID,
            recipients: ScheduledMailRecipients.label(copy.map { ($0.to + $0.cc).map(\.rawValue) } ?? payload.to),
            subject: copy?.subject ?? payload.subject, dueAt: job.dueAt,
            isSending: !ScheduledSendService.isChangeable(state: job.state),
            canEdit: ScheduledSendService.isChangeable(state: job.state) && copy != nil, isOnDevice: true
        )
    }

    /// A due follow-up is the scheduled, never-due job the Node parked for it (payload
    /// `due: true`, ID `<followUpID>.due.<unix time it fired>`), or this device's job the core
    /// parked at its due time (#96: the same job, still at its time).
    private func followUpRow(_ job: ScheduledMailJob, accountID: AccountID) -> FollowUpRow? {
        guard job.state == "scheduled",
              let payload = job.content.followUp, payload.due else { return nil }
        let firedAt = job.onDevice ? job.dueAt : job.jobID.split(separator: ".").last.flatMap { TimeInterval(String($0)) }
            .map { Date(timeIntervalSince1970: $0) } ?? job.dueAt
        return FollowUpRow(
            jobID: job.jobID, accountID: accountID, followUpID: payload.followUpID, draftID: DraftID(payload.draftID),
            recipients: ScheduledMailRecipients.label(payload.to), subject: payload.subject, to: payload.to,
            alerts: payload.alerts, dueAt: firedAt, isOnDevice: job.onDevice
        )
    }

    /// A reminder on sent mail whose time hasn't come. One waiting for its draft to be sent isn't
    /// about a conversation yet.
    private func pendingFollowUpRow(_ job: ScheduledMailJob, accountID: AccountID) -> FollowUpRow? {
        guard job.state == "scheduled",
              let payload = job.content.followUp, !payload.due, payload.sent else { return nil }
        return FollowUpRow(
            jobID: job.jobID, accountID: accountID, followUpID: payload.followUpID, draftID: DraftID(payload.draftID),
            recipients: ScheduledMailRecipients.label(payload.to), subject: payload.subject, to: payload.to,
            alerts: payload.alerts, dueAt: job.dueAt, isDue: false, isOnDevice: job.onDevice
        )
    }

    /// Held copies with a reminder whose Undo Send the Node finished while this app wasn't
    /// following it (a relaunch during the window, or still queued when the snackbar stopped):
    /// nothing has set the reminder of a sent message for them yet.
    private func undoSendsDoneUnwatched(_ jobs: [ScheduledMailJob], accountID: AccountID) -> [Draft] {
        let done = Set(jobs.compactMap { job -> String? in
            guard job.state == "done",
                  let payload = job.content.send,
                  payload.undoSend else { return nil }
            return payload.draftID
        })
        return localDrafts.held().filter {
            $0.accountID == accountID && $0.followUpAt != nil && done.contains($0.id.rawValue) && !handingOff.contains($0.id)
        }
    }

    /// Sets the sent-message reminder of each, unless the Node already lists one for it (one
    /// that went with the job).
    private func setMissingReminders(after sends: [Draft], accountID: AccountID) async {
        guard !sends.isEmpty, availability(.followUp, for: accountID) != .hidden,
              let reminders = try? await service.jobs(kind: .followUp, accountID: accountID) else { return }
        let reminded = Set(reminders.compactMap { $0.content.followUp?.draftID })
        for draft in sends where !reminded.contains(draft.id.rawValue) {
            await followUpAfterSend(draft)
        }
    }

    /// What each draft's newest scheduled send (by due time) came to, at its due time: a
    /// failed one is not sent when the Node's reason proves it never left
    /// (`ScheduledSendService.notSentReasons`), else it may have been; one that is waiting,
    /// went, or was cancelled leaves no mark. A draft with an active job is waiting.
    static func sendOutcomes(_ jobs: [ScheduledMailJob],
                             timeText: (Date) -> String = { $0.formatted(date: .abbreviated, time: .shortened) })
        -> [DraftID: DraftSendOutcome] {
        var newest: [DraftID: ScheduledMailJob] = [:]
        var active: Set<DraftID> = []
        for job in jobs {
            guard let payload = job.content.send else { continue }
            let draftID = DraftID(payload.draftID)
            if job.state == "scheduled" || job.state == "running" { active.insert(draftID) }
            if newest[draftID].map({ $0.dueAt < job.dueAt }) ?? true { newest[draftID] = job }
        }
        var outcomes: [DraftID: DraftSendOutcome] = [:]
        for (draftID, job) in newest {
            var problem: DraftSendProblem?
            if job.state == "failed", !active.contains(draftID) {
                if job.onDevice {
                    // This device's job says why itself: only `sendUncertain` may have gone out.
                    problem = ScheduleAvailabilityCopy.deviceSendNotSentReason(job.deviceFailure, dueAt: job.dueAt, timeText: timeText)
                        .map { .notSent(reason: $0) } ?? .mayHaveBeenSent
                } else {
                    let provenNotSent = job.lastError.map(ScheduledSendService.notSentReasons.contains) ?? false
                    problem = provenNotSent ? .notSent(reason: job.lastError) : .mayHaveBeenSent
                }
            }
            outcomes[draftID] = DraftSendOutcome(problem: problem, at: job.dueAt)
        }
        return outcomes
    }

    /// Settles this device's copies against the Node: a copy whose message is scheduled
    /// there is held (out of Drafts), a sent one goes, and a failed, cancelled or vanished
    /// one returns to Drafts.

    private func reconcile(_ jobs: [ScheduledMailJob], accountID: AccountID) -> ReturnedToDrafts {
        var active: [DraftID: ScheduledMailJob] = [:]
        var stateByDraft: [DraftID: String] = [:]
        for job in jobs {
            guard let payload = job.content.send else { continue }
            let draftID = DraftID(payload.draftID)
            // An active job wins over an older finished one for the same draft.
            if job.state == "scheduled" || job.state == "running" { active[draftID] = job }
            if stateByDraft[draftID] == "scheduled" || stateByDraft[draftID] == "running" { continue }
            stateByDraft[draftID] = job.state
        }
        // A copy this device has but doesn't hold (its schedule's answer was lost, or another
        // device scheduled it) leaves Drafts while its message is scheduled.
        for (draftID, job) in active {
            if let copy = localDrafts.draft(draftID), copy.accountID == accountID, copy.scheduledSendAt == nil {
                try? localDrafts.save(copy.scheduling(sendAt: job.dueAt, followUpAt: copy.followUpAt, followUpAlerts: copy.followUpAlerts))
            }
        }
        var returned: ReturnedToDrafts = .none
        for draft in localDrafts.held() where draft.accountID == accountID && !handingOff.contains(draft.id) {
            let state = stateByDraft[draft.id]
            switch state {
            case "scheduled", "running":
                continue
            case "done":
                closeEdit(draft.id)
                try? localDrafts.discard(draft)
            default:
                // Failed, cancelled, or gone from the Node. One that was sending, or whose
                // job vanished after its time, may already have gone out: say so, so it is
                // never sent again blindly.
                closeEdit(draft.id)
                try? localDrafts.save(draft.scheduling(sendAt: nil, followUpAt: draft.followUpAt, followUpAlerts: draft.followUpAlerts))
                let vanishedAfterItsTime = state == nil && (draft.scheduledSendAt.map { $0 <= now() } ?? true)
                let mayHaveBeenSent = lastSeenSending.contains(draft.id) || vanishedAfterItsTime
                returned = returned.combined(with: mayHaveBeenSent ? .mayHaveBeenSent : .returned)
            }
        }
        return returned
    }

    // MARK: Send Later

    public func schedule(_ draft: Draft, at dueAt: Date) async throws -> ScheduledSendReceipt {
        let receipt: ScheduledSendReceipt
        do {
            receipt = try await service.schedule(draft, at: dueAt,
                                                 onDevice: availability(.scheduledSend, for: draft.accountID) == .availableOnDevice)
        } catch ScheduledSendError.scheduleUncertain {
            // It may be scheduled: keep the copy out of Drafts, one tap from a second send.
            // Reconcile returns it, with a notice, once a listing shows no job for it.
            try? localDrafts.save(draft.scheduling(sendAt: dueAt, followUpAt: draft.followUpAt, followUpAlerts: draft.followUpAlerts))
            throw ScheduledSendError.scheduleUncertain
        }
        try? localDrafts.save(draft.scheduling(sendAt: dueAt, followUpAt: receipt.followUpJobID == nil ? nil : draft.followUpAt,
                                               followUpAlerts: receipt.followUpJobID == nil ? nil : draft.followUpAlerts))
        await reload()
        var title = "Scheduled for \(timeText(dueAt))"
        if let problem = receipt.reminderProblem { title += ". \(problem)" }
        notice = ScheduledMailNotice(title: title, undo: .cancelScheduledSend(receipt))
        return receipt
    }

    /// The toast's Undo. A failure is shown in the toast itself (the person is looking at it),
    /// not only in the list's banner. The Node drops a cancelled send's reminder with it; if the
    /// reminder's own cancel fails, the message is back in Drafts and the notice says the
    /// reminder may still be set.
    public func undo(_ notice: ScheduledMailNotice) async {
        guard case let .cancelScheduledSend(receipt)? = notice.undo else { return }
        self.notice = nil
        do {
            try await service.cancel(jobID: receipt.jobID, accountID: receipt.accountID)
        } catch is CancellationError {
            return
        } catch let error as ScheduledSendError {
            let reason = error.message.hasSuffix(".") ? error.message : error.message + "."
            let text = error == .alreadySending ? error.message : "Couldn't undo. \(reason) Cancel it in Scheduled."
            errorMessage = text
            self.notice = ScheduledMailNotice(title: text, undo: nil)
            await refreshKeepingError()
            return
        } catch {
            errorMessage = "Couldn't undo. Cancel it in Scheduled."
            self.notice = ScheduledMailNotice(title: "Couldn't undo. Cancel it in Scheduled.", undo: nil)
            await refreshKeepingError()
            return
        }
        returnToDrafts(receipt.draftID)
        errorMessage = nil
        if let followUp = receipt.followUpJobID {
            do {
                try await service.cancel(jobID: followUp, accountID: receipt.accountID, kind: .followUp)
            } catch is CancellationError {
            } catch {
                self.notice = ScheduledMailNotice(
                    title: "Cancelled, but its reminder may still be set. The message is back in Drafts.", undo: nil)
            }
        }
        await refreshKeepingError()
    }

    /// Cancel: the message goes back to Drafts, only once the Node has cancelled it.
    public func cancel(_ row: ScheduledSendRow) async {
        guard confirmed(row) else { return }
        if await perform({ try await self.service.cancel(jobID: row.jobID, accountID: row.accountID) }) {
            returnToDrafts(row.draftID)
        }
        await refreshKeepingError()
    }

    public func changeTime(_ row: ScheduledSendRow, to date: Date) async {
        guard confirmed(row) else { return }
        await perform { try await self.service.changeTime(jobID: row.jobID, accountID: row.accountID, to: date) }
        await refreshKeepingError()
    }

    /// Change Time with the reminder: moves both, in the order the Node accepts, or neither
    /// when the reminder would not come after the send.
    public func changeTimes(_ row: ScheduledSendRow, sendAt: Date, followUpAt: Date?, alerts: Bool) async {
        guard confirmed(row) else { return }
        await perform {
            let draft = try await self.nodeCopy(of: row)
            try await self.service.reschedule(jobID: row.jobID, draft: draft, sendAt: sendAt, followUpAt: followUpAt, alerts: alerts)
        }
        await refreshKeepingError()
    }

    /// Send Now: the scheduled job is cancelled first, then the message goes out through the
    /// ordinary send (with its 5-second Undo). Its content and reminder are read from the
    /// Node and kept here before the cancel, so a retry after a lost answer still has them.
    /// If anything after the cancel fails, the message is in Drafts, never lost and never
    /// sent twice.
    public func sendNow(_ row: ScheduledSendRow) async {
        guard confirmed(row) else { return }
        guard let send = sendThroughOrdinaryPath else {
            errorMessage = "Send Now isn't available here."
            return
        }
        do {
            let draft = try await sendNowCopy(of: row)
            try await service.cancel(jobID: row.jobID, accountID: row.accountID)
            // The Node dropped the reminder with the job; the ordinary send sets it again.
            let released = draft.scheduling(sendAt: nil, followUpAt: draft.followUpAt, followUpAlerts: draft.followUpAlerts)
            closeEdit(row.draftID)
            try? localDrafts.save(released)
            sendNowStarted.remove(row.draftID)
            if send(released, localDrafts.snapshot(released)) {
                sentNow.insert(row.draftID)
                errorMessage = nil
            } else {
                errorMessage = "A send is already in progress. The message is in Drafts."
            }
        } catch is CancellationError {
            return
        } catch ScheduledSendError.noLongerScheduled {
            sendNowStarted.remove(row.draftID)
            errorMessage = Self.noLongerScheduledMessage
        } catch let error as ScheduledSendError {
            errorMessage = error.message
        } catch {
            errorMessage = Self.genericFailure
        }
        await refreshKeepingError()
    }

    /// The Node's copy, kept here (held) before the cancel; or, when an earlier Send Now
    /// cancelled the job but its answer was lost, the copy it kept.
    private func sendNowCopy(of row: ScheduledSendRow) async throws -> Draft {
        do {
            let draft = try await nodeCopy(of: row)
            try localDrafts.save(draft)
            sendNowStarted.insert(row.draftID)
            return draft
        } catch ScheduledSendError.noLongerScheduled {
            // Only this model's own earlier Send Now may use the copy it kept; any other
            // cancelled job (another device, a stale row) is simply no longer scheduled.
            guard sendNowStarted.contains(row.draftID), let kept = localDrafts.draft(row.draftID) else { throw ScheduledSendError.noLongerScheduled }
            return kept
        }
    }

    /// How the ordinary send of a Send Now ended, from the session's Undo Send.
    public enum OrdinarySendEnd: Equatable, Sendable { case sent, undone, uncertain, failed }

    /// Says what became of a Send Now the person undid, or whose outcome is unknown.
    public func ordinarySendEnded(_ draftID: DraftID, _ end: OrdinarySendEnd) {
        guard sentNow.remove(draftID) != nil else { return }
        switch end {
        case .undone: notice = ScheduledMailNotice(title: Self.sendNowUndoneNotice, undo: nil)
        case .uncertain: notice = ScheduledMailNotice(title: Self.sendNowUncertainNotice, undo: nil)
        case .sent, .failed: break
        }
    }

    /// Releases a scheduled message this composer edits in place so the composer's own Send
    /// or Delete can run: its job is cancelled first (the Node drops the reminder with it).
    /// False, with `errorMessage` set, when the job can't be cancelled (it is sending, or the
    /// Node is away).
    public func releaseHeld(_ row: ScheduledSendRow) async -> Bool {
        guard confirmed(row) else { return false }
        let released = await perform { try await self.service.cancel(jobID: row.jobID, accountID: row.accountID) }
        if released {
            returnToDrafts(row.draftID)
            await refreshKeepingError()
        }
        return released
    }

    /// Opens a scheduled message for edit in place (D7) on any device. The content is read
    /// from the Node, so a device that didn't write it, or holds an older copy, edits the
    /// latest; so are its send time and reminder (another device may have changed them). It
    /// becomes this device's held local copy, and the revision it was read at is what the
    /// save expects. One this device sends (#96) is the stored draft its job holds, opened while
    /// that job is scheduled and unclaimed. Throws `ScheduledSendError` (`.alreadySending` once
    /// the send started, `.noLongerScheduled`, `.nodeUnreachable`).
    public func editSnapshot(_ row: ScheduledSendRow) async throws -> ComposerRestoreSnapshot {
        // An unconfirmed row's stand-in job ID must never reach the Node. The notice says why;
        // the cancellation keeps callers quiet, as for any read that didn't happen.
        guard confirmed(row) else { throw CancellationError() }
        let draft: Draft
        let base: EditBase
        if row.isOnDevice {
            try await service.requireEditable(jobID: row.jobID, accountID: row.accountID)
            draft = try await nodeCopy(of: row)
            base = .device
        } else {
            let held = try await service.heldDraft(row.draftID, accountID: row.accountID, jobID: row.jobID)
            draft = try await decoded(held, row: row)
            base = .node(held)
        }
        try localDrafts.save(draft)
        editBases[row.draftID] = base
        editReminders[row.draftID] = (draft.followUpAt, draft.followUpAlerts)
        return localDrafts.snapshot(draft)
    }

    /// The message as the Node holds it now, with the Node's send time and reminder. One this device sends is the
    /// stored draft its job holds.
    private func nodeCopy(of row: ScheduledSendRow) async throws -> Draft {
        guard row.isOnDevice else {
            return try await decoded(try await service.heldDraft(row.draftID, accountID: row.accountID, jobID: row.jobID), row: row)
        }
        guard let copy = localDrafts.draft(row.draftID) else { throw ScheduledSendError.noLongerScheduled }
        let reminder = try await service.reminder(for: row.draftID, accountID: row.accountID)
        return copy.scheduling(sendAt: row.dueAt, followUpAt: reminder?.dueAt, followUpAlerts: reminder?.alerts)
    }

    private func decoded(_ held: NodeHeldDraft, row: ScheduledSendRow) async throws -> Draft {
        let reminder = try await service.reminder(for: row.draftID, accountID: row.accountID)
        let localCopy = localDrafts.draft(row.draftID)
        let draft: Draft
        do {
            draft = try HeldDraftDecoder.draft(held, accountID: row.accountID, createdBy: localCopy?.createdBy ?? "local-user",
                                               localCopy: localCopy, scheduledSendAt: row.dueAt)
        } catch {
            throw ScheduledSendError.failed("This scheduled message couldn't be opened.")
        }
        // The decoder keeps the local copy's reminder; the Node's listing is the truth.
        return draft.scheduling(sendAt: row.dueAt, followUpAt: reminder?.dueAt, followUpAlerts: reminder?.alerts)
    }

    private func closeEdit(_ draftID: DraftID) {
        editBases[draftID] = nil
        editReminders[draftID] = nil
    }

    public func isOpenForEdit(_ draftID: DraftID) -> Bool { editBases[draftID] != nil }

    /// The Scheduled row's Edit: the snapshot to open, or nil with the reason shown
    /// ("Already sending", "Your Sync Node isn't reachable"). A cancelled read says nothing.
    public func openForEdit(_ row: ScheduledSendRow) async -> ComposerRestoreSnapshot? {
        guard confirmed(row) else { return nil }
        do {
            let snapshot = try await editSnapshot(row)
            errorMessage = nil
            return snapshot
        } catch is CancellationError {
            return nil
        } catch {
            await reload() // a send that started shows as Sending
            errorMessage = (error as? ScheduledSendError)?.message ?? "This scheduled message couldn't be opened."
            return nil
        }
    }

    /// Saves an edited held draft at the revision it was opened at: the Node replaces its
    /// copy, and this device's copy stays held. A confirmed save leaves the Node at the
    /// expected revision + 2 (+1 when the save is taken, +1 when it is filed in Drafts), so a
    /// second save from the same composer expects that, with this draft as the content. If
    /// the filing hasn't finished, the service's same-content retry covers it. On
    /// `.changedElsewhere` the composer reopens the row with `editSnapshot`.
    ///
    /// A reminder the edit changed is set on the Node after the content is saved. If that
    /// fails, the content stays saved and the notice says the reminder wasn't changed.
    /// `updatesReminder` false (reminders unavailable right now) leaves the Node's reminder,
    /// and this copy's, as they were.
    ///
    /// One this device sends (#96) has nothing to upload: the composer's save of `draft` (with
    /// `ComposerDraftInput.sendLaterJobID`) already replaced the stored draft and moved the job's
    /// pin, or was refused once the send started. Its reminder is set as a Node's is.
    public func saveEdit(_ draft: Draft, jobID: String, updatesReminder: Bool = true) async throws {
        guard let base = editBases[draft.id] else {
            throw ScheduledSendError.failed("Open this message from Scheduled to edit it.")
        }
        let heldAt = scheduled.first { $0.jobID == jobID }?.dueAt ?? localDrafts.draft(draft.id)?.scheduledSendAt ?? draft.scheduledSendAt
        if updatesReminder, let followUpAt = draft.followUpAt, let heldAt, followUpAt <= heldAt {
            throw ScheduledSendError.reminderBeforeSend
        }
        // The composer saves its copy locally before this, with the reminder it can see (none
        // while reminders are unavailable), so the reminder to keep is the one read from the
        // Node when this edit opened.
        let kept = editReminders[draft.id] ?? localDrafts.draft(draft.id).map { ($0.followUpAt, $0.followUpAlerts) }
        if case let .node(held) = base {
            editBases[draft.id] = .node(try await service.saveEdit(draft, jobID: jobID, base: held))
        }
        let followUpAt = updatesReminder ? draft.followUpAt : kept?.0
        let followUpAlerts = updatesReminder ? draft.followUpAlerts : kept?.1
        editReminders[draft.id] = (followUpAt, followUpAlerts)
        try? localDrafts.save(draft.scheduling(sendAt: heldAt, followUpAt: followUpAt, followUpAlerts: followUpAlerts))
        if updatesReminder, let heldAt {
            do {
                try await service.setReminder(for: draft, sendAt: heldAt, followUpAt: draft.followUpAt, alerts: draft.followUpAlerts ?? true)
            } catch is CancellationError {
            } catch {
                let reason = (error as? ScheduledSendError)?.message ?? Self.genericFailure
                notice = ScheduledMailNotice(title: "Saved. The reminder wasn't changed: \(reason)", undo: nil)
            }
        }
        await reload()
    }

    func returnToDrafts(_ draftID: DraftID) {
        closeEdit(draftID)
        guard let draft = localDrafts.draft(draftID) else { return }
        try? localDrafts.save(draft.scheduling(sendAt: nil, followUpAt: draft.followUpAt, followUpAlerts: draft.followUpAlerts))
    }

    // MARK: Follow-ups

    /// After an immediate send: schedules the reminder the draft carried.
    public func followUpAfterSend(_ draft: Draft) async {
        guard draft.followUpAt != nil, availability(.followUp, for: draft.accountID) != .hidden else { return }
        do {
            _ = try await service.scheduleFollowUp(after: draft)
        } catch is CancellationError {
        } catch {
            notice = ScheduledMailNotice(title: ScheduledSendService.reminderProblem(error), undo: nil)
        }
    }

    public func dismiss(_ row: FollowUpRow) async {
        let done = await perform { try await self.service.cancel(jobID: row.jobID, accountID: row.accountID, kind: .followUp) }
        followUpActionError = done ? nil : errorMessage
        await refreshKeepingError()
    }

    /// Remind Again: the parked job becomes a pending reminder again at `date`. One this device
    /// keeps (#96) gets only a new time: the core un-parks it.
    public func remindAgain(_ row: FollowUpRow, at date: Date) async {
        let done = await perform {
            try await self.service.remindAgain(jobID: row.jobID, accountID: row.accountID, payload: row.isOnDevice ? nil : FollowUpPayload(
                followUpID: row.followUpID, draftID: row.draftID.rawValue, alerts: row.alerts, sent: true,
                to: row.to, subject: row.subject, due: false), at: date)
        }
        followUpActionError = done ? nil : errorMessage
        await refreshKeepingError()
    }

    /// The follow-up whose Remind Again or Change Time is open in the Remind Me popover.
    @Published public var requestedFollowUp: FollowUpRow?

    public func requestRemindAgain(_ row: FollowUpRow) { requestedFollowUp = row }

    /// The Remind Me rows for a follow-up: it already waits for a reply, so no mode group, and
    /// Dismiss is the row's own.
    func makeFollowUpPicker(for row: FollowUpRow, defaults: UserDefaults = .standard) -> RemindMePickerModel {
        RemindMePickerModel(
            context: .init(targets: [], newestIsMine: false, existing: nil),
            now: now, calendar: .autoupdatingCurrent, locale: .autoupdatingCurrent, defaults: defaults,
            parser: reminderDateParser,
            remind: { [weak self] _, date, _ in
                await self?.remindAgain(row, at: date)
                return ReminderBatchResult(accepted: [], refused: [], wakeAt: date)
            },
            remove: { _ in }
        )
    }

    /// The follow-up last opened whose sent message isn't on this device.
    @Published public private(set) var unopenableFollowUpID: String?
    /// What the Reminders view reports: its follow-ups' actions and the listing. A Scheduled
    /// action's `errorMessage` isn't its business.
    @Published private var followUpActionError: String?
    @Published private var listingUnreachable = false
    public var remindersError: String? {
        followUpActionError ?? (listingUnreachable ? ScheduledSendError.nodeUnreachable.message : nil)
    }

    /// Opening a due follow-up dismisses it and returns the sent message to show. With no message
    /// to show it stays, and `unopenableFollowUpID` says so.
    public func open(_ row: FollowUpRow) async -> MessageID? {
        guard let messageID = sentMessageID(row.accountID, row.draftID) else {
            unopenableFollowUpID = row.jobID
            return nil
        }
        unopenableFollowUpID = nil
        // Still waiting: it stays.
        if row.isDue { await dismiss(row) }
        return messageID
    }

    /// Reloads after an action, keeping the action's error in view: a reload that reaches
    /// the Node would otherwise clear it.
    private func refreshKeepingError() async {
        let actionError = errorMessage
        await reload()
        if let actionError { errorMessage = actionError }
    }

    /// Runs `body`, showing its error. True when it succeeded; a cancelled call shows nothing.
    @discardableResult
    private func perform(_ body: @escaping () async throws -> Void) async -> Bool {
        do {
            try await body()
            errorMessage = nil
            return true
        } catch is CancellationError {
            return false
        } catch let error as ScheduledSendError {
            errorMessage = error.message
        } catch {
            errorMessage = Self.genericFailure
        }
        return false
    }
}
