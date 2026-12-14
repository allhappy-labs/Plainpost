import Combine
import Foundation
import PlainpostDB
import SwiftUI
#if canImport(AppKit)
import AppKit
#elseif canImport(UIKit)
import UIKit
#endif

/// The app's part of Auto Done, on the Mac and the iPhone alike. Auto Done itself runs in the core (its `autoDone`
/// loop on the writer: the Mac service, the iPhone's own core; docs/plans/2026-11-29-auto-done-in-core-design.md);
/// this tells it what only the app knows (`SetAutoDoneHost`): the AI switch, and the conversations the person has open
/// or a parked reply names, which Auto Done leaves alone. Over a core in another process (the Mac app's service) the
/// holds are a lease of `holdSeconds` the host renews while it runs (on a timer, as the store changes and when the app
/// becomes active, so App Nap can't let it lapse), and a quit app holds nothing. The iPhone's core is in the app's own
/// process: a suspended app can't renew while the core still runs passes in its background windows, so there the
/// holds have no lease and last until the host lets them go (a quit app takes the core with it). It also reads the
/// core's quiet failure line (`AutoDoneStatus`) for the status line as the store changes.
@MainActor
public final class AutoDoneHost: ObservableObject {
    /// What the core is told.
    struct State: Equatable, Sendable {
        var enabled: Bool
        var messageIDs: [String]
        var conversationKeys: [String]
        /// The holds' lease; nil: until the next send.
        var holdSeconds: Int? = nil
    }

    /// A quiet line while something can't be marked Done (no archive folder, say); nil otherwise.
    @Published public private(set) var failureStatus: String?
    static let failureText = "Auto Done couldn't mark some mail Done. It will try again."
    /// How long a core in another process keeps the holds; the host renews them well before.
    nonisolated static let holdSeconds = 180
    nonisolated static let renewInterval: Duration = .seconds(60)
    /// This platform's lease: the Mac app's core is its service's (another process), the iPhone's is in the app.
    #if os(iOS)
    nonisolated static let platformHoldSeconds: Int? = nil
    #else
    nonisolated static let platformHoldSeconds: Int? = holdSeconds
    #endif
    /// The app became active: a lease App Nap or a suspension let age is renewed.
    #if canImport(AppKit)
    nonisolated static let becameActive = NSApplication.didBecomeActiveNotification
    #elseif canImport(UIKit)
    nonisolated static let becameActive = UIApplication.didBecomeActiveNotification
    #else
    nonisolated static let becameActive = Notification.Name("PlainpostAutoDoneHostBecameActive")
    #endif

    private let isAIEnabled: () -> Bool
    private let holdSeconds: Int?
    private let renewInterval: Duration
    private let now: () -> ContinuousClock.Instant
    private var lastSentAt: ContinuousClock.Instant?
    private let send: @Sendable (State) async -> Bool
    private let readFailing: @Sendable () async -> Bool
    private var sessions: [Weak] = []
    private var subscriptions: Set<AnyCancellable> = []
    private var lastSent: State?
    private var sendTask: Task<Void, Never>?
    private var statusTask: Task<Void, Never>?
    private var renewTask: Task<Void, Never>?

    private struct Weak {
        weak var session: MailSession?
    }

    /// `send` answers whether the core took it (a refusal sends again next time); `readFailing` reads the status.
    /// `holdSeconds` is the holds' lease (nil: none, the core is in this process).
    init(
        isAIEnabled: @escaping () -> Bool,
        send: @escaping @Sendable (State) async -> Bool,
        readFailing: @escaping @Sendable () async -> Bool,
        holdSeconds: Int? = AutoDoneHost.platformHoldSeconds,
        renewInterval: Duration = AutoDoneHost.renewInterval,
        now: @escaping () -> ContinuousClock.Instant = { ContinuousClock.now },
        center: NotificationCenter = .default
    ) {
        self.isAIEnabled = isAIEnabled
        self.holdSeconds = holdSeconds
        self.renewInterval = renewInterval
        self.now = now
        self.send = send
        self.readFailing = readFailing
        // The AI switch is a preference: look again when one changes.
        center.publisher(for: UserDefaults.didChangeNotification)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in MainActor.assumeIsolated { self?.refresh() } }
            .store(in: &subscriptions)
        center.publisher(for: Self.becameActive)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in MainActor.assumeIsolated { self?.refresh(renewing: true) } }
            .store(in: &subscriptions)
        // Without a lease nothing ends, so nothing is renewed.
        guard holdSeconds != nil else { return }
        renewTask = Task { [weak self] in
            while !Task.isCancelled {
                try? await Task.sleep(for: renewInterval)
                guard !Task.isCancelled else { return }
                self?.refresh(renewing: true)
            }
        }
    }

    /// Over `store`'s core writer (the Mac app's is the service's, over the core channel).
    public convenience init(store: SQLiteMailStore, isAIEnabled: @escaping () -> Bool) {
        self.init(
            isAIEnabled: isAIEnabled,
            send: { state in
                await Task.detached {
                    (try? store.setAutoDoneHost(
                        enabled: state.enabled, messageIDs: state.messageIDs, conversationKeys: state.conversationKeys,
                        holdSeconds: state.holdSeconds
                    )) != nil
                }.value
            },
            readFailing: { await Task.detached { (try? store.autoDoneIsFailing()) ?? false }.value }
        )
    }

    deinit {
        renewTask?.cancel()
    }

    /// Follows `session`'s open conversation and parked replies.
    func watch(_ session: MailSession) {
        sessions.removeAll { $0.session == nil }
        guard !sessions.contains(where: { $0.session === session }) else { return }
        sessions.append(Weak(session: session))
        session.mailbox.$selectedMessageID.combineLatest(session.mailbox.$mailboxNavigation)
            .map { _ in () }
            .merge(with: session.compose.$parkedDrafts.map { _ in () })
            .receive(on: DispatchQueue.main)
            .sink { [weak self] in MainActor.assumeIsolated { self?.refresh() } }
            .store(in: &subscriptions)
        refresh()
    }

    /// The store changed: the status may have, a conversation may have closed, and a lease a throttled timer (App
    /// Nap) let age is renewed before the core acts on the change.
    func storeChanged() {
        refresh(renewing: true)
        readStatus()
    }

    /// The state now: the switch, and every live session's open message and parked replies' keys (their
    /// thread, or the message of a thread-less one: `ReplyDraftMarkers.keys`).
    var state: State {
        sessions.removeAll { $0.session == nil }
        var opened: Set<String> = []
        var keys: Set<String> = []
        for case let session? in sessions.map(\.session) {
            if let id = session.mailbox.openedMessageID { opened.insert(id) }
            keys.formUnion(ReplyDraftMarkers.keys(saved: [], parked: session.compose.parkedDrafts.keys))
        }
        return State(
            enabled: isAIEnabled(), messageIDs: opened.sorted(), conversationKeys: keys.sorted(), holdSeconds: holdSeconds
        )
    }

    /// Sends the state when it changed, or, renewing, when there is a lease and the last send is half a renewal old
    /// (a store change or an activation renews it no more often than that); one send after another.
    func refresh(renewing: Bool = false) {
        let next = state
        let current = now()
        let aging = holdSeconds != nil && lastSentAt.map { current - $0 >= renewInterval / 2 } ?? true
        guard next != lastSent || (renewing && aging) else { return }
        lastSent = next
        lastSentAt = current
        let previous = sendTask
        let send = send
        sendTask = Task { [weak self] in
            await previous?.value
            if !(await send(next)) { self?.lastSent = nil }
        }
    }

    private func readStatus() {
        statusTask?.cancel()
        let readFailing = readFailing
        statusTask = Task { [weak self] in
            let failing = await readFailing()
            guard !Task.isCancelled, let self else { return }
            let status = failing ? Self.failureText : nil
            if self.failureStatus != status { self.failureStatus = status }
        }
    }

    /// Waits for the sends and status read under way (tests).
    func settle() async {
        await sendTask?.value
        await statusTask?.value
    }
}

/// Keeps a status line's copy of Auto Done's failure line current.
struct AutoDoneStatusReader: ViewModifier {
    let host: AutoDoneHost?
    @Binding var status: String?

    func body(content: Content) -> some View {
        if let host {
            content.onReceive(host.$failureStatus) { status = $0 }
        } else {
            content
        }
    }
}
