#if os(macOS)
import AppKit
import Combine

/// The Mac's Dock badge: the same number as the iPhone's app icon (`AppIconBadgeController`),
/// unread inbox conversations as the Mailboxes list and the Inbox's All tab count them. It
/// follows the app's runtime: a new one (launch, unlock) is counted at once, and none (a locked
/// vault) clears the badge. The Dock needs no notification permission.
@MainActor
public final class PlainpostDockBadge {
    private var controller: AppIconBadgeController?
    private var subscription: AnyCancellable?
    private weak var followed: PlainpostAppRuntime?
    private let setLabel: @MainActor (String?) -> Void
    private let debounce: Duration
    private let center: NotificationCenter
    private let observeDistributedNotifications: Bool
    private let distributedCenter: NotificationCenter?

    public convenience init(applicationModel: PlainpostApplicationModel) {
        self.init(runtimes: applicationModel.$runtime.eraseToAnyPublisher()) { label in
            NSApp?.dockTile.badgeLabel = label
        }
    }

    init(
        runtimes: AnyPublisher<PlainpostAppRuntime?, Never>,
        debounce: Duration = .milliseconds(400),
        center: NotificationCenter = .default,
        observeDistributedNotifications: Bool = true,
        distributedCenter: NotificationCenter? = nil,
        setLabel: @escaping @MainActor (String?) -> Void
    ) {
        self.debounce = debounce
        self.center = center
        self.observeDistributedNotifications = observeDistributedNotifications
        self.distributedCenter = distributedCenter
        self.setLabel = setLabel
        subscription = runtimes.sink { [weak self] runtime in
            MainActor.assumeIsolated { self?.follow(runtime) }
        }
    }

    /// The Dock's text for a count: none at zero.
    nonisolated static func label(for count: Int) -> String? {
        count > 0 ? String(count) : nil
    }

    private func follow(_ runtime: PlainpostAppRuntime?) {
        if let runtime, runtime === followed, controller != nil { return }
        controller?.stop()
        controller = nil
        followed = runtime
        guard let runtime else {
            setLabel(nil)
            return
        }
        let setLabel = setLabel
        let controller = AppIconBadgeController(
            count: { [weak runtime] in await runtime?.inboxBadgeCount() },
            isAuthorized: { true },
            setBadge: { [weak self, weak runtime] badge in
                guard let self, let runtime, self.followed === runtime else { return false }
                setLabel(Self.label(for: badge))
                return true
            },
            debounce: debounce,
            center: center,
            observeDistributedNotifications: observeDistributedNotifications,
            distributedCenter: distributedCenter
        )
        controller.start()
        self.controller = controller
        Task { await controller.refresh(force: true) }
    }
}
#endif
