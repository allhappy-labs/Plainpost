import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes

/// A Direct account's Remind Me on this device (phase 6 decision 19; P6-d1s): a `directSnooze` (standard) or
/// `directRemind` (If no reply, Regardless) job in the device's mail core, which hides the conversation from the
/// Inbox until its time and then brings it back with a reminder return, as a Sync Node does. It is per device: the
/// Mac and the iPhone each hold their own, and the copy says so ("Comes back on this device").
///
/// Both apps make the same calls: the store's core writer (`ScheduleMail`, routed by the core since CR-8, and `CancelJob`; the Mac app's over XPC to
/// the service's core) and its reader (`SnoozedMessages`).
@MainActor
public protocol DirectReminderJobs: AnyObject {
    /// Whether this device's core runs `accountID`'s reminders: a Direct account, with a core writer here.
    func runsOnDevice(_ accountID: AccountID) -> Bool
    /// Schedules the reminder; a replay of the same job ID answers the stored one.
    func schedule(jobID: String, target: SnoozeTarget, dueAt: Date, mode: ReminderMode) async throws(DirectReminderScheduleError) -> DirectReminder
    /// Unsnooze, Remove Reminder, or the old job of a Change Time: the conversation comes back now, quietly.
    func cancel(jobID: String) async -> DirectReminderCancel
    /// The account's live reminders on this device (nil: every account's), less a Change Time's old jobs still
    /// waiting for their cancel (`supersede`); a throw is a read that failed.
    func reminders(accountID: AccountID?) throws -> [DirectReminder]
    /// A Change Time's old job, once the new one holds the conversation: cancelled; when the cancel isn't answered
    /// it is kept out of `reminders` (one reminder listed, one alert) and cancelled again by `retrySuperseded`.
    func supersede(jobID: String) async -> DirectReminderCancel
    /// Cancels again the old jobs `supersede` couldn't.
    func retrySuperseded() async
}

extension DirectReminderJobs {
    public func supersede(jobID: String) async -> DirectReminderCancel { await cancel(jobID: jobID) }
    public func retrySuperseded() async {}
}

/// One live reminder on this device.
public struct DirectReminder: Equatable, Sendable {
    public let jobID: String
    public let accountID: AccountID
    /// The local message it names (the core's ID).
    public let messageID: MessageID
    public let subject: String
    public let sender: String
    public let dueAt: Date
    public let mode: ReminderMode
    public let conversationKey: String?
    /// Its return has begun (claimed by the core's job runner).
    public let isRunning: Bool

    public init(jobID: String, accountID: AccountID, messageID: MessageID, subject: String, sender: String, dueAt: Date,
                mode: ReminderMode, conversationKey: String? = nil, isRunning: Bool = false) {
        self.jobID = jobID
        self.accountID = accountID
        self.messageID = messageID
        self.subject = subject
        self.sender = sender
        self.dueAt = dueAt
        self.mode = mode
        self.conversationKey = conversationKey
        self.isRunning = isRunning
    }

    /// The core's listed snooze; nil for one already over.
    init?(_ snooze: CoreAPIV1.CoreDirectSnooze) {
        guard snooze.state == .scheduled || snooze.state == .running else { return nil }
        self.init(
            jobID: snooze.jobID, accountID: AccountID(snooze.accountID), messageID: MessageID(snooze.snooze.messageID),
            subject: snooze.snooze.subject, sender: snooze.snooze.sender, dueAt: Date(timeIntervalSince1970: snooze.dueAt),
            mode: snooze.snooze.mode.flatMap { ReminderMode(rawValue: $0.rawValue) } ?? (snooze.jobKind == .directRemind ? .ifNoReply : .standard),
            conversationKey: snooze.conversationKey ?? snooze.snooze.conversationKey, isRunning: snooze.state == .running
        )
    }
}

public enum DirectReminderScheduleError: Error, Equatable, Sendable {
    /// The message isn't stored on this device (yet, or any more).
    case notStored
    /// Refused: nothing was scheduled (the time passed, the conversation is too long, the account moved).
    case refused
    /// No answer, and the reminders couldn't be read to tell: it may be scheduled.
    case noAnswer
}

public enum DirectReminderCancel: Equatable, Sendable {
    /// Cancelled before its time: the conversation is back in the Inbox.
    case cancelled
    /// Its return has already begun.
    case running
    /// It had already ended (returned, or gone).
    case ended
    /// No answer: it may still be on.
    case noAnswer
}

/// `DirectReminderJobs` over the app's mail store: both apps' runtimes install it (`PlainpostAppRuntime`).
@MainActor
public final class CoreDirectReminderJobs: DirectReminderJobs {
    private let store: SQLiteMailStore
    /// Whether the core runs the account's Remind Me on this device: the feature gate's `availableOnDevice` (the
    /// core's `FeatureAvailability`, CR-8). Swift reads no source to decide it.
    private let onDevice: @MainActor (AccountID) -> Bool
    /// Old jobs of a Change Time whose cancel wasn't answered (`supersede`).
    private var superseded: Set<String> = []

    public init(store: SQLiteMailStore, runsOnDevice: @escaping @MainActor (AccountID) -> Bool) {
        self.store = store
        self.onDevice = runsOnDevice
    }

    public func runsOnDevice(_ accountID: AccountID) -> Bool {
        store.coreMailWriter != nil && onDevice(accountID)
    }

    /// `ScheduleMail` (CR-8): the core routes the account's Remind Me to this device's job runner, fenced at its
    /// source generation, and builds the job from the target; a refusal of the time is outcome refused.
    public func schedule(jobID: String, target: SnoozeTarget, dueAt: Date, mode: ReminderMode) async throws(DirectReminderScheduleError) -> DirectReminder {
        guard let writer = store.coreMailWriter else { throw .refused }
        let request = Self.request(jobID: jobID, target: target, dueAt: dueAt, mode: mode, ownAddresses: ownAddresses(target.accountID))
        do {
            guard case .scheduleMailResult(let answer) = try await writer.scheduledMailRequest(.scheduleMail(request)) else {
                throw DirectReminderScheduleError.refused
            }
            // Anything but this device's job (the account moved to a Node meanwhile, or the time was refused): the
            // listing says what holds the conversation now.
            guard answer.outcome == .applied, answer.route == .device, let job = answer.job else { throw DirectReminderScheduleError.refused }
            return DirectReminder(
                jobID: jobID, accountID: target.accountID, messageID: target.messageID, subject: target.subject, sender: target.sender,
                dueAt: Date(timeIntervalSince1970: job.dueAt), mode: mode, conversationKey: target.knownConversationKey,
                isRunning: job.state == .running
            )
        } catch DirectReminderScheduleError.refused {
            throw .refused
        } catch {
            // A refusal, or a channel that failed after the request may have landed: the core's list says which.
            let listed: [DirectReminder]
            do { listed = try reminders(accountID: target.accountID) } catch { throw .noAnswer }
            if let reminder = listed.first(where: { $0.jobID == jobID }) { return reminder }
            if case PlainpostError.notFound = error { throw .notStored }
            throw .refused
        }
    }

    /// The stored account's own addresses (`ownAddresses(of:)`); nil for one not stored.
    func ownAddresses(_ accountID: AccountID) -> [String]? {
        store.accounts.first { $0.id == accountID }.map(Self.ownAddresses(of:))
    }

    /// The addresses `account` sends as, which never count as a reply: its address and its login when that is an
    /// address too (an alias the provider sends from), bare and lowercased, as the Node's `FollowUpOwnAddresses`
    /// (the provider identity and an SMTP login that is an address). A reply filed in Sent counts as the user's own
    /// whatever its From (the core's `InSent`).
    nonisolated static func ownAddresses(of account: Account) -> [String] {
        var seen = Set<String>()
        return [account.email.rawValue, account.username].compactMap { raw -> String? in
            let address = EmailAddress.normalized(raw)
            guard let at = address.firstIndex(of: "@"), at != address.startIndex, address.index(after: at) != address.endIndex,
                  !address.contains(where: \.isWhitespace), address.count <= CoreAPIV1.snoozeJobOwnAddressesItemMaxLength else { return nil }
            return seen.insert(address).inserted ? address : nil
        }
    }

    /// The `ScheduleMail`: standard is a snooze, If no reply and Regardless a Remind Me (the core's `directSnooze`
    /// and `directRemind` jobs here); the account's own addresses tell a reply from the user's own message.
    static func request(jobID: String, target: SnoozeTarget, dueAt: Date, mode: ReminderMode, ownAddresses: [String]?) -> CoreAPIV1.ScheduleMail {
        CoreAPIV1.ScheduleMail(
            accountID: target.accountID.rawValue, scheduleKind: mode == .standard ? .snooze : .remind, jobID: jobID,
            dueAt: dueAt.timeIntervalSince1970,
            target: .init(snooze: .init(messageID: target.messageID.rawValue, subject: target.subject, sender: target.sender,
                                        mode: CoreAPIV1.CoreReminderMode(rawValue: mode.rawValue), conversationKey: target.knownConversationKey,
                                        ownAddresses: ownAddresses))
        )
    }

    public func cancel(jobID: String) async -> DirectReminderCancel {
        guard let writer = store.coreMailWriter else { return .noAnswer }
        let answer: CoreAPIV1.CancelJobResult
        do {
            answer = try await writer.cancelJob(jobID: jobID)
        } catch {
            return .noAnswer
        }
        if answer.cancelled { return .cancelled }
        switch answer.state {
        // Not cancelled, yet scheduled: only a claim's race; it is coming back.
        case .running?, .scheduled?: return .running
        case .done?, .failed?, nil: return .ended
        }
    }

    public func reminders(accountID: AccountID?) throws -> [DirectReminder] {
        let superseded = superseded
        return try store.coreReads().snoozedMessages(accountID: accountID).compactMap(DirectReminder.init)
            .filter { !superseded.contains($0.jobID) }
    }

    public func supersede(jobID: String) async -> DirectReminderCancel {
        let answer = await cancel(jobID: jobID)
        if answer == .noAnswer { superseded.insert(jobID) } else { superseded.remove(jobID) }
        return answer
    }

    public func retrySuperseded() async {
        for jobID in superseded.sorted() where await cancel(jobID: jobID) != .noAnswer {
            superseded.remove(jobID)
        }
    }
}
