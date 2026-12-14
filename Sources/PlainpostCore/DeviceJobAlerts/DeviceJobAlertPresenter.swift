import Foundation

/// Whether this device's job alerts may be posted.
public enum DeviceJobAlertAuthorization: Equatable, Sendable {
    case authorized
    case denied
    /// Never asked: the presenter asks once, when it first has an alert to post.
    case notDetermined
}

/// One alert for this device's jobs, as the posting shell hands it to the system.
public struct DeviceJobAlert: Equatable, Sendable {
    public let id: String
    public let title: String
    public let body: String
    public let categoryIdentifier: String
    /// When it shows; nil: now.
    public let date: Date?
    public let tap: DeviceJobAlertTap
    public let playsSound: Bool

    public init(id: String, title: String, body: String, categoryIdentifier: String, date: Date?, tap: DeviceJobAlertTap,
                playsSound: Bool) {
        self.id = id
        self.title = title
        self.body = body
        self.categoryIdentifier = categoryIdentifier
        self.date = date
        self.tap = tap
        self.playsSound = playsSound
    }
}

/// Where `DeviceJobAlertPresenter` puts its alerts: the Mac service's `UNUserNotificationCenter`, or a fake in tests.
public protocol DeviceJobAlertPosting: Sendable {
    func authorization() async -> DeviceJobAlertAuthorization
    /// Asks for permission (the system prompts only the first time); true when granted.
    func requestAuthorization() async -> Bool
    /// Adds (or replaces, by `alert.id`) an alert.
    func add(_ alert: DeviceJobAlert) async throws
    /// Removes these alerts, pending and already delivered.
    func remove(ids: [String]) async
    /// The IDs of the alerts still pending.
    func pendingIDs() async -> [String]
}

/// The alerts for this device's Send Later and follow-ups (CR-12; #95), decided once for whichever process posts
/// them. On the Mac that is the service, which runs the jobs and outlives the app, so an alert is right with the app
/// quit; the app posts none (owner decision 2026-11-22: one source). The iPhone runs no device jobs, so has none.
///
/// It follows the core and keeps no state but the newest miss alerted:
///
/// - A follow-up with Alert Me on has a pending alert at its time ("No reply from … yet"), set when the jobs are read
///   (`refresh`: at launch, at `JobsChanged`, after each scheduling request the core answers).
/// - A reply before its time, a Dismiss or a hand-off ends it with `JobDue` without `notify` (`jobDue`): its alert
///   goes. Due with nobody replying (`notify`), it is the alert already shown at that time.
/// - A Send Later the core marked `missed` (this Mac was off a day past its time; the draft is kept) alerts once, now,
///   when the jobs are first read after the miss (live, or at the next launch).
/// - At launch, a pending follow-up alert whose job is over goes (it ended while nothing was running).
///
/// Permission is asked the first time there is an alert to post, in context: right after a follow-up with Alert Me
/// was scheduled, or when a miss is found.
@MainActor
public final class DeviceJobAlertPresenter {
    public nonisolated static func followUpID(_ jobID: String) -> String { "\(followUpPrefix)\(jobID)" }
    public nonisolated static func missedSendID(_ jobID: String) -> String { "\(missedSendPrefix)\(jobID)" }
    public nonisolated static let followUpPrefix = "device-follow-up-"
    public nonisolated static let missedSendPrefix = "device-send-missed-"
    /// Every alert ID this presenter owns (the app removes its own old ones at upgrade by these).
    public nonisolated static let prefixes = [followUpPrefix, missedSendPrefix]
    /// The defaults key of the newest miss alerted (a time interval since 1970). The app kept it before the service
    /// took the alerts over (#95): the service reads the app's value until it has its own, so no miss alerts twice.
    public nonisolated static let missedAlertedThroughKey = "plainpost.deviceSendLater.missedAlertedThrough"
    public nonisolated static let followUpCategory = "follow_up_due"
    public nonisolated static let missedSendCategory = "send_later_missed"

    private let center: any DeviceJobAlertPosting
    /// Whether the account alerts at all (its Inbox notification policy isn't None).
    private let alerts: (AccountID) -> Bool
    private let previewEnabled: () -> Bool
    private let soundEnabled: () -> Bool
    private let now: () -> Date
    /// The newest miss already alerted (`MissedSend.finishedAt`), kept across launches so each miss alerts once.
    private let missedAlertedThrough: () -> Date?
    private let setMissedAlertedThrough: (Date) -> Void
    private let timeText: (Date) -> String
    private let platform: PlainpostDevicePlatform
    /// Reads this device's job alerts from the core (nil: the read failed, and nothing changes).
    private var read: (@MainActor () -> DeviceJobAlerts?)?
    private var isRefreshing = false
    private var refreshAgain = false

    public init(
        center: any DeviceJobAlertPosting,
        alerts: @escaping (AccountID) -> Bool = { _ in true },
        previewEnabled: @escaping () -> Bool = { true },
        soundEnabled: @escaping () -> Bool = { true },
        now: @escaping () -> Date = Date.init,
        missedAlertedThrough: @escaping () -> Date?,
        setMissedAlertedThrough: @escaping (Date) -> Void,
        timeText: @escaping (Date) -> String = { $0.formatted(date: .abbreviated, time: .shortened) },
        platform: PlainpostDevicePlatform = .current
    ) {
        self.center = center
        self.alerts = alerts
        self.previewEnabled = previewEnabled
        self.soundEnabled = soundEnabled
        self.now = now
        self.missedAlertedThrough = missedAlertedThrough
        self.setMissedAlertedThrough = setMissedAlertedThrough
        self.timeText = timeText
        self.platform = platform
    }

    /// Where the jobs are read from; refreshes once now (the launch cleanup).
    public func follow(_ read: @escaping @MainActor () -> DeviceJobAlerts?) async {
        self.read = read
        await refresh()
    }

    /// Reads the jobs again and squares the alerts with them (one run at a time; a call during one runs it once
    /// more).
    public func refresh() async {
        guard let read else { return }
        guard !isRefreshing else {
            refreshAgain = true
            return
        }
        isRefreshing = true
        repeat {
            refreshAgain = false
            if let jobs = read() { await reconcile(jobs) }
        } while refreshAgain
        isRefreshing = false
    }

    /// The core's `JobDue` for one of this device's jobs: without `notify` (a reply came first, it was dismissed or
    /// handed off) its follow-up alert goes; with it, the alert already shown at its time is it.
    public func jobDue(jobID: String, notify: Bool) async {
        guard !notify else { return }
        await center.remove(ids: [Self.followUpID(jobID)])
    }

    /// Squares the alerts with `jobs`: a pending follow-up alert whose job is over goes, a live one ahead of its time
    /// without an alert gets one, and each miss after the last ones alerted alerts now.
    public func reconcile(_ jobs: DeviceJobAlerts) async {
        let pending = Set(await center.pendingIDs().filter { $0.hasPrefix(Self.followUpPrefix) })
        let live = jobs.followUps.filter { alerts($0.accountID) }
        let stale = pending.subtracting(live.map { Self.followUpID($0.jobID) })
        if !stale.isEmpty { await center.remove(ids: stale.sorted()) }
        let waiting = live.filter { $0.dueAt > now() && !pending.contains(Self.followUpID($0.jobID)) }
        let through = missedAlertedThrough() ?? .distantPast
        let missed = jobs.missedSends.filter { $0.finishedAt > through }
        let toAlert = missed.filter { alerts($0.accountID) }
        guard !waiting.isEmpty || !missed.isEmpty else { return }
        let authorized = waiting.isEmpty && toAlert.isEmpty ? false : await isAuthorized()
        if authorized {
            for followUp in waiting { try? await center.add(alert(followUp)) }
            for send in toAlert { try? await center.add(alert(send)) }
        }
        // Said once, or not at all without permission: a later grant doesn't replay old misses (the draft's Not Sent
        // row in Drafts still says it).
        if let newest = missed.map(\.finishedAt).max() { setMissedAlertedThrough(newest) }
    }

    /// Whether alerts may be posted, asking the first time.
    private func isAuthorized() async -> Bool {
        switch await center.authorization() {
        case .authorized: true
        case .denied: false
        case .notDetermined: await center.requestAuthorization()
        }
    }

    public func alert(_ followUp: DeviceJobAlerts.FollowUp) -> DeviceJobAlert {
        let text = DeviceJobAlertCopy.followUp(recipients: followUp.recipients, subject: followUp.subject, showsPreview: previewEnabled())
        return DeviceJobAlert(id: Self.followUpID(followUp.jobID), title: text.title, body: text.body,
                              categoryIdentifier: Self.followUpCategory, date: followUp.dueAt,
                              tap: .followUp(accountID: followUp.accountID, draftID: followUp.draftID), playsSound: soundEnabled())
    }

    public func alert(_ send: DeviceJobAlerts.MissedSend) -> DeviceJobAlert {
        let text = DeviceJobAlertCopy.missedSend(subject: send.subject, dueAt: send.dueAt, showsPreview: previewEnabled(),
                                                 platform: platform, timeText: timeText)
        return DeviceJobAlert(id: Self.missedSendID(send.jobID), title: text.title, body: text.body,
                              categoryIdentifier: Self.missedSendCategory, date: nil,
                              tap: .missedSend(accountID: send.accountID, draftID: send.draftID), playsSound: soundEnabled())
    }
}

/// What this device's job alerts say, shared with the app's copy (`ScheduleAvailabilityCopy`).
public enum DeviceJobAlertCopy {
    /// A follow-up's alert at its time, when nobody replied (Alert Me on): the title and body.
    public static func followUp(recipients: [String], subject: String, showsPreview: Bool) -> (title: String, body: String) {
        let subject = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        guard showsPreview else { return ("No reply yet", "Open Plainpost to view it.") }
        let title = recipients.isEmpty ? "No reply yet" : "No reply from \(ScheduledMailRecipients.label(recipients)) yet"
        return (title, subject.isEmpty ? "(No subject)" : subject)
    }

    /// A missed Send Later's alert: the title names the message, the body says what happened and what to do.
    public static func missedSend(subject: String, dueAt: Date, showsPreview: Bool, platform: PlainpostDevicePlatform = .current,
                                  timeText: (Date) -> String) -> (title: String, body: String) {
        let subject = subject.trimmingCharacters(in: .whitespacesAndNewlines)
        let title = showsPreview && !subject.isEmpty ? subject : "Scheduled message not sent"
        return (title, missedSendReason(at: dueAt, platform: platform, timeText: timeText) + " It's in Drafts.")
    }

    /// A Send Later this device didn't send because it was asleep or off for a day past its time (`JobFailed`
    /// `missed`): the draft is in Drafts.
    public static func missedSendReason(at dueAt: Date, platform: PlainpostDevicePlatform = .current,
                                        timeText: (Date) -> String) -> String {
        "Not sent: \(platform.thisDevice) was off at \(timeText(dueAt)). Send now or pick a new time."
    }
}

/// The app's notification preferences the service's alerts honour too: the keys the app's Settings writes in its
/// defaults (`PlainpostNotificationPreference`), read by the service from the app's domain.
public enum PlainpostNotificationPreferenceKeys {
    public static let newMailPreview = "Plainpost.notifications.newMailPreview"
    public static let sounds = "Plainpost.notifications.sounds"

    /// The value in `defaults`, `true` when it was never set.
    public static func isOn(_ key: String, in defaults: UserDefaults) -> Bool {
        defaults.object(forKey: key) == nil ? true : defaults.bool(forKey: key)
    }
}
