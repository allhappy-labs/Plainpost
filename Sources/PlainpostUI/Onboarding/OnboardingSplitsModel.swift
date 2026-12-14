import Combine
import Foundation
import PlainpostCore
import PlainpostDB

/// Choose your splits: the split library's choices as a checklist, ticked as the Inbox is now
/// (on a fresh install, the defaults). No counts or previews. With AI off, the categories only
/// AI sorts, and Smart Inbox label splits, can't be changed. Continue applies the ticks once
/// the splits are read; Skip changes nothing.
@MainActor
public final class OnboardingSplitsModel: ObservableObject {
    @Published public private(set) var choices: [InboxSplitChoice] = InboxSplitCatalog.choices(labels: [])
    @Published public var ticked: Set<InboxSplitID> = InboxSplitCatalog.defaultChoices
    /// The splits have been read: Continue waits for it, so it never applies a guess.
    @Published public private(set) var isLoaded = false
    /// The read failed: the page offers Try Again, and Skip still leaves.
    @Published public private(set) var loadFailed = false

    private let splits: InboxSplitsModel
    private let aiIsOff: Bool

    init(splits: InboxSplitsModel, aiIsOff: Bool) {
        self.splits = splits
        self.aiIsOff = aiIsOff
    }

    /// Reads the current splits and labels; the ticks start at the splits there are.
    func load() async {
        guard splits.isConnected else { return }
        await splits.load(accountFilter: .all)
        // A reload started meanwhile drops this read and answers instead.
        await splits.settled()
        // A failed read has nothing to tick; Continue would remove every split.
        guard splits.lastReadSucceeded else {
            isLoaded = false
            loadFailed = true
            return
        }
        loadFailed = false
        choices = InboxSplitCatalog.choices(labels: splits.cachedLabels)
        let offered = Set(choices.map(\.id))
        ticked = Set(splits.splits.map(\.id)).intersection(offered)
        isLoaded = true
    }

    /// The first read once the store is connected. Until then Continue stays off, so it can't
    /// apply a list that was never read (which would remove every split).
    func loadWhenConnected() async {
        for await connected in splits.$isConnected.values where connected {
            await load()
            return
        }
    }

    func isEnabled(_ id: InboxSplitID) -> Bool { disabledNote(id) == nil }

    /// Why a row can't be changed; nil when it can.
    func disabledNote(_ id: InboxSplitID) -> String? {
        guard aiIsOff else { return nil }
        return InboxSplitCatalog.aiOnlyChoices.contains(id) || id.rawValue.hasPrefix("label.")
            ? OnboardingCopy.Splits.needsAI : nil
    }

    func toggle(_ id: InboxSplitID) {
        guard isEnabled(id) else { return }
        if ticked.contains(id) { ticked.remove(id) } else { ticked.insert(id) }
    }

    /// Applies the ticks: a ticked split is added, an unticked library split removed.
    func confirm() throws {
        guard isLoaded else { return }
        try splits.apply(choices: ticked)
    }
}
