import PlainpostCore
@testable import PlainpostUI
import XCTest

final class MailActionLayoutTests: XCTestCase {
    @MainActor
    func testDefaultLayouts() {
        XCTAssertEqual(MailActionLayout.iPhone.bar, [.markUnread, .remindMe, .done, .star])
        XCTAssertEqual(MailActionLayout.iPhone.swipeRight, [.remindMe])
        XCTAssertEqual(MailActionLayout.iPhone.swipeLeft, [.done])
        // The Mac's header has room for the common ones: Done first, Trash and Mark Unread out of ⋯.
        XCTAssertEqual(MailActionLayout.mac.bar, [.done, .remindMe, .trash, .markUnread, .star, .label, .move])
        XCTAssertEqual(MailActionLayout.mac.overflow, [.spam, .mute])
        XCTAssertLessThanOrEqual(MailActionLayout.iPhone.bar.count, MailActionLayout.maxBarOnIPhone)
        XCTAssertLessThanOrEqual(MailActionLayout.mac.bar.count, MailActionLayout.maxBarOnMac)
        #if os(macOS)
        XCTAssertEqual(MailActionLayout.default, .mac)
        XCTAssertEqual(MailActionLayoutStore.storageKey, "Plainpost.mac.actionLayout")
        #else
        XCTAssertEqual(MailActionLayout.default, .iPhone)
        #endif
    }

    /// XCUITest can't drive a full swipe, so its wiring is checked here: the first action a side
    /// resolves to is what the row's full swipe runs (`allowsFullSwipe` on both edges).
    func testFullSwipeRunsTheFirstOfferedAction() {
        let inbox = MailActionContext(isUnread: false, isFlagged: false, allowsMutations: true, offersPermanentDelete: false,
                                        folderRole: nil, primaryRemoval: .archive)
        XCTAssertEqual(MailActionLayout.iPhone.swipes(.left, in: inbox).first?.mail, .archive)
        XCTAssertEqual(MailActionLayout.iPhone.swipes(.right, in: inbox).first?.action, .remindMe)
        let trash = MailActionContext(isUnread: false, isFlagged: false, allowsMutations: true, offersPermanentDelete: false,
                                        folderRole: .trash, primaryRemoval: .delete)
        let layout = MailActionLayout(bar: [], swipeRight: [], swipeLeft: [.trash, .star])
        XCTAssertEqual(layout.swipes(.left, in: trash).first?.action, .star, "absent Trash gives way to the next")
        XCTAssertEqual(layout.swipes(.right, in: trash), [], "an empty side has no swipe at all")
    }

    func testBarOverflowListsTheRest() {
        XCTAssertEqual(MailActionLayout.iPhone.overflow, [.move, .label, .trash, .spam, .mute])
    }

    func testEmptySideHasNoSwipes() throws {
        let saved = #"{"bar":[],"swipeRight":[],"swipeLeft":["trash"]}"#
        let layout = try JSONDecoder().decode(MailActionLayout.self, from: Data(saved.utf8))
        XCTAssertEqual(layout.swipeRight, [])
        XCTAssertEqual(layout.bar, [], "the bar keeps only ⌃⌄, which it always has")
        XCTAssertEqual(layout.swipeLeft, [.trash])
    }

    /// A saved layout this build can't read (an action it doesn't know) falls back to the
    /// defaults: nothing crashes, and the bar and swipes still work.
    @MainActor
    func testUnreadableSavedLayoutFallsBackToDefaults() throws {
        let suite = "action-layout-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suite))
        defer { defaults.removePersistentDomain(forName: suite) }
        #if os(iOS)
        XCTAssertEqual(MailActionLayoutStore.storageKey, "Plainpost.iphone.actionLayout", "the iPhone keeps its saved layout")
        #endif
        defaults.set(Data(#"{"bar":["star","snooze","done"],"swipeRight":["nope"],"swipeLeft":["done"]}"#.utf8),
                     forKey: MailActionLayoutStore.storageKey)
        XCTAssertEqual(MailActionLayoutStore(defaults: defaults).layout, .default)
    }
}
