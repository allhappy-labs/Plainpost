import Foundation
import PlainpostDB

/// Keeps the Reminders view, the drawer's badge and `liveReminder` true while nothing asks, on both apps: the lists
/// are read again when the core says they may have changed (`RemindersChanged`, `CoreChangeSignal.remindersChanged`).
/// The core decides when (docs/plans/2026-11-29-parity-core-design.md, section 3): after a reminder came due, a
/// schedule write, a Node mirror commit (a Node's return) or a finished Direct pass, folded so a busy sync reads them
/// at most every 30 s. No timer here: a listed time passing reaches the core as the job's end or the Node's return. A
/// user action reloads its model itself and never comes through here. One per session.
@MainActor
final class ReminderListsRefresher {
    private let reload: () async -> Void
    private let center: NotificationCenter
    private var observer: NSObjectProtocol?
    private var running: Task<Void, Never>?
    /// A signal while a read runs: one more read once it ends.
    private var again = false

    init(reload: @escaping () async -> Void, center: NotificationCenter = CoreChangeSignal.appCenter) {
        self.reload = reload
        self.center = center
    }

    func start() {
        guard observer == nil else { return }
        observer = center.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { [weak self] note in
            guard case .remindersChanged? = CoreChangeSignal.event(from: note) else { return }
            Task { @MainActor [weak self] in self?.remindersChanged() }
        }
    }

    /// The core's word that the lists may have changed: they are read now, or once the read under way ends.
    func remindersChanged() {
        guard running == nil else {
            again = true
            return
        }
        running = Task { [weak self] in
            await self?.reload()
            self?.finished()
        }
    }

    private func finished() {
        running = nil
        if again {
            again = false
            remindersChanged()
        }
    }

    isolated deinit {
        running?.cancel()
        if let observer { center.removeObserver(observer) }
    }
}
