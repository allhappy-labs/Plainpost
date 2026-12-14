import Combine
import Foundation
import PlainpostCore
import SwiftUI

/// A conversation to snooze. `messageID` is the Sync Node's own ID for its message, which the
/// Node finds the conversation by (the iPhone's mirror keeps local IDs of its own).
public struct SnoozeTarget: Equatable, Identifiable, Sendable {
    public var id: MessageID { messageID }
    public let messageID: MessageID
    public let accountID: AccountID
    public let subject: String
    public let sender: String
    /// The conversation it is in, as the list groups rows: a conversation has one reminder.
    public var conversationKey: String { knownConversationKey ?? "message_\(messageID.rawValue)" }
    /// What the store said; a job's payload keeps it. Nil for a message not stored here.
    public let knownConversationKey: String?

    public init(messageID: MessageID, accountID: AccountID, subject: String, sender: String, conversationKey: String? = nil) {
        self.messageID = messageID
        self.accountID = accountID
        self.subject = subject
        self.sender = sender
        knownConversationKey = conversationKey
    }
}

/// A refused conversation in a reminder batch, and why.
public struct ReminderRefusal: Equatable, Sendable {
    public let target: SnoozeTarget
    public let reason: String

    public init(target: SnoozeTarget, reason: String) {
        self.target = target
        self.reason = reason
    }
}

/// What the Node made of one Remind Me: one job per conversation, all at the same time.
public struct ReminderBatchResult: Equatable, Sendable {
    public let accepted: [SnoozeTarget]
    public let refused: [ReminderRefusal]
    public let wakeAt: Date

    public init(accepted: [SnoozeTarget], refused: [ReminderRefusal], wakeAt: Date) {
        self.accepted = accepted
        self.refused = refused
        self.wakeAt = wakeAt
    }
}

/// The time a reminder had before a new pick moved it. `payload` is set only if the pick also
/// changed its mode (a Node reminder: the content it goes back to); `mode` is its mode then (a reminder on this
/// device, which a move schedules again).
public struct PreviousReminderTime: Equatable, Sendable {
    public let dueAt: Date
    public let payload: SnoozePayload?
    public let mode: ReminderMode?

    public init(dueAt: Date, payload: SnoozePayload?, mode: ReminderMode? = nil) {
        self.dueAt = dueAt
        self.payload = payload
        self.mode = mode
    }
}

/// A job a reminder batch's Undo takes back: its old time if the pick moved it, else it returns now.
public struct ReminderJob: Equatable, Sendable {
    public let jobID: String
    public let accountID: AccountID
    public let previous: PreviousReminderTime?

    public init(jobID: String, accountID: AccountID, previous: PreviousReminderTime? = nil) {
        self.jobID = jobID
        self.accountID = accountID
        self.previous = previous
    }
}

/// The newest reminder batch while its Undo still stands, for Z.
public struct NewestReminderBatch: Equatable {
    public let notice: ScheduledMailNotice
    public let setAt: Date
}

public struct SnoozedRow: Identifiable, Equatable, Sendable {
    public var id: String { jobID }
    public let jobID: String
    public let accountID: AccountID
    public let messageID: MessageID
    public let subject: String
    public let sender: String
    public let wakeAt: Date
    public let mode: ReminderMode
    /// False for a snooze whose answer was lost: it may be snoozed, so it is listed until a
    /// listing from the Node settles it. Such a row offers no actions.
    public let isConfirmed: Bool
    /// The conversation it is in, as `SnoozeTarget.conversationKey`.
    public var conversationKey: String { knownConversationKey ?? "message_\(messageID.rawValue)" }
    /// The job's payload's, else what the store says; nil when neither knows.
    public let knownConversationKey: String?

    public init(jobID: String, accountID: AccountID, messageID: MessageID, subject: String, sender: String, wakeAt: Date,
                mode: ReminderMode = .standard, isConfirmed: Bool = true, conversationKey: String? = nil) {
        knownConversationKey = conversationKey
        self.jobID = jobID
        self.accountID = accountID
        self.messageID = messageID
        self.subject = subject
        self.sender = sender
        self.wakeAt = wakeAt
        self.mode = mode
        self.isConfirmed = isConfirmed
    }
}

/// What a Snoozed row offers. A snooze the Node hasn't confirmed offers nothing (its job may
/// not exist); while the account's Node is unreachable both actions are disabled.
public struct SnoozedRowActionsState: Equatable, Sendable {
    public enum Action: Equatable, Sendable { case unsnooze, changeTime }
    public struct Entry: Equatable, Sendable {
        public let action: Action
        public let isEnabled: Bool
    }

    public let entries: [Entry]
    public var actions: [Action] { entries.map(\.action) }

    public init(row: SnoozedRow, availability: SyncNodeFeatureAvailability) {
        guard row.isConfirmed else {
            entries = []
            return
        }
        entries = [Action.unsnooze, .changeTime].map { Entry(action: $0, isEnabled: availability.isUsable) }
    }

    public func isEnabled(_ action: Action) -> Bool { entries.first { $0.action == action }?.isEnabled ?? false }
}

/// Which failed snoozes this device has already shown, per account, so a failure shows once
/// and not again on every launch. A nil set means the account was never listed here: its
/// first listing marks what has already failed as seen, without showing it.
@MainActor
public protocol SnoozeFailureSeenStoring: AnyObject {
    func seenFailures(for accountID: AccountID) -> Set<String>?
    func setSeenFailures(_ jobIDs: Set<String>, for accountID: AccountID)
}

/// Seen failures for this app run only (tests and previews).
@MainActor
public final class InMemorySnoozeFailureSeenStore: SnoozeFailureSeenStoring {
    private var seen: [AccountID: Set<String>] = [:]
    public init() {}
    public func seenFailures(for accountID: AccountID) -> Set<String>? { seen[accountID] }
    public func setSeenFailures(_ jobIDs: Set<String>, for accountID: AccountID) { seen[accountID] = jobIDs }
}

/// Seen failures kept across launches, in the app's defaults. Each account's set holds only
/// failures its latest listing still showed, so it stays small.
@MainActor
public final class UserDefaultsSnoozeFailureSeenStore: SnoozeFailureSeenStoring {
    private let defaults: UserDefaults
    private let key: String

    public nonisolated static let defaultKey = "plainpost.snooze.seenFailures"

    public init(defaults: UserDefaults = .standard, key: String = UserDefaultsSnoozeFailureSeenStore.defaultKey) {
        self.defaults = defaults
        self.key = key
    }

    /// A mail account was deleted: its seen failures go with it.
    public nonisolated static func forget(_ accountID: AccountID, in defaults: UserDefaults = .standard, key: String = defaultKey) {
        guard var all = defaults.dictionary(forKey: key), all.removeValue(forKey: accountID.rawValue) != nil else { return }
        defaults.set(all, forKey: key)
    }

    public func seenFailures(for accountID: AccountID) -> Set<String>? {
        (defaults.dictionary(forKey: key)?[accountID.rawValue] as? [String]).map(Set.init)
    }

    public func setSeenFailures(_ jobIDs: Set<String>, for accountID: AccountID) {
        var all = defaults.dictionary(forKey: key) ?? [:]
        all[accountID.rawValue] = jobIDs.sorted()
        defaults.set(all, forKey: key)
    }
}

/// Reminders on every account, shared by iPhone and Mac: the time-sheet request the message menu and row actions
/// raise, the list, and the toast with Undo. The core routes each (`ScheduledMailClient`, CR-8): a Node account's
/// `snooze_return` job, or a Direct account's job on this device (`DirectReminderJobs`, where the core said
/// `availableOnDevice`).
/// One Remind Me may cover several conversations: one job each, one toast, one Undo. The Node
/// expands a job to its conversation, so a target is a conversation, never each of its messages.
///
/// It never queues: an account in fallback is refused before anything is sent (D1, D5).
/// Unsnooze (and Undo) never cancels the job, which would leave the mail in the folder: it
/// makes the return due now, marked manual so no push is sent.
///
/// A conversation is never snoozed twice. Each (account, message) keeps one job ID for the
/// app run, until the Node says that job is finished or refused it. A snooze whose answer
/// was lost is held, and settled only by the Node's own answer: listed, or the identical
/// schedule sent again (same job, time and payload, so the same idempotency key) and
/// answered. A conversation already snoozed is moved to the new time instead.
@MainActor
public final class SnoozedMailModel: ObservableObject {
    @Published public private(set) var rows: [SnoozedRow] = []
    /// The conversations waiting for a time; the shell presents its picker for them.
    @Published public var requestedTargets: [SnoozeTarget] = []
    /// What the picker for them stands beside: the first of these on screen.
    public private(set) var requestedAnchors: [RemindMeAnchor] = []
    #if os(macOS)
    public let remindMeAnchors = RemindMeAnchors()
    #endif
    @Published public private(set) var notice: ScheduledMailNotice?
    /// Undo for the newest batch, for Z, exactly while its toast is up: a host kind on the undo ledger
    /// (`undoLedger`), registered as it is set and ended as it goes.
    @Published public private(set) var newestBatch: NewestReminderBatch? {
        didSet { newestBatchChanged(from: oldValue) }
    }
    /// The session's undo ledger, where ⌘Z finds the newest batch. The session sets it.
    weak var undoLedger: UndoLedger? {
        didSet { newestBatchChanged(from: nil) }
    }
    private var batchUndoEntryID: String?
    /// The last action's error, or else the last listing's. Actions also say theirs in the toast.
    @Published public private(set) var errorMessage: String?
    /// The last listing's error alone, for the Snoozed list to show inline: an action's error
    /// is already in the toast.
    @Published public private(set) var listingError: String?

    static let notSynced = "This conversation hasn't synced yet. Try again in a moment."
    static let alreadySnoozing = "Already setting a reminder on this conversation…"
    static let timeHasPassed = "That time has passed. Pick another."
    static var refused: String { ScheduleAvailabilityCopy.reminderRefused }
    static let notSnoozedAfterAll = "A reminder wasn't set. The conversation is still in your Inbox."
    static let alreadyComingBack = "This conversation is already coming back to your Inbox."
    static let notSnoozed = "This conversation has no reminder."
    static let notAvailable = "Remind Me isn't available for this account."
    static var notNodeBacked: String { ScheduleAvailabilityCopy.message(for: .needsSync, feature: .remindMe) }
    static var genericFailure: String { "\(NodeWording.current.yourNameCapitalized) couldn't set that reminder. Try again." }
    static var unsnoozeUncertain: String { "\(NodeWording.current.yourNameCapitalized) didn't answer. The conversation may already be coming back." }
    static var changeTimeUncertain: String { "\(NodeWording.current.yourNameCapitalized) didn't answer. The reminder may still be at its old time." }
    static let changeTimeRefused = "Couldn't change the reminder time. Try again."
    /// A Direct account's reminder (decision 19): it is this device's alone.
    static var comesBackOnThisDevice: String { ScheduleAvailabilityCopy.comesBackOnThisDevice }
    static let onDeviceFailure = "Couldn't set that reminder. Try again."
    static let onDeviceUnsnoozeUncertain = "Couldn't remove this reminder. It may already be coming back."
    static let onDeviceReadFailed = "Couldn't read the reminders on this device."
    static let unsnoozeRefused = "Couldn't remove this reminder. Try again."
    /// A failed job whose reason isn't one of the Node's own sentences (a platform reason
    /// such as "lease expired after the last attempt"). The Node's failure handler puts what
    /// it moved back in the Inbox.
    static let unfinished = "A reminder didn't finish. Plainpost is putting the conversation back in your Inbox."
    static let extraFoldersReason = "Couldn't set a reminder: your server doesn't sync extra folders for this account."
    /// The Node's failure reasons, written for people; anything else is never shown as is.
    static let nodeFailureReasons: Set<String> = [
        "Couldn't set a reminder: your mail provider wouldn't create the Plainpost/Snoozed folder.",
        extraFoldersReason,
        "Some mail took longer to come back. Plainpost is moving it back to your Inbox.",
        "A reminder can't be set on this conversation now.",
        "This conversation is too long for a reminder.",
    ]

    /// A snooze whose answer was lost: what to do if it isn't in the Inbox.
    func mayAlreadyBeSnoozed(until date: Date) -> String {
        "\(NodeWording.current.yourNameCapitalized) didn't answer. This conversation may already have a reminder. If it's not in your Inbox, it comes back at \(timeText(date))."
    }

    /// An action on a held row.
    func unconfirmed(until date: Date) -> String {
        "\(NodeWording.current.yourNameCapitalized) hasn't confirmed this reminder yet. If it's not in your Inbox, it comes back at \(timeText(date))."
    }

    /// Several snoozes failed since the last listing.
    static func failedTogether(_ count: Int) -> String {
        "\(count) reminders didn't finish. Plainpost is putting their conversations back in your Inbox."
    }

    private let scheduling: any ScheduledMailClient
    private let gate: any SyncNodeFeatureGating
    private let accounts: () -> [AccountID]
    private let target: (MessageID, AccountID) -> SnoozeTarget?
    private let now: () -> Date
    private let makeID: () -> String
    private let calendar: Calendar
    private let locale: Locale
    private let seenFailures: any SnoozeFailureSeenStoring
    private let reminderSet: (SnoozeTarget) -> Void
    private let newestIsMine: (SnoozeTarget) -> Bool
    /// The conversation key of a message the Node names, for a listed job.
    private let conversationKey: (MessageID, AccountID) -> String?
    private let pickerDefaults: UserDefaults
    /// A Direct account's reminders, run by this device's core (decision 19); nil where the runtime has no core
    /// writer. Asked only for an account the gate says is `.availableOnDevice`.
    private let direct: (any DirectReminderJobs)?
    /// Their local notifications.
    private let notifier: LocalReminderNotifier?
    /// Remind Me's typed-time grammar (the core's), set by the runtime that installs this model.
    public var reminderDateParser: (any ReminderDateParsing)?

    private struct SnoozeKey: Hashable {
        let accountID: AccountID
        let conversationKey: String

        init(_ target: SnoozeTarget) {
            accountID = target.accountID
            conversationKey = target.conversationKey
        }
    }

    /// The job a conversation's snooze uses on the Node, kept for the app run so a retry
    /// replays or adopts it rather than adding a second snooze. Released only once the Node
    /// lists that job as finished, or refused it.
    private struct Reservation {
        let jobID: String
        var target: SnoozeTarget
        var wakeAt: Date
        var mode: ReminderMode
        var payload: SnoozePayload
        /// Its answer was lost: listed as maybe snoozed until the Node settles it.
        var held: Bool
        /// A schedule for it is on its way; nothing else may settle or change it meanwhile.
        var inFlight: Bool
    }
    private var reservations: [SnoozeKey: Reservation] = [:]
    /// Each reload's number, taken when it starts.
    private var reloadsStarted = 0
    /// The number of the newest reload that wrote what it read. A reload writes only if no
    /// newer one already has, so an older one finishing late changes nothing, and one that
    /// was cancelled (and so never writes) never stops another.
    private var reloadCommitted = 0
    /// Notices waiting behind the one shown, in order: each shows once the one before it goes.
    private var queuedNotices: [ScheduledMailNotice] = []
    /// Notices a listing found by itself, which a later action's toast queues again, not drops.
    private var announcedIDs: Set<UUID> = []
    /// `reloadsStarted` when the rows last changed here without a listing (a snooze listed
    /// before the Node lists it, a held snooze): a listing started before then is stale.
    private var localChangeTicket = 0

    public init(
        scheduling: any ScheduledMailClient,
        gate: any SyncNodeFeatureGating,
        accounts: @escaping () -> [AccountID],
        target: @escaping (MessageID, AccountID) -> SnoozeTarget?,
        now: @escaping () -> Date = Date.init,
        makeID: @escaping () -> String = { UUID().uuidString.lowercased() },
        calendar: Calendar = .autoupdatingCurrent,
        locale: Locale = .autoupdatingCurrent,
        seenFailures: (any SnoozeFailureSeenStoring)? = nil,
        reminderSet: @escaping (SnoozeTarget) -> Void = { _ in },
        newestIsMine: @escaping (SnoozeTarget) -> Bool = { _ in false },
        conversationKey: @escaping (MessageID, AccountID) -> String? = { _, _ in nil },
        pickerDefaults: UserDefaults = .standard,
        direct: (any DirectReminderJobs)? = nil,
        notifier: LocalReminderNotifier? = nil
    ) {
        self.direct = direct
        self.notifier = notifier
        self.reminderSet = reminderSet
        self.newestIsMine = newestIsMine
        self.conversationKey = conversationKey
        self.pickerDefaults = pickerDefaults
        self.scheduling = scheduling
        self.gate = gate
        self.accounts = accounts
        self.target = target
        self.now = now
        self.makeID = makeID
        self.calendar = calendar
        self.locale = locale
        // The app passes the persistent store; anything else (tests, previews) forgets on quit.
        self.seenFailures = seenFailures ?? InMemorySnoozeFailureSeenStore()
    }

    public func availability(for accountID: AccountID) -> SyncNodeFeatureAvailability {
        gate.availability(of: .snooze, for: accountID)
    }

    /// The account's reminders run on this device (a Direct account; decision 19).
    public func isOnDevice(_ accountID: AccountID) -> Bool {
        direct != nil && availability(for: accountID) == .availableOnDevice
    }

    public func untilText(_ row: SnoozedRow) -> String {
        "Until " + timeText(row.wakeAt)
    }

    /// When a Reminders row comes back.
    public func reminderTimeText(_ row: SnoozedRow) -> String { timeText(row.wakeAt) }

    private func timeText(_ date: Date) -> String {
        TimePresetResolver.trailingText(for: date, now: now(), calendar: calendar, locale: locale)
    }

    /// The toast went (closed, or timed out): the next waiting notice, if any, shows.
    public func dismissNotice() {
        if let notice, newestBatch?.notice.id == notice.id { newestBatch = nil }
        notice = queuedNotices.isEmpty ? nil : queuedNotices.removeFirst()
    }

    /// Shows `notices` in order: the first now, the rest after it and ahead of what was already
    /// waiting. A listing's announcement it replaces (a failure, a snooze that wasn't) is
    /// queued again first, so it isn't lost; an earlier action's toast is simply superseded.
    private func show(_ notices: [ScheduledMailNotice]) {
        guard let first = notices.first else { return }
        var replaced: [ScheduledMailNotice] = []
        if let current = notice, announcedIDs.contains(current.id),
           !notices.contains(where: { $0.title == current.title }) {
            replaced = [current]
        }
        if let current = notice, newestBatch?.notice.id == current.id { newestBatch = nil }
        notice = first
        queuedNotices = replaced + Array(notices.dropFirst()) + queuedNotices
    }

    /// An action's error: kept in `errorMessage`, and shown in the toast at once, since the
    /// action may come from a menu with nothing else on screen to say it.
    private func fail(_ message: String?) {
        errorMessage = message
        if let message { show([ScheduledMailNotice(title: message, undo: nil)]) }
    }

    /// Notices a listing found by itself: shown after whatever is on screen, never over it.
    private func announce(_ notices: [ScheduledMailNotice]) {
        if notice == nil, !queuedNotices.isEmpty { notice = queuedNotices.removeFirst() }
        for notice in notices where notice.title != self.notice?.title && !queuedNotices.contains(where: { $0.title == notice.title }) {
            announcedIDs.insert(notice.id)
            if self.notice == nil { self.notice = notice } else { queuedNotices.append(notice) }
        }
    }

    /// Asks for one time for these conversations (the route already said they can run). Those
    /// that can't be named to the Node yet are said, and the rest still get the picker.
    /// `unresolved`: messages the session couldn't even find an account for.
    public func requestRemind(_ messages: [(id: MessageID, accountID: AccountID)], unresolved: Int = 0, anchors: [RemindMeAnchor] = []) {
        let targets = messages.compactMap { target($0.id, $0.accountID) }
        let skipped = messages.count - targets.count + unresolved
        if skipped > 0 {
            show([ScheduledMailNotice(title: Self.notSyncedLine(skipped: skipped, total: messages.count + unresolved), undo: nil)])
        }
        guard !targets.isEmpty else { return }
        requestedAnchors = anchors
        requestedTargets = Self.oneForEachConversation(targets)
    }

    /// One conversation says so as before; part of a selection says how many were left out.
    static func notSyncedLine(skipped: Int, total: Int) -> String {
        if total == 1 { return notSynced }
        if skipped == total { return "These conversations haven't synced yet. Try again in a moment." }
        return "\(skipped) of \(total) conversations \(skipped == 1 ? "hasn't" : "haven't") synced yet, so \(skipped == 1 ? "it isn't" : "they aren't") included."
    }

    /// Two messages of one conversation are one target: the first named.
    private static func oneForEachConversation(_ targets: [SnoozeTarget]) -> [SnoozeTarget] {
        var named = Set<SnoozeKey>()
        return targets.filter { named.insert(SnoozeKey($0)).inserted }
    }

    /// Change Time on a listed reminder: the picker, as "Comes back …".
    public func requestChangeTime(_ row: SnoozedRow, anchors: [RemindMeAnchor] = []) {
        requestedAnchors = anchors
        requestedTargets = [SnoozeTarget(messageID: row.messageID, accountID: row.accountID, subject: row.subject,
                                         sender: row.sender, conversationKey: row.knownConversationKey)]
    }

    /// The Mac picker for these conversations. A live reminder is Change Time, and is offered
    /// only on one conversation; several conversations each keep or get their own job.
    func makePicker(for targets: [SnoozeTarget]) -> RemindMePickerModel {
        let single = targets.count == 1 ? targets.first : nil
        return RemindMePickerModel(
            context: .init(
                targets: targets,
                newestIsMine: single.map(newestIsMine) ?? false,
                existing: single.flatMap(liveReminder(for:)),
                onDevice: !targets.isEmpty && targets.allSatisfy { isOnDevice($0.accountID) }
            ),
            now: now, calendar: calendar, locale: locale, defaults: pickerDefaults,
            parser: reminderDateParser,
            remind: { [weak self] targets, date, mode in
                await self?.remind(targets, until: date, mode: mode) ?? ReminderBatchResult(accepted: [], refused: [], wakeAt: date)
            },
            remove: { [weak self] in await self?.unsnooze($0) }
        )
    }

    /// The confirmed reminder on this conversation, whichever of its messages it names (a
    /// Regardless reply is newer than the message reminded about), for "Comes back …" and to move it.
    public func liveReminder(for target: SnoozeTarget) -> SnoozedRow? {
        rows.first {
            $0.isConfirmed && $0.accountID == target.accountID
                && ($0.conversationKey == target.conversationKey || $0.messageID == target.messageID)
        }
    }

    /// The confirmed reminder on a message's conversation, for the reader's state line: nil
    /// until the listing has it, or while the message can't be named to the Node yet.
    public func liveReminder(forMessageID messageID: MessageID, accountID: AccountID) -> SnoozedRow? {
        target(messageID, accountID).flatMap(liveReminder(for:))
    }

    // MARK: Snooze

    /// Reminds about each conversation at `date`: one job each (a target named twice is one),
    /// or a move of the reminder it already has. One toast and one Undo for what the Node took;
    /// what it refused is named there. A batch of one says what happened as itself.
    @discardableResult
    public func remind(_ targets: [SnoozeTarget], until date: Date, mode: ReminderMode) async -> ReminderBatchResult {
        requestedTargets = []
        let targets = Self.oneForEachConversation(targets)
        var accepted: [SnoozeTarget] = []
        var jobs: [ReminderJob] = []
        var refusals: [ReminderRefusal] = []
        var refusal: Refusal?
        var listAgain = false
        for target in targets {
            switch await place(target, until: date, mode: mode, keepsLiveMode: targets.count > 1) {
            case let .placed(job):
                accepted.append(target)
                jobs.append(job)
                reminderSet(target)
            case let .refused(refused):
                refusal = refused
                listAgain = listAgain || refused.listAgain
                refusals.append(ReminderRefusal(target: target, reason: refused.reason ?? Self.genericFailure))
            }
        }
        let result = ReminderBatchResult(accepted: accepted, refused: refusals, wakeAt: date)
        guard !jobs.isEmpty else {
            if targets.count > 1 {
                fail(Self.refusedLine(refusals))
            } else if let refusal {
                if refusal.isError { fail(refusal.reason) } else { show(refusal.reason.map { [ScheduledMailNotice(title: $0, undo: nil)] } ?? []) }
            }
            if listAgain { announce(await refreshAfterAction()) }
            return result
        }
        let refusedLine = refusals.isEmpty ? nil : Self.refusedLine(refusals)
        errorMessage = refusedLine
        let news = await refreshAfterAction()
        var title = targets.count == 1 ? "Reminder set for " + timeText(date) : Self.batchTitle(jobs.count) + (refusedLine.map { ". " + $0 } ?? "")
        if jobs.allSatisfy({ isOnDevice($0.accountID) }) { title += (title.hasSuffix(".") ? " " : ". ") + Self.comesBackOnThisDevice }
        // The toast for this batch first; what the same listing found waits behind it.
        let toast = ScheduledMailNotice(title: title, undo: .unsnooze(jobs))
        newestBatch = NewestReminderBatch(notice: toast, setAt: now())
        show([toast] + news)
        return result
    }

    private static func batchTitle(_ count: Int) -> String {
        count == 1 ? "1 reminder set" : "\(count) reminders set"
    }

    /// "“Plans” wasn't set: …"; several name their subjects, and a reason only if they share it.
    private static func refusedLine(_ refusals: [ReminderRefusal]) -> String {
        let names = refusals.map { "“\($0.target.subject.isEmpty ? "(no subject)" : $0.target.subject)”" }.joined(separator: ", ")
        let verb = refusals.count == 1 ? "wasn't" : "weren't"
        let reasons = Set(refusals.map(\.reason))
        guard reasons.count == 1, let reason = reasons.first else { return "\(names) \(verb) set." }
        return "\(names) \(verb) set: \(reason)"
    }

    /// Why one conversation got no reminder. `isError` false is a notice, not a failure, and a
    /// nil reason says nothing. `listAgain`: the Node's answer may have changed the list.
    private struct Refusal {
        let reason: String?
        var isError = true
        var listAgain = false
    }

    private enum Placement {
        case placed(ReminderJob)
        case refused(Refusal)
    }

    /// One conversation's job: a new one, or a move of the reminder it already has. Says nothing
    /// itself; `remind` turns the batch's placements into one toast.
    private func place(_ target: SnoozeTarget, until date: Date, mode: ReminderMode, keepsLiveMode: Bool) async -> Placement {
        if let refusal = gateRefusal(target.accountID) { return .refused(Refusal(reason: refusal)) }
        guard date > now() else { return .refused(Refusal(reason: Self.timeHasPassed)) }
        if isOnDevice(target.accountID) { return await placeOnDevice(target, until: date, mode: mode, keepsLiveMode: keepsLiveMode) }
        let key = SnoozeKey(target)
        if let row = liveReminder(for: target) {
            // Already reminded: move it, never a second job. It keeps naming its own message, and
            // a batch has no mode of its own to give it.
            let mode = keepsLiveMode ? row.mode : mode
            let reminded = SnoozeTarget(messageID: row.messageID, accountID: row.accountID, subject: row.subject, sender: row.sender,
                                        conversationKey: row.knownConversationKey)
            let payload = row.mode == mode ? nil : Self.payload(for: reminded, mode: mode)
            switch await move(row, to: date, payload: payload) {
            case .moved:
                let previous = PreviousReminderTime(dueAt: row.wakeAt, payload: row.mode == mode ? nil : Self.payload(for: reminded, mode: row.mode))
                return .placed(ReminderJob(jobID: row.jobID, accountID: row.accountID, previous: previous))
            case let .notMoved(reason):
                return .refused(Refusal(reason: reason, listAgain: true))
            case .ended:
                // That snooze already ended (the row was stale): this is a new snooze.
                rows.removeAll { $0.jobID == row.jobID }
                localChangeTicket = reloadsStarted
                if reservations[key]?.jobID == row.jobID { reservations[key] = nil }
            }
        }
        let earlier = reservations[key]
        guard earlier?.inFlight != true else {
            // The same snooze is already on its way.
            return .refused(Refusal(reason: Self.alreadySnoozing, isError: false))
        }
        guard let payload = Self.payload(for: target, mode: mode) else {
            return .refused(Refusal(reason: Self.genericFailure))
        }
        var reservation = Reservation(jobID: earlier?.jobID ?? makeID(), target: target, wakeAt: date, mode: mode, payload: payload,
                                      held: earlier?.held ?? false, inFlight: true)
        reservations[key] = reservation
        reservation.inFlight = false
        do {
            try await scheduling.schedule(jobID: reservation.jobID, content: .snooze(payload), dueAt: date, accountID: target.accountID)
        } catch ScheduledMailError.rejected where earlier != nil {
            // This job ID was used before (a lost answer, or a try from before): the Node may
            // hold it at another time. Adopt it if it is still scheduled.
            switch await adopt(reservation.jobID, accountID: target.accountID, dueAt: date, payload: payload) {
            case .adopted:
                break
            case .finished:
                // That snooze already ended: its job ID is spent, so this is a new snooze.
                reservations[key] = nil
                return await place(target, until: date, mode: mode, keepsLiveMode: keepsLiveMode)
            case .noAnswer:
                // The Node holds this job, but no listing said at what time: it may be snoozed
                // as it was. Held, unchanged, until the Node settles it.
                guard var kept = earlier else { return .refused(Refusal(reason: nil)) }
                kept.held = true
                kept.inFlight = false
                reservations[key] = kept
                rebuildRows()
                return .refused(Refusal(reason: mayAlreadyBeSnoozed(until: kept.wakeAt)))
            case .notAdopted:
                reservations[key] = nil
                rebuildRows()
                return .refused(Refusal(reason: Self.refused))
            }
        } catch ScheduledMailError.nodeUnreachable {
            // No answer, a pending one, or the core's own refusal because the account just
            // went to fallback. They look the same from here, so it may be snoozed: held, with
            // its job ID, until the Node settles it.
            reservation.held = true
            reservations[key] = reservation
            rebuildRows()
            return .refused(Refusal(reason: mayAlreadyBeSnoozed(until: date)))
        } catch is CancellationError {
            reservation.held = true
            reservations[key] = reservation
            rebuildRows()
            return .refused(Refusal(reason: nil))
        } catch {
            // A definite refusal: the job ID was never taken.
            reservations[key] = nil
            rebuildRows()
            return .refused(Refusal(reason: Self.message(for: error)))
        }
        reservation.held = false
        reservations[key] = reservation
        // Listed now, so a listing that can't reach the Node still shows it.
        rows = (rows.filter { $0.jobID != reservation.jobID } + [row(for: reservation)]).sorted { $0.wakeAt < $1.wakeAt }
        localChangeTicket = reloadsStarted
        return .placed(ReminderJob(jobID: reservation.jobID, accountID: target.accountID))
    }

    private static func payload(for target: SnoozeTarget, mode: ReminderMode) -> SnoozePayload? {
        SnoozePayload(messageID: target.messageID.rawValue, subject: target.subject, sender: target.sender, manual: false, mode: mode,
                      conversationKey: target.knownConversationKey)
    }

    private enum Adoption { case adopted, finished, notAdopted, noAnswer }

    /// Adopted when the Node lists `jobID` as still scheduled: it is moved to `dueAt`.
    /// Finished when that job already ended (done, cancelled or failed). No answer when the
    /// listing failed: the Node holds the job, at a time unknown here.
    private func adopt(_ jobID: String, accountID: AccountID, dueAt: Date, payload: SnoozePayload) async -> Adoption {
        let listed: ScheduledMailJob?
        do {
            listed = try await listedJob(jobID, in: accountID)
        } catch {
            return .noAnswer
        }
        guard let job = listed else { return .notAdopted }
        if ["done", "cancelled", "failed"].contains(job.state) { return .finished }
        guard job.state == "scheduled" else { return .notAdopted }
        guard job.dueAt != dueAt || job.content.snooze != payload else { return .adopted }
        do {
            try await scheduling.update(jobID: jobID, dueAt: dueAt, content: .snooze(payload), accountID: accountID)
            return .adopted
        } catch {
            return .notAdopted
        }
    }

    private func listedJob(_ jobID: String, in accountID: AccountID) async throws -> ScheduledMailJob? {
        try await scheduling.jobs(kind: .snoozeReturn, accountID: accountID).first { $0.jobID == jobID }
    }

    // MARK: Unsnooze, Undo, Change Time

    public func unsnooze(_ row: SnoozedRow) async {
        guard confirmed(row) else { return }
        if let refusal = gateRefusal(row.accountID) {
            fail(refusal)
            return
        }
        var shown: [ScheduledMailNotice] = []
        switch await returnNow(jobID: row.jobID, accountID: row.accountID) {
        case .back:
            errorMessage = nil
        case .comingBack:
            errorMessage = nil
            shown = [ScheduledMailNotice(title: Self.alreadyComingBack, undo: nil)]
        case let .failed(reason, _):
            fail(reason)
        }
        finish(shown, then: await refreshAfterAction())
    }

    /// The toast's Undo, or Z: the batch's jobs the Node took. A reminder this pick moved goes
    /// back to its old time; a new one returns now. A failure is shown in the toast itself.
    public func undo(_ notice: ScheduledMailNotice) async {
        guard case let .unsnooze(jobs)? = notice.undo else { return }
        if self.notice?.id == notice.id { self.notice = nil }
        if newestBatch?.notice.id == notice.id { newestBatch = nil }
        var outcomes: [ReturnOutcome] = []
        for job in jobs {
            if let refusal = gateRefusal(job.accountID) {
                outcomes.append(.failed(refusal, retryInSnoozed: true))
            } else {
                outcomes.append(await takeBack(job))
            }
        }
        var shown: [ScheduledMailNotice] = []
        let failures = outcomes.filter { if case .failed = $0 { true } else { false } }.count
        if jobs.count > 1 {
            errorMessage = nil
            if failures > 0 {
                let text = "Couldn't undo \(failures == 1 ? "1 reminder. Remove it" : "\(failures) reminders. Remove them") in Reminders."
                errorMessage = text
                shown = [ScheduledMailNotice(title: text, undo: nil)]
            }
        } else if let outcome = outcomes.first {
            switch outcome {
            case .back:
                errorMessage = nil
            case .comingBack:
                errorMessage = nil
                shown = [ScheduledMailNotice(title: Self.alreadyComingBack, undo: nil)]
            case let .failed(reason, retryInSnoozed):
                let sentence = reason.hasSuffix(".") ? reason : reason + "."
                let text = retryInSnoozed ? "Couldn't undo. \(sentence) Remove it in Reminders." : reason
                errorMessage = text
                shown = [ScheduledMailNotice(title: text, undo: nil)]
            }
        }
        finish(shown, then: jobs.contains { gateRefusal($0.accountID) == nil } ? await refreshAfterAction() : [])
    }

    /// The newest batch's ledger entry follows it: a new batch registers, the old one's goes with its toast.
    private func newestBatchChanged(from old: NewestReminderBatch?) {
        guard old?.notice.id != newestBatch?.notice.id || batchUndoEntryID == nil else { return }
        undoLedger?.endHost(batchUndoEntryID)
        batchUndoEntryID = nil
        guard let batch = newestBatch, let undoLedger else { return }
        let notice = batch.notice
        batchUndoEntryID = undoLedger.registerHost(
            UndoLedger.HostAction(kind: .snooze) { [weak self] in
                guard let self, self.newestBatch?.notice.id == notice.id else { return false }
                await self.undo(notice)
                return true
            },
            title: notice.title
        )
    }

    /// Z's half of Undo.
    public func undoNewestBatch() async {
        guard let newestBatch else { return }
        await undo(newestBatch.notice)
    }

    private func takeBack(_ job: ReminderJob) async -> ReturnOutcome {
        guard let previous = job.previous, previous.dueAt > now() else {
            return await returnNow(jobID: job.jobID, accountID: job.accountID)
        }
        if isOnDevice(job.accountID) {
            // Back to its old time: scheduled again there, and this pick's job cancelled.
            guard let row = rows.first(where: { $0.jobID == job.jobID }) else { return await returnNow(jobID: job.jobID, accountID: job.accountID) }
            switch await moveOnDevice(row, to: previous.dueAt, mode: previous.mode ?? row.mode) {
            case .moved: return .back
            case let .notMoved(reason): return .failed(reason ?? Self.changeTimeRefused, retryInSnoozed: true)
            case .ended: return .back
            }
        }
        do {
            try await scheduling.update(jobID: job.jobID, kind: .snoozeReturn, dueAt: previous.dueAt, content: previous.payload.map { .snooze($0) },
                                        accountID: job.accountID)
            return .back
        } catch ScheduledMailError.nodeUnreachable {
            return .failed(Self.changeTimeUncertain, retryInSnoozed: true)
        } catch {
            return .failed(Self.changeTimeRefused, retryInSnoozed: true)
        }
    }

    /// An action's own notices now, then what its listing found to say.
    private func finish(_ shown: [ScheduledMailNotice], then news: [ScheduledMailNotice]) {
        if shown.isEmpty { announce(news) } else { show(shown + news) }
    }

    public func changeTime(_ row: SnoozedRow, to date: Date) async {
        guard confirmed(row) else { return }
        if let refusal = gateRefusal(row.accountID) {
            fail(refusal)
            return
        }
        guard date > now() else {
            fail(Self.timeHasPassed)
            return
        }
        let moved = isOnDevice(row.accountID) ? await moveOnDevice(row, to: date, mode: row.mode) : await move(row, to: date, payload: nil)
        switch moved {
        case .moved: errorMessage = nil
        case let .notMoved(reason): fail(reason)
        case let .ended(job):
            if let job, job.state == "failed" {
                markSeen(job.jobID, accountID: row.accountID) // this answer is its report
                fail(Self.failureText(job.lastError))
            } else {
                fail(Self.notSnoozed)
            }
        }
        announce(await refreshAfterAction())
    }

    private enum MoveResult {
        /// Moved; a reminder on this device moves to a new job, named here.
        case moved(String? = nil)
        /// The snooze is still on, at its old time (or unknown, for a lost answer).
        case notMoved(String?)
        /// Its job ended (listed as finished, or no longer listed).
        case ended(ScheduledMailJob?)
    }

    /// Moves a confirmed snooze to `date`, with a new payload if its mode changes too.
    private func move(_ row: SnoozedRow, to date: Date, payload: SnoozePayload?) async -> MoveResult {
        do {
            try await scheduling.update(jobID: row.jobID, kind: .snoozeReturn, dueAt: date, content: payload.map { .snooze($0) }, accountID: row.accountID)
            return .moved()
        } catch ScheduledMailError.rejected {
            // The Node gives no reason: say what became of the snooze, if a listing tells.
            let job: ScheduledMailJob?
            do {
                job = try await listedJob(row.jobID, in: row.accountID)
            } catch {
                return .notMoved(Self.changeTimeRefused)
            }
            guard let job else { return .ended(nil) }
            switch job.state {
            case "running": return .notMoved(Self.alreadyComingBack)
            // Due and still listed as scheduled: its return is retrying.
            case "scheduled": return .notMoved(job.dueAt <= now() ? Self.alreadyComingBack : Self.changeTimeRefused)
            default: return .ended(job)
            }
        } catch ScheduledMailError.nodeUnreachable {
            return .notMoved(Self.changeTimeUncertain)
        } catch is CancellationError {
            return .notMoved(nil)
        } catch {
            return .notMoved(Self.message(for: error))
        }
    }

    private enum ReturnOutcome: Equatable {
        /// Due now (or already back: finished, or cancelled, which the Node rescues).
        case back
        /// The return has already begun.
        case comingBack
        case failed(String, retryInSnoozed: Bool)
    }

    /// Unsnooze: the Node returns it within seconds, with no push (manual). Idempotent: a
    /// snooze already finished or cancelled is back, one running is on its way.
    private func returnNow(jobID: String, accountID: AccountID) async -> ReturnOutcome {
        if isOnDevice(accountID) { return await cancelOnDevice(jobID) }
        let job: ScheduledMailJob?
        do {
            job = try await listedJob(jobID, in: accountID)
        } catch is CancellationError {
            return .failed(Self.unsnoozeRefused, retryInSnoozed: true)
        } catch {
            return .failed(Self.message(for: error), retryInSnoozed: true)
        }
        guard let job else { return .failed(Self.notSnoozed, retryInSnoozed: false) }
        guard job.state == "scheduled" else { return outcome(after: job, accountID: accountID) }
        guard let original = job.content.snooze else { return .failed(Self.unsnoozeRefused, retryInSnoozed: true) }
        // Due now and marked manual: the Node returns it within seconds and sends no push.
        let payload = SnoozePayload(messageID: original.messageID, subject: original.subject, sender: original.sender, manual: true,
                                    mode: original.mode)
        do {
            try await scheduling.update(jobID: jobID, dueAt: now(), content: .snooze(payload), accountID: accountID)
            return .back
        } catch ScheduledMailError.rejected {
            // Refused: perhaps it began running, or ended, since the listing.
            guard let latest = try? await listedJob(jobID, in: accountID) else {
                return .failed(Self.unsnoozeRefused, retryInSnoozed: true)
            }
            return latest.state == "scheduled" ? .failed(Self.unsnoozeRefused, retryInSnoozed: true)
                : outcome(after: latest, accountID: accountID)
        } catch ScheduledMailError.nodeUnreachable {
            return .failed(Self.unsnoozeUncertain, retryInSnoozed: true)
        } catch {
            return .failed(Self.message(for: error), retryInSnoozed: true)
        }
    }

    private func outcome(after job: ScheduledMailJob, accountID: AccountID) -> ReturnOutcome {
        switch job.state {
        case "done", "cancelled": return .back
        case "running": return .comingBack
        default:
            markSeen(job.jobID, accountID: accountID) // this answer is its report
            return .failed(Self.failureText(job.lastError), retryInSnoozed: false)
        }
    }

    /// False, with a notice, for a row the Node hasn't confirmed.
    private func confirmed(_ row: SnoozedRow) -> Bool {
        guard row.isConfirmed else {
            show([ScheduledMailNotice(title: unconfirmed(until: row.wakeAt), undo: nil)])
            return false
        }
        return true
    }

    /// Why nothing may be sent for this account now: fallback (the gate's reason) or no snooze.
    private func gateRefusal(_ accountID: AccountID) -> String? {
        switch availability(for: accountID) {
        case .available: nil
        case .availableOnDevice: direct == nil ? Self.notAvailable : nil
        case let .unavailable(reason): reason
        case .hidden: Self.notAvailable
        }
    }

    // MARK: Loading

    private enum Settlement {
        /// The Node holds it: listed, or the identical schedule was taken.
        case confirmed
        /// Its job finished: the job ID is spent.
        case finished
        /// The Node refused the identical schedule: it wasn't snoozed.
        case refused
    }

    public func reload() async {
        guard let loaded = await load() else { return }
        // Only a change publishes: this runs on every mail change, and each publish updated the whole window (#47).
        if errorMessage != loaded.error { errorMessage = loaded.error }
        if listingError != loaded.error { listingError = loaded.error }
        announce(loaded.notices)
    }

    /// What a listing committed: the error to show while it can't reach the Node, and what
    /// it found to say (a held snooze that wasn't snoozed after all, then new failures).
    private struct Loaded {
        let error: String?
        let notices: [ScheduledMailNotice]
    }

    /// Lists every account's snoozes and commits them. Nil, with nothing written, when it was
    /// cancelled or a newer listing already committed.
    private func load() async -> Loaded? {
        reloadsStarted += 1
        let ticket = reloadsStarted
        var loaded: [SnoozedRow] = []
        var unreachable = false
        var settlements: [SnoozeKey: (jobID: String, settlement: Settlement)] = [:]
        var hiddenAccounts: Set<AccountID> = []
        var seenUpdates: [AccountID: Set<String>] = [:]
        var newFailures: [ScheduledMailJob] = []
        var onDeviceUnread = false
        var onDevice: [DirectReminder] = []
        // A Change Time's old job on this device whose cancel went unanswered: cancelled again first.
        await direct?.retrySuperseded()
        for accountID in accounts() {
            if let direct, isOnDevice(accountID) {
                // This device's own reminders (decision 19): read from its core, nothing to settle.
                do {
                    let reminders = try direct.reminders(accountID: accountID)
                    onDevice += reminders
                    loaded += reminders.map(Self.row(for:))
                } catch {
                    onDeviceUnread = true
                    loaded += rows.filter { $0.accountID == accountID && $0.isConfirmed }
                }
                continue
            }
            if gate.isDefinitelyHidden(.snooze, for: accountID) {
                hiddenAccounts.insert(accountID)
                continue
            }
            guard availability(for: accountID) != .hidden else {
                // Can't tell yet: keep what was known.
                loaded += rows.filter { $0.accountID == accountID && $0.isConfirmed }
                continue
            }
            let jobs: [ScheduledMailJob]
            do {
                jobs = try await scheduling.jobs(kind: .snoozeReturn, accountID: accountID)
            } catch is CancellationError {
                return nil
            } catch {
                unreachable = true
                loaded += rows.filter { $0.accountID == accountID && $0.isConfirmed }
                continue
            }
            for job in jobs where job.state == "scheduled" || job.state == "running" {
                guard let payload = job.content.snooze, !payload.manual else { continue }
                loaded.append(SnoozedRow(jobID: job.jobID, accountID: accountID, messageID: MessageID(payload.messageID),
                                         subject: payload.subject, sender: payload.sender, wakeAt: job.dueAt, mode: payload.mode,
                                         conversationKey: payload.conversationKey ?? conversationKey(MessageID(payload.messageID), accountID)))
            }
            // Failures: the folder was refused (nothing moved) or some mail took long to come back.
            // On an account's first listing here, what already failed is old news.
            let failed = jobs.filter { $0.state == "failed" }
            if let seen = seenFailures.seenFailures(for: accountID) {
                newFailures += failed.filter { !seen.contains($0.jobID) }
            }
            seenUpdates[accountID] = Set(failed.map(\.jobID))

            // Settle this account's reservations, by the Node's own answers only.
            let listed = Dictionary(jobs.map { ($0.jobID, $0) }, uniquingKeysWith: { first, _ in first })
            for (key, snapshot) in reservations where key.accountID == accountID && !snapshot.inFlight {
                // An earlier resend in this loop may have let another action change it meanwhile.
                guard let reservation = reservations[key], !reservation.inFlight, reservation.jobID == snapshot.jobID,
                      reservation.wakeAt == snapshot.wakeAt else { continue }
                if let job = listed[reservation.jobID] {
                    let finished = !(job.state == "scheduled" || job.state == "running")
                    if finished {
                        settlements[key] = (reservation.jobID, .finished)
                    } else if reservation.held {
                        settlements[key] = (reservation.jobID, .confirmed)
                    }
                } else if reservation.held, availability(for: accountID) == .available {
                    switch await resend(key, reservation) {
                    case .taken:
                        settlements[key] = (reservation.jobID, .confirmed)
                        loaded.append(row(for: reservation))
                    case .refused:
                        settlements[key] = (reservation.jobID, .refused)
                    case .noAnswer:
                        break
                    case .cancelled:
                        return nil
                    }
                }
            }
        }
        // A newer listing already committed, or the rows changed here since this one started:
        // what it read is older than what is shown.
        guard ticket > reloadCommitted, ticket > localChangeTicket else { return nil }
        reloadCommitted = ticket

        for (key, reservation) in reservations where hiddenAccounts.contains(key.accountID) && !reservation.inFlight {
            reservations[key] = nil
        }
        var notSnoozedAfterAll = false
        for (key, settled) in settlements {
            guard let current = reservations[key], current.jobID == settled.jobID, !current.inFlight else { continue }
            switch settled.settlement {
            case .confirmed: reservations[key]?.held = false
            case .finished: reservations[key] = nil
            case .refused:
                reservations[key] = nil
                notSnoozedAfterAll = true
            }
        }
        for (accountID, failed) in seenUpdates { seenFailures.setSeenFailures(failed, for: accountID) }

        let shown = Set(loaded.map(\.jobID))
        let listed = (loaded + heldRows().filter { !shown.contains($0.jobID) }).sorted { $0.wakeAt < $1.wakeAt }
        if listed != rows { rows = listed }
        var notices: [ScheduledMailNotice] = []
        if notSnoozedAfterAll { notices.append(ScheduledMailNotice(title: Self.notSnoozedAfterAll, undo: nil)) }
        if !newFailures.isEmpty {
            // Several at once read as one line; the same reason each time is said once.
            let texts = Set(newFailures.map { Self.failureText($0.lastError) })
            let title = texts.count == 1 ? texts.first ?? Self.unfinished : Self.failedTogether(newFailures.count)
            notices.append(ScheduledMailNotice(title: title, undo: nil))
        }
        // The pending alerts follow what the core holds: one for each live reminder ahead of its time, none for
        // one that ended while this app didn't hear it.
        if let notifier, direct != nil, !onDeviceUnread { await notifier.reconcile(live: onDevice) }
        let error = unreachable ? SyncNodeFeatureAvailability.unreachableReason : onDeviceUnread ? Self.onDeviceReadFailed : nil
        return Loaded(error: error, notices: notices)
    }

    // MARK: On this device

    private static func row(for reminder: DirectReminder) -> SnoozedRow {
        SnoozedRow(jobID: reminder.jobID, accountID: reminder.accountID, messageID: reminder.messageID, subject: reminder.subject,
                   sender: reminder.sender, wakeAt: reminder.dueAt, mode: reminder.mode, conversationKey: reminder.conversationKey)
    }

    /// Lists `reminder` at once (a listing started before it is stale), in place of `replacing`.
    private func list(_ reminder: DirectReminder, replacing jobID: String? = nil) {
        rows = (rows.filter { $0.jobID != reminder.jobID && $0.jobID != jobID } + [Self.row(for: reminder)]).sorted { $0.wakeAt < $1.wakeAt }
        localChangeTicket = reloadsStarted
    }

    /// One conversation's reminder on this device: a new job, or a move of the one it has. The core keeps each
    /// job ID once (a replay answers the stored job), so nothing is held here.
    private func placeOnDevice(_ target: SnoozeTarget, until date: Date, mode: ReminderMode, keepsLiveMode: Bool) async -> Placement {
        guard let direct else { return .refused(Refusal(reason: Self.notAvailable)) }
        if let row = liveReminder(for: target) {
            let mode = keepsLiveMode ? row.mode : mode
            switch await moveOnDevice(row, to: date, mode: mode) {
            case let .moved(jobID):
                return .placed(ReminderJob(jobID: jobID ?? row.jobID, accountID: row.accountID,
                                           previous: PreviousReminderTime(dueAt: row.wakeAt, payload: nil, mode: row.mode)))
            case let .notMoved(reason):
                return .refused(Refusal(reason: reason, listAgain: true))
            case .ended:
                rows.removeAll { $0.jobID == row.jobID }
                localChangeTicket = reloadsStarted
            }
        }
        do {
            let reminder = try await direct.schedule(jobID: makeID(), target: target, dueAt: date, mode: mode)
            list(reminder)
            await notifier?.scheduled(reminder)
            return .placed(ReminderJob(jobID: reminder.jobID, accountID: reminder.accountID))
        } catch .notStored {
            return .refused(Refusal(reason: Self.notSynced))
        } catch .refused {
            return .refused(Refusal(reason: Self.refused, listAgain: true))
        } catch {
            return .refused(Refusal(reason: Self.onDeviceFailure, listAgain: true))
        }
    }

    /// Change Time on this device: the new job first, then the old one cancelled, so the conversation stays
    /// hidden between the two.
    private func moveOnDevice(_ row: SnoozedRow, to date: Date, mode: ReminderMode) async -> MoveResult {
        guard let direct else { return .notMoved(Self.notAvailable) }
        let target = SnoozeTarget(messageID: row.messageID, accountID: row.accountID, subject: row.subject, sender: row.sender,
                                  conversationKey: row.knownConversationKey)
        let reminder: DirectReminder
        do {
            reminder = try await direct.schedule(jobID: makeID(), target: target, dueAt: date, mode: mode)
        } catch .notStored {
            return .ended(nil)
        } catch {
            return .notMoved(Self.changeTimeRefused)
        }
        await notifier?.scheduled(reminder)
        switch await direct.supersede(jobID: row.jobID) {
        // Unanswered: the old job may still be on, but it's cancelled again at each listing and isn't listed or
        // alerted meanwhile, so its alert goes too (one reminder, one alert).
        case .cancelled, .ended, .noAnswer: await notifier?.removed(jobIDs: [row.jobID])
        // Its return has begun: it alerts as it comes back.
        case .running: break
        }
        list(reminder, replacing: row.jobID)
        return .moved(reminder.jobID)
    }

    /// Unsnooze and Remove Reminder on this device: the core cancels the job and shows the conversation again,
    /// with no alert.
    private func cancelOnDevice(_ jobID: String) async -> ReturnOutcome {
        guard let direct else { return .failed(Self.notAvailable, retryInSnoozed: false) }
        switch await direct.cancel(jobID: jobID) {
        case .cancelled, .ended:
            await notifier?.removed(jobIDs: [jobID])
            rows.removeAll { $0.jobID == jobID }
            localChangeTicket = reloadsStarted
            return .back
        case .running:
            return .comingBack
        case .noAnswer:
            return .failed(Self.onDeviceUnsnoozeUncertain, retryInSnoozed: true)
        }
    }

    private enum ResendAnswer { case taken, refused, noAnswer, cancelled }

    /// The identical schedule again: same job, time and payload, so the Node replays its
    /// first answer, or takes it now if it never arrived.
    private func resend(_ key: SnoozeKey, _ reservation: Reservation) async -> ResendAnswer {
        reservations[key]?.inFlight = true
        defer { reservations[key]?.inFlight = false }
        do {
            try await scheduling.schedule(jobID: reservation.jobID, content: .snooze(reservation.payload), dueAt: reservation.wakeAt,
                                          accountID: key.accountID)
            return .taken
        } catch ScheduledMailError.rejected {
            return .refused
        } catch is CancellationError {
            return .cancelled
        } catch {
            return .noAnswer
        }
    }

    private func row(for reservation: Reservation, isConfirmed: Bool = true) -> SnoozedRow {
        SnoozedRow(jobID: reservation.jobID, accountID: reservation.target.accountID, messageID: reservation.target.messageID,
                   subject: reservation.target.subject, sender: reservation.target.sender, wakeAt: reservation.wakeAt,
                   mode: reservation.mode, isConfirmed: isConfirmed, conversationKey: reservation.target.knownConversationKey)
    }

    private func heldRows() -> [SnoozedRow] {
        reservations.values.filter(\.held).map { row(for: $0, isConfirmed: false) }
    }

    /// The listed rows as they were, with held snoozes as they are now.
    private func rebuildRows() {
        localChangeTicket = reloadsStarted
        let held = heldRows()
        let heldIDs = Set(held.map(\.jobID))
        rows = (rows.filter { $0.isConfirmed && !heldIDs.contains($0.jobID) } + held).sorted { $0.wakeAt < $1.wakeAt }
    }

    private func markSeen(_ jobID: String, accountID: AccountID) {
        guard var seen = seenFailures.seenFailures(for: accountID) else { return } // its first listing marks it
        seen.insert(jobID)
        seenFailures.setSeenFailures(seen, for: accountID)
    }

    /// Lists again after an action, keeping the action's error in view. Returns what the
    /// listing found to say, for the action to show after its own notice.
    private func refreshAfterAction() async -> [ScheduledMailNotice] {
        let actionError = errorMessage
        guard let loaded = await load() else { return [] }
        if errorMessage != actionError ?? loaded.error { errorMessage = actionError ?? loaded.error }
        if listingError != loaded.error { listingError = loaded.error }
        return loaded.notices
    }

    static func failureText(_ lastError: String?) -> String {
        guard let reason = lastError?.trimmingCharacters(in: .whitespacesAndNewlines), nodeFailureReasons.contains(reason) else {
            return unfinished
        }
        // The Node's own sentence says your server; Plainpost Sync's users read their words.
        if reason == extraFoldersReason, NodeWording.current.isHosted { return PlainpostSyncCopy.snoozeNoExtraFolders }
        return reason
    }

    /// A refusal's words: the core's outcome through the shared copy (`ScheduleAvailabilityCopy`).
    private static func message(for error: Error) -> String {
        switch error {
        case let error as ScheduledMailError: ScheduleAvailabilityCopy.message(for: error, feature: .remindMe)
        case PlainpostError.validationFailed(let message): message
        default: genericFailure
        }
    }
}

// MARK: - Views

/// Presents what asks for a time: the Remind Me popover on the Mac, its sheet on iPhone.
/// `isActive` false leaves the request to another host: on iPhone only the topmost sheet can
/// present a sheet.
struct SnoozePresenter: ViewModifier {
    @ObservedObject var model: SnoozedMailModel
    var isActive = true

    func body(content: Content) -> some View {
        #if os(macOS)
        // Over the window, not a system popover: dark in both appearances, and the mail keys
        // stand aside while it is open (`MailKeyGuards`).
        content.overlay {
            if isActive, !model.requestedTargets.isEmpty {
                RemindMePopoverHost(
                    picker: model.makePicker(for: model.requestedTargets), anchors: model.requestedAnchors,
                    registry: model.remindMeAnchors, close: { model.requestedTargets = [] }
                )
                    .id(model.requestedTargets.map(\.id))
            }
        }
        #else
        content.sheet(isPresented: Binding(
            get: { isActive && !model.requestedTargets.isEmpty },
            set: { if !$0 { model.requestedTargets = [] } }
        )) {
            RemindMeSheet(picker: model.makePicker(for: model.requestedTargets), close: { model.requestedTargets = [] })
        }
        #endif
    }
}

/// `SnoozePresenter` where the session has snooze; nothing otherwise.
struct SnoozePresenting: ViewModifier {
    let model: SnoozedMailModel?
    var isActive = true

    func body(content: Content) -> some View {
        if let model {
            content.modifier(SnoozePresenter(model: model, isActive: isActive))
        } else {
            content
        }
    }
}

