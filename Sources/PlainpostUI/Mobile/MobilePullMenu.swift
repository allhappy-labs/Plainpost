import CoreGraphics
import Foundation

/// What pulling a mail list or a conversation down past its top offers, as in Superhuman. A
/// straight pull shows the middle action; moving the finger left or right on the way picks
/// its neighbour. Letting go past `armDistance` runs the one shown, short of it nothing.
enum MobilePullAction: String, Sendable, CaseIterable {
    case refresh, search, command

    var title: String {
        switch self {
        case .refresh: "Refresh"
        case .search: "Search"
        case .command: "Command"
        }
    }

    var systemImage: String {
        switch self {
        case .refresh: "arrow.triangle.2.circlepath"
        case .search: "magnifyingglass"
        case .command: "bolt"
        }
    }
}

/// The actions one screen's pull offers, left to right, and which one a pull shows.
struct MobilePullMenu: Equatable, Sendable {
    /// How far past its top the content has to be pulled before letting go runs the action.
    static let armDistance: CGFloat = 70
    /// How far the finger moves sideways to reach the next action.
    static let step: CGFloat = 70

    let actions: [MobilePullAction]

    /// A mail list's pull: straight down is Refresh (the app's sync), left on the way Search, right
    /// Command. The iPhone UI test's pull to refresh drags straight down on this order.
    static let mailboxList = MobilePullMenu(actions: [.search, .refresh, .command])

    /// The action shown after `sideways` points of horizontal travel since the pull began: the
    /// middle one for a straight pull, then one neighbour per `step`, stopping at either end.
    func selectedIndex(sideways: CGFloat) -> Int {
        guard !actions.isEmpty else { return 0 }
        let middle = (actions.count - 1) / 2
        let steps = Int((sideways / Self.step).rounded())
        return min(max(middle + steps, 0), actions.count - 1)
    }

    func selected(sideways: CGFloat) -> MobilePullAction? {
        actions.isEmpty ? nil : actions[selectedIndex(sideways: sideways)]
    }

    /// 0 at rest, 1 once armed: how far the icons have faded in.
    static func progress(pull: CGFloat) -> CGFloat {
        min(max(pull / armDistance, 0), 1)
    }

    static func isArmed(pull: CGFloat) -> Bool { pull >= armDistance }
}

/// Command's search: every command for an empty query, in its order; otherwise those whose
/// title (or a keyword) has the query's letters in order, best match first, as ⌘K ranks them.
enum MobileCommandRanking {
    static func ranked<Item>(
        _ items: [Item], query: String, title: (Item) -> String, keywords: (Item) -> [String] = { _ in [] }
    ) -> [Item] {
        guard !query.allSatisfy(\.isWhitespace) else { return items }
        let scored = items.enumerated().compactMap { index, item -> (score: Int, index: Int, item: Item)? in
            let best = ([title(item)] + keywords(item)).compactMap { FuzzyMatch.score(query: query, in: $0) }.max()
            return best.map { ($0, index, item) }
        }
        return scored
            .sorted { $0.score != $1.score ? $0.score > $1.score : $0.index < $1.index }
            .map(\.item)
    }
}
