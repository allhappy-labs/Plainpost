import Combine
import Foundation
import PlainpostDB

/// What Get Me To Zero's onboarding step does next. Old mail shows the sheet whenever it's there;
/// a count of none means nothing to mark only once the first sync has finished; a failed read
/// (nil) says nothing either way. After `longestWait` the step finishes quietly: a first sync
/// that never ends (offline, a stuck account) doesn't hold onboarding.
enum GetMeToZeroStepWait: Equatable {
    case wait, show, finish

    static let longestWait: Duration = .seconds(120)

    static func next(count: Int?, firstSyncFinished: Bool, waited: Duration = .zero) -> Self {
        if let count, count > 0 { return .show }
        if waited >= longestWait { return .finish }
        guard let count else { return .wait }
        return count == 0 && firstSyncFinished ? .finish : .wait
    }
}

/// Waits for Get Me To Zero's onboarding step to show or finish (`GetMeToZeroStepWait`), reading the first sync and
/// the old-mail count again only when a signal says either may have moved (client-runtime B4e; it read both every
/// second): a mail or account change, a sync's move (`CoreChangeSignal.syncStateChanged`) or the Node client's
/// (`nodeStatusChanged`), and once at `GetMeToZeroStepWait.longestWait`, so a first sync that never ends still lets
/// onboarding go. Only the iPhone waits here: the Mac's step opens over its mail after the tour.
@MainActor
final class GetMeToZeroStepWaiter {
    private let storeChanges: MailStoreChangeMonitor
    private let coreChanges: NotificationCenter?
    private let longestWait: Duration

    init(
        storeChanges: MailStoreChangeMonitor = MailStoreChangeMonitor(),
        coreChanges: NotificationCenter? = CoreChangeSignal.appCenter,
        longestWait: Duration = GetMeToZeroStepWait.longestWait
    ) {
        self.storeChanges = storeChanges
        self.coreChanges = coreChanges
        self.longestWait = longestWait
    }

    /// `.show` or `.finish`; nil when the calling task was cancelled (the step went away).
    func wait(firstSyncFinished: () async -> Bool, count: () async -> Int?) async -> GetMeToZeroStepWait? {
        let (stream, continuation) = AsyncStream<Void>.makeStream(bufferingPolicy: .bufferingNewest(1))
        var subscriptions: Set<AnyCancellable> = []
        storeChanges.$mailboxRevision.dropFirst().sink { _ in continuation.yield() }.store(in: &subscriptions)
        storeChanges.$accountRevision.dropFirst().sink { _ in continuation.yield() }.store(in: &subscriptions)
        let token = coreChanges?.addObserver(forName: CoreChangeSignal.notificationName, object: nil, queue: nil) { notification in
            switch CoreChangeSignal.event(from: notification) {
            case .syncStateChanged?, .nodeStatusChanged?: continuation.yield()
            default: break
            }
        }
        let longestWait = longestWait
        let deadline = Task {
            try? await Task.sleep(for: longestWait)
            continuation.yield()
        }
        defer {
            deadline.cancel()
            if let token { coreChanges?.removeObserver(token) }
            subscriptions.forEach { $0.cancel() }
        }
        let started = ContinuousClock.now
        continuation.yield()
        return await withTaskCancellationHandler {
            for await _ in stream {
                guard !Task.isCancelled else { return nil }
                // In this order: a sync finishing between the two reads still gets its mail counted.
                let finished = await firstSyncFinished()
                let conversations = await count()
                guard !Task.isCancelled else { return nil }
                let waited = started.duration(to: .now)
                let next = GetMeToZeroStepWait.next(
                    count: conversations, firstSyncFinished: finished, waited: waited >= longestWait ? GetMeToZeroStepWait.longestWait : waited)
                if next != .wait { return next }
            }
            return nil
        } onCancel: {
            continuation.finish()
        }
    }
}

/// The swipe tutorial's steps, on demo cards. Pure: nothing here can reach mail.
struct MobileSwipeTutorialModel: Equatable {
    enum Step: String, Equatable {
        case remindMe, done, autoDrafts, recap
    }

    struct Chip: Equatable {
        let title: String
        let text: String
    }

    /// Auto Draft's chips, and the draft each one writes.
    static let chips = [
        Chip(title: "Sounds good", text: "Sounds good. See you Thursday."),
        Chip(title: "Can we move it?", text: "Could we move it to Friday? Thursday is tight."),
    ]

    private let steps: [Step]
    private var index = 0
    private(set) var isFinished = false
    private(set) var draft = chips[0].text

    /// With AI off there are no drafts to show.
    init(aiIsOff: Bool) {
        steps = aiIsOff ? [.remindMe, .done, .recap] : [.remindMe, .done, .autoDrafts, .recap]
    }

    var step: Step { steps[index] }

    mutating func advance() {
        if index + 1 < steps.count { index += 1 } else { isFinished = true }
    }

    mutating func choose(chip: Int) {
        guard Self.chips.indices.contains(chip) else { return }
        draft = Self.chips[chip].text
    }
}
