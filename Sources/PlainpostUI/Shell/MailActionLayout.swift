import Combine
import Foundation
import PlainpostCore

/// The conversation's action bar and the row swipes, as ordered lists of actions, stored per
/// device. Both apps read it: the iPhone's glass capsule (with ⌃⌄ beside it holding the rest)
/// and the Mac reader's header (with ⋯). Each side's swipes, whose first action is the full
/// swipe, are the iPhone's; the Mac keeps them only so one layout reads on both.
struct MailActionLayout: Codable, Equatable, Sendable {
    /// The iPhone's capsule holds four beside ⌃⌄; the Mac's header has room for more.
    static let maxBarOnIPhone = 4
    static let maxBarOnMac = 8
    static let maxSwipe = 3

    static let iPhone = MailActionLayout(
        bar: [.markUnread, .remindMe, .done, .star], swipeRight: [.remindMe], swipeLeft: [.done]
    )
    /// Done first (the primary action), then the rest of triage, then organise.
    static let mac = MailActionLayout(
        bar: [.done, .remindMe, .trash, .markUnread, .star, .label, .move], swipeRight: [.remindMe], swipeLeft: [.done]
    )

    #if os(macOS)
    static let maxBar = maxBarOnMac
    static let `default` = mac
    #else
    static let maxBar = maxBarOnIPhone
    static let `default` = iPhone
    #endif

    var bar: [MailTriageAction]
    var swipeRight: [MailTriageAction]
    var swipeLeft: [MailTriageAction]

    init(bar: [MailTriageAction], swipeRight: [MailTriageAction], swipeLeft: [MailTriageAction]) {
        self.bar = bar
        self.swipeRight = swipeRight
        self.swipeLeft = swipeLeft
    }

    /// What the bar's overflow menu (⌃⌄, ⋯) holds: the catalogue less the bar, in catalogue order.
    var overflow: [MailTriageAction] {
        MailTriageAction.allCases.filter { !bar.contains($0) }
    }
}

extension MailActionLayout {
    enum SwipeSide { case right, left }

    /// One side's actions on a row: what's offered there, in order. The first is the full swipe.
    func swipes(_ side: SwipeSide, in context: MailActionContext, isOffered: (MailResolvedAction) -> Bool = { _ in true }) -> [MailResolvedAction] {
        (side == .right ? swipeRight : swipeLeft)
            .compactMap { $0.resolve(in: context) }
            .filter(isOffered)
    }
}

/// The saved layout. Data this build can't read (an action it doesn't know) falls back to the
/// defaults.
@MainActor
final class MailActionLayoutStore: ObservableObject {
    static let shared = MailActionLayoutStore()
    /// Each app keeps its own: the iPhone's key is the one it always used.
    #if os(macOS)
    static let storageKey = "Plainpost.mac.actionLayout"
    #else
    static let storageKey = "Plainpost.iphone.actionLayout"
    #endif

    @Published var layout: MailActionLayout {
        didSet {
            guard layout != oldValue, let data = try? JSONEncoder().encode(layout) else { return }
            defaults.set(data, forKey: Self.storageKey)
        }
    }

    private let defaults: UserDefaults

    init(defaults: UserDefaults = .standard) {
        self.defaults = defaults
        layout = defaults.data(forKey: Self.storageKey)
            .flatMap { try? JSONDecoder().decode(MailActionLayout.self, from: $0) } ?? .default
    }

    func reset() { layout = .default }
}
