#if os(macOS)
import Foundation
import PlainpostCore
import PlainpostDB

/// The Mac's alert when a reminder comes back (the iPhone keeps the Node's push): one per
/// return, only soon after it came back, not on an account whose policy is None, and not for a
/// message a rule silences here, as new-mail delivery asks (a mute, a block, Suppress Notification). A returned reminder is Important, so the Important policy alerts too.
@MainActor
final class ReminderReturnNotifier {
    private let scheduler: any LocalNotificationScheduling
    private let policy: (AccountID) -> InboxNotificationPolicy
    private let previewEnabled: () -> Bool
    private let isSilenced: (NewReminderReturn) -> Bool
    private let userInfo: (MessageID) -> [String: String]
    private let window: TimeInterval
    private var observers: [(NotificationCenter, NSObjectProtocol)] = []
    /// A post that failed isn't tried again before this, however often the store changes.
    private var retryAt: [String: Date] = [:]
    private var isDelivering = false
    private var deliverAgain = false
    private var retryTimer: Task<Void, Never>?
    private let retryInterval: TimeInterval
    static let retryInterval: TimeInterval = 60

    init(
        scheduler: any LocalNotificationScheduling,
        policy: @escaping (AccountID) -> InboxNotificationPolicy,
        previewEnabled: @escaping () -> Bool = { PlainpostNotificationPreference.newMailPreviewEnabled },
        isSilenced: @escaping (NewReminderReturn) -> Bool,
        userInfo: @escaping (MessageID) -> [String: String],
        window: TimeInterval = SQLiteMailStore.reminderAlertWindow,
        retryInterval: TimeInterval = ReminderReturnNotifier.retryInterval
    ) {
        self.scheduler = scheduler
        self.policy = policy
        self.previewEnabled = previewEnabled
        self.isSilenced = isSilenced
        self.userInfo = userInfo
        self.window = window
        self.retryInterval = retryInterval
    }

    /// Whether new-mail delivery would keep quiet about this message (`ReminderAlertRules.silence`, shared with the
    /// iPhone's and the Mac's Direct reminders).
    nonisolated static func rulesSilence(
        _ messageID: MessageID, accountID: AccountID, in store: SQLiteMailStore,
        evaluator: any MailRuleEvaluating = MailRuleEvaluation.installed
    ) -> Bool {
        ReminderAlertRules.silence(messageID, accountID: accountID, in: store, evaluator: evaluator)
    }

    /// Alerts from now on: at each store change, what has come back and has its message here.
    /// The record and the mirrored message arrive in either order.
    func start(store: SQLiteMailStore) {
        let deliver: @Sendable (Notification) -> Void = { [weak self] notification in
            let scope = MailStoreChangeSignal.scope(from: notification)
            guard scope == .mailbox || scope == .all else { return }
            Task { @MainActor [weak self] in await self?.deliver(store: store) }
        }
        for center in [NotificationCenter.default, DistributedNotificationCenter.default()] {
            observers.append((center, center.addObserver(forName: MailStoreChangeSignal.notificationName, object: nil, queue: nil, using: deliver)))
        }
    }

    /// One pass at a time, so a return is never posted twice.
    private func deliver(store: SQLiteMailStore) async {
        await deliver(
            read: { (try? store.newReminderReturns(now: Date())) ?? [] },
            settle: { try? store.settleReminderAlerts(jobIDs: $0) }
        )
    }

    func deliver(read: @escaping () -> [NewReminderReturn], settle: @escaping ([String]) -> Void) async {
        guard !isDelivering else {
            deliverAgain = true
            return
        }
        isDelivering = true
        repeat {
            deliverAgain = false
            settle(await notify(newReturns: read(), now: Date()))
        } while deliverAgain
        isDelivering = false
        armRetry(read: read, settle: settle)
    }

    /// A failed post goes again at its time, whether or not the store changes by then.
    private func armRetry(read: @escaping () -> [NewReminderReturn], settle: @escaping ([String]) -> Void) {
        retryTimer?.cancel()
        retryTimer = nil
        guard let next = retryAt.values.min() else { return }
        let delay = max(0, next.timeIntervalSinceNow)
        retryTimer = Task { [weak self] in
            try? await Task.sleep(for: .seconds(delay))
            guard !Task.isCancelled else { return }
            await self?.deliver(read: read, settle: settle)
        }
    }

    /// Posts what is due. The job IDs whose alerts are done with: posted, or never to be; a failed
    /// post isn't among them, and goes again after `retryInterval`, while its window lasts.
    @discardableResult
    func notify(newReturns: [NewReminderReturn], now: Date) async -> [String] {
        var settled: [String] = []
        for new in newReturns {
            let job = new.value.jobID
            guard now.timeIntervalSince(new.value.returnedAt) <= window, policy(new.accountID) != .none,
                  !isSilenced(new) else {
                retryAt[job] = nil
                settled.append(job)
                continue
            }
            if let retryAt = retryAt[job], now < retryAt { continue }
            do {
                try await scheduler.schedule(notification(for: new))
                retryAt[job] = nil
                settled.append(job)
            } catch {
                retryAt[job] = now.addingTimeInterval(retryInterval)
            }
        }
        return settled
    }

    private func notification(for new: NewReminderReturn) -> PlainpostNotification {
        let subject = new.value.subject.trimmingCharacters(in: .whitespacesAndNewlines)
        return PlainpostNotification(
            id: "reminder-return-\(new.value.jobID)",
            title: "Reminder",
            body: previewEnabled() ? "\(new.value.sender): \(subject.isEmpty ? "(No subject)" : subject)" : "Open Plainpost to view it.",
            categoryIdentifier: "reminder_return",
            userInfo: userInfo(new.messageID),
            playsSound: PlainpostNotificationPreference.notificationSoundsEnabled
        )
    }

    isolated deinit {
        retryTimer?.cancel()
        for (center, observer) in observers { center.removeObserver(observer) }
    }
}
#endif
