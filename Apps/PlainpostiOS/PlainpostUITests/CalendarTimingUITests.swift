import XCTest

/// The iPhone calendar's open, week open, day switch and scroll timings on the seeded calendar
/// (`Scripts/measure-calendar.sh ios`, P7-0 G4). Skipped unless the runner has
/// `PLAINPOST_CALENDAR_TIMING=1` (xcodebuild passes `TEST_RUNNER_PLAINPOST_CALENDAR_TIMING=1` through).
/// Prints `CALENDAR_TIMING ios.<key>=<ms>` lines. XCUITest's own query cost is inside every number,
/// the same for the baseline and the candidate, so only compare runs of this test with each other.
final class CalendarTimingUITests: XCTestCase {
    override func setUpWithError() throws {
        continueAfterFailure = false
        try XCTSkipUnless(ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_TIMING"] == "1",
                          "set PLAINPOST_CALENDAR_TIMING=1 (TEST_RUNNER_ prefix through xcodebuild) to measure")
    }

    private var steps: Int { Int(ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_TIMING_STEPS"] ?? "") ?? 8 }

    private func any(_ id: String, in app: XCUIApplication) -> XCUIElement { app.descendants(matching: .any)[id].firstMatch }
    private func ms(_ since: Date) -> Double { Date().timeIntervalSince(since) * 1000 }
    private func emit(_ key: String, _ value: Double) { print(String(format: "CALENDAR_TIMING ios.%@=%.1f", key, value)) }
    private func emit(_ key: String, _ values: [Double]) {
        let sorted = values.sorted()
        guard !sorted.isEmpty else { return }
        emit("\(key)_median", sorted.count % 2 == 1 ? sorted[sorted.count / 2] : (sorted[sorted.count / 2 - 1] + sorted[sorted.count / 2]) / 2)
        emit("\(key)_p95", sorted[min(sorted.count - 1, Int((Double(sorted.count - 1) * 0.95).rounded(.up)))])
        emit("\(key)_max", sorted.last!)
    }
    private func choose(_ mode: String, in app: XCUIApplication) {
        any("calendar.mode", in: app).tap()
        let item = app.buttons[mode].firstMatch
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
    }

    func testCalendarTimings() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_UI_TEST_CALENDAR"] = "seeded"
        app.launchEnvironment["PLAINPOST_UI_TEST_CALENDAR_FRESH"] = "1"
        app.launch()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 120), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(2))

        // Open: the nav's Calendar to the first painted seeded event (the agenda, the phone's default).
        let opened = Date()
        any("mail.nav.calendar", in: app).tap()
        XCTAssertTrue(any("calendar.event.soon-a", in: app).waitForExistence(timeout: 20), app.debugDescription)
        emit("open_ms", ms(opened))

        // Week: time the switch into it.
        let weekStart = Date()
        choose("Week", in: app)
        XCTAssertTrue(any("calendar.week.day.0", in: app).waitForExistence(timeout: 10), app.debugDescription)
        emit("week_open_ms", ms(weekStart))
        RunLoop.current.run(until: Date().addingTimeInterval(1))

        // Day switch: Day mode's swipe (on its pager) to the next day then back, each until the day the hours read
        // (`calendar.day.grid`'s label) changes. week_walk_ms: the first seven together (a week, day by day).
        choose("Day", in: app)
        let grid = any("calendar.day.grid", in: app)
        XCTAssertTrue(grid.waitForExistence(timeout: 10), app.debugDescription)
        let pager = any("calendar.pager", in: app)
        let walk = max(steps, 7)
        var switches: [Double] = []
        for index in 0..<(walk * 2) {
            let before = grid.label
            let start = Date()
            if index < walk { pager.swipeLeft() } else { pager.swipeRight() }
            let changed = NSPredicate { _, _ in grid.exists && grid.label != before }
            XCTAssertEqual(XCTWaiter().wait(for: [expectation(for: changed, evaluatedWith: nil)], timeout: 10), .completed,
                           "day switch \(index) never changed the day: \(app.debugDescription)")
            switches.append(ms(start))
        }
        emit("day_switch_ms", switches)
        emit("week_walk_ms", switches.prefix(7).reduce(0, +))

        // Scroll: the Day grid swiped up then down.
        var scrolls: [Double] = []
        for index in 0..<(steps * 2) {
            let start = Date()
            if index < steps { pager.swipeUp(velocity: .slow) } else { pager.swipeDown(velocity: .slow) }
            scrolls.append(ms(start))
        }
        emit("scroll_step_ms", scrolls)
    }
}
