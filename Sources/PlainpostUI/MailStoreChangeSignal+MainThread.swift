import Combine
import Foundation
import PlainpostDB

public extension MailStoreChangeSignal {
    /// Store changes for SwiftUI's `onReceive`, delivered on the main thread. `post` runs on
    /// whichever thread wrote the store, usually a background one, and `onReceive` runs its
    /// action on the publisher's thread: an unhopped publisher makes SwiftUI log "Publishing
    /// changes from background threads is not allowed".
    /// One shared `mainThreadPublisher()` for views: the same publisher on every body pass, so
    /// `onReceive` has no reason to resubscribe and drop a change still hopping to main.
    @MainActor static let mainThreadChanges = mainThreadPublisher()

    /// `.operations` changes for a view that re-reads on them, one per half-second burst: a
    /// Smart Inbox batch posts one per job it claims, and each un-coalesced re-read would cost
    /// the main thread a core read.
    @MainActor static let mainThreadOperationChanges = operationChangesPublisher(mainThreadChanges)

    static func operationChangesPublisher<P: Publisher<MailStoreChangeScope, Never>>(
        _ changes: P,
        interval: DispatchQueue.SchedulerTimeType.Stride = .milliseconds(500)
    ) -> AnyPublisher<Void, Never> {
        changes
            .filter { $0 == .operations }
            .map { _ in () }
            .debounce(for: interval, scheduler: DispatchQueue.main)
            .eraseToAnyPublisher()
    }

    static func mainThreadPublisher(center: NotificationCenter = .default) -> AnyPublisher<MailStoreChangeScope, Never> {
        center.publisher(for: notificationName)
            .map { scope(from: $0) }
            .receive(on: DispatchQueue.main)
            .eraseToAnyPublisher()
    }
}
