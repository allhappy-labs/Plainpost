@testable import PlainpostUI
import XCTest

final class MobilePullMenuTests: XCTestCase {
    /// The mail list's own menu, so a reorder that moves Refresh off the straight pull fails here
    /// (the iPhone UI test's pull to refresh drags straight down and expects new mail).
    private let list = MobilePullMenu.mailboxList

    /// Straight down is Refresh, a move left on the way Search, right Command.
    func testStraightPullIsTheMiddleActionAndSidewaysPicksANeighbour() {
        XCTAssertEqual(list.selected(sideways: 0), .refresh)
        XCTAssertEqual(list.selected(sideways: 20), .refresh, "a wobble stays on Refresh")
        XCTAssertEqual(list.selected(sideways: -20), .refresh)
        XCTAssertEqual(list.selected(sideways: -MobilePullMenu.step), .search)
        XCTAssertEqual(list.selected(sideways: MobilePullMenu.step), .command)
    }

    func testSidewaysStopsAtEitherEnd() {
        XCTAssertEqual(list.selected(sideways: -1_000), .search)
        XCTAssertEqual(list.selected(sideways: 1_000), .command)
    }

    func testOneActionIsAlwaysTheOneShown() {
        let conversation = MobilePullMenu(actions: [.command])
        for dx: CGFloat in [-500, -70, 0, 70, 500] {
            XCTAssertEqual(conversation.selected(sideways: dx), .command)
        }
        XCTAssertNil(MobilePullMenu(actions: []).selected(sideways: 0))
    }

    func testArmsOnlyPastTheArmDistance() {
        XCTAssertFalse(MobilePullMenu.isArmed(pull: MobilePullMenu.armDistance - 1))
        XCTAssertTrue(MobilePullMenu.isArmed(pull: MobilePullMenu.armDistance))
        XCTAssertEqual(MobilePullMenu.progress(pull: 0), 0)
        XCTAssertEqual(MobilePullMenu.progress(pull: MobilePullMenu.armDistance / 2), 0.5)
        XCTAssertEqual(MobilePullMenu.progress(pull: MobilePullMenu.armDistance * 3), 1)
    }

    // MARK: Ranking

    private struct Item: Equatable {
        let title: String
        var keywords: [String] = []
    }

    private let items = [
        Item(title: "Ask AI", keywords: ["chat"]),
        Item(title: "Reply"),
        Item(title: "Reply All"),
        Item(title: "Mark Unread"),
        Item(title: "Remind Me"),
        Item(title: "New Message", keywords: ["compose"]),
    ]

    private func ranked(_ query: String) -> [String] {
        MobileCommandRanking.ranked(items, query: query, title: \.title, keywords: \.keywords).map(\.title)
    }

    func testEmptyQueryKeepsEveryCommandInOrder() {
        XCTAssertEqual(ranked(""), items.map(\.title))
        XCTAssertEqual(ranked("   "), items.map(\.title))
    }

    func testQueryKeepsMatchesBestFirst() {
        XCTAssertEqual(ranked("rep"), ["Reply", "Reply All"])
        XCTAssertEqual(ranked("rem").first, "Remind Me")
        XCTAssertEqual(ranked("REPLY ALL"), ["Reply All"], "case and spaces don't matter")
        XCTAssertEqual(ranked("zzz"), [])
    }

    func testKeywordsFindACommand() {
        XCTAssertEqual(ranked("compose"), ["New Message"])
        XCTAssertEqual(ranked("chat"), ["Ask AI"])
    }
}
