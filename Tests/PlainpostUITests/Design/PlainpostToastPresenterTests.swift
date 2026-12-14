import Combine
import XCTest
@testable import PlainpostUI

/// The window's one toast slot, on both apps: one toast at a time, one timeout, Undo once, paused while held.
@MainActor
final class PlainpostToastPresenterTests: XCTestCase {
    private actor Waits {
        var durations: [Duration] = []
        func append(_ duration: Duration) { durations.append(duration) }
    }

    private var clock = Date(timeIntervalSinceReferenceDate: 1_000)

    /// A presenter whose timers record what they wait and never fire by themselves.
    private func presenter(voiceOver: Bool = false, waits: Waits = Waits()) -> PlainpostToastPresenter {
        let presenter = PlainpostToastPresenter()
        presenter.isVoiceOverRunning = { voiceOver }
        presenter.now = { [unowned self] in clock }
        presenter.sleep = { duration in
            await waits.append(duration)
            try? await Task.sleep(for: .seconds(3600))
        }
        return presenter
    }

    private func item(
        _ id: String, undo: (() -> Void)? = nil, lifetime: PlainpostToastItem.Lifetime = .standard,
        ended: ((PlainpostToastPresenter.Ending) -> Void)? = nil
    ) -> PlainpostToastItem {
        PlainpostToastItem(
            id: id, message: id, action: undo.map { PlainpostToastAction("Undo", action: $0) }, lifetime: lifetime,
            onEnd: { ending in ended?(ending) }
        )
    }

    private func settle() async {
        for _ in 0..<20 { await Task.yield() }
    }

    func testANewerToastReplacesTheOneShowingWhoseChangeStays() {
        let presenter = presenter()
        var endings: [String: [PlainpostToastPresenter.Ending]] = [:]
        presenter.show(item("Muted a@x.com", undo: {}) { endings["mute", default: []].append($0) })
        presenter.show(item("Done", undo: {}) { endings["done", default: []].append($0) })
        XCTAssertEqual(presenter.current?.id, "Done", "one toast at a time")
        XCTAssertEqual(endings["mute"], [.replaced], "the older one's change stays made")
        XCTAssertNil(endings["done"])
    }

    func testTheSameToastUpdatesInPlace() async {
        let waits = Waits()
        let presenter = presenter(waits: waits)
        var ended = 0
        presenter.show(item("send", lifetime: .sticky) { _ in ended += 1 })
        var newer = item("send", lifetime: .sticky)
        newer.message = "Sending 2 messages…"
        presenter.show(newer)
        XCTAssertEqual(presenter.current?.message, "Sending 2 messages…")
        XCTAssertEqual(ended, 0)
        presenter.update(item("gone"))
        XCTAssertEqual(presenter.current?.id, "send", "an update never brings back a toast that went")
    }

    func testEveryToastHasTheStandardTimeLongerWithVoiceOverAndAnAction() async {
        let waits = Waits()
        presenter(waits: waits).show(item("Done", undo: {}))
        presenter(voiceOver: true, waits: waits).show(item("Muted", undo: {}))
        presenter(voiceOver: true, waits: waits).show(item("Unsubscribed from news@shop.com"))
        presenter(waits: waits).show(item("Dictation saved", lifetime: .sticky))
        await settle()
        let durations = await waits.durations
        XCTAssertEqual(durations, [.seconds(8), .seconds(30), .seconds(8)], "a sticky one has no timer")
    }

    func testItGoesWhenItsTimeIsUp() async {
        let presenter = PlainpostToastPresenter()
        presenter.isVoiceOverRunning = { false }
        presenter.sleep = { _ in }
        var endings: [PlainpostToastPresenter.Ending] = []
        presenter.show(item("Done", undo: {}) { endings.append($0) })
        await settle()
        XCTAssertNil(presenter.current)
        XCTAssertEqual(endings, [.expired])
    }

    func testUndoRunsOnceAndTheToastGoes() {
        let presenter = presenter()
        var undone = 0
        var endings: [PlainpostToastPresenter.Ending] = []
        presenter.show(item("Done", undo: { undone += 1 }) { endings.append($0) })
        presenter.performAction()
        presenter.performAction()
        XCTAssertEqual(undone, 1)
        XCTAssertNil(presenter.current)
        XCTAssertEqual(endings, [], "Undo isn't an ending: the source undoes and drops it itself")
    }

    func testDismissEndsItAndWithdrawingDoesNot() {
        let presenter = presenter()
        var endings: [PlainpostToastPresenter.Ending] = []
        presenter.show(item("Done", undo: {}) { endings.append($0) })
        presenter.dismiss()
        XCTAssertEqual(endings, [.dismissed])
        presenter.show(item("Muted", undo: {}) { endings.append($0) })
        presenter.retract("Muted")
        XCTAssertNil(presenter.current)
        XCTAssertEqual(endings, [.dismissed], "⌘Z undid it: the source already knows")
    }

    func testHoldingTheToastPausesItsTime() async {
        let waits = Waits()
        let presenter = presenter(waits: waits)
        presenter.show(item("Done", undo: {}))
        await settle()
        clock += 3
        presenter.setPaused(true)
        clock += 60
        await settle()
        XCTAssertEqual(presenter.current?.id, "Done", "held: it stays")
        presenter.setPaused(false)
        await settle()
        let durations = await waits.durations
        XCTAssertEqual(durations, [.seconds(8), .seconds(5)], "let go: the rest of its time")
    }

    func testAStickyToastComesBackOnceTheNewerOneGoes() {
        let presenter = presenter()
        var endings: [PlainpostToastPresenter.Ending] = []
        presenter.show(item("Sending in 5s", undo: {}, lifetime: .sticky) { endings.append($0) })
        presenter.show(item("Done", undo: {}))
        XCTAssertEqual(presenter.current?.id, "Done")
        presenter.dismiss()
        XCTAssertEqual(presenter.current?.id, "Sending in 5s", "the send's Undo comes back")
        XCTAssertEqual(endings, [])
        presenter.show(item("Done 2", undo: {}))
        presenter.retract("Sending in 5s")
        presenter.dismiss()
        XCTAssertNil(presenter.current, "a send that moved on doesn't come back")
    }

    func testUndoSendOffersUndoOnlyBeforeItsDeadline() {
        let presenter = presenter()
        var undone = 0
        let deadline = clock.addingTimeInterval(5)
        var send = item("send", undo: { undone += 1 }, lifetime: .sticky)
        send.countdown = .init(start: clock) { date in (date < deadline ? "Sending in 5s" : "Sending…", date < deadline) }
        presenter.show(send)
        clock = deadline
        presenter.performAction()
        XCTAssertEqual(undone, 0, "too late: the send goes")
        XCTAssertEqual(presenter.current?.id, "send")
    }

    // MARK: The feed

    func testTheFeedShowsEachSourcesNewestToastOnce() {
        let presenter = presenter()
        let feed = MailToastFeed(presenter: presenter)
        let mute = PassthroughSubject<String?, Never>()
        let ledger = PassthroughSubject<String?, Never>()
        feed.follow("mute", mute) { id in id.map { self.item($0, undo: {}) } }
        feed.follow("ledger", ledger) { id in id.map { self.item($0, undo: {}) } }

        mute.send("Muted a@x.com")
        XCTAssertEqual(presenter.current?.id, "Muted a@x.com")
        ledger.send("Done")
        XCTAssertEqual(presenter.current?.id, "Done", "the newest takes the slot")
        mute.send("Muted a@x.com")
        XCTAssertEqual(presenter.current?.id, "Done", "the same toast again doesn't come back")
        ledger.send(nil)
        XCTAssertNil(presenter.current, "its source withdrew it")
        mute.send("Muted b@x.com")
        XCTAssertEqual(presenter.current?.id, "Muted b@x.com", "a new one from the same source shows")
    }
}
