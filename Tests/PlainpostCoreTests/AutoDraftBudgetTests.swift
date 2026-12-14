import Foundation
import PlainpostCore
import XCTest

/// What the daily cap lets through when a pass finds candidates.
final class AutoDraftBudgetTests: XCTestCase {
    private func ids(_ count: Int) -> [MessageID] { (0..<count).map { MessageID("m\($0)") } }

    func testDayIsTheLocalCalendarDay() throws {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = try XCTUnwrap(TimeZone(identifier: "Asia/Tokyo"))
        let lateEvening = try XCTUnwrap(calendar.date(from: DateComponents(year: 2026, month: 10, day: 30, hour: 23, minute: 59)))
        XCTAssertEqual(AutoDraftBudget.day(for: lateEvening, calendar: calendar), "2026-10-30")
        XCTAssertEqual(AutoDraftBudget.day(for: lateEvening.addingTimeInterval(60), calendar: calendar), "2026-10-31")
    }

    func testAdmitsWhatIsLeftAfterUsedAndQueued() {
        let admitted = AutoDraftBudget.admit(ids(5), isPaid: true, cap: 30, used: 26, unfinished: 2)
        XCTAssertEqual(admitted.enqueue, Array(ids(5).prefix(2)))
        XCTAssertEqual(admitted.skip, Array(ids(5).suffix(3)))
    }

    func testCapZeroQueuesNothing() {
        let admitted = AutoDraftBudget.admit(ids(3), isPaid: true, cap: 0, used: 0, unfinished: 0)
        XCTAssertEqual(admitted.enqueue, [])
        XCTAssertEqual(admitted.skip, [], "no permanent skips: raising the limit later still reaches them")
    }

    func testPromptTextPrefersBodyThenHTMLThenPreview() {
        XCTAssertEqual(EmailBodyRenderer.promptText(body: "Text", html: "<p>H</p>", preview: "P"), "Text")
        XCTAssertEqual(EmailBodyRenderer.promptText(body: " \n", html: "<style>x{}</style><p>Can you do Friday?</p>", preview: "P"), "Can you do Friday?")
        XCTAssertEqual(EmailBodyRenderer.promptText(body: "", html: "<img src='x'>", preview: "P"), "P")
        XCTAssertEqual(EmailBodyRenderer.promptText(body: "", html: nil, preview: ""), "")
        let big = "<p>start</p>" + String(repeating: "<p>x</p>", count: 10_000)
        XCTAssertLessThan(EmailBodyRenderer.promptText(body: "", html: big, preview: "", maximumHTMLCharacters: 1_000).count, 500)
    }

    func testFreeProviderHasNoCap() {
        let admitted = AutoDraftBudget.admit(ids(40), isPaid: false, cap: 0, used: 500, unfinished: 500)
        XCTAssertEqual(admitted.enqueue, ids(40))
        XCTAssertEqual(admitted.skip, [])
    }

    func testSettingsDefaultOffAndCapClampedToRange() throws {
        let name = "auto-draft-settings-\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: name))
        defer { defaults.removePersistentDomain(forName: name) }
        XCTAssertEqual(AutoDraftSettings.load(from: defaults), AutoDraftSettings(isEnabled: false, dailyCap: 30))
        defaults.set(true, forKey: AutoDraftSettings.enabledKey)
        defaults.set(900, forKey: AutoDraftSettings.dailyCapKey)
        XCTAssertEqual(AutoDraftSettings.load(from: defaults), AutoDraftSettings(isEnabled: true, dailyCap: 200))
        defaults.set(0, forKey: AutoDraftSettings.dailyCapKey)
        XCTAssertEqual(AutoDraftSettings.load(from: defaults).dailyCap, 0, "0 is a real choice, not unset")
    }
}
