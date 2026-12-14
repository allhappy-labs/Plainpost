import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import SwiftUI

/// A saved draft that answers a conversation.
public struct ReplyDraftRef: Equatable, Sendable {
    public let draftID: String
    public let threadID: String

    public init(draftID: String, threadID: String) {
        self.draftID = draftID
        self.threadID = threadID
    }
}

/// Which conversations have an unsent reply, for the list's "Draft": the threads of the drafts
/// Drafts lists, read again as drafts are saved and ended in any window of the app.
@MainActor
final class ReplyDraftMarkers: ObservableObject {
    @Published private(set) var threadIDs: Set<String> = []

    private let load: @Sendable () -> [ReplyDraftRef]
    private var refs: [ReplyDraftRef] = []
    /// Drafts on their way out (a Send within its Undo time is still in the store).
    private var endedDraftIDs: Set<String> = []
    private var subscriptions: Set<AnyCancellable> = []
    private var isReading = false
    private var readsAgain = false

    /// `load` runs off the main actor: it reads the store.
    init(load: @escaping @Sendable () -> [ReplyDraftRef], center: NotificationCenter = .default) {
        self.load = load
        center.publisher(for: ComposeDraftEvents.saved)
            .sink { [weak self] note in
                guard let draftID = note.userInfo?["draftID"] as? String else { return }
                MainActor.assumeIsolated {
                    self?.endedDraftIDs.remove(draftID)
                    self?.reload()
                }
            }
            .store(in: &subscriptions)
        center.publisher(for: ComposeDraftEvents.ended)
            .sink { [weak self] note in
                guard let draftID = note.userInfo?["draftID"] as? String else { return }
                MainActor.assumeIsolated {
                    self?.endedDraftIDs.insert(draftID)
                    self?.publish()
                    self?.reload()
                }
            }
            .store(in: &subscriptions)
        // A draft can go without this window hearing of it (another window's send finishing).
        // It's posted from any thread.
        center.publisher(for: MailStoreChangeSignal.notificationName)
            .receive(on: DispatchQueue.main)
            .sink { [weak self] _ in
                MainActor.assumeIsolated { self?.reload() }
            }
            .store(in: &subscriptions)
        reload()
    }

    /// One read at a time; changes during a read make one more.
    func reload() {
        guard !isReading else {
            readsAgain = true
            return
        }
        isReading = true
        Task { [weak self, load] in
            let refs = await Task.detached { load() }.value
            guard let self else { return }
            self.refs = refs
            self.isReading = false
            self.publish()
            if self.readsAgain {
                self.readsAgain = false
                self.reload()
            }
        }
    }

    func isEnded(_ draftID: String) -> Bool { endedDraftIDs.contains(draftID) }

    private func publish() {
        let next = Set(refs.filter { !endedDraftIDs.contains($0.draftID) }.map(\.threadID))
        if next != threadIDs { threadIDs = next }
    }

    /// What a row looks itself up in: saved replies' threads and the keys of replies parked in
    /// this window (their thread, or the message of a thread-less one).
    static func keys(saved: Set<String>, parked: some Sequence<String>) -> Set<String> {
        saved.union(parked)
    }
}

extension EnvironmentValues {
    /// The conversations whose rows say "Draft" (`ReplyDraftMarkers.keys`).
    @Entry var mailReplyDraftKeys: Set<String> = []
}

/// Keeps the list's `mailReplyDraftKeys` current, without the whole root observing the markers.
struct ReplyDraftKeysModifier: ViewModifier {
    @ObservedObject var markers: ReplyDraftMarkers
    @ObservedObject var compose: ComposeCoordinator

    func body(content: Content) -> some View {
        content.environment(
            \.mailReplyDraftKeys,
            ReplyDraftMarkers.keys(saved: markers.threadIDs, parked: compose.parkedDrafts.keys)
        )
    }
}
