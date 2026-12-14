import XCTest
import UIKit

/// The iPhone shell (Mailboxes → mailbox → conversation) on the realistic fixture corpus and,
/// for actions that must reach a backend, the debug Sync Node fixture.
@MainActor
final class MobileMailUITests: XCTestCase {
    override func setUpWithError() throws {
        continueAfterFailure = false
        try XCTSkipUnless(UIDevice.current.userInterfaceIdiom == .phone, "The mobile shell is iPhone-only")
    }

    override func tearDownWithError() throws {
        XCUIDevice.shared.orientation = .portrait
    }

    // MARK: Bottom nav and top bar

    func navItem(_ id: String, in app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any)["mail.nav.\(id)"]
    }

    func testBottomNavSwitchesTabs() {
        let app = launchRealistic()
        XCTAssertTrue(navItem("mail", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(navItem("avatar", in: app).exists)
        navItem("calendar", in: app).tap()
        XCTAssertTrue(app.descendants(matching: .any)["mobile.calendar.root"].waitForExistence(timeout: 5), app.debugDescription)
        navItem("search", in: app).tap()
        XCTAssertTrue(searchField(in: app).waitForExistence(timeout: 5), app.debugDescription)
        // The keyboard is up, so the nav is down; Cancel leaves Search for the list.
        closeSearch(in: app)
        XCTAssertTrue(navItem("mail", in: app).waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5), app.debugDescription)
    }

    /// With the keyboard down the nav comes back on Search; the field stays clear of it, so a
    /// second search is one tap away.
    func testSearchFieldClearsTheNavOnceTheKeyboardIsDown() {
        let app = launchRealistic()
        let field = openSearch(in: app, typing: "parcel\n")
        XCTAssertTrue(waitUntil(timeout: 5) { !app.keyboards.firstMatch.exists }, "Search hides the keyboard")
        let nav = navItem("search", in: app)
        XCTAssertTrue(nav.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(field.isHittable, app.debugDescription)
        XCTAssertLessThan(field.frame.maxY, nav.frame.minY - 4, "the field sits under the nav: \(field.frame) vs \(nav.frame)")
        XCTAssertFalse(app.navigationBars["Search"].exists, "the field is the header: no title bar over it")
        XCTAssertFalse(app.buttons["search.suggestion.has-attachment"].exists, "with the keyboard down the hits have the screen")
        attach(app, "search-results-keyboard-down")
        field.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 5), "a tap on the field brings the keyboard back")
    }

    func testConversationHidesNav() {
        let app = launchRealistic()
        XCTAssertTrue(navItem("mail", in: app).waitForExistence(timeout: 10), app.debugDescription)
        openMaria(in: app)
        XCTAssertFalse(navItem("mail", in: app).exists, "a pushed screen has no bottom nav")
        back(in: app)
        XCTAssertTrue(navItem("mail", in: app).waitForExistence(timeout: 5))
    }

    /// The list keeps its scroll position across a tab switch: the Mail stack and its session
    /// stay installed under Calendar, not rebuilt on the way back.
    func testSwitchingTabsKeepsTheMailSession() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SHOW_SESSION_ID": "1"])
        XCTAssertTrue(navItem("calendar", in: app).waitForExistence(timeout: 10), app.debugDescription)
        let list = app.collectionViews.firstMatch
        list.swipeUp()
        // Scrolling down tucks the nav away (92e1b6331); a short drag back up brings it back
        // while the list stays scrolled.
        list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.4))
            .press(forDuration: 0.05, thenDragTo: list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)))
        XCTAssertTrue(waitUntil(timeout: 5) { self.navItem("calendar", in: app).isHittable }, "the nav came back: \(app.debugDescription)")
        RunLoop.current.run(until: Date().addingTimeInterval(1.5))
        let first = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.row.'")).allElementsBoundByIndex
            .first { $0.isHittable }
        guard let anchor = first else { return XCTFail("a row is on screen: \(app.debugDescription)") }
        let before = anchor.frame
        let session = app.staticTexts["debug.mail-session"]
        XCTAssertTrue(session.exists, "the session's identity shows: \(app.debugDescription)")
        let identity = session.label
        navItem("calendar", in: app).tap()
        XCTAssertTrue(app.descendants(matching: .any)["mobile.calendar.root"].waitForExistence(timeout: 5))
        navItem("mail", in: app).tap()
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertEqual(anchor.frame, before, "the list stayed where it was")
        XCTAssertEqual(session.label, identity, "the same MailSession")
    }

    func testNotificationTapFromCalendarOpensTheMessage() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "gm2.00000000000000000000000000000000000000a2"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_DELAY_S"] = "12"
        app.launch()
        let calendar = navItem("calendar", in: app)
        XCTAssertTrue(calendar.waitForExistence(timeout: 11), app.debugDescription)
        calendar.tap()
        XCTAssertTrue(app.descendants(matching: .any)["mobile.calendar.root"].waitForExistence(timeout: 5), app.debugDescription)
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 60), app.debugDescription)
        // The message is in place under the opening page, which then fades away.
        XCTAssertTrue(waitUntil(timeout: 5) { more.isHittable }, "Mail shows over Calendar")
        XCTAssertTrue(app.staticTexts["Compiler review"].firstMatch.exists, app.debugDescription)
    }

    func testToastSitsAboveTheNav() {
        let app = launchNode()
        let nav = navItem("mail", in: app)
        XCTAssertTrue(nav.waitForExistence(timeout: 10), app.debugDescription)
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        row.swipeLeft()
        app.buttons["Done"].firstMatch.tap()
        let undo = app.buttons["mailbox.undo"]
        XCTAssertTrue(undo.waitForExistence(timeout: 3))
        XCTAssertLessThanOrEqual(undo.frame.maxY, nav.frame.minY, "the toast clears the nav")
        XCTAssertTrue(row.waitForNonExistence(timeout: 2), "the row leaves the list during the Undo window")
    }

    func testListTopBarHasMenuComposeAndMore() {
        let app = launchRealistic()
        XCTAssertTrue(app.buttons["mail.topbar.menu"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["mailbox.toolbar.ask-mail"].exists, "Ask Mail is in the bottom nav")
        XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].exists)
        app.buttons["mailbox.toolbar.more"].tap()
        XCTAssertTrue(app.buttons["Unread Only"].waitForExistence(timeout: 3) || app.switches["Unread Only"].exists, app.debugDescription)
    }

    /// A date header sits with its group, further from the row above; its first row sits as far
    /// under the title as a row's content sits from the divider above it.
    func testDateHeaderSitsWithItsGroup() throws {
        // The fixture dates its mail "N hours ago": in the small hours "Today" holds one row and the swipe below
        // scrolls past it (what's pinned is then another group's header). Dated from noon, the groups are the same
        // whenever the test runs; `PLAINPOST_UI_TEST_DATE_HEADER_NOW` (an ISO time) tries a given hour instead.
        let fixtureNow = ProcessInfo.processInfo.environment["PLAINPOST_UI_TEST_DATE_HEADER_NOW"] ?? "noon"
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_FIXTURE_NOW": fixtureNow])
        let headers = app.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.dateHeader.'"))
        XCTAssertTrue(headers.firstMatch.waitForExistence(timeout: 15), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        let rowElements = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.row.'")).allElementsBoundByIndex
            .filter { !$0.frame.isEmpty }.sorted { $0.frame.minY < $1.frame.minY }
        let rows = rowElements.map(\.frame)
        // A header with a row above it and one below it on screen. Frames sit on a third of a
        // point and read back rounded, so a row touching the header can start 0.0001 pt above
        // its end: compare within half a point.
        let slack: CGFloat = 0.5
        let header = try XCTUnwrap(headers.allElementsBoundByIndex.map(\.frame).sorted { $0.minY < $1.minY }.first { frame in
            rows.contains { $0.maxY <= frame.minY + slack } && rows.contains { $0.minY >= frame.maxY - slack }
        }, "no header between two rows on screen: \(app.debugDescription)")
        let below = try XCTUnwrap(rowElements.first { $0.frame.minY >= header.maxY - slack })
        let texts = below.staticTexts.allElementsBoundByIndex.map(\.frame).filter { !$0.isEmpty }
        let textTop = try XCTUnwrap(texts.map(\.minY).min()), textBottom = try XCTUnwrap(texts.map(\.maxY).max())
        attachScreenshot("date-header-spacing", of: app)
        let frames = "header \(header), row below \(below.frame), its text \(textTop)–\(textBottom)"
        // The header's frame holds 16 pt above the title, the title, then 4 pt under it; a row's
        // frame ends at its divider. The first row's text sits as far under the title as the
        // row's last line sits above its divider (the frames pad their glyphs a little unevenly:
        // about 16 against 19 when the ink gaps match; the old tight title left 4).
        let underTitle = textTop - (header.maxY - 4)
        XCTAssertEqual(underTitle, below.frame.maxY - textBottom, accuracy: 4, "the first row sits as far under its title as its text from its divider: \(frames)")
        XCTAssertLessThanOrEqual(header.height, 36, "16 pt above the title, no wide gap between groups: \(frames)")
        // At the top and pinned, the title sits 16 pt under the bar's buttons, not the bar's taller edge.
        let buttons = app.buttons["mailbox.toolbar.compose"].frame.maxY
        let first = headers.firstMatch
        XCTAssertEqual(first.frame.minY, buttons, accuracy: 1, "the first header starts at the buttons: \(first.frame)")
        app.swipeUp(velocity: .slow)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertEqual(first.frame.minY, buttons, accuracy: 1, "a pinned header stays at the buttons: \(first.frame)")
    }

    // MARK: Calendar

    /// `fresh`: as if no view had been chosen yet: the last test's choice is stored in the app.
    func launchCalendar(_ scenario: String? = "seeded", fresh: Bool = true, extra: [String: String] = [:]) -> XCUIApplication {
        var environment = extra
        if fresh { environment["PLAINPOST_UI_TEST_CALENDAR_FRESH"] = "1" }
        if let scenario { environment["PLAINPOST_UI_TEST_CALENDAR"] = scenario }
        let app = launchRealistic(environment: environment)
        navItem("calendar", in: app).tap()
        return app
    }

    func any(_ id: String, in app: XCUIApplication) -> XCUIElement { app.descendants(matching: .any)[id] }

    func chooseCalendarMode(_ title: String, in app: XCUIApplication) {
        any("calendar.mode", in: app).firstMatch.tap()
        let item = app.buttons[title].firstMatch
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
    }

    /// Six all-day events on one day of the week: the row starts folded to a count per day; the gutter's chevrons
    /// open it to four lanes and "+2 more", which opens the rest; the chevrons fold it again.
    func testWeekAllDayRowFoldsAndOpens() {
        // Over the realistic mail (whose runtime installs the calendar's rules), so no wait for its Inbox.
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_CALENDAR_WEEK_PREVIEW"] = "all-day-many"
        app.launch()
        let toggle = any("calendar.allDay.toggle", in: app).firstMatch
        XCTAssertTrue(toggle.waitForExistence(timeout: 120), app.debugDescription)
        XCTAssertFalse(any("calendar.event.all-day-0", in: app).exists, "folded: counts, no bars")
        XCTAssertEqual(toggle.label, "Show all-day events")
        attach(app.screenshot().pngRepresentation, name: "week-all-day-folded")
        toggle.tap()
        let more = any("calendar.allDay.more", in: app).firstMatch
        XCTAssertTrue(more.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(more.label, "2 more all-day events")
        XCTAssertTrue(any("calendar.event.all-day-0", in: app).exists, app.debugDescription)
        XCTAssertFalse(any("calendar.event.all-day-5", in: app).exists, "past the cap: \(app.debugDescription)")
        attach(app.screenshot().pngRepresentation, name: "week-all-day-open")
        more.tap()
        XCTAssertTrue(any("calendar.event.all-day-5", in: app).waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(more.exists)
        toggle.tap()
        XCTAssertFalse(any("calendar.event.all-day-0", in: app).waitForExistence(timeout: 1), "folded again")
    }

    /// A swipe pages the week (and a day): the headers read the days swiped to, with their events at once.
    func testCalendarSwipesPagesTheWeekAndTheDay() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW"] = "busy"
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW_MODE"] = "week"
        app.launch()
        let monday = any("calendar.week.day.0", in: app).firstMatch
        XCTAssertTrue(monday.waitForExistence(timeout: 120), app.debugDescription)
        XCTAssertTrue(monday.label.hasPrefix("Monday, September 14"), monday.label)
        XCTAssertTrue(any("calendar.event.physio-2026-09-14", in: app).waitForExistence(timeout: 30), app.debugDescription)
        let pager = any("calendar.pager", in: app).firstMatch
        pager.swipeLeft()
        XCTAssertTrue(waitForLabel(monday, prefix: "Monday, September 21").label.hasPrefix("Monday, September 21"), monday.label)
        XCTAssertTrue(any("calendar.event.physio-2026-09-21", in: app).waitForExistence(timeout: 10), app.debugDescription)
        attach(app.screenshot().pngRepresentation, name: "week-swiped")
        pager.swipeRight()
        pager.swipeRight()
        XCTAssertTrue(waitForLabel(monday, prefix: "Monday, September 7").label.hasPrefix("Monday, September 7"), monday.label)
        // A day's header opens the day; a swipe on its hours pages a day at a time under the strip.
        any("calendar.week.day.2", in: app).firstMatch.tap()
        let grid = any("calendar.day.grid", in: app).firstMatch
        XCTAssertTrue(grid.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(waitForLabel(grid, prefix: "Wednesday, September 9").label.hasPrefix("Wednesday, September 9"), grid.label)
        any("calendar.pager", in: app).firstMatch.swipeLeft()
        XCTAssertTrue(waitForLabel(grid, prefix: "Thursday, September 10").label.hasPrefix("Thursday, September 10"), grid.label)
        let strip = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.strip.'")).allElementsBoundByIndex.sorted { $0.frame.minX < $1.frame.minX }
        XCTAssertEqual(strip.count, 7, app.debugDescription)
        XCTAssertTrue(strip[3].isSelected, "the strip follows the swipe")
        attach(app.screenshot().pngRepresentation, name: "day-swiped")
    }

    /// The title opens the month overview over the day; ‹ › and a swipe page it, a day closes it and shows that day.
    func testMonthOverviewPagesAndShowsTheDayPicked() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW"] = "busy"
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW_MODE"] = "day"
        app.launch()
        let grid = any("calendar.day.grid", in: app).firstMatch
        XCTAssertTrue(grid.waitForExistence(timeout: 120), app.debugDescription)
        XCTAssertTrue(waitForLabel(grid, prefix: "Wednesday, September 16").label.hasPrefix("Wednesday, September 16"), grid.label)
        XCTAssertTrue(any("calendar.event.physio-2026-09-16", in: app).waitForExistence(timeout: 30), app.debugDescription)
        let title = any("calendar.title", in: app).firstMatch
        title.tap()
        let card = any("calendar.overview", in: app).firstMatch
        XCTAssertTrue(card.waitForExistence(timeout: 5), app.debugDescription)
        let today = any("calendar.overview.day.2026-09-16", in: app).firstMatch
        XCTAssertTrue(today.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(today.label.hasPrefix("Today, Wednesday, September 16"), today.label)
        XCTAssertTrue(waitForEvents(today), "its events read: \(today.label)")
        RunLoop.current.run(until: Date().addingTimeInterval(0.5))
        attach(app.screenshot().pngRepresentation, name: "overview-september")
        // A tap outside closes it.
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.92)).tap()
        XCTAssertTrue(card.waitForNonExistence(timeout: 5), app.debugDescription)
        title.tap()
        XCTAssertTrue(card.waitForExistence(timeout: 5), app.debugDescription)
        any("calendar.overview.next", in: app).firstMatch.tap()
        XCTAssertTrue(any("calendar.overview.day.2026-10-14", in: app).firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(any("calendar.overview.title", in: app).firstMatch.label, "October")
        card.swipeLeft()
        XCTAssertTrue(any("calendar.overview.day.2026-11-25", in: app).firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        any("calendar.overview.previous", in: app).firstMatch.tap()
        let picked = any("calendar.overview.day.2026-10-14", in: app).firstMatch
        XCTAssertTrue(picked.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(waitForEvents(picked), "October read from the device's copy: \(picked.label)")
        attach(app.screenshot().pngRepresentation, name: "overview-october")
        picked.tap()
        XCTAssertTrue(card.waitForNonExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(waitForLabel(grid, prefix: "Wednesday, October 14").label.hasPrefix("Wednesday, October 14"), grid.label)
        XCTAssertTrue(any("calendar.event.physio-2026-10-14", in: app).waitForExistence(timeout: 30), app.debugDescription)
        // The same card in the dark.
        XCUIDevice.shared.appearance = .dark
        defer { XCUIDevice.shared.appearance = .light }
        title.tap()
        XCTAssertTrue(card.waitForExistence(timeout: 5), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        attach(app.screenshot().pngRepresentation, name: "overview-dark")
    }

    /// The polish tour: every view under the real tab with its floating nav (the seeded calendar), and the busy preview's
    /// interactive states (all-day row open, the overview card, an event's sheet, the new-event form), in light and dark,
    /// as PNGs in `PLAINPOST_SCREENSHOT_DIR`.
    func testCalendarPolishTour() {
        for dark in [false, true] {
            XCUIDevice.shared.appearance = dark ? .dark : .light
            let suffix = dark ? "dark" : "light"
            var app = launchCalendar()
            XCTAssertTrue(any("calendar.event.soon-a", in: app).waitForExistence(timeout: 15), app.debugDescription)
            RunLoop.current.run(until: Date().addingTimeInterval(1))
            saveScreenshot("tour-tab-agenda-\(suffix)", of: app)
            app.swipeUp(velocity: .fast); app.swipeUp(velocity: .fast); app.swipeUp(velocity: .fast)
            RunLoop.current.run(until: Date().addingTimeInterval(1.5))
            saveScreenshot("tour-tab-agenda-end-\(suffix)", of: app)
            for (mode, name) in [("Day", "day"), ("3 Days", "threeDay"), ("Week", "week"), ("Month", "month")] {
                chooseCalendarMode(mode, in: app)
                RunLoop.current.run(until: Date().addingTimeInterval(1.5))
                saveScreenshot("tour-tab-\(name)-\(suffix)", of: app)
                if name == "day" || name == "week" {
                    for _ in 0..<5 { any("calendar.pager", in: app).firstMatch.swipeUp(velocity: .fast) }
                    RunLoop.current.run(until: Date().addingTimeInterval(1.5))
                    saveScreenshot("tour-tab-\(name)-end-\(suffix)", of: app)
                }
            }
            any("calendar.title", in: app).firstMatch.tap()
            RunLoop.current.run(until: Date().addingTimeInterval(1.5))
            saveScreenshot("tour-tab-overview-\(suffix)", of: app)
            app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.85)).tap()
            openNewEventFromPlus(in: app)
            RunLoop.current.run(until: Date().addingTimeInterval(1))
            saveScreenshot("tour-form-\(suffix)", of: app)
            app.terminate()

            app = XCUIApplication()
            app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
            app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW"] = "busy"
            app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW_MODE"] = "week"
            app.launch()
            let toggle = any("calendar.allDay.toggle", in: app).firstMatch
            XCTAssertTrue(toggle.waitForExistence(timeout: 120), app.debugDescription)
            RunLoop.current.run(until: Date().addingTimeInterval(1))
            toggle.tap()
            RunLoop.current.run(until: Date().addingTimeInterval(1))
            saveScreenshot("tour-busy-week-allday-open-\(suffix)", of: app)
            any("calendar.title", in: app).firstMatch.tap()
            RunLoop.current.run(until: Date().addingTimeInterval(1.5))
            saveScreenshot("tour-busy-overview-\(suffix)", of: app)
            app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.92)).tap()
            chooseCalendarMode("Day", in: app)
            let physio = any("calendar.event.physio-2026-09-16", in: app).firstMatch
            XCTAssertTrue(physio.waitForExistence(timeout: 30), app.debugDescription)
            RunLoop.current.run(until: Date().addingTimeInterval(1))
            saveScreenshot("tour-busy-day-\(suffix)", of: app)
            any("calendar.allDay.toggle", in: app).firstMatch.tap()
            RunLoop.current.run(until: Date().addingTimeInterval(1))
            saveScreenshot("tour-busy-day-allday-open-\(suffix)", of: app)
            physio.tap()
            RunLoop.current.run(until: Date().addingTimeInterval(1.5))
            saveScreenshot("tour-busy-sheet-\(suffix)", of: app)
            app.terminate()
        }
        XCUIDevice.shared.appearance = .light
    }

    /// Whether an overview day's label counts some events within ten seconds.
    func waitForEvents(_ day: XCUIElement) -> Bool {
        let counted = NSPredicate(format: "label ENDSWITH ' events' AND NOT (label ENDSWITH 'no events')")
        return XCTWaiter().wait(for: [XCTNSPredicateExpectation(predicate: counted, object: day)], timeout: 10) == .completed
    }

    /// An event's details sheet (busy preview's Wednesday): a family calendar's event says no organizer or response
    /// it has no use for, a call has its Join, the notes fold behind More; in light and dark, kept as attachments
    /// (and as PNGs in `PLAINPOST_SCREENSHOT_DIR`, when set).
    func testCalendarEventDetailsSheet() {
        for dark in [false, true] {
            XCUIDevice.shared.appearance = dark ? .dark : .light
            let app = XCUIApplication()
            app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
            app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW"] = "busy"
            app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW_MODE"] = "day"
            app.launch()
            let suffix = dark ? "dark" : "light"
            let physio = any("calendar.event.physio-2026-09-16", in: app).firstMatch
            XCTAssertTrue(physio.waitForExistence(timeout: 120), app.debugDescription)
            physio.tap()
            let close = app.buttons["calendar.event.close"]
            XCTAssertTrue(close.waitForExistence(timeout: 10), app.debugDescription)
            RunLoop.current.run(until: Date().addingTimeInterval(1.5))
            XCTAssertFalse(app.staticTexts["No response status"].exists, "nothing to answer, nothing said")
            XCTAssertFalse(app.descendants(matching: .any).matching(NSPredicate(format: "label CONTAINS 'group.calendar.google.com'")).firstMatch.exists)
            XCTAssertTrue(app.buttons["calendar.popover.provider"].exists, app.debugDescription)
            saveScreenshot("ios-details-family-\(suffix)", of: app)
            close.tap()
            for id in ["sync-2026-09-16", "invite-2026-09-16"] {
                let event = any("calendar.event." + id, in: app).firstMatch
                XCTAssertTrue(event.waitForExistence(timeout: 10), app.debugDescription)
                event.tap()
                XCTAssertTrue(app.buttons["calendar.popover.join"].waitForExistence(timeout: 10), app.debugDescription)
                RunLoop.current.run(until: Date().addingTimeInterval(1.5))
                saveScreenshot("ios-details-\(id.prefix { $0 != "-" })-\(suffix)", of: app)
                if id.hasPrefix("sync") {
                    app.buttons["calendar.popover.notes.more"].tap()
                    RunLoop.current.run(until: Date().addingTimeInterval(1.5))
                    saveScreenshot("ios-details-sync-more-\(suffix)", of: app)
                }
                if id.hasPrefix("invite") {
                    // A Google invitation in the account's own calendar, its email never opened here: the address is
                    // said once, and it is answered from here.
                    XCTAssertEqual(any("calendar.popover.calendar", in: app).firstMatch.label, "Calendar: me@example.test")
                    let accept = app.buttons["calendar.popover.respond.accepted"]
                    XCTAssertTrue(accept.exists, app.debugDescription)
                    accept.tap()
                    expectation(for: NSPredicate(format: "value == 'Selected'"), evaluatedWith: accept)
                    waitForExpectations(timeout: 10)
                    RunLoop.current.run(until: Date().addingTimeInterval(1))
                    saveScreenshot("ios-details-invite-accepted-\(suffix)", of: app)
                }
                close.tap()
            }
            app.terminate()
        }
        XCUIDevice.shared.appearance = .light
    }

    func saveScreenshot(_ name: String, of app: XCUIApplication) {
        let png = app.screenshot().pngRepresentation
        attach(png, name: name)
        if let directory = ProcessInfo.processInfo.environment["PLAINPOST_SCREENSHOT_DIR"], !directory.isEmpty {
            try? png.write(to: URL(fileURLWithPath: directory).appendingPathComponent(name + ".png"))
        }
    }

    /// The element, once its label starts with `prefix` (or after ten seconds).
    @discardableResult
    func waitForLabel(_ element: XCUIElement, prefix: String) -> XCUIElement {
        let deadline = Date().addingTimeInterval(10)
        while Date() < deadline, !(element.exists && element.label.hasPrefix(prefix)) {
            RunLoop.current.run(until: Date().addingTimeInterval(0.2))
        }
        return element
    }

    func attach(_ png: Data, name: String) {
        let attachment = XCTAttachment(data: png, uniformTypeIdentifier: "public.png")
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
    }

    func testAgendaIsDefaultAndModeIsRemembered() {
        var app = launchCalendar()
        XCTAssertTrue(any("calendar.agenda", in: app).waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(any("calendar.event.soon-a", in: app).waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(any("calendar.event.soon-offsite", in: app).exists, "all-day events are listed too")
        XCTAssertFalse(row("Maria Chen", in: app).isHittable, "the list under Calendar can't be touched")
        chooseCalendarMode("Week", in: app)
        XCTAssertTrue(any("calendar.week.day.0", in: app).waitForExistence(timeout: 10), app.debugDescription)
        app.terminate()
        app = launchCalendar(fresh: false)
        XCTAssertTrue(any("calendar.week.day.0", in: app).waitForExistence(timeout: 15), "the week stays chosen: \(app.debugDescription)")
        // A tap on a column opens that day.
        any("calendar.week.day.2", in: app).tap()
        XCTAssertTrue(any("calendar.day.grid", in: app).waitForExistence(timeout: 10), app.debugDescription)
        let strip = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.strip.'")).allElementsBoundByIndex.sorted { $0.frame.minX < $1.frame.minX }
        XCTAssertEqual(strip.count, 7, app.debugDescription)
        XCTAssertTrue(strip[2].isSelected, "the third column's day is the one that opened")
    }

    /// Day, Week and Agenda on the seeded calendar, kept as attachments to compare by eye.
    func testCalendarViewsScreenshots() {
        let app = launchCalendar()
        XCTAssertTrue(any("calendar.event.soon-a", in: app).waitForExistence(timeout: 15), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        attachScreenshot("calendar-agenda", of: app)
        chooseCalendarMode("Week", in: app)
        XCTAssertTrue(any("calendar.week.day.0", in: app).waitForExistence(timeout: 10), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        attachScreenshot("calendar-week", of: app)
        chooseCalendarMode("Day", in: app)
        XCTAssertTrue(any("calendar.day.grid", in: app).waitForExistence(timeout: 10), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        attachScreenshot("calendar-day", of: app)
    }

    func attachScreenshot(_ name: String, of app: XCUIApplication) {
        let shot = XCTAttachment(screenshot: app.screenshot())
        shot.name = name
        shot.lifetime = .keepAlways
        add(shot)
    }

    /// Without a membership the fixture's Direct accounts have their own calendar (P7-u2): Calendar asks to connect it,
    /// never for Plainpost Sync (that only with no account at all, `CalendarAccessRouteTests.testNone`).
    func testADirectDeviceAsksToConnectItsCalendar() {
        let app = launchCalendar(nil)
        XCTAssertTrue(app.staticTexts["Connect a calendar"].waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(any("calendar.access.connect", in: app).exists, app.debugDescription)
        XCTAssertFalse(app.staticTexts["Calendar needs Plainpost Sync"].exists, app.debugDescription)
        XCTAssertFalse(any("calendar.agenda", in: app).exists)
        // Mail is as it was.
        navItem("mail", in: app).tap()
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5), app.debugDescription)
    }

    /// A Direct Google account (P7-g2; SPEC-H 8.1: its own calendar-only sign-in): Calendar asks "Connect Google Calendar", which
    /// opens Settings › Calendars and asks Google (a fake consent here); the calendar connects on the account's grant.
    func testAGoogleDirectAccountAllowsCalendarAccess() {
        let app = launchCalendar("google-direct")
        let allow = any("calendar.access.allowCalendarAccess", in: app).firstMatch
        XCTAssertTrue(allow.waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Connect Google Calendar"].exists, app.debugDescription)
        XCTAssertFalse(app.staticTexts["Calendar needs Plainpost Sync"].exists, app.debugDescription)
        allow.tap()
        XCTAssertTrue(any("calendar.settings", in: app).waitForExistence(timeout: 10), app.debugDescription)
        let message = any("calendar.direct.google.message", in: app).firstMatch
        XCTAssertTrue(message.waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(message.label.contains("Google Calendar connected"), message.label)
        XCTAssertTrue(any("calendar.account.google-2", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(any("calendar.direct.google.allow.seeded-calendar-google", in: app).exists, "nothing left to allow")
        XCTAssertFalse(any("calendar.account.google-attempt-1", in: app).exists, "the refused attempt doesn't stay")
    }

    /// Calendar unticked on Google's screen: the calendar stays waiting for access, and says how to finish.
    func testAGoogleConsentWithoutCalendarStaysWaiting() {
        let app = launchCalendar("google-direct", extra: ["PLAINPOST_UI_TEST_GOOGLE_CONSENT": "partial"])
        let allow = any("calendar.access.allowCalendarAccess", in: app).firstMatch
        XCTAssertTrue(allow.waitForExistence(timeout: 15), app.debugDescription)
        allow.tap()
        let message = any("calendar.direct.google.message", in: app).firstMatch
        XCTAssertTrue(message.waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(message.label.contains("tick both calendar permissions"), message.label)
        XCTAssertTrue(any("calendar.direct.google.allow.seeded-calendar-google", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(any("calendar.account.google-attempt-1", in: app).exists, app.debugDescription)
        XCTAssertFalse(any("calendar.account.google-attempt-2", in: app).exists, app.debugDescription)
    }

    func testConnectingStateOffersRetry() {
        let app = launchCalendar("connecting")
        XCTAssertTrue(app.staticTexts["Plainpost Sync is still connecting."].waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(any("calendar.access.retry", in: app).exists, app.debugDescription)
    }

    func testEventSheetRespondsToInvitation() {
        let app = launchCalendar()
        let event = any("calendar.event.soon-invited", in: app)
        XCTAssertTrue(event.waitForExistence(timeout: 15), app.debugDescription)
        event.tap()
        let accept = app.buttons["calendar.popover.respond.accepted"]
        XCTAssertTrue(accept.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["calendar.popover.join"].exists, "the meeting link shows too")
        accept.tap()
        expectation(for: NSPredicate(format: "value == 'Selected'"), evaluatedWith: accept)
        waitForExpectations(timeout: 10)
    }

    func testCalendarShowsTheAccountBanner() {
        let app = launchCalendar(extra: ["PLAINPOST_UI_TEST_BANNER": "1"])
        XCTAssertTrue(any("calendar.agenda", in: app).waitForExistence(timeout: 15), app.debugDescription)
        // The hidden list carries the same line; the one on Calendar is the one that can be touched.
        let banners = app.descendants(matching: .any).matching(identifier: "mail-account.test-banner").allElementsBoundByIndex
        XCTAssertTrue(banners.contains { $0.isHittable }, "the banner shows over Calendar: \(app.debugDescription)")
    }

    func openNewEventFromPlus(in app: XCUIApplication) {
        let plus = any("calendar.newEvent", in: app).firstMatch
        XCTAssertTrue(plus.waitForExistence(timeout: 15), app.debugDescription)
        plus.tap()
        XCTAssertTrue(any("calendar.create.form", in: app).waitForExistence(timeout: 10), app.debugDescription)
    }

    func testSlotTapOpensFormAtThatTime() {
        let app = launchCalendar()
        chooseCalendarMode("Day", in: app)
        // The next day: a swipe on the hours.
        XCTAssertTrue(any("calendar.day.grid", in: app).firstMatch.waitForExistence(timeout: 10), app.debugDescription)
        any("calendar.pager", in: app).firstMatch.swipeLeft()
        // 13:00 is free on every day of the seeded calendar; 14:00 isn't on a Thursday (its
        // Design review), and a tap there opens the event instead.
        let slot = any("calendar.slot.13:00", in: app).firstMatch
        XCTAssertTrue(slot.waitForExistence(timeout: 10), app.debugDescription)
        // It may be below the fold: the grid scrolls to the morning.
        var tries = 0
        while !slot.isHittable, tries < 6 { any("calendar.pager", in: app).firstMatch.swipeUp(velocity: .slow); tries += 1 }
        slot.tap()
        XCTAssertTrue(any("calendar.create.form", in: app).waitForExistence(timeout: 10), app.debugDescription)
        let start = any("calendar.create.startTime", in: app).firstMatch
        XCTAssertTrue(start.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.staticTexts["calendar.create.summary"].label.contains("13:00"), app.debugDescription)
        XCTAssertTrue(app.staticTexts["calendar.create.summary"].label.contains("13:30"), "thirty minutes: \(app.debugDescription)")
    }

    /// A day opens on the morning, not at midnight.
    func testDayGridOpensOnTheMorning() {
        let app = launchCalendar()
        chooseCalendarMode("Day", in: app)
        XCTAssertTrue(any("calendar.day.grid", in: app).firstMatch.waitForExistence(timeout: 10), app.debugDescription)
        any("calendar.pager", in: app).firstMatch.swipeLeft()
        let slot = any("calendar.slot.15:00", in: app).firstMatch
        XCTAssertTrue(slot.waitForExistence(timeout: 10), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        // Where in the day it sits follows today's (it opens on the morning or near now), so any daytime hour will do.
        let daytime = (8...22).contains { hour in
            any(String(format: "calendar.slot.%02d:00", hour), in: app).firstMatch.isHittable
        }
        XCTAssertTrue(daytime, app.debugDescription)
        XCTAssertFalse(any("calendar.slot.02:00", in: app).firstMatch.isHittable, "scrolled past the night")
    }

    func testFormCantDismissWhenDirty() {
        let app = launchCalendar()
        openNewEventFromPlus(in: app)
        let title = any("calendar.create.title", in: app).firstMatch
        title.tap()
        title.typeText("Budget review")
        // A swipe down leaves it where it is.
        app.navigationBars.firstMatch.swipeDown(velocity: .fast)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(any("calendar.create.title", in: app).firstMatch.exists, "the form stays: \(app.debugDescription)")
        // Cancel asks.
        app.buttons["calendar.create.cancel"].tap()
        XCTAssertTrue(app.buttons["Discard"].waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["Keep Editing"].tap()
        XCTAssertEqual(any("calendar.create.title", in: app).firstMatch.value as? String, "Budget review")
        app.buttons["calendar.create.cancel"].tap()
        app.buttons["Discard"].tap()
        XCTAssertTrue(any("calendar.newEvent", in: app).firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(any("calendar.create.form", in: app).exists)
    }

    func testSavingAnEventShowsItAndKeepsGoingThroughTheBackground() {
        let app = launchCalendar()
        openNewEventFromPlus(in: app)
        let title = any("calendar.create.title", in: app).firstMatch
        title.tap()
        title.typeText("Budget review")
        app.buttons["calendar.create.save"].tap()
        // The phone goes away straight after Save.
        XCUIDevice.shared.press(.home)
        RunLoop.current.run(until: Date().addingTimeInterval(2))
        app.activate()
        // A save that went says nothing: the event shows in the week, past its dashed pending block.
        let saved = app.descendants(matching: .any).matching(
            NSPredicate(format: "identifier BEGINSWITH %@ AND label CONTAINS %@", "calendar.event.", "Budget review")
        ).firstMatch
        XCTAssertTrue(saved.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertFalse(app.staticTexts["Event not saved"].exists, "never says so for a save that went")
        XCTAssertFalse(any("calendar.toast", in: app).exists, "a plain success is no toast")
    }

    func testNewEventFromConversationPrefillsGuestsAndSubject() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_CALENDAR": "seeded", "PLAINPOST_UI_TEST_CALENDAR_FRESH": "1"])
        openMaria(in: app)
        app.buttons["conversation.toolbar.more"].tap()
        let item = app.buttons["conversation.more.newEvent"]
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
        XCTAssertTrue(any("calendar.create.form", in: app).waitForExistence(timeout: 10), app.debugDescription)
        let title = any("calendar.create.title", in: app).firstMatch
        XCTAssertEqual(title.value as? String, "Quarterly planning — draft agenda", app.debugDescription)
        XCTAssertTrue(any("calendar.create.emailChip", in: app).exists, app.debugDescription)
        // A kit chip (ChipTokenField, cd6c29d68) is a container carrying the address as its
        // value, holding its name button and Remove.
        let chip = app.descendants(matching: .any).matching(NSPredicate(format: "value CONTAINS[c] 'maria.chen@northwind.example'")).firstMatch
        XCTAssertTrue(chip.exists, "Maria is a guest: \(app.debugDescription)")
        let name = chip.buttons.firstMatch
        XCTAssertTrue(name.label.hasPrefix("Maria"), "by name: \(chip.debugDescription)")
    }

    func testNotificationTapLeavesTheFormAndOpensTheMessageBehindIt() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_CALENDAR"] = "seeded"
        app.launchEnvironment["PLAINPOST_UI_TEST_CALENDAR_FRESH"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "gm2.00000000000000000000000000000000000000a2"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_DELAY_S"] = "20"
        app.launch()
        let calendar = navItem("calendar", in: app)
        XCTAssertTrue(calendar.waitForExistence(timeout: 15), app.debugDescription)
        calendar.tap()
        openNewEventFromPlus(in: app)
        let title = any("calendar.create.title", in: app).firstMatch
        title.tap()
        title.typeText("Budget review")
        // The tap lands while the form is up.
        let conversation = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(conversation.waitForExistence(timeout: 40), "the message opens behind the form: \(app.debugDescription)")
        XCTAssertEqual(any("calendar.create.title", in: app).firstMatch.value as? String, "Budget review", "what was typed stays")
        XCTAssertTrue(any("calendar.create.openedBehind", in: app).waitForExistence(timeout: 3), "and the form says what happened: \(app.debugDescription)")
        app.buttons["calendar.create.cancel"].tap()
        app.buttons["Discard"].tap()
        XCTAssertFalse(any("calendar.create.form", in: app).waitForExistence(timeout: 2))
        XCTAssertTrue(conversation.isHittable, "closing the form shows the message: \(app.debugDescription)")
    }

    /// At accessibility sizes the bars are as tall as ever and the rows are not: the end of a list
    /// still clears the nav.
    func testBottomNavClearsTheLastRowAtAccessibilitySizes() throws {
        let ax3 = ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXL"]
        let app = launchRealistic(arguments: ax3, environment: ["PLAINPOST_UI_TEST_CALENDAR": "seeded", "PLAINPOST_UI_TEST_CALENDAR_FRESH": "1"])
        let nav = navItem("mail", in: app)
        XCTAssertTrue(nav.waitForExistence(timeout: 10), app.debugDescription)
        // Where the bars rest: scrolling down tucks them away, and they come back to the same place.
        let bars = app.descendants(matching: .any).matching(NSPredicate(format: "identifier == 'mailbox.split-pill' OR identifier BEGINSWITH 'mail.nav.'")).allElementsBoundByIndex
        let top = bars.map(\.frame.minY).min() ?? nav.frame.minY
        let list = app.collectionViews.firstMatch
        for _ in 0..<14 { list.swipeUp(velocity: .fast) }
        RunLoop.current.run(until: Date().addingTimeInterval(1.5))
        let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.row.'")).allElementsBoundByIndex
        let last = rows.filter { !$0.frame.isEmpty && $0.frame.minY < app.frame.maxY }.max { $0.frame.maxY < $1.frame.maxY }
        XCTAssertLessThanOrEqual(try XCTUnwrap(last).frame.maxY, top + 0.5, "the last row ends above the bars: \(app.debugDescription)")

        list.swipeDown()
        XCTAssertTrue(waitUntil(timeout: 5) { nav.isHittable && nav.frame.maxY <= app.frame.maxY }, "scrolling up brings the nav back: \(app.debugDescription)")
        nav.tap()
        navItem("calendar", in: app).tap()
        XCTAssertTrue(any("calendar.event.soon-a", in: app).waitForExistence(timeout: 15), app.debugDescription)
        for _ in 0..<14 { any("calendar.agenda", in: app).firstMatch.swipeUp(velocity: .fast) }
        RunLoop.current.run(until: Date().addingTimeInterval(1.5))
        let events = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.event.'")).allElementsBoundByIndex
        let lastEvent = events.filter { !$0.frame.isEmpty && $0.frame.minY < app.frame.maxY }.max { $0.frame.maxY < $1.frame.maxY }
        XCTAssertLessThanOrEqual(try XCTUnwrap(lastEvent).frame.maxY, navItem("calendar", in: app).frame.minY + 0.5, "the last event ends above the nav: \(app.debugDescription)")
    }

    func testSparseAgendaKeepsPagingAndOffersMore() {
        let app = launchCalendar()
        XCTAssertTrue(any("calendar.event.soon-a", in: app).waitForExistence(timeout: 15), app.debugDescription)
        let far = any("calendar.event.soon-far", in: app)
        for _ in 0..<12 where !far.exists {
            any("calendar.agenda", in: app).firstMatch.swipeUp(velocity: .fast)
            RunLoop.current.run(until: Date().addingTimeInterval(0.5))
        }
        XCTAssertTrue(far.exists, "seventy-five days out, past two empty pages: \(app.debugDescription)")
        XCTAssertTrue(any("calendar.agenda.more", in: app).exists, "and more can be asked for: \(app.debugDescription)")
    }

    /// Scrolling down the agenda reads the next days by itself, page after page (busy preview, the first page ends
    /// 16 October): three pages further on, "Show more" never tapped.
    func testAgendaReadsTheNextDaysWhileScrollingDown() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW"] = "busy"
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW_MODE"] = "agenda"
        app.launch()
        let list = any("calendar.agenda", in: app).firstMatch
        XCTAssertTrue(any("calendar.agenda.day.2026-09-16", in: app).firstMatch.waitForExistence(timeout: 120), app.debugDescription)
        // Into December: past the first page's end and two more pages, read as the list nears its end.
        let december = any("calendar.agenda.day.2026-12-20", in: app).firstMatch
        for _ in 0..<160 where !december.exists {
            list.swipeUp(velocity: .fast)
        }
        XCTAssertTrue(december.exists, "three pages read by scrolling alone: \(app.debugDescription)")
        attachScreenshot("calendar-agenda-december", of: app)
    }

    /// The zone over the hours opens the time zone picker: the device's zone on top, a search, and a zone picked moves
    /// the week into it (its label says so); the device's zone comes back from the same picker.
    func testTheZoneLabelPicksTheCalendarsTimeZone() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW"] = "busy"
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW_MODE"] = "week"
        app.launch()
        let label = any("calendar.timezone.button", in: app).firstMatch
        XCTAssertTrue(label.waitForExistence(timeout: 120), app.debugDescription)
        XCTAssertTrue(any("calendar.event.physio-2026-09-14", in: app).waitForExistence(timeout: 30), app.debugDescription)
        let before = label.label
        label.tap()
        let picker = any("calendar.timezone.picker", in: app).firstMatch
        XCTAssertTrue(picker.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(any("calendar.timezone.device", in: app).firstMatch.exists, "the device's zone on top")
        // The preview's zone, picked lately: among the recent ones, or the device's own on top.
        XCTAssertTrue(any("calendar.timezone.option.Europe/Zurich", in: app).firstMatch.exists || TimeZone.current.identifier == "Europe/Zurich", app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(0.8))
        attachScreenshot("calendar-timezone-picker", of: app)
        let search = app.searchFields.firstMatch
        XCTAssertTrue(search.waitForExistence(timeout: 5), app.debugDescription)
        search.tap()
        search.typeText("Tokyo")
        let tokyo = any("calendar.timezone.option.Asia/Tokyo", in: app).firstMatch
        XCTAssertTrue(tokyo.waitForExistence(timeout: 5), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(0.5))
        attachScreenshot("calendar-timezone-search", of: app)
        tokyo.tap()
        XCTAssertTrue(waitUntil(timeout: 10) { !picker.exists }, "picking one closes the picker")
        XCTAssertTrue(waitUntil(timeout: 10) { label.label != before && label.label.contains("Japan") }, "the label names the zone picked: \(label.label)")
        // 16:00 in Zürich is 23:00 in Tokyo: the physiotherapy is still on Monday 14, later in the day.
        XCTAssertTrue(any("calendar.event.physio-2026-09-14", in: app).waitForExistence(timeout: 30), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        attachScreenshot("calendar-week-tokyo", of: app)
        label.tap()
        XCTAssertTrue(picker.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(any("calendar.timezone.option.Asia/Tokyo", in: app).firstMatch.exists, "Tokyo, picked lately")
        any("calendar.timezone.device", in: app).firstMatch.tap()
        XCTAssertTrue(waitUntil(timeout: 10) { !picker.exists && !label.label.contains("Japan") }, "the device's zone again: \(label.label)")
    }

    /// The agenda reads back as well as ahead (busy preview, now 16 September): it opens on today with the month
    /// before already above it, scrolling up reaches it and reads further back, and nothing in view moves as those
    /// days arrive. Today brings today back to the top.
    func testAgendaScrollsBackIntoEarlierDaysWithoutJumping() throws {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW"] = "busy"
        app.launchEnvironment["PLAINPOST_CALENDAR_PREVIEW_MODE"] = "agenda"
        app.launch()
        let list = any("calendar.agenda", in: app).firstMatch
        let today = any("calendar.agenda.day.2026-09-16", in: app).firstMatch
        XCTAssertTrue(today.waitForExistence(timeout: 120), app.debugDescription)
        // The month before reads at once, above today.
        RunLoop.current.run(until: Date().addingTimeInterval(3))
        let top = today.frame.minY
        XCTAssertLessThan(top - list.frame.minY, 120, "today opens on top: \(today.frame) in \(list.frame)")
        XCTAssertFalse(any("calendar.agenda.earlier", in: app).firstMatch.isHittable, "with days read above it")
        attachScreenshot("calendar-agenda-opens-on-today", of: app)

        list.swipeDown(velocity: .slow)
        // The swipe settles in its own time on a busy simulator: wait for it rather than look once.
        let yesterday = any("calendar.agenda.day.2026-09-15", in: app).firstMatch
        let settled = expectation(for: NSPredicate(format: "isHittable == true"), evaluatedWith: yesterday)
        wait(for: [settled], timeout: 10)
        XCTAssertTrue(yesterday.isHittable, "yesterday, above it: \(app.debugDescription)")
        attachScreenshot("calendar-agenda-yesterday", of: app)

        // Up to the month's first day, read before the list opened.
        let first = any("calendar.agenda.day.2026-08-17", in: app).firstMatch
        // Not fast: a fling past it would read back further and further, as it should.
        let lateAugust = app.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.agenda.day.2026-08-2'")).firstMatch
        for _ in 0..<30 where !lateAugust.exists && !first.exists { list.swipeDown() }
        for _ in 0..<30 where !(first.exists && first.isHittable) { list.swipeDown(velocity: .slow) }
        XCTAssertTrue(first.isHittable, "the first day read back: \(app.debugDescription)")
        // Near the top the days before read; they come in above without moving it.
        let before = first.frame
        RunLoop.current.run(until: Date().addingTimeInterval(3))
        XCTAssertTrue(first.isHittable, "17 August stays in view as the month before is read above it: \(app.debugDescription)")
        XCTAssertEqual(first.frame.minY, before.minY, accuracy: 2, "and where it was")
        attachScreenshot("calendar-agenda-read-back", of: app)
        list.swipeDown(velocity: .slow)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(any("calendar.agenda.day.2026-08-14", in: app).firstMatch.waitForExistence(timeout: 5), "the days before above it: \(app.debugDescription)")

        // On up, two more months read on the way: the days in view go back a few at a swipe and never leap a
        // page, as they would if a read above moved the list.
        let headers = app.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH 'calendar.agenda.day.'"))
        let format = DateFormatter()
        format.locale = Locale(identifier: "en_US_POSIX"); format.timeZone = TimeZone(identifier: "UTC"); format.dateFormat = "yyyy-MM-dd"
        func topDay() -> Date? {
            headers.allElementsBoundByIndex
                .filter { $0.frame.maxY > list.frame.minY + 100 && $0.frame.minY < list.frame.maxY }
                .compactMap { format.date(from: String($0.identifier.dropFirst("calendar.agenda.day.".count))) }
                .min()
        }
        let goal = try XCTUnwrap(format.date(from: "2026-06-15"))
        var shown = try XCTUnwrap(topDay())
        for _ in 0..<80 where shown > goal {
            list.swipeDown(velocity: .slow)
            let next = try XCTUnwrap(topDay(), app.debugDescription)
            XCTAssertLessThan(shown.timeIntervalSince(next), 10 * 86_400, "from \(shown) to \(next) in a swipe: \(app.debugDescription)")
            shown = next
        }
        XCTAssertLessThanOrEqual(shown, goal, "back into June")
        attachScreenshot("calendar-agenda-read-back-again", of: app)

        any("calendar.today", in: app).firstMatch.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { today.exists && abs(today.frame.minY - top) < 2 }, "Today brings today back on top: \(today.frame)")
    }

    func testNotificationTapClosesTheEventSheetAndOpensTheMessage() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_CALENDAR"] = "seeded"
        app.launchEnvironment["PLAINPOST_UI_TEST_CALENDAR_FRESH"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "gm2.00000000000000000000000000000000000000a2"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_DELAY_S"] = "18"
        app.launch()
        let calendar = navItem("calendar", in: app)
        XCTAssertTrue(calendar.waitForExistence(timeout: 15), app.debugDescription)
        calendar.tap()
        let event = any("calendar.event.soon-a", in: app)
        XCTAssertTrue(event.waitForExistence(timeout: 15), app.debugDescription)
        event.tap()
        XCTAssertTrue(app.buttons["calendar.event.close"].waitForExistence(timeout: 5), app.debugDescription)
        let conversation = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(conversation.waitForExistence(timeout: 40), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1.5))
        XCTAssertFalse(app.buttons["calendar.event.close"].exists, "the sheet went with Calendar: \(app.debugDescription)")
        XCTAssertTrue(conversation.isHittable, app.debugDescription)
    }

    func testCalendarSettingsComeUpOnAColdStart() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_CALENDAR": "seeded"])
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.calendars"]
        for _ in 0..<4 where !section.exists || !section.isHittable { app.collectionViews.firstMatch.swipeUp() }
        section.tap()
        XCTAssertTrue(any("calendar.settings", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.staticTexts["Calendar unavailable"].exists, app.debugDescription)
    }

    /// Settings › Calendars as a settings page: accounts first (or an empty state), Add Account
    /// with Google and the CalDAV form, and a failed setup that says why. With
    /// `PLAINPOST_CALENDAR_SHOTS` set (as `TEST_RUNNER_PLAINPOST_CALENDAR_SHOTS`), each state is
    /// saved there as a PNG.
    func testCalendarSettingsPageStates() throws {
        func openCalendars(_ scenario: String) -> XCUIApplication {
            let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_CALENDAR": scenario])
            tapDrawerRow("settings", in: app)
            let section = app.buttons["settings.section.calendars"]
            for _ in 0..<4 where !section.exists || !section.isHittable { app.collectionViews.firstMatch.swipeUp() }
            section.tap()
            XCTAssertTrue(any("calendar.settings", in: app).waitForExistence(timeout: 10), app.debugDescription)
            return app
        }
        func shot(_ name: String) {
            guard let folder = ProcessInfo.processInfo.environment["PLAINPOST_CALENDAR_SHOTS"] else { return }
            try? FileManager.default.createDirectory(atPath: folder, withIntermediateDirectories: true)
            try? XCUIScreen.main.screenshot().pngRepresentation.write(to: URL(fileURLWithPath: folder).appendingPathComponent(name + ".png"))
        }

        var app = openCalendars("settings-empty")
        XCTAssertTrue(any("calendar.accounts.empty", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(any("calendar.google.connect", in: app).exists, app.debugDescription)
        shot("1-empty")

        any("calendar.caldav.add", in: app).firstMatch.tap()
        let server = any("calendar.caldav.server", in: app).firstMatch
        XCTAssertTrue(server.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(any("calendar.caldav.mailbox", in: app).exists, "one mailbox needs no choice")
        XCTAssertFalse(any("calendar.caldav.noMail", in: app).exists, app.debugDescription)
        shot("2-caldav-form")
        server.tap(); server.typeText("dav.example.test")
        let user = any("calendar.caldav.username", in: app).firstMatch
        user.tap(); user.typeText("sam")
        let password = any("calendar.caldav.password", in: app).firstMatch
        password.tap(); password.typeText("wrong")
        let email = any("calendar.caldav.email", in: app).firstMatch
        email.tap(); email.typeText("sam@home.example")
        let connect = any("calendar.caldav.connect", in: app).firstMatch
        XCTAssertTrue(connect.isEnabled, app.debugDescription)
        connect.tap()
        let error = any("calendar.setup.error", in: app).firstMatch
        XCTAssertTrue(error.waitForExistence(timeout: 10), app.debugDescription)
        shot("3-caldav-error")
        XCTAssertTrue(error.label.contains("user name and password"), error.label)
        app.terminate()

        app = openCalendars("settings-connected")
        let account = any("calendar.account.google", in: app).firstMatch
        XCTAssertTrue(account.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(any("calendar.account.caldav", in: app).exists, app.debugDescription)
        shot("4-connected")
        account.tap()
        XCTAssertTrue(any("calendar.account.remove", in: app).waitForExistence(timeout: 10), app.debugDescription)
        shot("5-account")
    }

    /// A Direct account without Plainpost Sync has a calendar of its own (P7-u2): New Event asks to connect it,
    /// never for Plainpost Sync.
    /// A Direct account's own calendar (P7-u2, decision 5): its CalDAV form asks only its server, user name and
    /// password (never prefilled, never the mail's), no invitation address or mailbox, and no Google of the Node's.
    func testDirectCalDAVFormAsksOnlyItsOwnSignIn() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_CALENDAR": "settings-direct"])
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.calendars"]
        for _ in 0..<4 where !section.exists || !section.isHittable { app.collectionViews.firstMatch.swipeUp() }
        section.tap()
        XCTAssertTrue(any("calendar.settings", in: app).waitForExistence(timeout: 10), app.debugDescription)
        let add = any("calendar.direct.caldav.add.seeded-calendar-direct", in: app).firstMatch
        XCTAssertTrue(add.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(any("calendar.google.connect", in: app).exists, "Google on a Direct account is Connect Google Calendar (SPEC-H 8.1)")
        XCTAssertFalse(any("calendar.caldav.add", in: app).exists, "no Node to add a calendar to")
        add.tap()
        let server = any("calendar.caldav.server", in: app).firstMatch
        XCTAssertTrue(server.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(any("calendar.caldav.email", in: app).exists, "invitations go out as the account")
        XCTAssertFalse(any("calendar.caldav.mailbox", in: app).exists, app.debugDescription)
        XCTAssertFalse(any("calendar.caldav.noMail", in: app).exists, app.debugDescription)
        let password = any("calendar.caldav.password", in: app).firstMatch
        XCTAssertTrue(password.exists, app.debugDescription)
        let typed = (password.value as? String) ?? ""
        XCTAssertTrue(typed.isEmpty || typed == "Required", "the password starts empty: \(typed)")
        let connect = any("calendar.caldav.connect", in: app).firstMatch
        XCTAssertFalse(connect.isEnabled, app.debugDescription)
        server.tap(); server.typeText("dav.example.test")
        let user = any("calendar.caldav.username", in: app).firstMatch
        user.tap(); user.typeText("sam")
        password.tap(); password.typeText("calendar-only")
        XCTAssertTrue(connect.isEnabled, "server, user name and password are enough: \(app.debugDescription)")
        connect.tap()
        let error = any("calendar.setup.error", in: app).firstMatch
        XCTAssertTrue(error.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertFalse(error.label.contains("Plainpost Sync"), error.label)
    }

    func testNewEventWithoutSyncOpensTheSharedSheet() {
        let app = launchRealistic()
        openMaria(in: app)
        app.buttons["conversation.toolbar.more"].tap()
        let item = app.buttons["conversation.more.newEvent"]
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
        XCTAssertTrue(app.staticTexts["Connect a calendar"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.staticTexts["Calendar needs Plainpost Sync"].exists, app.debugDescription)
        XCTAssertTrue(app.buttons["calendar.access.connect"].exists, app.debugDescription)
        XCTAssertFalse(any("calendar.create.form", in: app).exists)
        app.buttons["calendar.access.notNow"].tap()
        XCTAssertTrue(app.buttons["conversation.toolbar.more"].waitForExistence(timeout: 5), "still in the conversation")
    }

    func testOpenEmailSwitchesToMail() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_CALENDAR": "seeded", "PLAINPOST_UI_TEST_CALENDAR_FRESH": "1"])
        openMaria(in: app)
        app.buttons["conversation.toolbar.more"].tap()
        let item = app.buttons["conversation.more.newEvent"]
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
        XCTAssertTrue(any("calendar.create.form", in: app).waitForExistence(timeout: 10), app.debugDescription)
        app.buttons["calendar.create.save"].tap()
        // The toast's Open shows the event in Calendar.
        let open = app.buttons["calendar.toast.action"]
        XCTAssertTrue(open.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Event created"].waitForExistence(timeout: 20) || app.staticTexts["Event created · sending invitations"].exists, app.debugDescription)
        open.tap()
        let email = app.buttons["calendar.popover.openEmail"]
        XCTAssertTrue(email.waitForExistence(timeout: 15), app.debugDescription)
        email.tap()
        XCTAssertTrue(app.buttons["conversation.toolbar.more"].waitForExistence(timeout: 10), "back in Mail, on the conversation: \(app.debugDescription)")
        XCTAssertFalse(any("calendar.popover.openEmail", in: app).exists)
    }

    // MARK: Onboarding

    /// A device with no accounts, on a clean slate unless told to keep where it was.
    func launchFresh(keep: Bool = false, environment: [String: String] = [:]) -> XCUIApplication {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_LOCAL_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        if keep { app.launchEnvironment["PLAINPOST_UI_TEST_ONBOARDING_KEEP"] = "1" }
        for (key, value) in environment { app.launchEnvironment[key] = value }
        app.launch()
        return app
    }

    func enterEmail(_ address: String, in app: XCUIApplication) {
        any("onboarding.welcome.start", in: app).firstMatch.tap()
        let other = app.buttons["setup.provider.other"]
        XCTAssertTrue(other.waitForExistence(timeout: 10), app.debugDescription)
        other.tap()
        let email = app.textFields["setup.email"]
        XCTAssertTrue(email.waitForExistence(timeout: 10), app.debugDescription)
        email.tap()
        email.typeText(address)
        app.buttons["setup.continue"].tap()
    }

    func testFreshInstallStartsAtWelcome() {
        let app = launchFresh()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertFalse(navItem("mail", in: app).isHittable, "the cover is over the mail")
    }

    /// The email-first setup's lookup through the phone's Go core against the real DNS and ISPDB (opt-in:
    /// `TEST_RUNNER_PLAINPOST_LIVE_DETECTION=1`): an olhapi.com address lands on Purelymail by its MX, a gmail.com
    /// one on Google. Each prints what it found (a screenshot taken from the test hangs on the simulator).
    func testLiveDetectionFillsTheProvider() throws {
        try XCTSkipUnless(ProcessInfo.processInfo.environment["PLAINPOST_LIVE_DETECTION"] == "1", "set PLAINPOST_LIVE_DETECTION=1 to ask the real DNS")
        let app = launchFresh()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60), "no welcome")
        enterEmail("someone@olhapi.com", in: app)
        let servers = app.staticTexts["setup.discoveredServers"]
        XCTAssertTrue(servers.waitForExistence(timeout: 20), "no discovered servers")
        XCTAssertTrue(servers.label.contains("imap.purelymail.com"), servers.label)
        print("live detection, olhapi.com: \(servers.label)")

        any("setup.useDifferentEmail", in: app).firstMatch.tap()
        let email = app.textFields["setup.email"]
        XCTAssertTrue(email.waitForExistence(timeout: 10), "no address field")
        email.tap()
        // The field keeps the last address.
        email.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: 30) + "someone@gmail.com")
        app.buttons["setup.continue"].tap()
        // The Google route: Google's app-password guide (SPEC-H §8.1).
        let appPassword = any("setup.appPassword", in: app).firstMatch
        if !appPassword.waitForExistence(timeout: 20) {
            let seen = (app.buttons.allElementsBoundByIndex + app.staticTexts.allElementsBoundByIndex + app.textFields.allElementsBoundByIndex)
                .map { "\($0.identifier)=\($0.label)" }
            XCTFail("no Google app-password route: \(seen)")
        }
        print("live detection, gmail.com: \(appPassword.label)")
    }

    func testExistingInstallNeverSeesOnboarding() {
        let app = launchRealistic()
        XCTAssertFalse(any("onboarding.welcome.start", in: app).exists)
        XCTAssertFalse(any("setup.email", in: app).exists)
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5), app.debugDescription)
    }

    func testCoverCantBeSwipedAway() {
        let app = launchFresh()
        let start = any("onboarding.welcome.start", in: app)
        XCTAssertTrue(start.waitForExistence(timeout: 60), app.debugDescription)
        app.swipeDown(velocity: .fast)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(start.isHittable, app.debugDescription)
    }

    func testRelaunchResumesAtSavedStep() {
        var app = launchFresh()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60), app.debugDescription)
        any("onboarding.welcome.start", in: app).firstMatch.tap()
        XCTAssertTrue(app.buttons["setup.provider.google"].waitForExistence(timeout: 10), app.debugDescription)
        app.terminate()
        app = launchFresh(keep: true)
        XCTAssertTrue(app.buttons["setup.provider.google"].waitForExistence(timeout: 60), "back on Add your email: \(app.debugDescription)")
        XCTAssertFalse(any("onboarding.welcome.start", in: app).exists)
    }

    /// Gmail mail connects with a Google app password (SPEC-H §8.1): no Google sign-in for mail.
    func testGmailAddressRoutesToGooglesAppPassword() {
        let app = launchFresh()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60), app.debugDescription)
        enterEmail("someone@gmail.com", in: app)
        XCTAssertTrue(any("setup.appPassword", in: app).firstMatch.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertFalse(app.buttons["setup.google"].exists, "Gmail mail doesn't sign in with Google")
    }

    func testProviderPickerLeadsToGoogleAddressStep() {
        let app = launchFresh()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60), app.debugDescription)
        any("onboarding.welcome.start", in: app).firstMatch.tap()
        let google = app.buttons["setup.provider.google"]
        XCTAssertTrue(google.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["setup.provider.microsoft"].exists && app.buttons["setup.provider.other"].exists)
        XCTAssertFalse(app.textFields["setup.email"].exists, "the picker comes before the address")
        google.tap()
        XCTAssertTrue(app.textFields["setup.email"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(app.buttons["setup.continue"].label, "Continue", "Gmail continues to its app-password guide")
        // One way back: the onboarding header's Back returns to the provider list.
        XCTAssertFalse(app.buttons["setup.allProviders"].exists, "no second Back under onboarding's")
        app.buttons["onboarding.back"].tap()
        XCTAssertTrue(google.waitForExistence(timeout: 10), app.debugDescription)
        app.buttons["onboarding.back"].tap()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 10), "the list's Back is Welcome: \(app.debugDescription)")
    }

    func testUnknownDomainFallsToServerSettings() {
        let app = launchFresh()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60), app.debugDescription)
        enterEmail("reader@unknown-domain.invalid", in: app)
        XCTAssertTrue(any("setup.serverSettings", in: app).waitForExistence(timeout: 30), app.debugDescription)
    }

    func testAppPasswordRouteReachesItsField() {
        let app = launchFresh()
        XCTAssertTrue(any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60), app.debugDescription)
        enterEmail("reader@icloud.com", in: app)
        let field = app.secureTextFields["setup.appPassword"]
        XCTAssertTrue(field.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertEqual(app.textFields["setup.name"].value as? String, "reader", "the address's name, not the device's")
        for _ in 0..<4 where !field.isHittable { app.scrollViews.firstMatch.swipeUp() }
        XCTAssertTrue(field.isHittable, app.debugDescription)
        let connect = app.buttons["setup.connect"]
        if app.keyboards.firstMatch.exists { app.keyboards.buttons["return"].tap() }
        for _ in 0..<4 where !connect.isHittable { app.scrollViews.firstMatch.swipeUp() }
        XCTAssertTrue(connect.isHittable, "Connect is reachable: \(app.debugDescription)")
    }

    /// The owner's iPhone showed the app password (and the name) empty under "Checking your mail…":
    /// the first account is stored before its check ends and the runtime under the page is replaced.
    /// Typed values stay on the page through the check and through that swap (the scripted setup's
    /// `gmail-check-swap` replaces the session 0.8 s into the check).
    func testPasswordStaysWhileChecked() {
        let app = launchFresh(environment: ["PLAINPOST_SETUP_PREVIEW": "gmail-check-swap"])
        let field = app.secureTextFields["setup.appPassword"]
        XCTAssertTrue(field.waitForExistence(timeout: 60), app.debugDescription)
        field.tap()
        field.typeText("abcdefghijklmnop\n")
        let checking = any("setup.status", in: app).firstMatch
        XCTAssertTrue(checking.waitForExistence(timeout: 10), "Return starts the check: \(app.debugDescription)")
        func holdsPassword() -> Bool {
            let value = field.value as? String ?? ""
            return !value.isEmpty && value != "xxxx xxxx xxxx xxxx"
        }
        XCTAssertTrue(holdsPassword(), "while checking: \(String(describing: field.value))")
        // The session under the page is replaced; the check still runs.
        RunLoop.current.run(until: Date().addingTimeInterval(2))
        XCTAssertTrue(checking.exists, app.debugDescription)
        XCTAssertTrue(holdsPassword(), "after the swap: \(String(describing: field.value))")
        XCTAssertEqual(app.textFields["setup.name"].value as? String, "Alexandra Whitfield")
    }

    func testAddAccountInSettingsUsesEmailFirst() {
        let app = launchRealistic()
        navItem("avatar", in: app).tap()
        let add = app.buttons["mail.accounts.add"]
        XCTAssertTrue(add.waitForExistence(timeout: 5), app.debugDescription)
        add.tap()
        let other = app.buttons["setup.provider.other"]
        XCTAssertTrue(other.waitForExistence(timeout: 10), app.debugDescription)
        other.tap()
        let email = app.textFields["setup.email"]
        XCTAssertTrue(email.waitForExistence(timeout: 10), app.debugDescription)
        email.tap()
        email.typeText("reader@icloud.com")
        app.buttons["setup.continue"].tap()
        // The name recipients see, from the address until it's changed; never the device's.
        let name = app.textFields["setup.name"]
        XCTAssertTrue(name.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertEqual(name.value as? String, "reader")
    }

    func testOnboardingPagesRunInOrderOnThisIPhone() {
        // Accounts in place and a saved step: the pages after Add your email, with no account to add.
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "ai"])
        XCTAssertTrue(any("onboarding.page.ai", in: app).waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(app.staticTexts["On this iPhone"].exists, "not this Mac: \(app.debugDescription)")
        any("onboarding.skip", in: app).firstMatch.tap()
        XCTAssertTrue(any("onboarding.page.splits", in: app).waitForExistence(timeout: 10), app.debugDescription)
        any("onboarding.skip", in: app).firstMatch.tap()
        XCTAssertTrue(any("onboarding.page.sync", in: app).waitForExistence(timeout: 10), app.debugDescription)
        // Sync has no Skip: its own Not now (Continue where Sync can't be turned on) moves on.
        XCTAssertFalse(any("onboarding.skip", in: app).exists, app.debugDescription)
        any("onboarding.sync.notNow", in: app).firstMatch.tap()
        XCTAssertTrue(any("onboarding.page.devices", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Notifications"].exists, app.debugDescription)
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label BEGINSWITH 'Plainpost never tells senders'")).firstMatch.exists, app.debugDescription)
    }

    // MARK: Swipe tutorial, default mail app, Replay

    func walkSwipeTutorial(in app: XCUIApplication) {
        let card = any("onboarding.tutorial.card", in: app).firstMatch
        XCTAssertTrue(card.waitForExistence(timeout: 20), app.debugDescription)
        card.swipeRight(velocity: .fast)
        let chosen = app.buttons["onboarding.tutorial.pickerRow"]
        if !chosen.waitForExistence(timeout: 3) {
            app.buttons["Remind Me"].firstMatch.tap()
        }
        XCTAssertTrue(chosen.waitForExistence(timeout: 5), app.debugDescription)
        chosen.tap()
        XCTAssertTrue(any("onboarding.tutorial.step.done", in: app).waitForExistence(timeout: 5), app.debugDescription)
        let done = any("onboarding.tutorial.card", in: app).firstMatch
        done.swipeLeft(velocity: .fast)
        if app.buttons["Done"].firstMatch.waitForExistence(timeout: 1), !any("onboarding.tutorial.recap", in: app).exists, !any("onboarding.tutorial.chips", in: app).exists {
            app.buttons["Done"].firstMatch.tap()
        }
    }

    func testSwipeTutorialPerformsNoMailAction() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "swipeTutorial", "PLAINPOST_UI_TEST_STORE_COUNTS": "1"])
        walkSwipeTutorial(in: app)
        // Auto Draft's chips, with AI on: a tap swaps the text. (AI off omits them: the model's test.)
        let chip = app.buttons["onboarding.tutorial.chip.1"]
        XCTAssertTrue(chip.waitForExistence(timeout: 5), app.debugDescription)
        let draft = any("onboarding.tutorial.draft", in: app).firstMatch
        let before = draft.label
        chip.tap()
        XCTAssertNotEqual(draft.label, before)
        app.buttons["onboarding.tutorial.continue"].tap()
        XCTAssertTrue(any("onboarding.tutorial.recap", in: app).waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["onboarding.tutorial.continue"].tap()
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 15), "Maria is still in the Inbox: \(app.debugDescription)")
        XCTAssertFalse(any("mailbox.undo", in: app).exists, "nothing to undo: nothing happened")
        let counts = any("debug.store.counts", in: app)
        XCTAssertTrue(counts.waitForExistence(timeout: 5), app.debugDescription)
        // "messages=<at launch>/<now> actions=<at launch>/<now>": no row and no action came of the tour.
        let parts = counts.label.split(whereSeparator: { " =/".contains($0) })
        XCTAssertEqual(parts.count, 6, counts.label)
        XCTAssertGreaterThan(Int(parts[1]) ?? 0, 0, counts.label)
        XCTAssertEqual(parts[1], parts[2], counts.label)
        XCTAssertEqual(parts[4], parts[5], counts.label)
    }

    func testDefaultMailStepShowsOnlyWithTheEntitlementFlag() {
        var app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "devices"])
        XCTAssertTrue(any("onboarding.devices.continue", in: app).waitForExistence(timeout: 20), app.debugDescription)
        any("onboarding.devices.continue", in: app).firstMatch.tap()
        XCTAssertTrue(any("onboarding.tutorial.card", in: app).waitForExistence(timeout: 10), app.debugDescription)
        any("onboarding.skip", in: app).firstMatch.tap()
        XCTAssertFalse(any("onboarding.defaultMail.open", in: app).waitForExistence(timeout: 2), "hidden without the flag: \(app.debugDescription)")
        app.terminate()
        app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "swipeTutorial", "PLAINPOST_UI_TEST_MAIL_CLIENT_ENTITLED": "1"])
        XCTAssertTrue(any("onboarding.tutorial.card", in: app).waitForExistence(timeout: 20), app.debugDescription)
        any("onboarding.skip", in: app).firstMatch.tap()
        XCTAssertTrue(any("onboarding.defaultMail.open", in: app).waitForExistence(timeout: 5), app.debugDescription)
    }

    func testReplayStartsAtTutorial() {
        let app = launchRealistic()
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.general"]
        XCTAssertTrue(section.waitForExistence(timeout: 5), app.debugDescription)
        section.tap()
        let replay = app.buttons["settings.general.replayTour"]
        XCTAssertTrue(replay.waitForExistence(timeout: 5), app.debugDescription)
        replay.tap()
        XCTAssertTrue(any("onboarding.tutorial.card", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.textFields["setup.email"].exists, "never account setup")
        // A replay has no way back into setup, and shows none of setup's steps.
        XCTAssertFalse(any("onboarding.back", in: app).exists, app.debugDescription)
        XCTAssertFalse(any("onboarding.dots", in: app).exists, app.debugDescription)
    }

    /// Settings › General's "After marking Done" is a menu picker (as on the Mac); a choice sticks.
    func testGeneralSettingsAfterDoneIsAMenuPicker() {
        let app = launchRealistic()
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.general"]
        XCTAssertTrue(section.waitForExistence(timeout: 5), app.debugDescription)
        section.tap()
        let picker = app.buttons["settings.general.afterDone"]
        XCTAssertTrue(picker.waitForExistence(timeout: 5), app.debugDescription)
        picker.tap()
        let list = app.buttons["Back to the list"].firstMatch
        XCTAssertTrue(list.waitForExistence(timeout: 5), app.debugDescription)
        list.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { (picker.value as? String)?.contains("Back to the list") == true || picker.label.contains("Back to the list") },
                      picker.debugDescription)
        let shot = XCTAttachment(screenshot: app.screenshot())
        shot.name = "settings-general"
        shot.lifetime = .keepAlways
        add(shot)
        picker.tap()
        let next = app.buttons["Next conversation"].firstMatch
        XCTAssertTrue(next.waitForExistence(timeout: 5), app.debugDescription)
        next.tap()
    }

    func testAfterDoneListSettingReturnsToTheList() {
        let app = launchRealistic(arguments: ["-Plainpost.afterDone", "list"])
        openMaria(in: app)
        let done = app.buttons["conversation.toolbar.done"]
        XCTAssertTrue(done.waitForExistence(timeout: 10), app.debugDescription)
        done.tap()
        XCTAssertTrue(navItem("mail", in: app).waitForExistence(timeout: 10), "back on the list: \(app.debugDescription)")
    }

    func testGetMeToZeroStepGoesByItselfWithNothingToMark() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "getMeToZero"])
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertFalse(any("getMeToZero.sheet", in: app).exists)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(navItem("mail", in: app).isHittable, "the cover went: \(app.debugDescription)")
    }

    func testGetMeToZeroStepOffersOldMailAndEndsOnboarding() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "getMeToZero", "PLAINPOST_UI_TEST_OLD_MAIL": "1"])
        let later = app.buttons["getMeToZero.cancel"]
        XCTAssertTrue(later.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertFalse(any("onboarding.back", in: app).exists)
        XCTAssertFalse(any("onboarding.skip", in: app).exists, "the sheet has its own way out: \(app.debugDescription)")
        later.tap()
        XCTAssertTrue(navItem("mail", in: app).waitForExistence(timeout: 10), app.debugDescription)
    }

    /// No mail yet while the first sync runs is not "nothing to mark": the step waits, however
    /// long, and Skip is the way out.
    func testGetMeToZeroStepWaitsForTheFirstSync() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "getMeToZero", "PLAINPOST_UI_TEST_FIRST_SYNC_PENDING": "1"])
        let waiting = app.staticTexts["Your mail is on its way…"]
        XCTAssertTrue(waiting.waitForExistence(timeout: 20), app.debugDescription)
        sleep(4)
        XCTAssertTrue(waiting.exists, "still waiting: \(app.debugDescription)")
        let skip = app.buttons["onboarding.skip"]
        XCTAssertTrue(skip.exists, app.debugDescription)
        skip.tap()
        XCTAssertTrue(waiting.waitForNonExistence(timeout: 10), app.debugDescription)
    }

    func testMailtoOpensADraft() {
        let app = launchRealistic()
        app.open(URL(string: "mailto:ada@example.test?subject=Hello%20there")!)
        let subject = app.textFields["Subject"]
        let confirm = app.buttons["Open"]
        if confirm.waitForExistence(timeout: 3) { confirm.tap() }
        XCTAssertTrue(subject.waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertEqual(subject.value as? String, "Hello there")
        XCTAssertTrue(app.buttons["compose.token.to.ada@example.test"].waitForExistence(timeout: 5), app.debugDescription)
    }

    /// A link that opens the app: nothing has mounted yet when it arrives.
    func testMailtoOnColdLaunchOpensADraft() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_UI_TEST_COLD_MAILTO"] = "mailto:ada@example.test?subject=Cold%20start"
        app.launch()
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertEqual(subject.value as? String, "Cold start")
    }

    /// A link under the onboarding cover waits for the mail to show, and opens no draft under it.
    func testMailtoWaitsForTheCover() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_ONBOARDING_STEP": "swipeTutorial"])
        XCTAssertTrue(any("onboarding.tutorial.card", in: app).waitForExistence(timeout: 20), app.debugDescription)
        app.open(URL(string: "mailto:ada@example.test?subject=After%20the%20cover")!)
        let confirm = app.buttons["Open"]
        if confirm.waitForExistence(timeout: 3) { confirm.tap() }
        let subject = app.textFields["Subject"]
        XCTAssertFalse(subject.waitForExistence(timeout: 3), "no draft under the cover: \(app.debugDescription)")
        XCTAssertTrue(any("onboarding.tutorial.card", in: app).exists, app.debugDescription)
        any("onboarding.skip", in: app).firstMatch.tap()
        XCTAssertTrue(subject.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertEqual(subject.value as? String, "After the cover")
    }

    // MARK: Drawer and account scope

    func testDrawerOpensDoneAndReturns() {
        let app = launchRealistic()
        showDrawer(in: app)
        let done = app.buttons["mailboxes.row.done"]
        XCTAssertTrue(done.waitForExistence(timeout: 5), app.debugDescription)
        done.tap()
        XCTAssertTrue(app.navigationBars["Done"].waitForExistence(timeout: 5), app.debugDescription)
        showDrawer(in: app)
        app.buttons["mailboxes.row.inbox"].tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5), app.debugDescription)
    }

    /// The drawer closes from its own button, back on the list it opened over.
    func testDrawerCloseButtonReturnsToTheList() {
        let app = launchRealistic()
        showDrawer(in: app)
        let close = app.buttons["mail.drawer.close"]
        XCTAssertTrue(close.waitForExistence(timeout: 5) && close.isHittable, app.debugDescription)
        close.tap()
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForNonExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.navigationBars["Inbox"].exists)
    }

    func testAvatarOpensAccounts() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        navItem("avatar", in: app).tap()
        let settings = app.buttons["mail.accounts.settings"]
        XCTAssertTrue(settings.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["mail.accounts.add"].exists)
        XCTAssertTrue(app.buttons["mail.accounts.account.realistic-fixture-work"].exists, app.debugDescription)
        settings.tap()
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5), app.debugDescription)
    }

    /// Long press on the avatar narrows the list and the split counts to one account, in place.
    func testAccountScopeFiltersPillAndList() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        let chip = app.buttons["mailbox.chip.important"]
        XCTAssertTrue(chip.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(row("Maria Chen", in: app).exists)
        let countBefore = chip.label
        navItem("avatar", in: app).press(forDuration: 1.2)
        let work = app.buttons["mail.nav.scope.realistic-fixture-work"]
        XCTAssertTrue(work.waitForExistence(timeout: 5), app.debugDescription)
        work.tap()
        XCTAssertTrue(row("Work IT", in: app).waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(row("Maria Chen", in: app).waitForNonExistence(timeout: 5), "the other account's mail leaves")
        XCTAssertTrue(waitUntil(timeout: 5) { chip.label != countBefore }, "the split's count follows: \(chip.label)")
        navItem("avatar", in: app).press(forDuration: 1.2)
        app.buttons["mail.nav.scope.all"].tap()
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5), "All accounts brings it back")
    }

    /// A draft stays where it was when the scope changes: nothing was rebuilt.
    func testScopeChangeKeepsAnOpenDraft() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        app.buttons["mailbox.toolbar.compose"].tap()
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        subject.tap()
        subject.typeText("Kept across scope")
        app.buttons["compose.close"].tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10))
        navItem("avatar", in: app).press(forDuration: 1.2)
        let work = app.buttons["mail.nav.scope.realistic-fixture-work"]
        XCTAssertTrue(work.waitForExistence(timeout: 5), app.debugDescription)
        work.tap()
        navItem("avatar", in: app).press(forDuration: 1.2)
        app.buttons["mail.nav.scope.all"].tap()
        showDrawer(in: app)
        let drafts = app.buttons["mailboxes.row.drafts"]
        XCTAssertTrue(drafts.waitForExistence(timeout: 5), app.debugDescription)
        drafts.tap()
        let entry = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "Kept across scope")).firstMatch
        XCTAssertTrue(entry.waitForExistence(timeout: 10), app.debugDescription)
    }

    // MARK: Split pill

    func testPillShowsTitleAndCount() {
        let app = launchRealistic()
        let pill = app.descendants(matching: .any)["mailbox.split-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(pill.frame.maxY <= navItem("mail", in: app).frame.minY, "the pill floats above the nav")
        XCTAssertTrue(pill.staticTexts["Important"].exists, app.debugDescription)
        XCTAssertTrue(app.buttons["mailbox.chip.important"].exists)
    }

    /// Swiping the pill goes to the next or previous split, as Safari's bar does between tabs,
    /// one at a time, and stops at Important.
    func testSwipingThePillSwitchesSplit() {
        let app = launchRealistic()
        let pill = app.descendants(matching: .any)["mailbox.split-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 5), app.debugDescription)
        let important = app.buttons["mailbox.chip.important"]
        XCTAssertTrue(important.isSelected)
        pill.swipeLeft()
        XCTAssertTrue(waitUntil(timeout: 5) { app.buttons["mailbox.chip.all"].isSelected }, app.debugDescription)
        pill.swipeLeft()
        XCTAssertTrue(waitUntil(timeout: 5) { app.buttons["mailbox.chip.notifications"].isSelected }, app.debugDescription)
        XCTAssertTrue(row("GitHub", in: app).waitForExistence(timeout: 5), "the list follows the swipe")
        pill.swipeRight()
        pill.swipeRight()
        XCTAssertTrue(waitUntil(timeout: 5) { important.isSelected }, app.debugDescription)
        pill.swipeRight()
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(important.isSelected, "nothing before Important: a swipe doesn't wrap")
    }

    /// The names and the list follow a slow drag on the pill live, as Safari's tab overview between tab
    /// groups: let go before the next name is halfway to the lens and it springs back; past halfway and
    /// it settles on the next split, whose rows the list then shows. A mostly vertical drag does nothing.
    func testSlowDragOnThePillSettlesPastTheMiddle() {
        let app = launchRealistic()
        let pill = app.descendants(matching: .any)["mailbox.split-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 5), app.debugDescription)
        let important = app.buttons["mailbox.chip.important"]
        XCTAssertTrue(important.isSelected)
        let maria = row("Maria Chen", in: app)
        XCTAssertTrue(maria.waitForExistence(timeout: 10), app.debugDescription)
        let restingX = maria.frame.minX
        // In the app's own coordinates: the pill's height, across the screen's width.
        let y = pill.frame.midY / app.frame.height
        func drag(from start: CGFloat, to end: CGFloat, endY: CGFloat? = nil) {
            let from = app.coordinate(withNormalizedOffset: CGVector(dx: start, dy: y))
            let to = app.coordinate(withNormalizedOffset: CGVector(dx: end, dy: endY ?? y))
            from.press(forDuration: 0.05, thenDragTo: to, withVelocity: .slow, thenHoldForDuration: 0.3)
        }

        // "All 11" is about 70 pt from "Important 4": 20 pt is short of halfway.
        drag(from: 0.55, to: 0.5)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(important.isSelected, "short of halfway: back")
        XCTAssertEqual(maria.frame.minX, restingX, accuracy: 1, "the list is back where it rests")

        drag(from: 0.55, to: 0.5, endY: y - 0.25)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(important.isSelected, "a mostly vertical drag does nothing")

        drag(from: 0.7, to: 0.4)
        XCTAssertTrue(waitUntil(timeout: 5) { app.buttons["mailbox.chip.all"].isSelected }, "past halfway: the next split")
        XCTAssertTrue(waitUntil(timeout: 5) { maria.exists && abs(maria.frame.minX - restingX) < 1 }, "the list shows it in place")
    }

    func testTappingAnItemSwitchesSplit() {
        let app = launchRealistic()
        XCTAssertTrue(app.descendants(matching: .any)["mailbox.split-pill"].waitForExistence(timeout: 5), app.debugDescription)
        showSplit("notifications", in: app)
        XCTAssertTrue(row("GitHub", in: app).waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(row("Maria Chen", in: app).exists)
        XCTAssertTrue(navItem("mail", in: app).exists, "tabs didn't move")
    }

    func testPillCollapsesToMenuAtAccessibilitySizes() {
        let app = launchRealistic(arguments: ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXL"])
        let pill = app.buttons["mailbox.split-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(pill.label.hasPrefix("Important"), pill.label)
        pill.tap()
        let notifications = app.buttons["mailbox.chip.notifications"]
        XCTAssertTrue(notifications.waitForExistence(timeout: 5), app.debugDescription)
        notifications.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { pill.label.hasPrefix("Notifications") }, pill.label)
    }

    /// The list scrolls its last row clear of the pill and the nav.
    func testLastRowIsReachableAbovePill() {
        let app = launchRealistic()
        let pill = app.descendants(matching: .any)["mailbox.split-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 5), app.debugDescription)
        // Where the pill rests is what the last row has to clear: a list long enough to scroll
        // tucks it away on the way down.
        let pillTop = pill.frame.minY
        let list = app.collectionViews.firstMatch
        for _ in 0..<8 { list.swipeUp() }
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.row.'")).allElementsBoundByIndex
        let last = rows.max { $0.frame.maxY < $1.frame.maxY }
        XCTAssertLessThanOrEqual(try XCTUnwrap(last).frame.maxY, pillTop, "the last row clears the pill")
    }

    /// As in Superhuman: scrolling down the list slides the pill and the nav off the bottom for
    /// more rows, scrolling back up slides them back. At a large text size, so the fixture's
    /// list is long enough to scroll.
    func testScrollingDownTucksThePillAndNavAway() {
        let app = launchRealistic(arguments: ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXL"])
        let pill = app.descendants(matching: .any)["mailbox.split-pill"]
        let nav = navItem("mail", in: app)
        XCTAssertTrue(pill.waitForExistence(timeout: 5), app.debugDescription)
        let restingNav = nav.frame
        let list = app.collectionViews.firstMatch
        let belowScreen = { (element: XCUIElement) in !element.exists || element.frame.minY >= app.frame.maxY }

        list.swipeUp()
        XCTAssertTrue(waitUntil(timeout: 5) { belowScreen(nav) && belowScreen(pill) }, "scrolling down tucks both away: \(app.debugDescription)")

        list.swipeDown(velocity: .slow)
        XCTAssertTrue(waitUntil(timeout: 5) { !belowScreen(nav) && !belowScreen(pill) }, "scrolling up brings them back: \(app.debugDescription)")
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertEqual(nav.frame.minY, restingNav.minY, accuracy: 0.5, "back where it rests")
        XCTAssertTrue(nav.isHittable)
    }

    /// Done takes the row out of the count at once, while Undo is still on offer.
    func testPillCountDropsDuringUndoWindow() {
        let app = launchRealistic()
        let chip = app.buttons["mailbox.chip.important"]
        XCTAssertTrue(chip.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.descendants(matching: .any)["mailbox.split-pill"].exists)
        let before = chip.label
        let tom = row("Tom Okafor, Dinner on Saturday?", in: app)
        XCTAssertTrue(tom.waitForExistence(timeout: 10))
        tom.press(forDuration: 1.2)
        app.buttons["Delete"].firstMatch.tap()
        XCTAssertTrue(app.buttons["mailbox.undo"].waitForExistence(timeout: 3))
        XCTAssertTrue(waitUntil(timeout: 3) { chip.label != before }, "\(before) → \(chip.label)")
        let dropped = chip.label
        app.buttons["mailbox.undo"].tap()
        XCTAssertTrue(waitUntil(timeout: 3) { chip.label != dropped }, "Undo brings the count back")
    }

    // MARK: Swipes and Customize Actions

    func openCustomizeActions(in app: XCUIApplication) {
        tapDrawerRow("settings", in: app)
        let inbox = app.buttons["settings.section.inbox"]
        XCTAssertTrue(inbox.waitForExistence(timeout: 5), app.debugDescription)
        inbox.tap()
        let customize = app.buttons["settings.inbox.customize"]
        XCTAssertTrue(customize.waitForExistence(timeout: 5), app.debugDescription)
        customize.tap()
        XCTAssertTrue(app.navigationBars["Customize Actions"].waitForExistence(timeout: 5), app.debugDescription)
    }

    /// The layout is kept per device, across launches: each test leaves the defaults behind.
    func resetCustomizedActions(in app: XCUIApplication) {
        let reset = app.buttons["customize.reset"]
        for _ in 0..<4 where !reset.isHittable { app.collectionViews.firstMatch.swipeUp() }
        reset.tap()
    }

    func leaveCustomizeActions(in app: XCUIApplication) {
        for _ in 0..<3 { back(in: app) }
        XCTAssertTrue(app.buttons["mail.topbar.menu"].waitForExistence(timeout: 5), app.debugDescription)
    }

    func testFullSwipeLeftMarksDoneAndUndoRestores() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        // XCUITest can't drive a full swipe (a long drag lands as a tap): reveal, then the first
        // action, which is the one a full swipe runs.
        row.swipeLeft()
        app.buttons["mailbox.row.swipe.done"].firstMatch.tap()
        let undo = app.buttons["mailbox.undo"]
        XCTAssertTrue(undo.waitForExistence(timeout: 3), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Done"].exists, app.debugDescription)
        XCTAssertTrue(row.waitForNonExistence(timeout: 3))
        XCTAssertLessThanOrEqual(undo.frame.maxY, navItem("mail", in: app).frame.minY, "the toast clears the nav")
        undo.tap()
        XCTAssertTrue(row.waitForExistence(timeout: 3), "Undo brings the row back")
    }

    func testSwipeRightOpensRemindMe() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        XCTAssertTrue(waitUntil(timeout: 15) {
            row.swipeRight()
            let action = app.buttons["mailbox.row.swipe.remindMe"]
            if action.waitForExistence(timeout: 2) { return true }
            return false
        }, app.debugDescription)
        app.buttons["mailbox.row.swipe.remindMe"].tap()
        XCTAssertTrue(app.staticTexts["Remind Me"].firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["mailbox.undo"].exists, "nothing happened to the mail yet")
    }

    func testCustomizingBarChangesConversationButtons() {
        let app = launchRealistic()
        openCustomizeActions(in: app)
        resetCustomizedActions(in: app)
        app.buttons["customize.bar.remove.done"].tap()
        leaveCustomizeActions(in: app)
        openMaria(in: app)
        XCTAssertFalse(app.buttons["conversation.toolbar.done"].exists, "Done left the bar")
        app.buttons["conversation.toolbar.actions"].tap()
        XCTAssertTrue(app.buttons["conversation.more.done"].waitForExistence(timeout: 3), "and is in ⌃⌄: \(app.debugDescription)")
        // Anew: this fixture's mark-read fails with an alert over the conversation.
        app.terminate()
        let again = launchRealistic()
        openCustomizeActions(in: again)
        resetCustomizedActions(in: again)
    }

    func testCustomizingSwipeChangesRowAction() {
        let app = launchRealistic()
        openCustomizeActions(in: app)
        resetCustomizedActions(in: app)
        app.buttons["customize.swipeLeft.remove.done"].tap()
        let add = app.buttons["customize.swipeLeft.add"]
        for _ in 0..<4 where !add.isHittable { app.collectionViews.firstMatch.swipeUp() }
        add.tap()
        let star = app.buttons.matching(NSPredicate(format: "label == 'Star'")).firstMatch
        XCTAssertTrue(star.waitForExistence(timeout: 3), app.debugDescription)
        star.tap()
        leaveCustomizeActions(in: app)
        let tom = row("Tom Okafor, Dinner on Saturday?", in: app)
        XCTAssertTrue(tom.waitForExistence(timeout: 10))
        tom.swipeLeft()
        XCTAssertTrue(app.buttons["mailbox.row.swipe.star"].waitForExistence(timeout: 3), app.debugDescription)
        XCTAssertFalse(app.buttons["mailbox.row.swipe.done"].exists)
        app.buttons["mailbox.row.swipe.star"].tap()
        openCustomizeActions(in: app)
        resetCustomizedActions(in: app)
    }

    func testResetRestoresDefaults() {
        let app = launchRealistic()
        openCustomizeActions(in: app)
        app.buttons["customize.bar.remove.star"].tap()
        XCTAssertFalse(app.buttons["customize.bar.remove.star"].exists)
        resetCustomizedActions(in: app)
        XCTAssertTrue(app.buttons["customize.bar.remove.star"].waitForExistence(timeout: 3), app.debugDescription)
    }

    func testSavedDraftRowKeepsDelete() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        subject.tap()
        subject.typeText("Keeps its Delete")
        app.buttons["compose.close"].tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10))
        tapDrawerRow("drafts", in: app)
        let saved = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.saved-draft.' AND label CONTAINS 'Keeps its Delete'")).firstMatch
        XCTAssertTrue(saved.waitForExistence(timeout: 10), app.debugDescription)
        saved.swipeLeft()
        XCTAssertTrue(app.buttons["Delete"].firstMatch.waitForExistence(timeout: 3), app.debugDescription)
        app.buttons["Delete"].firstMatch.tap()
    }

    // MARK: Account scope review

    func chooseScope(_ id: String, in app: XCUIApplication) {
        navItem("avatar", in: app).press(forDuration: 1.2)
        let item = app.buttons["mail.nav.scope.\(id)"]
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
    }

    /// A quiet account next to a busy one: the first pages hold none of its mail.
    func testScopedListShowsAQuietAccount() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1", "PLAINPOST_UI_TEST_BUSY_PRIMARY_MESSAGES": "260"])
        XCTAssertTrue(navItem("avatar", in: app).waitForExistence(timeout: 10))
        chooseScope("realistic-fixture-work", in: app)
        XCTAssertTrue(row("Work IT", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.descendants(matching: .any)["mailbox.empty"].exists)
        chooseScope("all", in: app)
    }

    func testSettingsFromCalendarShowsSettings() {
        let app = launchRealistic()
        XCTAssertTrue(navItem("calendar", in: app).waitForExistence(timeout: 10))
        navItem("calendar", in: app).tap()
        navItem("avatar", in: app).tap()
        app.buttons["mail.accounts.settings"].tap()
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["settings.section.inbox"].waitForExistence(timeout: 5) && app.buttons["settings.section.inbox"].isHittable,
                      "Settings shows, not Calendar over it: \(app.debugDescription)")
    }

    func testNotificationTapClosesTheDrawer() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "gm2.00000000000000000000000000000000000000a2"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_DELAY_S"] = "12"
        app.launch()
        XCTAssertTrue(app.buttons["mail.topbar.menu"].waitForExistence(timeout: 11), app.debugDescription)
        app.buttons["mail.topbar.menu"].tap()
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 5) { more.isHittable }, "the drawer closed: \(app.debugDescription)")
        XCTAssertFalse(app.navigationBars["Mailboxes"].exists)
        back(in: app)
        XCTAssertTrue(app.descendants(matching: .any)["mailbox.split-pill"].waitForExistence(timeout: 5), "Back returns to the list it was on, with its pill")
    }

    /// A message outside the scope: all accounts show for it, and Back restores the scope, which
    /// was never overwritten. Needs a runtime that offers account scope.
    /// A notification tap while rows are chosen ends choosing: the message opens, and the list
    /// comes back with the nav, not the selection bar.
    func testNotificationTapEndsSelecting() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "gm2.00000000000000000000000000000000000000a2"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_DELAY_S"] = "14"
        app.launch()
        let row = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.row.' AND NOT identifier BEGINSWITH 'mailbox.row.swipe'")).firstMatch
        select(row, in: app)
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 5) { more.isHittable }, app.debugDescription)
        back(in: app)
        XCTAssertTrue(navItem("avatar", in: app).waitForExistence(timeout: 5), "the nav, not the bar: \(app.debugDescription)")
        XCTAssertFalse(app.descendants(matching: .any)["mail.selection.bar"].exists)
    }

    func testNotificationOutsideTheScopeSetsItAsideUntilBack() throws {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "gm2.00000000000000000000000000000000000000a2"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_DELAY_S"] = "14"
        app.launch()
        XCTAssertTrue(navItem("avatar", in: app).waitForExistence(timeout: 12), app.debugDescription)
        // Ada's account: the tapped message ("Compiler review") is grace's, so it's outside.
        // AccountID.stableAccountID(email: ada@example.test, scope: .personal), as the phone adds the Node's account.
        let chosen = "acc2_eea8fd47685bf3c0387dbe294a977f01"
        let scoped = app.staticTexts.matching(NSPredicate(format: "label BEGINSWITH 'ada@example.test'")).firstMatch
        // A tap on the menu while it's still opening can be lost: then the long press goes again.
        for _ in 0..<2 where !scoped.exists {
            navItem("avatar", in: app).press(forDuration: 1.2)
            let scope = app.buttons["mail.nav.scope.\(chosen)"]
            try XCTSkipUnless(scope.waitForExistence(timeout: 3), "this fixture's runtime offers no account scope")
            RunLoop.current.run(until: Date().addingTimeInterval(0.5))
            scope.tap()
            _ = scoped.waitForExistence(timeout: 3)
        }
        XCTAssertTrue(scoped.exists, "the list is scoped to ada before the tap arrives: \(app.debugDescription)")
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Compiler review"].firstMatch.exists, app.debugDescription)
        // Past the push's animation, which a tap on Back would be lost in.
        XCTAssertTrue(waitUntil(timeout: 5) { more.isHittable }, app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        back(in: app)
        XCTAssertTrue(navItem("avatar", in: app).waitForExistence(timeout: 5), app.debugDescription)
        // The stored scope comes back: the drawer has it chosen, not All accounts.
        showDrawer(in: app)
        let scopeRow = app.buttons["mail.drawer.scope.\(chosen)"]
        XCTAssertTrue(scopeRow.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(scopeRow.isSelected, "the scope is back after Back: \(app.debugDescription)")
        XCTAssertFalse(app.buttons["mail.drawer.scope.all"].isSelected)
        app.buttons["mail.drawer.scope.all"].tap()
    }

    func testScopeAwayFromAFolderReturnsToInbox() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        showDrawer(in: app)
        let sent = app.buttons["mailboxes.folder.realistic-fixture|Sent"]
        scrollDrawer(to: sent, in: app)
        sent.tap()
        XCTAssertTrue(app.navigationBars["Sent"].waitForExistence(timeout: 5), app.debugDescription)
        chooseScope("realistic-fixture-work", in: app)
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5), app.debugDescription)
        chooseScope("all", in: app)
    }

    func testScopedDrawerCountsFollowScope() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        app.buttons["mailbox.toolbar.compose"].tap()
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        subject.tap()
        subject.typeText("Only the first account's")
        app.buttons["compose.close"].tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10))
        showDrawer(in: app)
        XCTAssertTrue(app.buttons["mailboxes.row.drafts"].waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["mail.drawer.scope.realistic-fixture-work"].tap()
        XCTAssertTrue(app.buttons["mailboxes.row.drafts"].waitForNonExistence(timeout: 5), "the other account's draft isn't counted here")
        app.buttons["mail.drawer.scope.all"].tap()
    }

    func testSingleAccountHasNoScopeMenu() {
        let app = launchRealistic()
        XCTAssertTrue(navItem("avatar", in: app).waitForExistence(timeout: 10))
        XCTAssertEqual(navItem("avatar", in: app).elementType, .button, "a plain button, not a menu: \(app.debugDescription)")
    }

    /// A Done row stays gone once its archive commits, on a fixture whose archive does.
    func testDoneRowStaysGoneAfterCommit() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        row.swipeLeft()
        app.buttons["mailbox.row.swipe.done"].firstMatch.tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("archive ada@example.test", timeout: 20), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(2))
        XCTAssertFalse(row.exists, "it doesn't come back")
    }

    func testDoneViewOffersNotDone() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        row.swipeLeft()
        app.buttons["mailbox.row.swipe.done"].firstMatch.tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("archive ada@example.test", timeout: 20), app.debugDescription)
        tapDrawerRow("done", in: app)
        XCTAssertTrue(app.navigationBars["Done"].waitForExistence(timeout: 5), app.debugDescription)
        let done = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(done.waitForExistence(timeout: 15), app.debugDescription)
        done.swipeLeft()
        XCTAssertTrue(app.buttons["Not done"].firstMatch.waitForExistence(timeout: 3), app.debugDescription)
    }

    // MARK: Remind Me on every account

    func revealRemindMe(on row: XCUIElement, in app: XCUIApplication) {
        row.swipeRight()
        let action = app.buttons["mailbox.row.swipe.remindMe"].firstMatch
        XCTAssertTrue(action.waitForExistence(timeout: 3), app.debugDescription)
        action.tap()
    }

    /// Decision 19 (P6-d1s): a Direct account's Remind Me runs on this iPhone. The picker says so, the
    /// conversation leaves the Inbox, and Reminders lists it until Remove Reminder brings it back.
    func testDirectAccountRemindMeRunsOnThisDevice() {
        let app = launchRealistic()
        let tom = row("Tom Okafor, Dinner on Saturday?", in: app)
        XCTAssertTrue(tom.waitForExistence(timeout: 10))
        revealRemindMe(on: tom, in: app)
        let tomorrow = app.buttons["remind.row.preset.tomorrow"]
        XCTAssertTrue(tomorrow.waitForExistence(timeout: 10), "the picker, not the sheet: \(app.debugDescription)")
        XCTAssertFalse(app.buttons["needsSync.notNow"].exists)
        let header = app.staticTexts["remind.header"]
        XCTAssertTrue(header.exists, app.debugDescription)
        XCTAssertEqual(header.label, "Comes back on this device")
        tomorrow.tap()
        let toast = app.otherElements["snooze.toast"]
        XCTAssertTrue(toast.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "Comes back on this device")).firstMatch.exists,
                      app.debugDescription)
        XCTAssertTrue(app.buttons["snooze.toast.undo"].exists)
        XCTAssertTrue(tom.waitForNonExistence(timeout: 15), "hidden from the Inbox until its time: \(app.debugDescription)")

        tapDrawerRow("reminders", in: app)
        XCTAssertTrue(app.navigationBars["Reminders"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.descendants(matching: .any)["reminders.needsSync"].exists, app.debugDescription)
        XCTAssertTrue(app.descendants(matching: .any)["reminders.section.comingBack"].waitForExistence(timeout: 10), app.debugDescription)
        let listed = rowContaining("Dinner on Saturday", in: app)
        XCTAssertTrue(listed.waitForExistence(timeout: 10), app.debugDescription)
    }

    func testRemindMeFromConversationBar() {
        let app = launchRealistic()
        openMaria(in: app)
        let remind = app.buttons["conversation.toolbar.remind"]
        XCTAssertTrue(remind.waitForExistence(timeout: 5), "on every account: \(app.debugDescription)")
        remind.tap()
        // A Direct account's Remind Me runs on this iPhone (P6-d1s): the picker, not the sheet.
        XCTAssertTrue(app.buttons["remind.row.preset.tomorrow"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["needsSync.notNow"].exists)
    }

    func testRemindSheetRowsAndToast() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        revealRemindMe(on: row, in: app)
        let tomorrow = app.buttons["remind.row.preset.tomorrow"]
        XCTAssertTrue(tomorrow.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["remind.row.pickDateAndTime"].exists, app.debugDescription)
        XCTAssertFalse(app.textFields.firstMatch.exists, "no text field on iPhone")
        XCTAssertFalse(app.descendants(matching: .any)["remind.mode"].exists, "the newest message isn't mine")
        tomorrow.tap()
        XCTAssertTrue(app.otherElements["snooze.toast"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["snooze.toast.undo"].exists)
    }

    func testRemindersMergesSnoozedAndFollowUps() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        revealRemindMe(on: row, in: app)
        let tomorrow = app.buttons["remind.row.preset.tomorrow"]
        XCTAssertTrue(tomorrow.waitForExistence(timeout: 10), app.debugDescription)
        tomorrow.tap()
        XCTAssertTrue(row.waitForNonExistence(timeout: 10), app.debugDescription)
        tapDrawerRow("reminders", in: app)
        XCTAssertTrue(app.navigationBars["Reminders"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.descendants(matching: .any)["reminders.section.comingBack"].waitForExistence(timeout: 10), app.debugDescription)
        // As a mailbox's date groups: nothing waits for a reply here, so that section isn't listed.
        XCTAssertFalse(app.descendants(matching: .any)["reminders.section.waitingForReply"].exists, app.debugDescription)
        XCTAssertFalse(app.buttons["mailboxes.row.followUps"].exists)
    }

    /// A Direct account's reminders are this iPhone's (P6-d1s): Reminders lists them, with no Sync offer.
    func testRemindersOnDirectListsThisDevicesReminders() {
        let app = launchRealistic()
        tapDrawerRow("reminders", in: app)
        XCTAssertTrue(app.navigationBars["Reminders"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.staticTexts["No Reminders"].waitForExistence(timeout: 5), "the empty list: \(app.debugDescription)")
        XCTAssertFalse(app.descendants(matching: .any)["reminders.needsSync"].exists, app.debugDescription)
    }

    func testDirectComposePlusShowsSendLaterSheet() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        // Send Later, like Send, waits for someone to send to.
        to.tap()
        to.typeText("ada@example.test\n")
        choosePlusItem("compose.plus.sendLater", in: app)
        // A sheet over a sheet: slower on a loaded machine.
        XCTAssertTrue(app.buttons["needsSync.notNow"].waitForExistence(timeout: 15), "the sheet, over compose: \(app.debugDescription)")
    }

    // MARK: The thread

    func openNewsletter(in app: XCUIApplication) {
        showSplit("newsletters", in: app)
        let brief = rowContaining("The Morning Brief", in: app)
        XCTAssertTrue(brief.waitForExistence(timeout: 5), app.debugDescription)
        brief.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10), app.debugDescription)
    }

    func testSenderPillOpensContact() {
        let app = launchRealistic()
        openMaria(in: app)
        let pill = app.buttons["conversation.sender-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(pill.label.contains("Maria Chen"), pill.label)
        pill.tap()
        let card = app.descendants(matching: .any)["contact.sheet"]
        XCTAssertTrue(card.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.staticTexts["maria.chen@northwind.example"].exists, app.debugDescription)
        XCTAssertTrue(app.buttons["contact.muteSender"].exists, app.debugDescription)
    }

    func testSummaryLineShowsWithAIOnHidesWithAIOff() {
        let on = launchRealistic(environment: ["PLAINPOST_UI_TEST_AI_PROVIDER": "deterministic"])
        openMaria(in: on)
        let line = on.buttons["mailbox.reader.summary"]
        XCTAssertTrue(line.waitForExistence(timeout: 30), on.debugDescription)
        attachScreenshot("summary-line", of: on)
        line.tap()
        XCTAssertTrue(on.buttons["ask-mail.close"].waitForExistence(timeout: 10), "the tap opens the chat: \(on.debugDescription)")
        on.terminate()
        let off = launchRealistic(arguments: ["-Plainpost.ai.selectedProviderID", "off"])
        openMaria(in: off)
        RunLoop.current.run(until: Date().addingTimeInterval(2))
        XCTAssertFalse(off.descendants(matching: .any)["mailbox.reader.summary"].exists, "no AI, no line")
    }

    /// Unsubscribe is in ⋯ only, never beside the sender's name.
    func testUnsubscribeInMoreMenuNotHeader() {
        let app = launchRealistic()
        openNewsletter(in: app)
        XCTAssertTrue(app.buttons["conversation.toolbar.more"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["mailbox.reader.unsubscribe"].exists, "no link in the message header")
        app.buttons["conversation.toolbar.more"].tap()
        let link = app.buttons["conversation.more.unsubscribe"]
        XCTAssertTrue(link.waitForExistence(timeout: 5), app.debugDescription)
        link.tap()
        XCTAssertTrue(app.buttons["Unsubscribe"].firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        // A bottom sheet as tall as its content, not a full-height one with the dialog adrift.
        let title = app.staticTexts["unsubscribe.title"]
        XCTAssertTrue(title.waitForExistence(timeout: 5), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertGreaterThan(title.frame.minY, app.windows.firstMatch.frame.height / 2, app.debugDescription)
        capturePNG("unsubscribe-sheet", in: app)
    }

    // MARK: Pull down

    /// Drags down from near the top of `element`, moving `dx` sideways on the way, and holds a
    /// moment before letting go, as a pull does.
    func pullDown(_ element: XCUIElement, dx: CGFloat = 0, dy: CGFloat = 380) {
        let start = element.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.3))
        start.press(forDuration: 0.05, thenDragTo: start.withOffset(CGVector(dx: dx, dy: dy)),
                    withVelocity: .slow, thenHoldForDuration: 0.3)
    }

    /// Pulling a conversation down opens Command under the conversation's card: the actions
    /// it already has, which "Tap to type…" narrows; one chosen runs once Command closes.
    func testPullDownOnConversationOpensCommand() {
        let app = launchRealistic()
        openMaria(in: app)
        XCTAssertEqual(app.buttons["conversation.toolbar.star"].value as? String, "Not starred")
        pullDown(app.staticTexts["mailbox.reader.subject"])
        let palette = any("command.palette", in: app)
        XCTAssertTrue(palette.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(any("command.conversation", in: app).exists, app.debugDescription)
        for id in ["askAI", "reply", "forward", "markUnread"] {
            XCTAssertTrue(app.buttons["command.row.\(id)"].exists, "missing \(id): \(app.debugDescription)")
        }
        attach(app, "conversation-command")
        // ✕ closes it with nothing run.
        app.buttons["command.close"].tap()
        XCTAssertTrue(waitUntil(timeout: 5) { !palette.exists }, app.debugDescription)
        XCTAssertTrue(app.buttons["conversation.toolbar.reply"].exists)

        pullDown(app.staticTexts["mailbox.reader.subject"])
        XCTAssertTrue(palette.waitForExistence(timeout: 5), app.debugDescription)
        let field = app.textFields["command.field"]
        field.tap()
        field.typeText("star")
        let star = app.buttons["command.row.star"]
        XCTAssertTrue(star.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["command.row.reply"].exists, "typing narrows the list")
        star.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { !palette.exists }, app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 5) { app.buttons["conversation.toolbar.star"].value as? String == "Starred" },
                      app.debugDescription)
        // Undo the star for the next test.
        app.buttons["conversation.toolbar.star"].tap()
    }

    /// The list's pull (`MobilePullMenu.mailboxList`): straight down is Refresh, left on the way is
    /// Search, right is Command.
    func testPullDownOnListOffersSearchCommandAndRefresh() {
        let app = launchRealistic()
        let first = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mailbox.row.")).firstMatch
        XCTAssertTrue(first.waitForExistence(timeout: 10), app.debugDescription)
        pullDown(first, dx: -150)
        XCTAssertTrue(searchField(in: app).waitForExistence(timeout: 5), "left: \(app.debugDescription)")
        closeSearch(in: app)
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5), app.debugDescription)

        pullDown(first, dx: 150)
        let palette = any("command.palette", in: app)
        XCTAssertTrue(palette.waitForExistence(timeout: 5), "right: \(app.debugDescription)")
        XCTAssertFalse(any("command.conversation", in: app).exists, "a list has no conversation card")
        for id in ["search", "askAI", "go.starred", "go.done"] {
            XCTAssertTrue(app.buttons["command.row.\(id)"].exists, "missing \(id): \(app.debugDescription)")
        }
        XCTAssertFalse(app.buttons["command.row.go.inbox"].exists, "no Go to for the list shown")
        attach(app, "list-command")
        app.buttons["command.row.go.starred"].tap()
        XCTAssertTrue(app.navigationBars["Starred"].waitForExistence(timeout: 5), app.debugDescription)

        pullDown(app.navigationBars["Starred"])
        XCTAssertFalse(palette.waitForExistence(timeout: 2), "straight down is Refresh: \(app.debugDescription)")
        XCTAssertFalse(searchField(in: app).exists)
        XCTAssertTrue(app.navigationBars["Starred"].exists)
    }

    func testMuteShowsMutedToastAndUndo() {
        let app = launchRealistic()
        openMaria(in: app)
        app.buttons["conversation.toolbar.actions"].tap()
        let mute = app.buttons["conversation.more.mute"]
        XCTAssertTrue(mute.waitForExistence(timeout: 5), app.debugDescription)
        mute.tap()
        let undo = app.buttons["mailbox.undo"]
        XCTAssertTrue(undo.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Muted"].exists, app.debugDescription)
        undo.tap()
        XCTAssertTrue(undo.waitForNonExistence(timeout: 3))
    }

    func testLabelSheetTogglesAndUndoes() {
        let app = launchRealistic()
        openMaria(in: app)
        app.buttons["conversation.toolbar.actions"].tap()
        let label = app.buttons["conversation.more.label"]
        XCTAssertTrue(label.waitForExistence(timeout: 5), app.debugDescription)
        label.tap()
        let row = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'label.row.'")).firstMatch
        XCTAssertTrue(row.waitForExistence(timeout: 10), app.debugDescription)
        let before = row.isSelected
        row.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { row.isSelected != before }, app.debugDescription)
        app.buttons["label.close"].tap()
        let undo = app.buttons["mailbox.label-undo"]
        XCTAssertTrue(undo.waitForExistence(timeout: 5), app.debugDescription)
        undo.tap()
        XCTAssertTrue(undo.waitForNonExistence(timeout: 3))
    }

    func testAlwaysImportantMovesSender() {
        let app = launchRealistic()
        showSplit("newsletters", in: app)
        let brief = rowContaining("The Morning Brief", in: app)
        XCTAssertTrue(brief.waitForExistence(timeout: 5), app.debugDescription)
        brief.tap()
        app.buttons["conversation.sender-pill"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["contact.sheet"].waitForExistence(timeout: 5), app.debugDescription)
        let important = app.buttons["contact.alwaysImportant"]
        // Under the conversations; the sheet's rows are built as they come on screen.
        for _ in 0..<4 where !(important.exists && important.isHittable) {
            app.buttons["contact.close"].coordinate(withNormalizedOffset: CGVector(dx: 0, dy: 0))
                .withOffset(CGVector(dx: -150, dy: 300))
                .press(forDuration: 0.05, thenDragTo: app.buttons["contact.close"].coordinate(withNormalizedOffset: CGVector(dx: 0, dy: 0)).withOffset(CGVector(dx: -150, dy: 50)))
        }
        XCTAssertTrue(important.waitForExistence(timeout: 5), app.debugDescription)
        important.tap()
        XCTAssertTrue(app.descendants(matching: .any)["contact.sheet"].waitForNonExistence(timeout: 5))
        back(in: app)
        showSplit("important", in: app)
        XCTAssertTrue(rowContaining("The Morning Brief", in: app).waitForExistence(timeout: 5), "the sender is in Important now: \(app.debugDescription)")
    }

    // MARK: Compose parity

    /// Opens a new message on the page and waits for its body.
    func openNewMessage(in app: XCUIApplication) -> XCUIElement {
        app.buttons["mailbox.toolbar.compose"].tap()
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        return body
    }

    func testSignatureRowPicksAccountDefault() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SIGNATURES": "1"])
        _ = openNewMessage(in: app)
        let preview = app.descendants(matching: .any)["compose.signature.preview"]
        XCTAssertTrue(preview.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(preview.label.contains("Work"), "the account's default for new mail: \(preview.label)")
    }

    func testChevronsSwitchSignature() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SIGNATURES": "1"])
        _ = openNewMessage(in: app)
        let preview = app.descendants(matching: .any)["compose.signature.preview"]
        XCTAssertTrue(preview.waitForExistence(timeout: 5), app.debugDescription)
        // None, Personal, Work: after Work comes None, before it Personal.
        app.buttons["compose.signature.next"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["compose.signature.none"].waitForExistence(timeout: 3), app.debugDescription)
        app.buttons["compose.signature.previous"].tap()
        app.buttons["compose.signature.previous"].tap()
        XCTAssertTrue(waitUntil(timeout: 3) { preview.exists && preview.label.contains("Personal") }, app.debugDescription)
    }

    func testVoiceFakeTranscriberInsertsWithAIOff() {
        let app = launchRealistic(arguments: ["-Plainpost.ai.selectedProviderID", "off"],
                                  environment: ["PLAINPOST_UI_TEST_VOICE": "fake"])
        let body = openNewMessage(in: app)
        let mic = app.buttons["compose.voice"]
        XCTAssertTrue(mic.waitForExistence(timeout: 5), "the mic is in the capsule with AI off too: \(app.debugDescription)")
        mic.tap()
        let stop = app.buttons["compose.voice.stop"]
        XCTAssertTrue(stop.waitForExistence(timeout: 10), app.debugDescription)
        stop.tap()
        XCTAssertTrue(waitUntil(timeout: 10) { (body.value as? String)?.contains("Thursday at ten works") == true },
                      "what was said goes in as said: \(body.value ?? "")")
        XCTAssertTrue(stop.waitForNonExistence(timeout: 5))
    }

    /// With AI on too, what was said goes straight in: it's the person's own words, so there's
    /// no suggestion to keep and nothing goes to AI.
    func testVoiceInsertsAsSaidWithAIOn() {
        let app = launchRealisticWithAI(environment: ["PLAINPOST_UI_TEST_VOICE": "fake"])
        let body = openNewMessage(in: app)
        app.buttons["compose.voice"].tap()
        let stop = app.buttons["compose.voice.stop"]
        XCTAssertTrue(stop.waitForExistence(timeout: 10), app.debugDescription)
        stop.tap()
        XCTAssertTrue(waitUntil(timeout: 10) { (body.value as? String)?.contains("Thursday at ten works") == true },
                      "what was said goes in as said: \(body.value ?? "")")
        XCTAssertFalse(app.descendants(matching: .any)["compose.ai-ghost"].exists, "no Keep this suggestion: \(app.debugDescription)")
    }

    func testVoiceCancelInsertsNothing() {
        let app = launchRealistic(arguments: ["-Plainpost.ai.selectedProviderID", "off"],
                                  environment: ["PLAINPOST_UI_TEST_VOICE": "fake"])
        let body = openNewMessage(in: app)
        app.buttons["compose.voice"].tap()
        let cancel = app.buttons["compose.voice.cancel"]
        XCTAssertTrue(app.buttons["compose.voice.stop"].waitForExistence(timeout: 10), app.debugDescription)
        cancel.tap()
        XCTAssertTrue(app.descendants(matching: .any)["compose.voice-bar"].waitForNonExistence(timeout: 5), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertFalse((body.value as? String)?.contains("Thursday") == true, "Cancel keeps nothing: \(body.value ?? "")")
        XCTAssertTrue(app.buttons["compose.voice"].exists, "the capsule is back")
    }

    /// Ask Mail dictates as compose does: the mic beside Send, the voice bar in the field's
    /// place, and what was said in the field to send or edit.
    func testAskMailDictationFillsTheField() {
        let app = launchRealisticWithAI(environment: ["PLAINPOST_UI_TEST_VOICE": "fake"])
        app.buttons["mail.nav.ask-mail"].tap()
        XCTAssertTrue(app.buttons["ask-mail.close"].waitForExistence(timeout: 10), app.debugDescription)
        let mic = app.buttons["ask-mail.voice"]
        XCTAssertTrue(mic.waitForExistence(timeout: 5), app.debugDescription)
        mic.tap()
        let stop = app.buttons["ask-mail.voice.stop"]
        XCTAssertTrue(stop.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(chatField(in: app).exists, "the voice bar holds the field's place")
        stop.tap()
        let field = chatField(in: app)
        XCTAssertTrue(waitUntil(timeout: 10) { (field.value as? String)?.contains("Thursday at ten works") == true },
                      "what was said goes in the field: \(field.value ?? "")")
        XCTAssertTrue(app.buttons["ask-mail.voice"].exists, "the mic is back")
    }

    /// The mic and Send do only what they say: neither brings up the keyboard. Only a tap on the
    /// field itself does.
    func testAskMailMicAndSendLeaveTheKeyboardDown() {
        let app = launchRealisticWithAI(environment: ["PLAINPOST_UI_TEST_VOICE": "fake"])
        app.buttons["mail.nav.ask-mail"].tap()
        XCTAssertTrue(app.buttons["ask-mail.close"].waitForExistence(timeout: 10), app.debugDescription)
        let mic = app.buttons["ask-mail.voice"]
        XCTAssertTrue(mic.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.keyboards.firstMatch.exists, "the chat opens without the keyboard")
        mic.tap()
        let stop = app.buttons["ask-mail.voice.stop"]
        XCTAssertTrue(stop.waitForExistence(timeout: 10), app.debugDescription)
        stop.tap()
        let field = chatField(in: app)
        XCTAssertTrue(waitUntil(timeout: 10) { (field.value as? String)?.contains("Thursday at ten works") == true },
                      "what was said goes in the field: \(field.value ?? "")")
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertFalse(app.keyboards.firstMatch.exists, "the mic leaves the keyboard down")
        let send = app.buttons["Send"].firstMatch
        XCTAssertTrue(send.waitForExistence(timeout: 5), app.debugDescription)
        send.tap()
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertFalse(app.keyboards.firstMatch.exists, "Send leaves the keyboard down")
        field.tap()
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 5), "a tap on the field brings it up")
    }

    func testAutoDraftCardChipsSwapText() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_AUTO_DRAFT": "1"])
        openMaria(in: app)
        let card = app.descendants(matching: .any)["autoDraft.card"]
        XCTAssertTrue(card.waitForExistence(timeout: 10), app.debugDescription)
        let body = app.staticTexts["autoDraft.body"]
        XCTAssertTrue(body.label.hasPrefix("Thanks Maria"), body.label)
        XCTAssertFalse(app.buttons["autoDraft.send"].exists, "no Send on the card")
        app.buttons["autoDraft.chip.1"].tap()
        XCTAssertTrue(waitUntil(timeout: 3) { body.label.hasPrefix("Sorry, I can't make Thursday") }, body.label)
        // Edit opens the reply card with the chosen text.
        app.buttons["autoDraft.edit"].tap()
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForExistence(timeout: 10), app.debugDescription)
        let reply = app.textViews["compose.body"]
        XCTAssertTrue(waitUntil(timeout: 5) { (reply.value as? String)?.contains("Sorry, I can't make Thursday") == true },
                      "\(reply.value ?? "")")
    }

    func testAutoDraftDiscardHidesTheCard() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_AUTO_DRAFT": "1"])
        openMaria(in: app)
        let discard = app.buttons["autoDraft.discard"]
        XCTAssertTrue(discard.waitForExistence(timeout: 10), app.debugDescription)
        discard.tap()
        XCTAssertTrue(app.descendants(matching: .any)["autoDraft.card"].waitForNonExistence(timeout: 5), app.debugDescription)
        back(in: app)
        openMaria(in: app)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertFalse(app.descendants(matching: .any)["autoDraft.card"].exists, "a discarded draft stays gone")
    }

    /// Auto Drafts is this iPhone's own and off until turned on. (That off queues nothing is
    /// `MobileComposeParityHostedTests.testAutoDraftsToggleOffRunsNothing`.)
    func testAutoDraftsToggleIsOffByDefaultOnThisIPhone() {
        let app = launchRealisticWithAI()
        back(in: app)
        tapDrawerRow("settings", in: app)
        app.buttons["settings.section.ai"].tap()
        XCTAssertTrue(app.navigationBars["AI"].waitForExistence(timeout: 5), app.debugDescription)
        let toggle = app.switches["settings.ai.autoDrafts"]
        for _ in 0..<6 where !(toggle.exists && toggle.isHittable) { app.swipeUp() }
        XCTAssertTrue(toggle.exists, app.debugDescription)
        XCTAssertEqual(toggle.value as? String, "0", "off by default")
        let privacy = app.staticTexts["settings.ai.autoDrafts.privacy"]
        XCTAssertTrue(privacy.exists, app.debugDescription)
        XCTAssertTrue(privacy.label.contains("this iPhone"), privacy.label)
        // The summary line's switch is on the iPhone too, where the line shows.
        let summary = app.switches["settings.ai.summaryLine"]
        for _ in 0..<4 where !summary.exists { app.swipeDown() }
        XCTAssertTrue(summary.exists, app.debugDescription)
    }

    /// Auto Done runs in the core on the iPhone too: the switch is offered as on the Mac, once Smart Inbox is on.
    func testAutoDoneToggleIsOfferedOnTheIPhone() {
        let app = launchRealistic()
        back(in: app)
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.rulesLabels"]
        for _ in 0..<4 where !section.isHittable { app.swipeUp() }
        section.tap()
        XCTAssertTrue(app.navigationBars["Rules & Labels"].waitForExistence(timeout: 5), app.debugDescription)
        let addLabel = app.buttons["Add mail label"]
        for _ in 0..<4 where !addLabel.isHittable { app.swipeUp() }
        addLabel.tap()
        XCTAssertTrue(app.textFields["Title"].waitForExistence(timeout: 5), app.debugDescription)
        let toggle = app.switches["labels.editor.autoDone"]
        XCTAssertTrue(toggle.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(toggle.isEnabled, "it needs Smart Inbox first")
        let note = app.staticTexts.containing(NSPredicate(format: "label CONTAINS %@", "skips the Inbox and is marked Done")).firstMatch
        XCTAssertTrue(note.exists || toggle.label.contains("skips the Inbox and is marked Done"), app.debugDescription)
        XCTAssertFalse(app.staticTexts.containing(NSPredicate(format: "label CONTAINS %@", "on your Mac")).firstMatch.exists)
        // Smart Inbox needs a description, then the switch itself (a tap on its words doesn't flip it).
        let description = app.textFields["labels.editor.description"]
        XCTAssertTrue(description.waitForExistence(timeout: 5), app.debugDescription)
        description.tap()
        description.typeText("Offers and deals")
        let smartInbox = app.switches["labels.editor.smartInbox"]
        XCTAssertTrue(smartInbox.waitForExistence(timeout: 5), app.debugDescription)
        smartInbox.switches.firstMatch.tap()
        let enabled = expectation(for: NSPredicate(format: "isEnabled == true"), evaluatedWith: toggle)
        XCTAssertEqual(XCTWaiter().wait(for: [enabled], timeout: 5), .completed,
                       "the iPhone runs it now, with Smart Inbox on: \(app.debugDescription)")
    }

    func testDiscardUndoRestoresDraft() {
        let app = launchRealistic()
        _ = openNewMessage(in: app)
        let subject = app.textFields["Subject"]
        subject.tap()
        subject.typeText("Keep this note")
        app.buttons["compose.close"].press(forDuration: 1.2)
        let discard = app.buttons["Discard Draft"]
        XCTAssertTrue(discard.waitForExistence(timeout: 5), app.debugDescription)
        discard.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Draft discarded"].waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["mailbox.undo"].tap()
        XCTAssertTrue(subject.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(subject.value as? String, "Keep this note")
    }

    func testSignaturesOpenFromSettings() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SIGNATURES": "1"])
        back(in: app)
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.signatures"]
        for _ in 0..<4 where !section.isHittable { app.swipeUp() }
        section.tap()
        XCTAssertTrue(app.navigationBars["Signatures"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["signatures.row.fixture-work"].exists, app.debugDescription)
        XCTAssertTrue(app.staticTexts["Stored on this iPhone."].exists, app.debugDescription)
    }

    // MARK: Bulk select and Get Me To Zero

    /// Long-presses `row` and chooses Select: the selection bar takes the nav's place.
    func select(_ row: XCUIElement, in app: XCUIApplication) {
        XCTAssertTrue(row.waitForExistence(timeout: 10), app.debugDescription)
        row.press(forDuration: 1.0)
        let select = app.buttons["mailbox.row.select"]
        XCTAssertTrue(select.waitForExistence(timeout: 5), app.debugDescription)
        select.tap()
        XCTAssertTrue(app.descendants(matching: .any)["mail.selection.bar"].waitForExistence(timeout: 5), app.debugDescription)
    }

    func testSelectFromLongPressThenDoneShowsCountToastAndUndoes() {
        let app = launchRealistic()
        let maria = row("Maria Chen, Re: Quarterly planning", in: app)
        select(maria, in: app)
        XCTAssertFalse(navItem("avatar", in: app).exists, "the bar stands in for the nav")
        let tom = rowContaining("Dinner on Saturday?", in: app)
        tom.tap()
        let count = app.staticTexts["mail.selection.count"]
        XCTAssertTrue(waitUntil(timeout: 3) { count.label == "2 selected" }, count.label)
        app.buttons["mail.selection.done"].tap()
        XCTAssertTrue(app.staticTexts["2 Done"].waitForExistence(timeout: 3), app.debugDescription)
        XCTAssertFalse(maria.exists, "the rows leave the list")
        XCTAssertTrue(navItem("avatar", in: app).exists, "selecting ends with the batch")
        app.buttons["mailbox.undo"].tap()
        XCTAssertTrue(maria.waitForExistence(timeout: 5), "Undo brings them back")
        XCTAssertTrue(rowContaining("Dinner on Saturday?", in: app).exists)
    }

    func testBatchTrashAsksNothing() {
        let app = launchRealistic()
        let tom = rowContaining("Dinner on Saturday?", in: app)
        select(tom, in: app)
        app.buttons["mail.selection.trash"].tap()
        // Straight to the toast, inside its 4 s Undo window.
        XCTAssertTrue(app.staticTexts["Moved to Trash"].waitForExistence(timeout: 3), app.debugDescription)
        XCTAssertFalse(app.alerts.firstMatch.exists, "no confirmation")
        XCTAssertFalse(tom.exists)
        app.buttons["mailbox.undo"].tap()
        XCTAssertTrue(tom.waitForExistence(timeout: 5))
    }

    /// A Direct account's batch Remind Me runs on this device (decision 19): the picker, not the Sync sheet.
    func testBatchRemindMeOnDirectOpensThePicker() {
        let app = launchRealistic()
        select(rowContaining("Dinner on Saturday?", in: app), in: app)
        app.buttons["mail.selection.remindMe"].tap()
        XCTAssertTrue(app.buttons["remind.row.preset.tomorrow"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(app.staticTexts["remind.header"].label, "Comes back on this device")
        XCTAssertFalse(app.buttons["needsSync.notNow"].exists)
    }

    func testCancelClearsSelection() {
        let app = launchRealistic()
        let maria = row("Maria Chen, Re: Quarterly planning", in: app)
        select(maria, in: app)
        rowContaining("Dinner on Saturday?", in: app).tap()
        app.buttons["mail.selection.cancel"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["mail.selection.bar"].waitForNonExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(navItem("avatar", in: app).waitForExistence(timeout: 5))
        select(maria, in: app)
        XCTAssertEqual(app.staticTexts["mail.selection.count"].label, "1 selected", "nothing stayed selected")
    }

    /// ⋯ › Get Me To Zero on the Inbox: one Done batch over the old mail, with Undo for 30 s, longer
    /// than any other toast's.
    func testGetMeToZeroFromMoreRunsOneBatchWithThirtySecondGrace() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_OLD_MAIL_COUNT": "12"])
        app.buttons["mailbox.toolbar.more"].tap()
        let item = app.buttons["mailbox.more.getMeToZero"]
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
        let summary = app.staticTexts["getMeToZero.summary"]
        XCTAssertTrue(summary.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 10) { summary.label == "12 conversations will be marked Done." }, summary.label)
        app.buttons["getMeToZero.confirm"].tap()
        XCTAssertTrue(app.staticTexts["12 Done"].waitForExistence(timeout: 10), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(15))
        XCTAssertTrue(app.staticTexts["12 Done"].exists, "Undo still offered after 15 s")
        app.buttons["mailbox.undo"].tap()
        XCTAssertTrue(app.staticTexts["12 Done"].waitForNonExistence(timeout: 5))
    }

    /// A large Done says so above the pill while it commits.
    func testStatusLineWhileCommitting() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_OLD_MAIL_COUNT": "60"])
        app.buttons["mailbox.toolbar.more"].tap()
        app.buttons["mailbox.more.getMeToZero"].tap()
        let summary = app.staticTexts["getMeToZero.summary"]
        XCTAssertTrue(waitUntil(timeout: 10) { summary.label == "60 conversations will be marked Done." }, summary.label)
        app.buttons["getMeToZero.confirm"].tap()
        let status = app.staticTexts["mail.status-line"]
        XCTAssertTrue(status.waitForExistence(timeout: 45), app.debugDescription)
        XCTAssertTrue(status.label.hasPrefix("Marking"), status.label)
    }

    /// Gmail's Done is its primary removal; the bar's Trash still moves Gmail mail to Trash.
    func testBatchTrashOnGmailMovesToTrash() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_GMAIL_ACCOUNT": "1"])
        let gmail = rowContaining("Gmail fixture note", in: app)
        select(gmail, in: app)
        app.buttons["mail.selection.trash"].tap()
        XCTAssertTrue(app.staticTexts["Moved to Trash"].waitForExistence(timeout: 3), app.debugDescription)
        XCTAssertFalse(app.staticTexts["Done"].exists, "not marked Done")
    }

    /// Gmail first, then an IMAP row: each is resolved on its own, and both go to Trash.
    func testBatchTrashOnMixedGmailAndIMAPMovesBothToTrash() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_GMAIL_ACCOUNT": "1"])
        select(rowContaining("Gmail fixture note", in: app), in: app)
        rowContaining("Dinner on Saturday?", in: app).tap()
        app.buttons["mail.selection.trash"].tap()
        XCTAssertTrue(app.staticTexts["Moved 2 to Trash"].waitForExistence(timeout: 3), app.debugDescription)
        XCTAssertFalse(app.staticTexts["2 Done"].exists)
    }

    /// No bulk permanent delete: in Trash, the bar has no Trash.
    func testTrashFolderSelectionHasNoTrash() {
        let app = launchRealistic()
        tapDrawerRow("trash", in: app)
        select(rowContaining("Last chance: 50% off", in: app), in: app)
        XCTAssertFalse(app.buttons["mail.selection.trash"].exists, app.debugDescription)
    }

    /// In Done the bar offers Not done, which brings the mail back to its Inbox.
    func testBatchNotDoneInDone() {
        let app = launchRealistic()
        tapDrawerRow("done", in: app)
        XCTAssertTrue(app.navigationBars["Done"].waitForExistence(timeout: 5), app.debugDescription)
        select(rowContaining("Your weekly Figma digest", in: app), in: app)
        XCTAssertFalse(app.buttons["mail.selection.done"].exists, "no Done on mail that's Done")
        app.buttons["mail.selection.notDone"].tap()
        XCTAssertTrue(app.staticTexts["Not done"].waitForExistence(timeout: 3), app.debugDescription)
    }

    /// Labels are per account: a selection across accounts has no Label.
    func testBatchLabelHiddenAcrossAccounts() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_GMAIL_ACCOUNT": "1"])
        let tom = rowContaining("Dinner on Saturday?", in: app)
        select(tom, in: app)
        XCTAssertTrue(app.buttons["mail.selection.label"].exists, app.debugDescription)
        rowContaining("Gmail fixture note", in: app).tap()
        XCTAssertTrue(app.buttons["mail.selection.label"].waitForNonExistence(timeout: 3), app.debugDescription)
        XCTAssertFalse(app.buttons["mail.selection.move"].exists)
    }

    /// What was said into a composer that closed is kept: a toast offers Copy, and nothing goes
    /// to the clipboard unless Copy is tapped.
    func testDictationFromAClosedComposerOffersCopy() {
        let app = launchRealistic(arguments: ["-Plainpost.ai.selectedProviderID", "off"],
                                  environment: ["PLAINPOST_UI_TEST_VOICE": "fake"])
        _ = openNewMessage(in: app)
        app.buttons["compose.voice"].tap()
        XCTAssertTrue(app.buttons["compose.voice.stop"].waitForExistence(timeout: 10), app.debugDescription)
        app.buttons["compose.close"].tap()
        XCTAssertTrue(app.staticTexts["Dictation saved"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["mail.toast.dictation.copy"].exists)
        // Past the sheet sliding away, so the tap lands on the toast where it settles.
        XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].waitForExistence(timeout: 5), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1.5))
        app.buttons["mail.toast.dictation.dismiss"].tap()
        XCTAssertTrue(app.staticTexts["Dictation saved"].waitForNonExistence(timeout: 3), app.debugDescription)
    }

    /// Read-only mail offers Select only as disabled.
    func testSelectIsOffOnReadOnlyMail() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_READ_ONLY_MAIL": "1"])
        let tom = rowContaining("Dinner on Saturday?", in: app)
        XCTAssertTrue(tom.waitForExistence(timeout: 10), app.debugDescription)
        tom.press(forDuration: 1.0)
        let select = app.buttons["mailbox.row.select"]
        XCTAssertTrue(select.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(select.isEnabled)
    }

    /// The reply card stays two rows: no signature line at all. The page shows it, with its
    /// chevrons.
    func testReplyCardHasNoSignatureRow() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SIGNATURES": "1"])
        openMaria(in: app)
        openReplyCard(in: app)
        let signature = app.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH 'compose.signature.'"))
        XCTAssertEqual(signature.count, 0, "the card has no signature line: \(app.debugDescription)")
        app.buttons["compose.expand"].tap()
        XCTAssertTrue(app.buttons["compose.signature.next"].waitForExistence(timeout: 10), app.debugDescription)
    }

    // MARK: Helpers

    func launchRealistic(arguments: [String] = [], environment: [String: String] = [:]) -> XCUIApplication {
        let app = XCUIApplication()
        // All on whatever an earlier run left in the app's defaults (a test that turns it off and failed).
        app.launchArguments += ["-inboxSplits.showsAllTab", "YES"] + arguments
        app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        for (key, value) in environment { app.launchEnvironment[key] = value }
        app.launch()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 120), app.debugDescription)
        return app
    }

    func launchNode(_ environment: [String: String] = [:], arguments: [String] = []) -> XCUIApplication {
        let app = XCUIApplication()
        app.launchArguments += arguments
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_DEBUG_NODE_SINGLE_ACCOUNT"] = "1"
        for (key, value) in environment { app.launchEnvironment[key] = value }
        app.launch()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 120), app.debugDescription)
        return app
    }

    func row(_ labelPrefix: String, in app: XCUIApplication) -> XCUIElement {
        app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", labelPrefix)).firstMatch
    }

    /// Opens the list of mailboxes over the mail.
    func showDrawer(in app: XCUIApplication) {
        guard !app.navigationBars["Mailboxes"].exists else { return }
        app.buttons["mail.topbar.menu"].tap()
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5), app.debugDescription)
    }

    /// Scrolls the open drawer until `element` is on screen: its rows are built as they appear.
    func scrollDrawer(to element: XCUIElement, in app: XCUIApplication) {
        let list = app.collectionViews["mail.drawer.list"]
        for _ in 0..<12 where !(element.exists && element.isHittable) {
            list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.7))
                .press(forDuration: 0.05, thenDragTo: list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.45)))
        }
        XCTAssertTrue(element.exists && element.isHittable, app.debugDescription)
    }

    /// Whether an account's folders show is kept across launches, so a failed run can leave it
    /// collapsed: a test that needs its folders opens it first.
    func expandWorkAccount(in app: XCUIApplication) {
        let account = app.buttons["mailboxes.account.realistic-fixture-work"]
        scrollDrawer(to: account, in: app)
        if (account.value as? String)?.hasPrefix("Collapsed") == true { account.tap() }
    }

    /// Toggles Unread Only in the list's ⋯.
    func setUnreadOnly(in app: XCUIApplication) {
        app.buttons["mailbox.toolbar.more"].tap()
        let toggle = app.buttons["Unread Only"]
        XCTAssertTrue(toggle.waitForExistence(timeout: 3), app.debugDescription)
        toggle.tap()
    }

    func back(in app: XCUIApplication) {
        app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()
    }

    /// Polls `condition` on the main actor until it holds or `timeout` passes.
    func waitUntil(timeout: TimeInterval, _ condition: () -> Bool) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if condition() { return true }
            RunLoop.current.run(until: Date().addingTimeInterval(0.2))
        }
        return condition()
    }

    /// Taps a Smart Inbox split chip (`mailbox.chip.<id>`) and waits for it to be chosen.
    /// The pill keeps the chosen split under its lens, in its middle: a split out of sight is reached as
    /// a person reaches it, by choosing the one at the edge towards it until it shows.
    func showSplit(_ id: String, in app: XCUIApplication) {
        let chip = app.buttons["mailbox.chip.\(id)"]
        XCTAssertTrue(app.buttons["mailbox.chip.important"].waitForExistence(timeout: 10)
            || app.buttons["mailbox.chip.all"].waitForExistence(timeout: 1), app.debugDescription)
        var towardsStart = true
        for _ in 0..<8 where !(chip.exists && chip.isHittable) {
            let shown = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'mailbox.chip.'")).allElementsBoundByIndex
                .filter(\.isHittable).sorted { $0.frame.minX < $1.frame.minX }
            guard let edge = towardsStart ? shown.first : shown.last else { break }
            if edge.isSelected { towardsStart = false; continue }
            edge.tap()
            RunLoop.current.run(until: Date().addingTimeInterval(0.6))
        }
        XCTAssertTrue(chip.waitForExistence(timeout: 5), app.debugDescription)
        chip.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { chip.isSelected }, "the \(id) chip was not chosen")
    }

    func openMaria(in app: XCUIApplication) {
        let maria = row("Maria Chen, Re: Quarterly planning", in: app)
        XCTAssertTrue(maria.waitForExistence(timeout: 10), app.debugDescription)
        maria.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
    }

    /// Taps the reply pill's Reply and waits for the reply card over the conversation.
    func openReplyCard(in app: XCUIApplication) {
        let reply = app.buttons["conversation.toolbar.reply"]
        XCTAssertTrue(reply.waitForExistence(timeout: 10), app.debugDescription)
        reply.tap()
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForExistence(timeout: 10), app.debugDescription)
    }

    /// Opens the reply card, then ↗ to the full page, where To and Cc are fields.
    func openReplyPage(in app: XCUIApplication) {
        openReplyCard(in: app)
        app.buttons["compose.expand"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10), app.debugDescription)
    }

    /// Taps the card's ✕ and waits for the card to go.
    func closeReplyCard(in app: XCUIApplication) {
        let close = app.buttons["compose.close"]
        XCTAssertTrue(close.waitForExistence(timeout: 5), "the card's ✕: \(app.debugDescription)")
        close.tap()
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForNonExistence(timeout: 10), app.debugDescription)
    }

    /// Opens compose's + menu and taps its item `identifier`.
    func choosePlusItem(_ identifier: String, in app: XCUIApplication) {
        let plus = app.buttons["compose.plus"]
        XCTAssertTrue(plus.waitForExistence(timeout: 10), app.debugDescription)
        plus.tap()
        let item = app.buttons[identifier]
        XCTAssertTrue(item.waitForExistence(timeout: 5), app.debugDescription)
        item.tap()
    }

    /// The realistic fixture answering with the deterministic local AI, since simulators have
    /// no on-device model.
    func launchRealisticWithAI(environment: [String: String] = [:]) -> XCUIApplication {
        var merged = environment
        merged["PLAINPOST_UI_TEST_AI_PROVIDER"] = "deterministic"
        return launchRealistic(environment: merged)
    }

    /// Taps ✦ and waits for the conversation chat with its Summarize suggestion, starting a new
    /// chat when an earlier run left one saved for this conversation.
    @discardableResult
    func openConversationAI(in app: XCUIApplication) -> XCUIElement {
        let button = app.buttons["conversation.toolbar.ai"]
        XCTAssertTrue(button.waitForExistence(timeout: 10), app.debugDescription)
        button.tap()
        // New chat shows only once the chat has something in it: Close says the sheet is up.
        XCTAssertTrue(app.buttons["ask-mail.close"].waitForExistence(timeout: 10), app.debugDescription)
        let summarize = app.buttons["Summarize this conversation"]
        if !summarize.waitForExistence(timeout: 2) { app.buttons["New chat"].tap() }
        XCTAssertTrue(summarize.waitForExistence(timeout: 10), app.debugDescription)
        return summarize
    }

    /// The realistic fixture whose agent chats answer from the scripted UI-test agent: it
    /// searches for the question, lists what it found, and offers two follow-ups.
    func launchRealisticWithScriptedAgent(readOnly: Bool = false) -> XCUIApplication {
        var environment = ["PLAINPOST_UI_TEST_AGENT": "scripted"]
        if readOnly { environment["PLAINPOST_UI_TEST_READ_ONLY_MAIL"] = "1" }
        return launchRealisticWithAI(environment: environment)
    }

    /// The text field of whichever chat sheet is open.
    func chatField(in app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any)["parley.composer.field"]
    }

    /// The first message row the agent listed, in whichever chat sheet is open.
    func sourceRow(in app: XCUIApplication) -> XCUIElement {
        app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "ask-mail.source.")).firstMatch
    }

    /// Types `question` into the open chat and sends it.
    func ask(_ question: String, in app: XCUIApplication) {
        let field = chatField(in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 10), app.debugDescription)
        field.tap()
        field.typeText(question)
        app.buttons["Send"].tap()
    }

    /// Opens Ask Mail on a fresh chat, asks `question`, and returns the first message row the
    /// agent listed.
    func askMailListing(_ question: String, in app: XCUIApplication) -> XCUIElement {
        app.buttons["mail.nav.ask-mail"].tap()
        XCTAssertTrue(app.buttons["ask-mail.close"].waitForExistence(timeout: 10), app.debugDescription)
        // A chat saved by an earlier run would list other rows. New chat shows only over one.
        let newChat = app.buttons["New chat"]
        if newChat.exists { newChat.tap() }
        ask(question, in: app)
        let row = sourceRow(in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)
        return row
    }

    // MARK: Milestone 1

    func testLaunchOpensSmartInboxAndBackShowsMailboxes() {
        let app = launchRealistic()
        XCTAssertTrue(row("Maria Chen, Re: Quarterly planning", in: app).waitForExistence(timeout: 5), app.debugDescription)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5))
        for id in ["inbox", "starred", "done", "muted"] {
            XCTAssertTrue(app.buttons["mailboxes.row.\(id)"].exists, "missing Mailboxes row \(id)")
        }
        XCTAssertFalse(app.buttons["mailbox.toolbar.command-center"].exists)
        XCTAssertFalse(app.staticTexts["Plainpost"].exists, "no sidebar title on iPhone")
        XCTAssertFalse(app.buttons["mailboxes.account-switcher"].exists, "Mailboxes has no account switcher; Settings switches accounts")
    }

    func testConversationBackWalksOneLevelAtATime() {
        let app = launchRealistic()
        openMaria(in: app)
        XCTAssertTrue(app.navigationBars["3 Messages"].exists)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5))
        XCTAssertFalse(app.navigationBars["Mailboxes"].exists, "one Back must not reach Mailboxes")
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5))
    }

    func testConversationShowsNewestFirstWithItsActions() {
        let app = launchRealistic()
        openMaria(in: app)
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "Good catch — updated")).firstMatch
            .waitForExistence(timeout: 5), app.debugDescription)
        // Superhuman's two glass rows: the reply pill (Reply, ↩ ▾ for the other replies, and ✦
        // at its end); then Mark Unread, Done, Star and the ⌃⌄ menu. No round Compose (8c6de424a).
        XCTAssertFalse(app.buttons["conversation.toolbar.compose"].exists, "Compose is the lists'")
        for id in ["reply", "ai", "mark-unread", "done", "star", "actions"] {
            XCTAssertTrue(app.buttons["conversation.toolbar.\(id)"].exists, "missing \(id): \(app.debugDescription)")
        }
        XCTAssertTrue(app.buttons["conversation.reply-mode"].exists)
        XCTAssertTrue(app.buttons["conversation.toolbar.remind"].exists, "Remind Me shows on every account")
        XCTAssertFalse(app.buttons["conversation.toolbar.remove"].exists, "Done archives; Delete is in ⌃⌄")
        attach(app, "conversation-glass-rows")
        // ⌃⌄ holds what the bar doesn't: Delete, which a non-Gmail account's mail went to
        // before, and Customize Actions. It doesn't open another conversation.
        app.buttons["conversation.toolbar.actions"].tap()
        XCTAssertTrue(app.buttons["conversation.more.customize"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["conversation.more.move"].exists, app.debugDescription)
        let delete = app.buttons["conversation.more.delete"]
        XCTAssertTrue(delete.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(delete.label, "Delete")
    }

    /// Background sync and snapshot refreshes while ⌃⌄ is open must not rebuild the presented
    /// menu, stall animations, or swallow a single tap on Delete.
    func testDeleteFromConversationOverflowMenuCompletesOnOneTapDuringRefreshes() {
        let app = launchRealistic(environment: [
            "PLAINPOST_UI_TEST_VERIFICATION_CODE_MAIL": "1",
            "PLAINPOST_UI_TEST_CONVERSATION_REPROJECT_MS": "200",
        ])
        showSplit("notifications", in: app)
        let codeMail = row("GitHub, [GitHub] Please verify your device", in: app)
        XCTAssertTrue(codeMail.waitForExistence(timeout: 10), app.debugDescription)
        codeMail.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10), app.debugDescription)
        app.buttons["conversation.toolbar.actions"].tap()
        let delete = app.buttons["conversation.more.delete"]
        XCTAssertTrue(delete.waitForExistence(timeout: 5), app.debugDescription)
        delete.tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5),
                      "Did not pop back to Inbox after 1 tap on Delete while re-rendering: \(app.debugDescription)")
        XCTAssertTrue(app.buttons["mailbox.undo"].waitForExistence(timeout: 5),
                      "Delete offered no Undo toast: \(app.debugDescription)")
        XCTAssertFalse(app.staticTexts["mailbox.reader.subject"].exists)
        XCTAssertFalse(app.buttons["conversation.more.delete"].exists)
    }

    /// A sign-in code mail offers its code above the conversation; Copy confirms, then resets.
    func testVerificationCodeBannerCopiesTheCode() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_VERIFICATION_CODE_MAIL": "1"])
        // A sign-in code is a security mail: the Notifications split's.
        showSplit("notifications", in: app)
        let codeMail = row("GitHub, [GitHub] Please verify your device", in: app)
        XCTAssertTrue(codeMail.waitForExistence(timeout: 10), app.debugDescription)
        codeMail.tap()
        let banner = app.descendants(matching: .any)["conversation.verificationCode"]
        XCTAssertTrue(banner.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(banner.label, "Verification code 482913")
        let copy = app.buttons["conversation.verificationCode.copy"]
        XCTAssertEqual(copy.label, "Copy")
        let before = XCTAttachment(screenshot: app.screenshot())
        before.name = "verification-code-banner"
        before.lifetime = .keepAlways
        add(before)

        copy.tap()
        XCTAssertTrue(waitUntil(timeout: 2) { copy.label == "Copied" }, app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(0.5))
        let after = XCTAttachment(screenshot: app.screenshot())
        after.name = "verification-code-copied"
        after.lifetime = .keepAlways
        add(after)
        XCTAssertTrue(waitUntil(timeout: 5) { copy.label == "Copy" }, app.debugDescription)

        back(in: app)
        showSplit("important", in: app)
        openMaria(in: app)
        XCTAssertFalse(banner.exists, "a conversation without a code shows no banner")
    }

    /// ✦ opens the conversation's agent chat, Summarize first, tall enough for all of it: every
    /// suggestion shows above the scope chip. Drafting a reply is the reply pill's, not a chip.
    func testConversationAIOpensTheChatWithSummarizeFirst() {
        let app = launchRealistic()
        openMaria(in: app)
        let summarize = openConversationAI(in: app)
        XCTAssertTrue(summarize.isHittable)
        XCTAssertFalse(app.buttons["Draft reply"].exists, app.debugDescription)
        let want = app.buttons["What do they want from me?"]
        XCTAssertTrue(want.exists, app.debugDescription)
        let translate = app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", "Translate to")).firstMatch
        XCTAssertTrue(translate.exists, app.debugDescription)
        let scope = app.buttons["parley.composer.scope"]
        XCTAssertTrue(scope.waitForExistence(timeout: 5), app.debugDescription)
        for chip in [summarize, translate, want] {
            XCTAssertLessThan(chip.frame.maxY, scope.frame.minY, "\(chip.label) is cut off by the composer")
        }
        capture("conversation-ai-open", in: app)
    }

    func testTranslateClosesTheSheetAndShowOriginalRestores() {
        let app = launchRealisticWithAI()
        openMaria(in: app)
        let summarize = openConversationAI(in: app)
        app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", "Translate to")).firstMatch.tap()
        XCTAssertTrue(summarize.waitForNonExistence(timeout: 10), "Translate closes the sheet")
        let pill = app.descendants(matching: .any)["conversation.translation-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 30), app.debugDescription)
        let showOriginal = app.buttons["conversation.translation-pill.show-original"]
        XCTAssertTrue(showOriginal.waitForExistence(timeout: 30), app.debugDescription)
        showOriginal.tap()
        XCTAssertTrue(pill.waitForNonExistence(timeout: 10))
    }

    /// A question about the conversation is answered in the sheet, with follow-ups under it.
    func testAskAboutThisConversationAnswersInTheSheet() {
        let app = launchRealisticWithScriptedAgent()
        openMaria(in: app)
        openConversationAI(in: app)
        let field = chatField(in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 10), app.debugDescription)
        field.tap()
        field.typeText("When is the meeting?")
        app.buttons["Send"].tap()
        XCTAssertTrue(app.buttons["Show more like this"].waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue(app.buttons["New chat"].exists, "the answer stays in the sheet")
    }

    /// Maria's thread is just her and the user, so Reply All, which would reach no one else, is hidden.
    func testReplyMenuOffersReplyForwardAndDraftWithAIButNoReplyAllOneToOne() {
        let app = launchRealisticWithAI()
        openMaria(in: app)
        app.buttons["conversation.reply-mode"].tap()
        XCTAssertTrue(app.buttons["conversation.reply-menu.reply"].waitForExistence(timeout: 5))
        XCTAssertFalse(app.buttons["conversation.reply-menu.reply-all"].exists)
        XCTAssertTrue(app.buttons["conversation.reply-menu.forward"].exists)
        let draft = app.buttons["conversation.reply-menu.draft-with-ai"]
        XCTAssertTrue(draft.exists)
        XCTAssertEqual(draft.label, "Draft Reply with AI")
        XCTAssertFalse(app.buttons["conversation.reply-menu.translate"].exists)
    }

    /// The Reply menu's Draft with AI opens a reply and fills its body with the AI draft.
    func testReplyMenuDraftWithAIOpensAReplyWithTheDraft() {
        let app = launchRealisticWithAI()
        openMaria(in: app)
        app.buttons["conversation.reply-mode"].tap()
        let item = app.buttons["conversation.reply-menu.draft-with-ai"]
        XCTAssertTrue(item.waitForExistence(timeout: 5))
        XCTAssertTrue(waitUntil(timeout: 10) { item.isEnabled }, "Draft with AI waits for the thread")
        item.tap()
        // It opens the reply card, which names who it goes to.
        let recipients = app.buttons["compose.card.recipients"]
        XCTAssertTrue(recipients.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(recipients.label.contains("Maria Chen"),
                      "the reply goes to Maria, who wrote the newest message: \(recipients.label)")
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 30) { (body.value as? String)?.contains("Tuesday works for me") == true },
                      "composer body: \(body.value ?? "")")
        // The page shows Maria as the To token.
        app.buttons["compose.expand"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10), app.debugDescription)
        let mariaToken = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND identifier CONTAINS %@",
            "compose.token.to.", "maria.chen@northwind.example"
        )).firstMatch
        XCTAssertTrue(mariaToken.waitForExistence(timeout: 5), app.debugDescription)
    }

    func testReplyMenuDraftWithAIIsHiddenWhenAIIsUnavailable() {
        let app = launchRealistic(environment: ["PLAINPOST_AI_AVAILABILITY_UI_ACCEPTANCE": "model-not-ready"])
        openMaria(in: app)
        app.buttons["conversation.reply-mode"].tap()
        XCTAssertTrue(app.buttons["conversation.reply-menu.reply"].waitForExistence(timeout: 5))
        XCTAssertFalse(app.buttons["conversation.reply-menu.draft-with-ai"].exists)
    }

    /// Reply opens the reply card over the conversation, in place of the bottom bar, writing in
    /// the body; ↗ makes it the full page with the same reply.
    func testReplyOpensTheReplyCardWhichExpandsToTheSheet() {
        let app = launchRealistic()
        openMaria(in: app)
        attach(app, "conversation-reply-pill")
        app.buttons["conversation.toolbar.reply"].tap()
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["compose.card.recipients"].label.contains("Maria Chen"), app.buttons["compose.card.recipients"].label)
        XCTAssertFalse(app.buttons["conversation.toolbar.reply"].exists, "the card stands in for the reply pill")
        XCTAssertFalse(app.buttons["conversation.toolbar.done"].exists, "and for the action capsule")
        XCTAssertTrue(app.buttons["compose.plus"].exists && app.buttons["compose.send"].exists, app.debugDescription)
        // Send is always lit (a2be530da); a press that can't send says why above it.
        XCTAssertTrue(app.buttons["compose.send"].isEnabled, "Send stays lit with nothing to send")
        let body = app.textViews["compose.body"]
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value(forKey: "hasKeyboardFocus") as? Bool) == true },
                      "the card opens writing: \(app.debugDescription)")
        attach(app, "reply-card-empty")
        app.typeText("Thanks Maria, Thursday works.\nI'll bring the numbers.")
        XCTAssertTrue(waitUntil(timeout: 5) { app.buttons["compose.send"].isEnabled })
        attach(app, "reply-card-written")

        app.buttons["compose.plus"].tap()
        XCTAssertTrue(app.buttons["compose.attach"].waitForExistence(timeout: 5), app.debugDescription)
        attach(app, "reply-card-plus-menu")
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.2)).tap()

        app.buttons["compose.expand"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10), app.debugDescription)
        let mariaToken = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND identifier CONTAINS %@",
            "compose.token.to.", "maria.chen@northwind.example"
        )).firstMatch
        XCTAssertTrue(mariaToken.waitForExistence(timeout: 5), "Reply must address Maria: \(app.debugDescription)")
        XCTAssertFalse(app.textFields["Subject"].exists, "a reply keeps its subject without showing it")
        XCTAssertTrue(app.buttons["compose.card.mode"].exists, "the page keeps the reply's ↩ ▾")
        XCTAssertTrue(((app.textViews["compose.body"].value as? String) ?? "").hasPrefix("Thanks Maria"), "the page holds what the card had")
        attach(app, "reply-sheet-expanded")
    }

    /// A new message opens as the page: From, To, Subject, the body, + · ✦ and Send.
    func testNewMessageOpensAsThePage() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.textFields["Subject"].exists)
        XCTAssertTrue(app.buttons["compose.plus"].exists && app.buttons["compose.send"].exists, app.debugDescription)
        attach(app, "new-message-page")
    }

    /// The card's body offers Paste on a long-press, as any text view does.
    func testTheReplyCardBodyOffersPaste() {
        let app = launchRealistic()
        openMaria(in: app)
        app.buttons["conversation.toolbar.reply"].tap()
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        UIPasteboard.general.string = "Pasted line"
        body.press(forDuration: 1)
        let paste = app.menuItems["Paste"]
        XCTAssertTrue(paste.waitForExistence(timeout: 5), app.debugDescription)
        paste.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value as? String)?.contains("Pasted line") == true },
                      "body: \(body.value ?? "")")
    }

    /// Leaving the conversation closes its card; the reply waits in Drafts.
    func testLeavingTheConversationClosesTheReplyCard() {
        let app = launchRealistic()
        openMaria(in: app)
        app.buttons["conversation.toolbar.reply"].tap()
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForExistence(timeout: 10), app.debugDescription)
        app.typeText("Draft for later")
        back(in: app)
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForNonExistence(timeout: 5), app.debugDescription)
        openMaria(in: app)
        XCTAssertTrue(app.buttons["conversation.toolbar.reply"].waitForExistence(timeout: 10), "the glass rows are back")
    }

    /// Every message of a conversation shows in full, newest first: no folded rows, no "N earlier
    /// messages", and a tap on a header folds nothing (the name opens the sender's card instead).
    func testEveryMessageShowsInFull() {
        let app = launchRealistic()
        openMaria(in: app)
        let bodies = ["Good catch — updated", "Section 3 is missing the two contractor roles", "Attached is the draft agenda"]
        func body(_ text: String) -> XCUIElement {
            app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", text)).firstMatch
        }
        XCTAssertTrue(body(bodies[0]).waitForExistence(timeout: 10), app.debugDescription)
        for text in bodies.dropFirst() {
            for _ in 0..<4 where !body(text).exists { app.swipeUp() }
            XCTAssertTrue(body(text).exists, "\(text) shows in full: \(app.debugDescription)")
        }
        XCTAssertFalse(app.buttons["conversation.earlier"].exists)
        XCTAssertEqual(app.buttons.matching(identifier: "conversation.message.recipients-collapse").count, 0)
        attach(app, "conversation-all-messages")
    }

    /// "to …" under the sender opens the People sheet: From, Reply-To, To and Cc, each person with
    /// their whole address, the reader's own as "Me" over the address; a row pushes that person's
    /// card inside the sheet, where Unsubscribe (the sender's alone) doesn't show.
    func testRecipientsLineOpensThePeopleSheet() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_PEOPLE_MAIL": "1"])
        openPeopleMail(in: app)
        let summary = app.buttons.matching(identifier: "conversation.message.recipients-summary").firstMatch
        XCTAssertTrue(summary.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(summary.label.hasPrefix("to Me"), summary.label)
        summary.tap()
        XCTAssertTrue(app.navigationBars["People"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["message-details.done"].exists, "no Details sheet")
        for section in ["from", "reply-to", "to"] {
            XCTAssertTrue(firstAny("people.section.\(section)", in: app).exists, "missing \(section): \(app.debugDescription)")
        }
        let me = firstAny("people.person.reader@example.test", in: app)
        XCTAssertTrue(me.exists, app.debugDescription)
        XCTAssertEqual(me.label, "Me, reader@example.test", "the own address shows under Me")
        attach(app, "people-sheet")
        // The sheet opens at half height; the rest of the list is a swipe away.
        firstAny("people.list", in: app).swipeUp()
        XCTAssertTrue(firstAny("people.section.cc", in: app).waitForExistence(timeout: 5), app.debugDescription)
        let long = firstAny("people.person.very.long.mailbox.name.for.wrapping@studio-north-wind-collective.example", in: app)
        XCTAssertTrue(long.exists, app.debugDescription)
        attach(app, "people-sheet-end")
        firstAny("people.list", in: app).swipeDown()

        let maria = firstAny("people.person.maria.chen@northwind.example", in: app)
        maria.tap()
        XCTAssertTrue(firstAny("contact.sheet", in: app).waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.staticTexts["contact.name"].label.contains("maria.chen@northwind.example"), app.debugDescription)
        XCTAssertFalse(app.buttons["contact.unsubscribe"].exists, "only the sender's card offers Unsubscribe")
        attach(app, "people-contact-card")
        // The card's own Back, in the sheet's bar (not the conversation's behind it).
        app.navigationBars["maria.chen@northwind.example"].buttons.firstMatch.tap()
        XCTAssertTrue(app.navigationBars["People"].waitForExistence(timeout: 5), "back to the list: \(app.debugDescription)")
        app.buttons["people.close"].tap()
        XCTAssertTrue(app.navigationBars["People"].waitForNonExistence(timeout: 5))
    }

    /// The sender's name (and their avatar) opens their contact card at once.
    func testSenderNameOpensTheirContactCard() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_PEOPLE_MAIL": "1"])
        openPeopleMail(in: app)
        let name = app.buttons.matching(identifier: "conversation.message.sender").firstMatch
        XCTAssertTrue(name.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(name.label, "Three.js Journey")
        name.tap()
        XCTAssertTrue(firstAny("contact.sheet", in: app).waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(app.staticTexts["contact.name"].label, "Three.js Journey")
        XCTAssertEqual(app.staticTexts.matching(identifier: "contact.address").firstMatch.label, "contact@threejs-journey.com")
        attach(app, "sender-contact-card")
        app.buttons["contact.close"].tap()
        XCTAssertTrue(firstAny("contact.sheet", in: app).waitForNonExistence(timeout: 5))
    }

    func firstAny(_ id: String, in app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any).matching(identifier: id).firstMatch
    }

    /// Opens the People fixture's message (`PLAINPOST_UI_TEST_PEOPLE_MAIL`).
    func openPeopleMail(in app: XCUIApplication) {
        let mail = rowContaining("Black Friday and a fresh Three.js course", in: app)
        XCTAssertTrue(mail.waitForExistence(timeout: 10), app.debugDescription)
        mail.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
    }

    /// The opened message's actions live in the navigation bar's ⋯: the messages carry no "…"
    /// of their own, Reply, Reply All and Forward stay in the Reply menu only, and the triage
    /// actions (Star, Delete, Move) are the capsule's and its ⌃⌄'s, not ⋯'s.
    func testConversationMoreMenuHoldsTheMessageActions() {
        let app = launchRealistic()
        openMaria(in: app)
        let perMessage = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'conversation.message.menu.'"))
        XCTAssertEqual(perMessage.count, 0, "no per-message menu: \(app.debugDescription)")
        app.buttons["conversation.toolbar.more"].tap()
        XCTAssertTrue(app.buttons["message-menu.details"].waitForExistence(timeout: 5), app.debugDescription)
        attach(app, "conversation-more-menu")
        for id in ["conversation.more.delete", "conversation.more.move", "conversation.more.star"] {
            XCTAssertFalse(app.buttons[id].exists, "\(id) is in the capsule's ⌃⌄, not ⋯")
        }
        for id in ["message-menu.block", "message-menu.mark-as-spam", "message-menu.details"] {
            XCTAssertTrue(app.buttons[id].exists, "\(id) is in More: \(app.debugDescription)")
        }
        for id in ["message-menu.reply", "message-menu.reply-all", "message-menu.forward"] {
            XCTAssertFalse(app.buttons[id].exists, "\(id) would duplicate the Reply menu")
        }
    }

    /// Read-only mail disables the changing entries in More, and the reason must be readable in
    /// the native menu; More itself stays usable for Details.
    func testReadOnlyMessageMenuShowsItsReason() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_READ_ONLY_MAIL": "1"])
        openMaria(in: app)
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(more.isEnabled, "More opens while read-only, for Details")
        more.tap()
        let spam = app.buttons["message-menu.mark-as-spam"]
        XCTAssertTrue(spam.waitForExistence(timeout: 5), app.debugDescription)
        attach(app, "read-only-message-menu")
        XCTAssertFalse(spam.isEnabled, "read-only disables Mark as Spam")
        // The native menu doesn't expose an item's subtitle to XCUITest, so the reason shows as
        // extra height: a disabled item is taller than the enabled Details beside it.
        let details = app.buttons["message-menu.details"]
        XCTAssertTrue(details.exists, app.debugDescription)
        XCTAssertTrue(details.isEnabled, "Details stays usable while read-only")
        XCTAssertGreaterThan(spam.frame.height, details.frame.height * 1.5,
                             "the disabled reason must render under the title: \(app.debugDescription)")
    }

    /// A message's quoted history opens from its "Show quoted text", and ⋯ › Details opens
    /// Details (the header's "to …" opens the People sheet; see testRecipientsLineOpensThePeopleSheet).
    func testMoreOpensDetailsAndQuotedTextOpens() {
        let app = launchRealistic()
        openMaria(in: app)
        let quoted = app.buttons["Show quoted text"].firstMatch
        if quoted.waitForExistence(timeout: 5) {
            quoted.tap()
            XCTAssertTrue(quoted.waitForNonExistence(timeout: 5), "the quoted text opened in place of its \"…\"")
            attach(app, "quoted-text-open")
        } else {
            attach(app, "no-quoted-text-in-fixture")
            XCTFail("no message in the fixture has quoted text: \(app.debugDescription)")
        }
        openDetailsFromMore(in: app)
        attach(app, "details")
    }

    /// ⋯ in the conversation's bar › Details: the one way to the Details sheet.
    func openDetailsFromMore(in app: XCUIApplication) {
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10), app.debugDescription)
        more.tap()
        let details = app.buttons["message-menu.details"]
        XCTAssertTrue(details.waitForExistence(timeout: 5), app.debugDescription)
        details.tap()
        XCTAssertTrue(app.navigationBars["Details"].waitForExistence(timeout: 10), app.debugDescription)
    }

    /// The avatar and time centre on the line just under the name (`messageHeaderNameLine`,
    /// f8f7dfeec), the gap between the name and "to …". The name's button reaches 1 pt below its
    /// text and "to …"'s 1 pt above its own, so that line is where the two buttons meet.
    func testMessageHeaderTextCentresOnTheTime() {
        let app = launchRealistic()
        openMaria(in: app)
        // The message's own name, not the pill in the bar with the same label.
        let sender = app.buttons.matching(identifier: "conversation.message.sender").firstMatch
        XCTAssertTrue(sender.waitForExistence(timeout: 5), app.debugDescription)
        let recipients = app.buttons.matching(identifier: "conversation.message.recipients-summary").firstMatch
        let time = app.staticTexts.matching(NSPredicate(format: "label BEGINSWITH %@ OR label BEGINSWITH %@", "Today ", "Yesterday ")).firstMatch
        XCTAssertTrue(recipients.exists && time.exists, app.debugDescription)
        attach(app, "message-header")
        let frames = "sender \(sender.frame), recipients \(recipients.frame), time \(time.frame)"
        XCTAssertEqual(sender.frame.maxY, recipients.frame.minY, accuracy: 0.5, "\"to …\" follows the name: \(frames)")
        XCTAssertEqual(time.frame.midY, sender.frame.maxY, accuracy: 1.5, frames)
    }

    /// A tap on a Details row copies that row's value and marks it Copied. (The runner can't read the
    /// app's pasteboard without stalling on the paste prompt, so the mark stands in for it.)
    func testDetailsRowCopiesItsValueOnTap() {
        let app = launchRealistic()
        openMaria(in: app)
        openDetailsFromMore(in: app)
        let rows = app.buttons.matching(identifier: "message-details.row")
        XCTAssertTrue(rows.firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        let row = rows.firstMatch
        row.tap()
        let copied = expectation(for: NSPredicate(format: "value == %@", "Copied"), evaluatedWith: row)
        wait(for: [copied], timeout: 5)
        attach(app, "details-row-copied")
    }

    /// The AI chat's source reader has the conversation's header: "to …" opens the People sheet,
    /// and the message's "…" › Details pushes Details.
    func testSourceReaderRecipientsLineOpensPeopleAndMoreOpensDetails() {
        let app = launchRealisticWithScriptedAgent()
        let row = askMailListing("parcel", in: app)
        row.tap()
        XCTAssertTrue(app.buttons["ask-mail.source-reader.close"].waitForExistence(timeout: 10), app.debugDescription)
        let summary = app.buttons.matching(identifier: "conversation.message.recipients-summary").firstMatch
        XCTAssertTrue(summary.waitForExistence(timeout: 10), app.debugDescription)
        summary.tap()
        XCTAssertTrue(app.navigationBars["People"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.navigationBars["Details"].exists, "no Details from the recipients line")
        app.buttons["people.close"].tap()
        XCTAssertTrue(app.navigationBars["People"].waitForNonExistence(timeout: 5))
        let menu = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'conversation.message.menu.'")).firstMatch
        XCTAssertTrue(menu.waitForExistence(timeout: 5), app.debugDescription)
        menu.tap()
        let details = app.buttons["message-menu.details"]
        XCTAssertTrue(details.waitForExistence(timeout: 5), app.debugDescription)
        details.tap()
        XCTAssertTrue(app.navigationBars["Details"].waitForExistence(timeout: 10), app.debugDescription)
        attach(app, "source-reader-details")
    }

    /// The realistic fixture has no Junk folder, so Mark as Spam shows disabled with its reason
    /// (taller than the enabled Details; XCUITest can't read the native subtitle itself).
    func testMessageMenuMarkAsSpamIsDisabledWithoutAJunkFolder() {
        let app = launchRealistic()
        openMaria(in: app)
        app.buttons["conversation.toolbar.more"].tap()
        let spam = app.buttons["message-menu.mark-as-spam"]
        XCTAssertTrue(spam.waitForExistence(timeout: 5), app.debugDescription)
        attach(app, "mark-as-spam-without-junk")
        XCTAssertFalse(spam.isEnabled, "no Junk folder: \(spam.debugDescription)")
        let details = app.buttons["message-menu.details"]
        XCTAssertGreaterThan(spam.frame.height, details.frame.height * 1.5, "the reason shows under the title")
    }

    /// Compose is the lists'; a conversation's bottom row has only the reply pill (Command still
    /// offers New Message there).
    func testComposeIsOnTheListsNotTheConversation() {
        let app = launchRealistic()
        XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].isHittable)
        openMaria(in: app)
        XCTAssertTrue(app.buttons["conversation.toolbar.reply"].isHittable, app.debugDescription)
        XCTAssertFalse(app.buttons["conversation.toolbar.compose"].exists, "no round Compose beside the reply pill")
        XCTAssertFalse(app.buttons["mailbox.toolbar.compose"].exists, "the list's Compose isn't shown over it")
        back(in: app)
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].isHittable)
        app.buttons["mailbox.toolbar.compose"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10))
    }

    func testSettingsRowAlwaysOpensTheSettingsList() {
        let app = launchRealistic()
        back(in: app)
        for _ in 0..<2 {
            showDrawer(in: app)
            tapDrawerRow("settings", in: app)
            XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
            XCTAssertTrue(app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'settings.account.'")).firstMatch.exists)
            XCTAssertFalse(app.buttons["mailboxes.account-switcher"].exists, "account switching left Settings")
            app.buttons["settings.section.ai"].tap()
            XCTAssertTrue(app.navigationBars["AI"].waitForExistence(timeout: 5))
            back(in: app)
            back(in: app)
            XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5))
        }
    }

    /// Settings › Inbox › Notifications on iPhone: Important, All mail or None per account, with
    /// the alert rows beside it, and no separate Notifications page or New messages switch.
    func testPolicyPickerPerAccount() {
        let app = launchRealistic()
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        XCTAssertFalse(app.buttons["settings.section.notifications"].exists, "folded into Inbox")
        app.buttons["settings.section.inbox"].tap()
        let header = app.staticTexts.matching(NSPredicate(format: "label ==[c] %@", "Notify me about")).firstMatch
        for _ in 0..<8 where !header.exists { app.swipeUp() }
        XCTAssertTrue(header.waitForExistence(timeout: 10), app.debugDescription)
        let pickers = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "settings.inbox.notifications."))
        XCTAssertGreaterThanOrEqual(pickers.count, 1, app.debugDescription)
        let picker = pickers.firstMatch
        for _ in 0..<4 where !picker.isHittable { app.swipeUp() }
        picker.tap()
        let none = app.buttons["None"].firstMatch
        XCTAssertTrue(none.waitForExistence(timeout: 5), app.debugDescription)
        none.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { (picker.value as? String)?.contains("None") == true || picker.label.contains("None") },
                      "the account's choice shows: \(picker.debugDescription)")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "Sorted on this iPhone")).firstMatch.exists, app.debugDescription)
        XCTAssertFalse(app.switches["New messages"].exists)
        let sounds = app.switches["settings.inbox.alerts.sounds"]
        for _ in 0..<6 where !sounds.exists { app.swipeUp() }
        XCTAssertTrue(sounds.exists, app.debugDescription)
    }

    /// The Muted view lists the muted senders above the conversations; Unmute takes one off.
    func testMutedViewUnmutes() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_MUTED_SENDER": "news@digest.example.test"])
        tapDrawerRow("muted", in: app)
        XCTAssertTrue(app.navigationBars["Muted"].waitForExistence(timeout: 10), app.debugDescription)
        let unmute = app.buttons["muted.sender.unmute"]
        XCTAssertTrue(unmute.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["news@digest.example.test"].exists, app.debugDescription)
        XCTAssertFalse(any("mailbox.empty", in: app).exists, "not empty while a sender is listed: \(app.debugDescription)")
        unmute.tap()
        XCTAssertTrue(unmute.waitForNonExistence(timeout: 10), "the sender is no longer muted: \(app.debugDescription)")
        XCTAssertTrue(any("mailbox.empty", in: app).waitForExistence(timeout: 5), "nothing muted now: \(app.debugDescription)")
    }

    /// Every iPhone parity row the spec lists opens from where it lives: Done, Reminders,
    /// Scheduled, Muted and Auto Labels from the drawer; Signatures, Calendars and Customize
    /// Actions from Settings.
    func testEverySpecParityRowIsReachable() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        XCTAssertTrue(app.buttons["mail.topbar.menu"].waitForExistence(timeout: 30), app.debugDescription)
        // Reminders and Scheduled list once the Sync account's abilities are in.
        showDrawer(in: app)
        XCTAssertTrue(app.buttons["mailboxes.row.reminders"].waitForExistence(timeout: 30), app.debugDescription)
        for (id, title) in [("done", "Done"), ("reminders", "Reminders"), ("scheduled", "Scheduled"), ("muted", "Muted")] {
            tapDrawerRow(id, in: app)
            XCTAssertTrue(app.navigationBars[title].waitForExistence(timeout: 10), "\(title): \(app.debugDescription)")
            if !app.buttons["mail.topbar.menu"].exists { back(in: app) }
        }
        showDrawer(in: app)
        let label = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mailboxes.row.label.")).firstMatch
        scrollDrawer(to: label, in: app)
        XCTAssertTrue(label.exists, "Auto Labels: \(app.debugDescription)")
        let labelTitle = label.label
        label.tap()
        XCTAssertTrue(app.navigationBars.matching(NSPredicate(format: "identifier BEGINSWITH %@", labelTitle.components(separatedBy: ",").first ?? labelTitle)).firstMatch.waitForExistence(timeout: 10),
                      "\(labelTitle): \(app.debugDescription)")
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5), app.debugDescription)
        for (section, title) in [("signatures", "Signatures"), ("calendars", "Calendars")] {
            let row = app.buttons["settings.section.\(section)"]
            for _ in 0..<6 where !row.isHittable { app.swipeUp() }
            row.tap()
            XCTAssertTrue(app.navigationBars[title].waitForExistence(timeout: 10), "\(title): \(app.debugDescription)")
            back(in: app)
        }
        let inbox = app.buttons["settings.section.inbox"]
        for _ in 0..<6 where !inbox.isHittable { app.swipeDown() }
        inbox.tap()
        let customize = app.buttons["settings.inbox.customize"]
        XCTAssertTrue(customize.waitForExistence(timeout: 5), app.debugDescription)
        customize.tap()
        XCTAssertTrue(app.navigationBars["Customize Actions"].waitForExistence(timeout: 5), app.debugDescription)
    }

    /// Settings › Inbox on iPhone, as on the Mac: each split's ⋯ holds Also Show in Important, Edit Filter, the
    /// order and Remove; a tap on the row itself does nothing, and Remove asks first for a filter split.
    func testInboxSplitMenusEditAndNothingRemovesWithoutAsking() {
        let app = launchRealistic()
        back(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        app.buttons["settings.section.inbox"].tap()
        let options = app.buttons["settings.inbox.split.notifications.options"]
        XCTAssertTrue(options.waitForExistence(timeout: 10), app.debugDescription)

        options.tap()
        XCTAssertTrue(app.buttons["settings.inbox.split.notifications.remove"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.descendants(matching: .any)["settings.inbox.split.notifications.alsoImportant"].exists, app.debugDescription)
        // Close the menu without choosing.
        app.navigationBars.firstMatch.tap()
        XCTAssertTrue(options.waitForExistence(timeout: 5), "opening the menu removed the split")

        // A filter split, made through Add Split… › Filter….
        let addSplit = app.buttons["settings.inbox.addSplit"]
        for _ in 0..<4 where !addSplit.isHittable { app.swipeUp() }
        addSplit.tap()
        let filterButton = app.buttons["splitLibrary.filter"]
        for _ in 0..<4 where !filterButton.isHittable { app.swipeUp() }
        filterButton.tap()
        let name = app.textFields["splitEditor.title"]
        XCTAssertTrue(name.waitForExistence(timeout: 5), app.debugDescription)
        name.tap()
        name.typeText("Anna")
        let sender = app.descendants(matching: .any)["splitEditor.criterion.0"].textFields.firstMatch
        sender.tap()
        sender.typeText("anna@example.com")
        app.buttons["splitEditor.save"].tap()
        let filterMenu = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@ AND identifier ENDSWITH %@",
                                                         "settings.inbox.split.filter.", ".options")).firstMatch
        XCTAssertTrue(filterMenu.waitForExistence(timeout: 10), app.debugDescription)
        let filterID = String(filterMenu.identifier.dropLast(".options".count))

        filterMenu.tap()
        app.buttons["\(filterID).edit"].tap()
        XCTAssertTrue(app.textFields["splitEditor.title"].waitForExistence(timeout: 5), "Edit Filter opens the editor")
        app.buttons["Cancel"].tap()
        XCTAssertTrue(filterMenu.waitForExistence(timeout: 5), "Edit didn't remove the split")

        filterMenu.tap()
        app.buttons["\(filterID).remove"].tap()
        let confirm = app.buttons["settings.inbox.confirmRemove"].firstMatch
        XCTAssertTrue(confirm.waitForExistence(timeout: 5), "removing a filter split asks first: \(app.debugDescription)")
        // The confirmation is a popover with no Cancel button: a tap outside it cancels.
        app.otherElements["PopoverDismissRegion"].firstMatch.tap()
        XCTAssertTrue(confirm.waitForNonExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(filterMenu.waitForExistence(timeout: 5), "cancelling keeps the split")

        filterMenu.tap()
        app.buttons["\(filterID).remove"].tap()
        XCTAssertTrue(confirm.waitForExistence(timeout: 5))
        confirm.tap()
        XCTAssertTrue(filterMenu.waitForNonExistence(timeout: 5), app.debugDescription)
    }

    /// Settings lists every account; each row opens that account's page without switching,
    /// and Mailboxes keeps both accounts.
    func testSettingsOpensEachAccountsPageWithoutSwitching() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        back(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        let work = app.buttons["settings.account.realistic-fixture-work"]
        XCTAssertTrue(work.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["settings.account.realistic-fixture"].exists, app.debugDescription)
        work.tap()
        XCTAssertTrue(app.navigationBars["work@example.test"].waitForExistence(timeout: 10), app.debugDescription)
        back(in: app)
        back(in: app)
        showDrawer(in: app)
        scrollDrawer(to: app.buttons["mailboxes.account.realistic-fixture"], in: app)
        scrollDrawer(to: app.buttons["mailboxes.account.realistic-fixture-work"], in: app)
    }

    /// All Inboxes mixes every account's mail, and says which account each message came to.
    func testAllInboxesShowsMailFromEveryAccount() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        XCTAssertTrue(row("Maria Chen, Re: Quarterly planning", in: app).waitForExistence(timeout: 10), app.debugDescription)
        let welcome = row("Work IT, Welcome to the work account", in: app)
        XCTAssertTrue(welcome.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(welcome.label.hasSuffix("account work"), welcome.label)
    }

    /// A collapsed account stays collapsed after the app restarts.
    func testACollapsedAccountStaysCollapsedAfterARestart() {
        let environment = ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"]
        var app = launchRealistic(environment: environment)
        back(in: app)
        expandWorkAccount(in: app)
        var account = app.buttons["mailboxes.account.realistic-fixture-work"]
        var workInbox = app.buttons["mailboxes.folder.realistic-fixture-work|INBOX"]
        scrollDrawer(to: workInbox, in: app)
        account.tap()
        XCTAssertTrue(workInbox.waitForNonExistence(timeout: 5), app.debugDescription)

        app.terminate()
        app = launchRealistic(environment: environment)
        back(in: app)
        account = app.buttons["mailboxes.account.realistic-fixture-work"]
        workInbox = app.buttons["mailboxes.folder.realistic-fixture-work|INBOX"]
        scrollDrawer(to: account, in: app)
        XCTAssertEqual(account.value as? String, "Collapsed")
        XCTAssertFalse(workInbox.exists, app.debugDescription)

        // Expanded again, so later tests start from the default.
        account.tap()
        XCTAssertTrue(workInbox.waitForExistence(timeout: 5), app.debugDescription)
    }

    /// One account's Inbox shows only that account's mail.
    func testAnAccountsInboxShowsOnlyThatAccount() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        back(in: app)
        expandWorkAccount(in: app)
        let workInbox = app.buttons["mailboxes.folder.realistic-fixture-work|INBOX"]
        scrollDrawer(to: workInbox, in: app)
        workInbox.tap()
        XCTAssertTrue(row("Work IT, Welcome to the work account", in: app).waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(row("Maria Chen, Re: Quarterly planning", in: app).exists)
    }

    /// With two accounts, New Message offers both as From.
    func testComposeOffersEveryAccountAsFrom() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SECOND_LOCAL_ACCOUNT": "1"])
        app.buttons["mailbox.toolbar.compose"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10))
        // From has a row of its own, above To, without opening Cc/Bcc.
        let from = app.buttons["compose.from-picker"]
        XCTAssertTrue(from.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertLessThanOrEqual(from.frame.maxY, app.textFields["To recipients"].frame.minY + 1,
                                 "From isn't on the To line: \(from.frame) \(app.textFields["To recipients"].frame)")
        XCTAssertFalse(app.textFields["Cc recipients"].exists, "Cc and Bcc stay hidden until needed")
        // cc bcc shows at the end of the To row while To is being edited.
        app.textFields["To recipients"].tap()
        app.buttons["compose.show-cc-bcc"].tap()
        XCTAssertTrue(app.textFields["Cc recipients"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.textFields["Bcc recipients"].exists)
    }

    func testSettingsSectionsOpenWithTheirTitles() {
        let app = launchRealistic()
        back(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertFalse(app.buttons["settings.section.plainpostAccount"].exists, "the iPhone has no Plainpost Account")
        for (raw, title) in [("ai", "AI"), ("inbox", "Inbox"), ("signatures", "Signatures"),
                             ("privacy", "Privacy"), ("advanced", "Advanced"),
                             ("calendars", "Calendars"), ("syncNode", "Plainpost Sync")] {
            // The list is longer than a screen: up, then back down.
            let section = app.buttons["settings.section.\(raw)"]
            for attempt in 0..<8 where !section.exists || !section.isHittable {
                if attempt < 4 { app.collectionViews.firstMatch.swipeUp() } else { app.collectionViews.firstMatch.swipeDown() }
            }
            section.tap()
            XCTAssertTrue(app.navigationBars[title].waitForExistence(timeout: 5), title)
            XCTAssertFalse(app.buttons["mailbox.toolbar.compose"].exists, "\(title) shows the mailbox toolbar")
            if raw == "advanced" {
                XCTAssertTrue(app.staticTexts["Last sync"].waitForExistence(timeout: 5), app.debugDescription)
            }
            if raw == "syncNode" {
                // No Node account here: Set Up a Sync Node and Join with a Code, no sign-in.
                XCTAssertTrue(app.buttons["sync-node.entry.set-up"].waitForExistence(timeout: 5), app.debugDescription)
                XCTAssertTrue(app.buttons["sync-node.entry.join"].exists, app.debugDescription)
                // On the iPhone the entry actions are full-width cards, Set Up over Join, with
                // their descriptions.
                let setUp = app.buttons["sync-node.entry.set-up"].frame, join = app.buttons["sync-node.entry.join"].frame
                XCTAssertLessThanOrEqual(setUp.maxY, join.minY)
                XCTAssertEqual(setUp.minX, join.minX, accuracy: 1)
                XCTAssertEqual(setUp.width, join.width, accuracy: 1)
                XCTAssertGreaterThan(setUp.width, app.frame.width * 0.7, "full width: \(setUp)")
                XCTAssertTrue(app.buttons["sync-node.entry.join"].label.contains("From your other device."), app.buttons["sync-node.entry.join"].label)
                if let directory = ProcessInfo.processInfo.environment["PLAINPOST_TILE_SNAPSHOT"] {
                    try? app.screenshot().pngRepresentation.write(to: URL(fileURLWithPath: directory).appendingPathComponent("ios-tiles.png"))
                }
                XCTAssertFalse(app.staticTexts["Sign in to Plainpost"].exists)
            }
            back(in: app)
        }
    }

    /// Rules & Labels opens on its list even when labels exist: a label's editor
    /// opens only from its row or Add, and stays closed after going back.
    func testRulesAndLabelsOpensOnTheListWithLabelsPresent() {
        let app = launchRealistic()
        back(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        let section = app.buttons["settings.section.rulesLabels"]
        func openRulesAndLabels() {
            for _ in 0..<4 where !section.isHittable { app.swipeUp() }
            section.tap()
            XCTAssertTrue(app.navigationBars["Rules & Labels"].waitForExistence(timeout: 5), app.debugDescription)
        }
        openRulesAndLabels()

        let addLabel = app.buttons["Add mail label"]
        for _ in 0..<4 where !addLabel.isHittable { app.swipeUp() }
        addLabel.tap()
        let title = app.textFields["Title"]
        XCTAssertTrue(title.waitForExistence(timeout: 5), app.debugDescription)
        title.tap()
        title.typeText("Receipts UI\n")
        let save = app.buttons["Save Label"]
        for _ in 0..<4 where !save.isHittable { app.swipeUp() }
        save.tap()
        back(in: app)

        // Back on the list: the saved label is listed and no editor is pushed.
        // The row reads "title, scope".
        let row = app.buttons.matching(
            NSPredicate(format: "identifier BEGINSWITH %@ AND label BEGINSWITH %@", "labels.row.", "Receipts UI")
        ).firstMatch
        XCTAssertTrue(row.waitForExistence(timeout: 5), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertFalse(app.textFields["Title"].exists, "the editor re-opened after going back")

        // Opening the page again shows the list, not the first label's editor.
        back(in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        openRulesAndLabels()
        XCTAssertTrue(row.waitForExistence(timeout: 5), app.debugDescription)
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertFalse(app.textFields["Title"].exists, "opening Rules & Labels pushed a label editor")
        XCTAssertTrue(app.navigationBars["Rules & Labels"].exists)
        let screenshot = XCTAttachment(screenshot: app.screenshot())
        screenshot.name = "rules-labels-list"
        screenshot.lifetime = .keepAlways
        add(screenshot)

        // A row opens its label's editor; "Receipts UI" has no description, so its Smart Inbox
        // switch can't turn on and the editor says why.
        row.tap()
        XCTAssertTrue(app.textFields["Title"].waitForExistence(timeout: 5), app.debugDescription)
        let toggle = app.switches["labels.editor.smartInbox"]
        XCTAssertTrue(toggle.waitForExistence(timeout: 5), app.debugDescription)
        // The switch itself: a tap on the row's words doesn't flip it.
        toggle.switches.firstMatch.tap()
        // A kit status reads as one element: its words are its label.
        let reason = app.descendants(matching: .any).matching(
            NSPredicate(format: "label == %@", "Add a description before using this label in Smart Inbox.")).firstMatch
        for _ in 0..<4 where !reason.exists { app.swipeUp() }
        XCTAssertTrue(reason.exists, app.debugDescription)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Rules & Labels"].waitForExistence(timeout: 5), app.debugDescription)

        // A row tap still opens that label's editor.
        row.tap()
        XCTAssertTrue(app.textFields["Title"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(app.textFields["Title"].value as? String, "Receipts UI")
        attachScreenshot("rules-labels-editor", of: app)
    }

    func testApprovalsOpenOnTheList() {
        let app = launchNode(["PLAINPOST_APPROVAL_QUEUE_UI_ACCEPTANCE": UUID().uuidString])
        back(in: app)
        app.buttons["mailboxes.row.approvals"].tap()
        XCTAssertTrue(app.navigationBars["Agent Approvals"].waitForExistence(timeout: 10))
        let request = app.staticTexts["Review the quarterly plan"].firstMatch
        XCTAssertTrue(request.waitForExistence(timeout: 10))
        XCTAssertFalse(app.otherElements["approvals.detail.empty"].exists)
        attach(app, "approvals-list")
        request.tap()
        XCTAssertTrue(app.staticTexts["reviewer@example.test"].firstMatch.waitForExistence(timeout: 10))
        XCTAssertTrue(app.buttons["approvals.send"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.buttons["approvals.decline"].isHittable)
        attach(app, "approvals-review")
        app.buttons["approvals.decline"].tap()
        XCTAssertTrue(app.buttons["Decline"].firstMatch.waitForExistence(timeout: 5), "Decline asks first")
        attach(app, "approvals-decline-confirm")
    }

    /// A simulator can stop rotating altogether until it reboots: then the screen stays
    /// portrait for every app, not only Plainpost. Says so, so the failure isn't read as the app's.
    func simulatorRotationHint() -> String {
        let screen = XCUIScreen.main.screenshot().image.size
        guard screen.height > screen.width else { return "" }
        let safari = XCUIApplication(bundleIdentifier: "com.apple.mobilesafari")
        safari.activate()
        XCUIDevice.shared.orientation = .portrait
        XCUIDevice.shared.orientation = .landscapeLeft
        let safariWindow = safari.windows.firstMatch
        let safariTurned = waitUntil(timeout: 5) { safariWindow.frame.width > safariWindow.frame.height }
        safari.terminate()
        return safariTurned ? "" : " (Safari doesn't turn either: the simulator has stopped rotating; reboot it)"
    }

    func testRotationKeepsTheConversation() {
        let app = launchRealistic()
        openMaria(in: app)
        let subject = app.staticTexts["mailbox.reader.subject"]
        let window = app.windows.firstMatch
        XCUIDevice.shared.orientation = .landscapeLeft
        XCTAssertEqual(XCUIDevice.shared.orientation, .landscapeLeft)
        XCTAssertTrue(
            waitUntil(timeout: 5) { window.frame.width > window.frame.height },
            "the window never turned landscape\(simulatorRotationHint())"
        )
        XCTAssertTrue(subject.waitForExistence(timeout: 5))
        XCTAssertTrue(app.navigationBars["3 Messages"].exists, "the conversation must survive the rotation")
        XCTAssertFalse(app.navigationBars["Mailboxes"].exists)
        XCUIDevice.shared.orientation = .portrait
        XCTAssertEqual(XCUIDevice.shared.orientation, .portrait)
        XCTAssertTrue(waitUntil(timeout: 5) { window.frame.height > window.frame.width }, "the window never returned to portrait")
        XCTAssertTrue(subject.waitForExistence(timeout: 5))
        XCTAssertTrue(app.navigationBars["3 Messages"].exists)
    }

    func testRowsShowNamesAndCleanText() {
        let app = launchRealistic()
        // Vercel's mail is a notification, so it sits in the Notifications split.
        showSplit("notifications", in: app)
        XCTAssertTrue(row("Vercel, Deployment ready", in: app).waitForExistence(timeout: 10), "raw header sender shows only its name")
        XCTAssertEqual(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "<")).count, 0)
        showSplit("important", in: app)
        let list = app.collectionViews.firstMatch
        for _ in 0..<6 where !row("Anonymous, (No subject)", in: app).exists { list.swipeUp() }
        XCTAssertTrue(row("Anonymous, (No subject)", in: app).exists)
        XCTAssertEqual(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "<")).count, 0)
    }

    /// A row's accessibility label reads "sender, subject" (`MailRowText.accessibilityLabel`);
    /// strips the sender to compare against `mailbox.reader.subject`.
    private static func subjectPart(of rowLabel: String) -> String {
        guard let range = rowLabel.range(of: ", ") else { return rowLabel }
        return String(rowLabel[range.upperBound...])
    }


    // MARK: Milestone 2

    func rowContaining(_ subject: String, in app: XCUIApplication) -> XCUIElement {
        app.buttons.matching(NSPredicate(format: "label CONTAINS %@", subject)).firstMatch
    }

    func testLeadingSwipeMarksRead() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        row.press(forDuration: 1.2)
        app.buttons["Mark as Read"].firstMatch.tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("markRead ada@example.test", timeout: 10))
    }

    /// The Sync Node page and Mailboxes agree: an account the Node can't sign in to says
    /// "Needs sign-in" under its title, and the row below opens the account's page, where
    /// Sign In Again gives the Node a new Google sign-in. (The Google sign-in itself can't run
    /// here; `NodeAccountMoveTests` and `ServiceNodeAccountsTests` cover what it sends.)
    func testANodeAccountThatNeedsSignInSaysSoOnMailboxes() {
        let app = launchNode(["PLAINPOST_DEBUG_NODE_SIGN_IN_REQUIRED": "ada@example.test"])
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5))
        let account = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH %@ AND value CONTAINS %@", "mailboxes.account.", "Needs sign-in"
        )).firstMatch
        XCTAssertTrue(waitUntil(timeout: 30) { app.staticTexts["Muted"].exists }, app.debugDescription)
        scrollDrawer(to: account, in: app)
        let fix = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mailboxes.account-settings.")).firstMatch
        XCTAssertTrue(fix.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(fix.label, "Sign In Again")
        capturePNG("mailboxes-node-needs-sign-in", in: app)
        fix.tap()
        XCTAssertTrue(app.navigationBars["ada@example.test"].waitForExistence(timeout: 10), app.debugDescription)
        let health = app.descendants(matching: .any).matching(identifier: "account.sync-node.health").firstMatch
        XCTAssertTrue(health.waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(health.label.contains("Needs sign-in"), health.label)
        XCTAssertTrue(app.buttons["sync-node.account.ada@example.test.sign-in-again"].waitForExistence(timeout: 5), app.debugDescription)
        // No backup Google sign-in on this iPhone (SPEC-H §8.1).
        XCTAssertFalse(app.buttons["account.sync-node.sign-in"].exists, app.debugDescription)
        capturePNG("account-node-sign-in-again", in: app)
    }

    /// Writes a screenshot to `$PLAINPOST_CAPTURE_DIR/<name>.png` when the runner has it.
    private func capturePNG(_ name: String, in app: XCUIApplication) {
        guard let dir = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_DIR"] else { return }
        try? app.screenshot().pngRepresentation.write(to: URL(fileURLWithPath: dir).appendingPathComponent("\(name).png"))
    }

    /// The fixture account is Gmail, so its trailing swipe archives, as a Direct Gmail
    /// account's does.
    func testTrailingSwipeArchivesAfterTheUndoWindow() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        row.swipeLeft()
        app.buttons["Done"].firstMatch.tap()
        XCTAssertTrue(app.buttons["mailbox.undo"].waitForExistence(timeout: 3), "Undo shows during the grace period")
        XCTAssertTrue(app.staticTexts["Done"].exists, "the toast says Done, as on the Mac")
        let mutation = app.staticTexts["debug.node-mutation.last"]
        // `debug.node-mutation.last` renders only once a mutation has landed (DebugNodeMutationLog),
        // so it doesn't exist yet here; `.labelIfExists` (PlainpostUITests.swift's own idiom for
        // this identifier) reads that safely instead of `.label`, which throws on a missing element.
        XCTAssertFalse(mutation.labelIfExists.hasPrefix("archive"), "nothing reaches the Node inside the Undo window")
        XCTAssertTrue(mutation.waitForLabel("archive ada@example.test", timeout: 10))
        XCTAssertTrue(app.buttons["mailbox.undo"].waitForNonExistence(timeout: 5))
    }

    func testUndoBringsTheRowBack() {
        let app = launchRealistic()
        let tom = row("Tom Okafor, Dinner on Saturday?", in: app)
        XCTAssertTrue(tom.waitForExistence(timeout: 10))
        tom.press(forDuration: 1.2)
        app.buttons["Delete"].firstMatch.tap()
        XCTAssertTrue(tom.waitForNonExistence(timeout: 3))
        app.buttons["mailbox.undo"].tap()
        XCTAssertTrue(tom.waitForExistence(timeout: 3))
        XCTAssertFalse(app.alerts.firstMatch.exists)
    }

    func testContextMenuOffersTheRowActions() {
        let app = launchRealistic()
        let tom = row("Tom Okafor, Dinner on Saturday?", in: app)
        XCTAssertTrue(tom.waitForExistence(timeout: 10))
        tom.press(forDuration: 1.2)
        for title in ["Mark as Read", "Reply", "Forward", "Done", "Delete"] {
            XCTAssertTrue(app.buttons[title].waitForExistence(timeout: 5), title)
        }
    }

    /// The chips are the Inbox splits, Important first and chosen, then All; each split shows
    /// only its own mail, All the whole Inbox.
    func testChipsShowTheInboxSplits() {
        let app = launchRealistic()
        let important = app.buttons["mailbox.chip.important"]
        XCTAssertTrue(important.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(important.isSelected, "Smart Inbox opens on Important")
        let chips = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mailbox.chip."))
        XCTAssertEqual(chips.firstMatch.identifier, "mailbox.chip.important", "Important is the first chip")
        for id in ["notifications", "newsletters", "updates"] {
            XCTAssertTrue(app.buttons["mailbox.chip.\(id)"].exists, "missing the \(id) chip: \(app.debugDescription)")
        }
        let all = app.buttons["mailbox.chip.all"]
        XCTAssertTrue(all.exists, "All follows Important: \(app.debugDescription)")
        XCTAssertEqual(chips.element(boundBy: 1).identifier, "mailbox.chip.all", "All is the second chip")
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5), "people's mail is Important")
        XCTAssertFalse(rowContaining("Top 5 launches today", in: app).exists, "a newsletter is not Important")

        showSplit("newsletters", in: app)
        XCTAssertTrue(rowContaining("Top 5 launches today", in: app).waitForExistence(timeout: 5))
        XCTAssertTrue(row("Maria Chen", in: app).waitForNonExistence(timeout: 5))
        showSplit("all", in: app)
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5), "All lists people's mail")
        XCTAssertTrue(row("GitHub", in: app).exists, "and the splits' (Notifications)")
        showSplit("important", in: app)
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5))
        XCTAssertFalse(rowContaining("Top 5 launches today", in: app).exists)
    }

    /// All, right after Important, is the whole Inbox; Settings › Inbox › Splits turns it off
    /// (back to Important) and on again. `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir>` keeps
    /// `all-inbox[-dark].png` and `all-settings[-dark].png`.
    func testAllChipShowsTheWholeInboxAndSettingsTurnsItOff() {
        let app = launchRealistic()
        let all = app.buttons["mailbox.chip.all"]
        XCTAssertTrue(all.waitForExistence(timeout: 10), app.debugDescription)
        all.tap()
        XCTAssertTrue(all.isSelected)
        XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 5), "All lists people's mail")
        allSplitShots("all-inbox", in: app)

        back(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        app.buttons["settings.section.inbox"].tap()
        let toggle = app.switches["settings.inbox.split.all"]
        XCTAssertTrue(toggle.waitForExistence(timeout: 10), app.debugDescription)
        for _ in 0..<4 where !toggle.isHittable { app.swipeUp() }
        XCTAssertEqual(toggle.value as? String, "1", "All is on by default")
        allSplitShots("all-settings", in: app)
        toggle.switches.firstMatch.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { toggle.value as? String == "0" }, toggle.debugDescription)

        let important = app.buttons["mailbox.chip.important"]
        for _ in 0..<3 where !important.exists {
            if app.navigationBars["Mailboxes"].exists { app.buttons["mailboxes.row.inbox"].tap() } else { back(in: app) }
            _ = important.waitForExistence(timeout: 3)
        }
        XCTAssertTrue(important.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(important.isSelected, "turning All off while it shows goes back to Important")
        XCTAssertFalse(all.exists, "no All chip while it is off")

        back(in: app)
        tapDrawerRow("settings", in: app)
        app.buttons["settings.section.inbox"].tap()
        XCTAssertTrue(toggle.waitForExistence(timeout: 10), app.debugDescription)
        for _ in 0..<4 where !toggle.isHittable { app.swipeUp() }
        toggle.switches.firstMatch.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { toggle.value as? String == "1" }, toggle.debugDescription)
    }

    /// Light and dark shots of the screen, kept in `$PLAINPOST_CAPTURE_DIR` when the runner has it.
    private func allSplitShots(_ name: String, in app: XCUIApplication) {
        for dark in [false, true] {
            XCUIDevice.shared.appearance = dark ? .dark : .light
            RunLoop.current.run(until: Date().addingTimeInterval(1.2))
            let screenshot = app.screenshot()
            let attachment = XCTAttachment(screenshot: screenshot)
            attachment.name = name + (dark ? "-dark" : "")
            attachment.lifetime = .keepAlways
            add(attachment)
            if let dir = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_DIR"] {
                try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
                try? screenshot.pngRepresentation.write(to: URL(fileURLWithPath: dir).appendingPathComponent("\(attachment.name!).png"))
            }
        }
        XCUIDevice.shared.appearance = .light
    }

    /// The All chip at accessibility L: the pill collapses to a menu that names it.
    /// `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir>` keeps `all-inbox-axl.png`.
    func testAllInPillMenuAtAccessibilityL() {
        let app = launchRealistic(arguments: ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityL"])
        let pill = app.buttons["mailbox.split-pill"]
        XCTAssertTrue(pill.waitForExistence(timeout: 10), app.debugDescription)
        if pill.label.hasPrefix("Important") {
            pill.tap()
            let all = app.buttons["mailbox.chip.all"]
            XCTAssertTrue(all.waitForExistence(timeout: 5), app.debugDescription)
            all.tap()
        } else {
            app.buttons["mailbox.chip.all"].tap()
        }
        XCTAssertTrue(waitUntil(timeout: 5) { pill.label.hasPrefix("All") || app.buttons["mailbox.chip.all"].isSelected },
                      pill.label)
        RunLoop.current.run(until: Date().addingTimeInterval(1.2))
        let screenshot = app.screenshot()
        let attachment = XCTAttachment(screenshot: screenshot)
        attachment.name = "all-inbox-axl"
        attachment.lifetime = .keepAlways
        add(attachment)
        if let dir = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_DIR"] {
            try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
            try? screenshot.pngRepresentation.write(to: URL(fileURLWithPath: dir).appendingPathComponent("all-inbox-axl.png"))
        }
    }

    /// The list's title and subtitle sit beside ☰ on every split, however short the subtitle.
    func testListTitleStaysLeadingOnEverySplit() {
        let app = launchRealistic()
        let menu = app.buttons["mail.topbar.menu"]
        let title = app.descendants(matching: .any).matching(identifier: "mail.topbar.title").firstMatch
        XCTAssertTrue(title.waitForExistence(timeout: 10), app.debugDescription)
        for id in ["important", "newsletters", "notifications"] {
            showSplit(id, in: app)
            let gap = title.frame.minX - menu.frame.maxX
            XCTAssertTrue((0...32).contains(gap), "\(id): title starts \(gap)pt after ☰: \(app.debugDescription)")
            let shot = XCTAttachment(screenshot: app.screenshot())
            shot.name = "title-\(id)"
            shot.lifetime = .keepAlways
            add(shot)
        }
    }

    /// A short subtitle ("All accounts · 2 unread", the fixture Sync Node's Inbox) stays beside
    /// ☰ too: in the principal place the system centred it.
    func testShortListTitleStaysLeading() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_PERF_NODE"] = "title-\(UUID().uuidString.prefix(8))"
        app.launch()
        let menu = app.buttons["mail.topbar.menu"]
        let title = app.descendants(matching: .any).matching(identifier: "mail.topbar.title").firstMatch
        XCTAssertTrue(title.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertTrue(menu.exists, app.debugDescription)
        let gap = title.frame.minX - menu.frame.maxX
        XCTAssertTrue((0...32).contains(gap), "title starts \(gap)pt after ☰: \(app.debugDescription)")
        XCTAssertGreaterThan(title.frame.width, 100, "the title isn't squeezed: \(app.debugDescription)")
    }

    func testUnreadFilterHidesReadMail() {
        let app = launchRealistic()
        // "Landlord — Peter Novak" sorts 12th by recency; the list only materializes the first
        // screenful, so it needs scrolling into view first, same as testRowsShowNamesAndCleanText.
        let list = app.collectionViews.firstMatch
        for _ in 0..<6 where !row("Landlord — Peter Novak", in: app).exists { list.swipeUp() }
        XCTAssertTrue(row("Landlord — Peter Novak", in: app).exists, app.debugDescription)
        setUnreadOnly(in: app)
        XCTAssertTrue(row("Landlord — Peter Novak", in: app).waitForNonExistence(timeout: 5))
        XCTAssertTrue(row("Tom Okafor", in: app).exists)
    }

    /// A row's value starts with its read state, then Starred, the date, the preview and the rest
    /// (`MailRowContent.accessibilityValue`).
    func isUnread(_ row: XCUIElement) -> Bool {
        (row.value as? String)?.components(separatedBy: ", ").first == "Unread"
    }

    func testMarkedUnreadStaysUnreadAfterLeavingAndReturning() {
        let app = launchRealistic()
        openMaria(in: app)
        back(in: app)
        let maria = row("Maria Chen, Re: Quarterly planning", in: app)
        XCTAssertTrue(maria.waitForExistence(timeout: 5))
        XCTAssertTrue(waitUntil(timeout: 10) { !isUnread(maria) }, "opening marks it read")
        maria.press(forDuration: 1.2)
        app.buttons["Mark as Unread"].firstMatch.tap()
        XCTAssertTrue(waitUntil(timeout: 10) { isUnread(maria) }, app.debugDescription)

        // A detour through another mailbox must not restore Maria as a hidden selection,
        // which would mark it read again.
        back(in: app)
        tapDrawerRow("starred", in: app)
        XCTAssertTrue(app.navigationBars["Starred"].waitForExistence(timeout: 5))
        back(in: app)
        app.buttons["mailboxes.row.inbox"].tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5))
        XCTAssertTrue(maria.waitForExistence(timeout: 5))
        XCTAssertFalse(waitUntil(timeout: 3) { !isUnread(maria) }, "Maria was marked read again")
    }

    func testFlagFromTheLeadingSwipeReachesTheNode() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        row.press(forDuration: 1.2)
        app.buttons["Star"].firstMatch.tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("flag ada@example.test", timeout: 10))
    }

    /// Move to… lists the message's account's other folders; the fixture account's only
    /// mirrored folder is its Inbox, so the sheet says there is nowhere else to go.
    func testMoveToOpensWithTheAccountsOtherFolders() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30))
        row.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
        // Move to… is in the capsule's ⌃⌄.
        app.buttons["conversation.toolbar.actions"].tap()
        app.buttons["conversation.more.move"].tap()
        XCTAssertTrue(app.navigationBars["Move to"].waitForExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["No Other Folders"].waitForExistence(timeout: 5))
        app.buttons["Cancel"].tap()
        XCTAssertTrue(app.navigationBars["Move to"].waitForNonExistence(timeout: 5))
    }

    func testMarkAllAsReadReachesTheNode() {
        let app = launchNode()
        XCTAssertTrue(rowContaining("Analytical engine notes", in: app).waitForExistence(timeout: 30))
        app.buttons["mailbox.toolbar.more"].tap()
        app.buttons["Mark All as Read"].tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("markRead ada@example.test", timeout: 10))
    }

    // MARK: Conversation glass rows (Superhuman)

    /// Done archives the conversation and opens the next one on the list in its place, with
    /// Undo; one Back reaches the list.
    func testDoneArchivesAndOpensTheNextConversation() {
        let app = launchRealistic()
        // Notifications' rows are one-message conversations, so a row's subject is the reader's.
        showSplit("notifications", in: app)
        let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mailbox.row."))
        XCTAssertTrue(waitUntil(timeout: 10) { rows.count >= 2 }, app.debugDescription)
        let firstLabel = rows.element(boundBy: 0).label
        let secondLabel = rows.element(boundBy: 1).label
        rows.element(boundBy: 0).tap()
        let subject = app.staticTexts["mailbox.reader.subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(subject.label, Self.subjectPart(of: firstLabel))
        let done = app.buttons["conversation.toolbar.done"]
        XCTAssertTrue(waitUntil(timeout: 10) { done.isEnabled }, app.debugDescription)
        done.tap()
        XCTAssertTrue(waitUntil(timeout: 10) { subject.exists && subject.label == Self.subjectPart(of: secondLabel) },
                      "Done must open the next conversation: \(app.debugDescription)")
        XCTAssertTrue(app.buttons["mailbox.undo"].waitForExistence(timeout: 3), "Undo shows for Done")
        back(in: app)
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5), "⌃⌄-style in place: one Back")
        // That the row leaves is testToastSitsAboveTheNav's: this fixture has no IMAP credentials,
        // so its archive fails once the Undo window ends and the row comes back.
    }

    /// Done reaches the Sync Node as an archive once the Undo window has passed.
    func testDoneReachesTheNodeAsAnArchive() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)
        row.tap()
        let done = app.buttons["conversation.toolbar.done"]
        XCTAssertTrue(done.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 10) { done.isEnabled }, app.debugDescription)
        done.tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("archive ada@example.test", timeout: 20),
                      app.debugDescription)
    }

    /// Back from a conversation (glass rows, no system bottom bar) the list's bottom bar is
    /// whole and usable, and Starred, spanning every account, names none even with one set up.
    func testTheListsBottomBarIsWholeAfterAConversation() {
        let app = launchRealistic()
        openMaria(in: app)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5), app.debugDescription)
        assertBottomBarIsWhole(in: app)
        attach(app, "smart-inbox-after-conversation")
        back(in: app)
        app.buttons["mailboxes.row.starred"].tap()
        XCTAssertTrue(app.navigationBars["Starred"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.staticTexts["All accounts"].waitForExistence(timeout: 5), app.debugDescription)
        assertBottomBarIsWhole(in: app)
        attach(app, "starred-list-bottom-bar")
    }

    /// Unread Only (on a mail list), Search, Ask Mail and Compose side by side along the
    /// bottom, each tappable, with no text drawn over them.
    func assertBottomBarIsWhole(in app: XCUIApplication) {
        let window = app.windows.firstMatch.frame
        var frames: [CGRect] = []
        XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].waitForExistence(timeout: 5), app.debugDescription)
        for id in ["mail.nav.mail", "mail.nav.calendar", "mail.nav.ask-mail", "mail.nav.search", "mail.nav.avatar"] {
            let button = app.descendants(matching: .any)[id]
            XCTAssertTrue(button.waitForExistence(timeout: 5) && button.isHittable, "\(id): \(app.debugDescription)")
            XCTAssertGreaterThan(button.frame.minY, window.height * 0.85, "\(id) is in the bottom bar: \(button.frame)")
            XCTAssertGreaterThanOrEqual(button.frame.height, 30, "\(id) is drawn whole: \(button.frame)")
            frames.append(button.frame)
        }
        for (lhs, rhs) in zip(frames, frames.dropFirst()) {
            XCTAssertFalse(lhs.intersects(rhs), "bar items overlap: \(lhs) \(rhs)")
        }
        // The list scrolls under the glass bar by design; anything else drawn on it is stray.
        let bar = frames.reduce(CGRect.null) { $0.union($1) }
        let listTexts = Set(app.collectionViews.staticTexts.allElementsBoundByIndex.map { "\($0.frame)" })
        // The avatar's own name is part of the bar.
        let avatar = app.descendants(matching: .any)["mail.nav.avatar"].frame
        for text in app.staticTexts.allElementsBoundByIndex where text.exists && !text.frame.isEmpty
            && !listTexts.contains("\(text.frame)") && !avatar.intersects(text.frame) {
            XCTAssertFalse(text.frame.intersects(bar), "\"\(text.label)\" is drawn over the bottom bar: \(text.frame)")
        }
    }

    /// Done on the last conversation of the list goes back to the list.
    func testDoneOnTheLastConversationGoesBack() {
        let app = launchNode()
        let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mailbox.row."))
        XCTAssertTrue(rowContaining("Analytical engine notes", in: app).waitForExistence(timeout: 30), app.debugDescription)
        rows.element(boundBy: rows.count - 1).tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10), app.debugDescription)
        let done = app.buttons["conversation.toolbar.done"]
        XCTAssertTrue(waitUntil(timeout: 10) { done.isEnabled }, app.debugDescription)
        done.tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["mailbox.undo"].waitForExistence(timeout: 3), "Undo shows for Done")
    }

    /// Star flags the conversation (the button fills), and the conversation is listed in
    /// Starred; Unstar takes it off.
    func testStarTogglesAndTheConversationShowsInStarred() {
        let app = launchNode()
        let analytical = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(analytical.waitForExistence(timeout: 30), app.debugDescription)
        analytical.tap()
        let star = app.buttons["conversation.toolbar.star"]
        XCTAssertTrue(star.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(star.label, "Star")
        star.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { star.label == "Unstar" }, star.debugDescription)
        XCTAssertEqual(star.value as? String, "Starred")
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("flag ada@example.test", timeout: 10))
        attach(app, "conversation-starred")
        back(in: app)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["mailboxes.row.starred"].tap()
        XCTAssertTrue(app.navigationBars["Starred"].waitForExistence(timeout: 5), app.debugDescription)
        let starred = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(starred.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue((starred.value as? String)?.contains("Starred") == true, "\(starred.value ?? "")")
        // One Node account is set up, yet Starred spans every account: it names none.
        XCTAssertTrue(app.staticTexts["All accounts"].waitForExistence(timeout: 5), app.debugDescription)
        assertBottomBarIsWhole(in: app)
        attach(app, "starred-mailbox")

        // Opened from Starred, Unstar takes it off the list.
        starred.tap()
        XCTAssertTrue(star.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 5) { star.label == "Unstar" }, star.debugDescription)
        star.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { star.label == "Star" }, star.debugDescription)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Starred"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(starred.waitForNonExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.descendants(matching: .any)["mailbox.empty"].waitForExistence(timeout: 10), app.debugDescription)
    }

    /// Done from Starred archives the conversation and keeps its star, so it stays in Starred.
    func testDoneFromStarredKeepsTheConversationStarred() {
        let app = launchNode()
        let analytical = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(analytical.waitForExistence(timeout: 30), app.debugDescription)
        analytical.press(forDuration: 1.2)
        app.buttons["Star"].firstMatch.tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("flag ada@example.test", timeout: 10))
        back(in: app)
        app.buttons["mailboxes.row.starred"].tap()
        XCTAssertTrue(app.navigationBars["Starred"].waitForExistence(timeout: 5), app.debugDescription)
        let starred = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(starred.waitForExistence(timeout: 30), app.debugDescription)
        starred.tap()
        let done = app.buttons["conversation.toolbar.done"]
        XCTAssertTrue(done.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 10) { done.isEnabled }, app.debugDescription)
        XCTAssertEqual(app.buttons["conversation.toolbar.star"].label, "Unstar")
        done.tap()
        XCTAssertTrue(app.navigationBars["Starred"].waitForExistence(timeout: 10), app.debugDescription)
        // Done keeps the star, so the row stays while the archive waits out Undo and goes out.
        // (After it lands, this fixture's mirror drops the archived copy, which keeps no folder
        // here; the store's Starred query keeps archived mail: SQLiteMailStoreDirectoryTests.)
        XCTAssertTrue(starred.exists, "Done keeps the star, so it stays in Starred: \(app.debugDescription)")
        XCTAssertTrue(app.buttons["mailbox.undo"].waitForExistence(timeout: 3), app.debugDescription)
        attach(app, "starred-after-done")
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("archive ada@example.test", timeout: 20))
    }

    /// Mark Unread marks the conversation unread and goes back to the list, where it reads unread.
    func testMarkUnreadFromTheConversationGoesBackUnread() {
        let app = launchNode()
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)
        row.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10), app.debugDescription)
        // Opening marks it read; let that land first, so it can't follow Mark Unread.
        _ = app.staticTexts["debug.node-mutation.last"].waitForLabel("markRead ada@example.test", timeout: 10)
        app.buttons["conversation.toolbar.mark-unread"].tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("markUnread ada@example.test", timeout: 10))
        XCTAssertTrue(waitUntil(timeout: 10) { (row.value as? String)?.contains("Unread") == true }, "\(row.value ?? "")")
    }

    /// Remind Me is the Sync Node's snooze: it opens the snooze times over the conversation.
    func testRemindMeOpensTheSnoozeTimesOnASyncNodeAccount() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        let row = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)
        row.tap()
        let remind = app.buttons["conversation.toolbar.remind"]
        XCTAssertTrue(remind.waitForExistence(timeout: 10), app.debugDescription)
        attach(app, "conversation-glass-rows-node")
        remind.tap()
        XCTAssertTrue(app.buttons["remind.row.preset.tomorrow"].waitForExistence(timeout: 5), app.debugDescription)
        // Snooze is the capsule's Remind Me, so ⋯ doesn't offer it again.
        app.buttons["remind.close"].firstMatch.tap()
        XCTAssertTrue(app.buttons["remind.row.preset.tomorrow"].waitForNonExistence(timeout: 5), app.debugDescription)
        app.buttons["conversation.toolbar.more"].tap()
        XCTAssertTrue(app.buttons["message-menu.details"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["message-menu.snooze"].exists, "snooze shows once, as Remind Me")
    }

    func testFoldersOpenFromMailboxes() {
        let app = launchRealistic()
        back(in: app)
        let sent = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@ AND label BEGINSWITH %@", "mailboxes.row.", "Sent")).firstMatch
        XCTAssertTrue(sent.waitForExistence(timeout: 10), app.debugDescription)
        sent.tap()
        XCTAssertTrue(app.navigationBars["Sent"].waitForExistence(timeout: 5))
        XCTAssertTrue(row("Reader, Re: Quarterly planning", in: app).waitForExistence(timeout: 10))
    }

    func testEmptyFolderShowsContentUnavailable() {
        let app = launchRealistic()
        back(in: app)
        let drafts = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@ AND label BEGINSWITH %@", "mailboxes.row.", "Drafts")).firstMatch
        XCTAssertTrue(drafts.waitForExistence(timeout: 10))
        drafts.tap()
        XCTAssertTrue(app.descendants(matching: .any)["mailbox.empty"].waitForExistence(timeout: 10))
    }

    // The Task 15 note asks for a UI test of "a committed archive in a folder row stays gone
    // after the 4 s window, on the Node fixture." `launchNode()` now lists the fixture Node's
    // account in Mailboxes (the catalog sync adds it to the store, so
    // `testANodeAccountThatNeedsSignInSaysSoOnMailboxes` finds its section and Inbox row), so
    // such a test could be written; none is yet. The regression is pinned at the unit level
    // by `FolderRowsModelTests.testANodeFolderReloadsOnceTheSnapshotLands` and
    // `testCommittedArchiveAndDeleteLeaveTheLoadedRows`.

    // MARK: Milestone 3

    /// Search's own field, its header (the screen has no title bar).
    func searchField(in app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any)["search.field"].firstMatch
    }

    /// Cancel, Search's one way out.
    func closeSearch(in app: XCUIApplication) {
        app.buttons["search.cancel"].tap()
    }

    func openSearch(in app: XCUIApplication, typing query: String) -> XCUIElement {
        app.buttons["mail.nav.search"].tap()
        let field = searchField(in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.keyboards.firstMatch.waitForExistence(timeout: 5), "Search opens with the keyboard up")
        field.typeText(query)
        return field
    }

    func testSearchResultBackReturnsToResults() {
        let app = launchRealistic()
        let field = openSearch(in: app, typing: "parcel")
        let hit = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "search.result.")).firstMatch
        XCTAssertTrue(hit.waitForExistence(timeout: 30), app.debugDescription)
        hit.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
        back(in: app)
        XCTAssertTrue(field.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(field.value as? String, "parcel", "Back from a hit keeps the query")
        XCTAssertTrue(hit.exists, "and its results")
    }

    /// A writer core that doesn't open is "Mail can't start" in place of the mail (`MailCoreLaunch`, shared with the
    /// Mac's reader core, R5), with Reset Mail Storage; Try Again opens the core again and, while it still can't,
    /// stays on the screen.
    func testACoreThatDoesntOpenShowsMailCantStart() {
        // A plain launch (a mail fixture would seed through the core first): the core's open at launch fails.
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_DEBUG_CORE_OPEN_FAILURE"] = "1"
        app.launch()
        let screen = app.otherElements["mail-store.cant-start"].firstMatch
        let retry = app.buttons["mail-store.cant-start.retry"]
        XCTAssertTrue(retry.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Mail can't start"].exists || screen.exists, app.debugDescription)
        XCTAssertTrue(app.buttons["mail-store.reset"].exists, "Reset Mail Storage is the way out")
        XCTAssertFalse(app.navigationBars["Inbox"].exists)
        retry.tap()
        XCTAssertTrue(retry.waitForExistence(timeout: 30), "still can't open: still the screen")
        XCTAssertFalse(app.navigationBars["Inbox"].exists)
    }

    func testSearchFindsSeededMailAndSuggestsAttachments() {
        let app = launchRealistic()
        _ = openSearch(in: app, typing: "Post")
        XCTAssertTrue(rowContaining("Parcel update", in: app).waitForExistence(timeout: 30))
        let suggestion = app.buttons["search.suggestion.has-attachment"]
        XCTAssertTrue(suggestion.exists)
        XCTAssertEqual(suggestion.frame.height, 44, accuracy: 1, "suggestions are dense: a row is its tap target")
        XCTAssertFalse(app.staticTexts["bcc:legal"].exists, "no query-syntax cheat sheet")
        attach(app, "search-typing")
    }

    /// Search v2 on the Sync Node: after the device's own index, the Node searches inside
    /// messages at grace's provider and finds one the phone never mirrored.
    func testSearchInsideMessagesOnTheSyncNodeSaysItSearchedGmail() {
        // Both fixture accounts: the provider's hit is grace's.
        let app = launchNode(["PLAINPOST_DEBUG_NODE_PROVIDER_SEARCH": "1", "PLAINPOST_DEBUG_NODE_SINGLE_ACCOUNT": "0"])
        _ = openSearch(in: app, typing: "lighthouse")
        let hit = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "search.result.")).firstMatch
        XCTAssertTrue(hit.waitForExistence(timeout: 30), app.debugDescription)
        let note = app.staticTexts["search.body-search-note"]
        XCTAssertTrue(note.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(note.label, "Searched inside messages at Gmail")
        hit.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10), app.debugDescription)
    }

    func testComposeSuggestsPeopleFromYourMail() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("mar")
        let maria = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "maria.chen@northwind.example")).firstMatch
        XCTAssertTrue(maria.waitForExistence(timeout: 10), app.debugDescription)
        maria.tap()
        XCTAssertTrue(app.buttons["compose.token.to.maria.chen@northwind.example"].waitForExistence(timeout: 5))
    }

    /// Ledger Task 21: Return turns the typed address into a token and moves on, To → Subject
    /// (Cc and Bcc are collapsed) → the body.
    func testReturnMovesFromToThroughSubjectToTheBody() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("someone@example.test\n")
        XCTAssertTrue(app.buttons["compose.token.to.someone@example.test"].waitForExistence(timeout: 5))
        app.typeText("Plans\n")
        XCTAssertEqual(app.textFields["Subject"].value as? String, "Plans")
        app.typeText("See you then")
        XCTAssertTrue((app.textViews.firstMatch.value as? String)?.contains("See you then") == true,
                      app.debugDescription)
    }

    /// Pasting a list of addresses: a long-press anywhere after the tokens offers Paste, and
    /// every address in the list becomes a token.
    func testPastingAListOfRecipientsMakesATokenOfEach() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("first@example.test,")
        XCTAssertTrue(app.buttons["compose.token.to.first@example.test"].waitForExistence(timeout: 5))
        let rowEnd = app.buttons["compose.show-cc-bcc"].frame.minX
        XCTAssertGreaterThan(to.frame.maxX, rowEnd - 24,
                             "the field fills the rest of its row up to Cc/Bcc: \(to.frame)")

        UIPasteboard.general.string = "daniela@dhersche.example, podologie.meier@gmx.example; info@freipodologie.example"
        // The edit menu can miss a long press right after the token lands, so it's asked for again.
        let paste = app.menuItems["Paste"]
        for _ in 0..<3 where !paste.exists {
            to.coordinate(withNormalizedOffset: CGVector(dx: 0.8, dy: 0.5)).press(forDuration: 1.2)
            _ = paste.waitForExistence(timeout: 4)
        }
        XCTAssertTrue(paste.exists, app.debugDescription)
        paste.tap()

        for address in ["daniela@dhersche.example", "podologie.meier@gmx.example", "info@freipodologie.example"] {
            XCTAssertTrue(app.buttons["compose.token.to.\(address)"].waitForExistence(timeout: 5), app.debugDescription)
        }
    }

    /// A new message opens with the keyboard on To, so the first thing typed is a recipient;
    /// a reply, which has its recipients, opens in the body.
    func testANewMessageOpensOnToAndAReplyInTheBody() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        XCTAssertTrue(waitUntil(timeout: 5) { (to.value(forKey: "hasKeyboardFocus") as? Bool) == true },
                      "a new message opens on To: \(app.debugDescription)")
        XCTAssertTrue(app.keyboards.firstMatch.exists)
        app.typeText("someone@example.test,")
        XCTAssertTrue(app.buttons["compose.token.to.someone@example.test"].waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["compose.close"].press(forDuration: 1.2)
        let delete = app.buttons["Discard Draft"]
        XCTAssertTrue(delete.waitForExistence(timeout: 5), app.debugDescription)
        delete.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10))

        openMaria(in: app)
        app.buttons["conversation.toolbar.reply"].tap()
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value(forKey: "hasKeyboardFocus") as? Bool) == true },
                      "a reply opens in the body: \(app.debugDescription)")
        XCTAssertFalse(app.textFields["To recipients"].exists, "the reply card has no To field")
        app.typeText("Thanks")
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value as? String)?.hasPrefix("Thanks") == true }, "body: \(body.value ?? "")")
    }

    /// An empty body says "Write a message…" (`ComposePlaceholder`) in grey until something is written, and again
    /// once it's cleared.
    func testAnEmptyBodyShowsItsPlaceholder() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let placeholder = app.staticTexts["compose.body.placeholder"]
        XCTAssertTrue(placeholder.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(placeholder.label, "Write a message…")
        let body = app.textViews["compose.body"]
        XCTAssertGreaterThan(placeholder.frame.minY, body.frame.minY - 1, "it sits in the body: \(placeholder.frame) \(body.frame)")
        let subject = app.textFields["Subject"]
        XCTAssertEqual(placeholder.frame.minX, subject.frame.minX, accuracy: 3,
                       "it lines up with Subject on the page margin: \(placeholder.frame) \(subject.frame)")
        body.tap()
        body.typeText("Hi")
        XCTAssertTrue(placeholder.waitForNonExistence(timeout: 5), "typing hides it")
        body.typeText(XCUIKeyboardKey.delete.rawValue + XCUIKeyboardKey.delete.rawValue)
        XCTAssertTrue(placeholder.waitForExistence(timeout: 5), "an emptied body shows it again")
    }

    /// Backspace with nothing typed deletes the last recipient whole, not a letter of it.
    func testBackspaceDeletesAWholeRecipient() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("first@example.test,")
        XCTAssertTrue(app.buttons["compose.token.to.first@example.test"].waitForExistence(timeout: 5))
        to.typeText("second@example.test,")
        let second = app.buttons["compose.token.to.second@example.test"]
        XCTAssertTrue(second.waitForExistence(timeout: 5), app.debugDescription)
        to.typeText(XCUIKeyboardKey.delete.rawValue)
        XCTAssertTrue(second.waitForNonExistence(timeout: 5), "backspace takes the whole name: \(app.debugDescription)")
        XCTAssertTrue(app.buttons["compose.token.to.first@example.test"].exists, "only the last one")
    }

    /// Ledger Task 21: a tap selects a recipient token; Remove, the second step, removes it.
    func testRemovingARecipientTakesSelectThenRemove() {
        let app = launchRealistic()
        openMaria(in: app)
        // The card has no To field: its recipients are edited on the page.
        openReplyPage(in: app)
        let token = app.buttons["compose.token.to.maria.chen@northwind.example"]
        XCTAssertTrue(token.waitForExistence(timeout: 10))
        token.tap()
        let remove = app.buttons["compose.token-remove.to.maria.chen@northwind.example"]
        XCTAssertTrue(remove.waitForExistence(timeout: 5))
        XCTAssertTrue(token.exists, "one tap only selects the recipient")
        remove.tap()
        XCTAssertTrue(token.waitForNonExistence(timeout: 5))
    }

    /// ✕ closes without asking (the draft is saved); a long-press on ✕ offers Discard Draft.
    func testComposeCloseSavesAndLongPressOffersDelete() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        subject.tap()
        subject.typeText("An unfinished note")
        app.buttons["compose.close"].press(forDuration: 1.2)
        let delete = app.buttons["Discard Draft"]
        XCTAssertTrue(delete.waitForExistence(timeout: 5), app.debugDescription)
        delete.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10))

        app.buttons["mailbox.toolbar.compose"].tap()
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        XCTAssertTrue(["", "Subject"].contains(subject.value as? String ?? ""), "the deleted draft is gone (an empty field reads its placeholder)")
        subject.tap()
        subject.typeText("Kept")
        app.buttons["compose.close"].tap()
        XCTAssertFalse(app.alerts.firstMatch.waitForExistence(timeout: 1), "closing never asks")
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10))
    }

    /// Swiping the sheet down saves the draft without asking, and it is in Drafts.
    func testSwipingComposeDownSavesTheDraftIntoDrafts() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        subject.tap()
        subject.typeText("Swiped away")
        // The sheet itself, by its top row (From and ✕): grabbed mid-row, clear of ✕.
        let close = app.buttons["compose.close"]
        XCTAssertTrue(close.waitForExistence(timeout: 5), app.debugDescription)
        let window = app.windows.firstMatch
        window.coordinate(withNormalizedOffset: .zero)
            .withOffset(CGVector(dx: window.frame.width * 0.6, dy: close.frame.midY))
            .press(forDuration: 0.1, thenDragTo: window.coordinate(withNormalizedOffset: CGVector(dx: 0.6, dy: 1.0)))
        XCTAssertFalse(app.alerts.firstMatch.waitForExistence(timeout: 1), "closing never asks")
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10), app.debugDescription)

        showDrawer(in: app)
        let drafts = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@ AND label BEGINSWITH %@", "mailboxes.row.", "Drafts")).firstMatch
        XCTAssertTrue(drafts.waitForExistence(timeout: 10), app.debugDescription)
        drafts.tap()
        let saved = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "Swiped away")).firstMatch
        XCTAssertTrue(saved.waitForExistence(timeout: 15), "the draft is in Drafts: \(app.debugDescription)")
    }

    /// A reply closed without typing anything isn't a draft: Drafts stays empty.
    func testAnUntouchedReplyClosesWithoutADraft() {
        let app = launchRealistic()
        openMaria(in: app)
        openReplyCard(in: app)
        XCTAssertTrue(app.buttons["compose.card.recipients"].label.contains("Maria Chen"), app.debugDescription)
        // Longer than the autosave pause, so an autosave would have run. (The page no longer
        // shows a save state, so Drafts below is the witness.)
        Thread.sleep(forTimeInterval: 3)
        closeReplyCard(in: app)
        XCTAssertTrue(app.buttons["conversation.toolbar.reply"].waitForExistence(timeout: 10), "the pill is back")
        back(in: app)
        back(in: app)
        showDrawer(in: app)
        let drafts = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@ AND label BEGINSWITH %@", "mailboxes.row.", "Drafts")).firstMatch
        XCTAssertTrue(drafts.waitForExistence(timeout: 10), app.debugDescription)
        drafts.tap()
        XCTAssertTrue(app.descendants(matching: .any)["mailbox.empty"].waitForExistence(timeout: 10),
                      "no draft was made: \(app.debugDescription)")
    }

    /// A comma after an address makes a chip, and Return after a partial name takes the top match.
    func testACommaMakesAChipAndReturnTakesTheTopSuggestion() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("someone@example.test,")
        XCTAssertTrue(app.buttons["compose.token.to.someone@example.test"].waitForExistence(timeout: 5), app.debugDescription)
        to.typeText("mar")
        let top = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "maria.chen@northwind.example")).firstMatch
        XCTAssertTrue(top.waitForExistence(timeout: 10), app.debugDescription)
        to.typeText(",")
        XCTAssertTrue(app.buttons["compose.token.to.maria.chen@northwind.example"].waitForExistence(timeout: 5), app.debugDescription)
    }

    /// A Direct account's + menu has nothing scheduled: no Send Later or Remind Me, only the
    /// writing tools. (With neither, there is no send options sheet to open.)
    func testDirectAccountsSendOptionsRouteScheduling() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        app.buttons["compose.plus"].tap()
        XCTAssertTrue(app.buttons["compose.attach"].waitForExistence(timeout: 5), "the + menu opened: \(app.debugDescription)")
        XCTAssertTrue(app.buttons["compose.plus.sendLater"].exists, "Send Later shows, and answers with the sheet")
        XCTAssertTrue(app.buttons["compose.plus.remindMe"].exists, "Remind Me too")
        XCTAssertFalse(app.buttons["compose.sendLater"].exists)
        XCTAssertFalse(app.buttons["compose.remindMe"].exists)
        XCTAssertFalse(app.buttons["compose.remindMe.noReply"].exists)
    }

    func testComposeSheetAcceptsTypingAndKeepsSendVisible() {
        let app = launchRealistic()
        openMaria(in: app)
        openReplyCard(in: app)
        XCTAssertTrue(app.buttons["compose.card.recipients"].label.contains("Maria Chen"),
                      "Reply goes to Maria: \(app.buttons["compose.card.recipients"].label)")
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10))
        body.tap()
        body.typeText("Typed into the reply")
        XCTAssertTrue((body.value as? String)?.contains("Typed into the reply") == true)
        XCTAssertTrue(app.buttons["compose.send"].isHittable, "Send floats above the keyboard in the card")
        // The page fills To with a token, and keeps Send in reach while writing.
        app.buttons["compose.expand"].tap()
        XCTAssertTrue(app.buttons["compose.token.to.maria.chen@northwind.example"].waitForExistence(timeout: 10),
                      "Reply fills To with a token")
        XCTAssertTrue((body.value as? String)?.contains("Typed into the reply") == true, "body: \(body.value ?? "")")
        XCTAssertTrue(waitUntil(timeout: 5) { app.keyboards.firstMatch.exists }, "the page opens writing: \(app.debugDescription)")
        XCTAssertTrue(app.buttons["compose.send"].isHittable, "Send floats above the keyboard on the page")
    }

    /// Attach asks where the attachment comes from instead of going straight to Files, so a
    /// photo can be attached from the library. Take Photo shows only where there's a camera.
    func testComposeAttachOffersPhotosOrFiles() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let body = app.textViews.firstMatch
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        body.tap()
        // Attach is in the + menu, as a submenu.
        choosePlusItem("compose.attach", in: app)
        XCTAssertTrue(app.buttons["compose.attach.photos"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(app.buttons["compose.attach.photos"].label, "Photo Library")
        XCTAssertTrue(app.buttons["compose.attach.file"].exists, app.debugDescription)
        XCTAssertEqual(app.buttons["compose.attach.file"].label, "Choose File")
    }

    /// A photo over the 2 MB cap isn't refused: Compose asks which smaller version to attach.
    /// Needs a large photo in the simulator's library, newest first, added with
    /// `xcrun simctl addmedia <sim> <4032×3024 JPEG over 2 MB>`; skipped without one.
    func testComposeOffersASmallerVersionOfALargePhoto() throws {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let body = app.textViews.firstMatch
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        body.tap()
        choosePlusItem("compose.attach", in: app)
        let library = app.buttons["compose.attach.photos"]
        XCTAssertTrue(library.waitForExistence(timeout: 5), app.debugDescription)
        library.tap()

        let newest = app.images.matching(NSPredicate(format: "label BEGINSWITH 'Photo'")).firstMatch
        guard newest.waitForExistence(timeout: 10) else {
            throw XCTSkip("The simulator's photo library has no photos: \(app.debugDescription)")
        }
        // The picker runs out of process: its cells are found but only a coordinate tap reaches them.
        newest.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        let add = app.buttons["Add"]
        if add.waitForExistence(timeout: 3) { add.tap() }

        let title = app.staticTexts.matching(NSPredicate(format: "label ENDSWITH 'is too large to attach'")).firstMatch
        guard title.waitForExistence(timeout: 30) else {
            throw XCTSkip("The newest photo isn't over the cap: \(app.debugDescription)")
        }
        let small = app.buttons.matching(NSPredicate(format: "label BEGINSWITH 'Small – 1024 × '")).firstMatch
        XCTAssertTrue(small.exists, app.debugDescription)
        XCTAssertTrue(app.buttons["Cancel"].exists)
        small.tap()

        let attached = app.buttons.matching(NSPredicate(format: "label BEGINSWITH 'Remove ' AND label ENDSWITH '.jpg'")).firstMatch
        XCTAssertTrue(attached.waitForExistence(timeout: 15), app.debugDescription)
    }

    // MARK: Compose ✦ AI bar

    /// Opens a new message to someone with a subject and `text` in the body, and returns the body.
    private func newMessage(typing text: String, in app: XCUIApplication) -> XCUIElement {
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("someone@example.test\n")
        app.typeText("Plans\n")
        app.typeText(text)
        let body = app.textViews["compose.body"]
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value as? String) == text }, "body: \(body.value ?? "")")
        return body
    }

    /// ✦ shows the AI bar above the keyboard. Fix grammar's answer appears as ghost text, the
    /// body untouched until Keep; Undo leaves it exactly as typed, Keep applies it with Undo.
    func testComposeAIBarGhostTextUndoLeavesTheBodyAndKeepAppliesIt() {
        let app = launchRealisticWithAI()
        let body = newMessage(typing: "See you Tuesday", in: app)
        let typed = body.value as? String ?? ""

        app.buttons["compose.ai-menu"].tap()
        let grammar = app.buttons["compose.ai-bar.chip.grammar"]
        XCTAssertTrue(grammar.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.textFields["compose.ai-bar.prompt"].exists)
        XCTAssertFalse(app.buttons["compose.ai-bar.chip.translate"].exists, "an .test recipient implies no other language")
        grammar.tap()

        let undo = app.buttons["compose.ai-ghost.undo"]
        XCTAssertTrue(undo.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue((body.value as? String)?.hasSuffix("(revised)") == true, "the ghost shows in the editor: \(body.value ?? "")")
        // Send is always lit (a2be530da), but a press while the ghost is up sends nothing: the
        // ghost and its Keep and Undo stay, and so does compose.
        app.buttons["compose.send"].tap()
        RunLoop.current.run(until: Date().addingTimeInterval(1))
        XCTAssertTrue(undo.exists, "Send waits for Keep or Undo: \(app.debugDescription)")
        XCTAssertTrue((body.value as? String)?.hasSuffix("(revised)") == true, "body: \(body.value ?? "")")
        capture("ai-ghost", in: app)
        undo.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value as? String) == typed }, "body: \(body.value ?? "")")
        XCTAssertTrue(app.buttons["compose.send"].isEnabled)

        grammar.tap()
        let keep = app.buttons["compose.ai-ghost.keep"]
        XCTAssertTrue(keep.waitForExistence(timeout: 30), app.debugDescription)
        keep.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value as? String)?.hasSuffix("(revised)") == true }, "body: \(body.value ?? "")")
        XCTAssertFalse(app.buttons["compose.ai-undo"].waitForExistence(timeout: 2),
                       "Keep was the answer: no \"AI changed your text\" line after it")
    }

    /// An empty reply's Finish it drafts the reply as ghost text; Keep puts it in the body, with
    /// no "AI changed your text" line after it.
    func testComposeAIBarFinishesAnEmptyReply() {
        let app = launchRealisticWithAI()
        openMaria(in: app)
        app.buttons["conversation.toolbar.reply"].tap()
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        body.tap()
        app.buttons["compose.ai-menu"].tap()
        let finish = app.buttons["compose.ai-bar.chip.finish"]
        XCTAssertTrue(finish.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertFalse(app.buttons["compose.ai-bar.chip.grammar"].isEnabled, "an empty reply has nothing to fix")
        finish.tap()

        let keep = app.buttons["compose.ai-ghost.keep"]
        XCTAssertTrue(keep.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue((body.value as? String)?.contains("Tuesday works for me") == true, "body: \(body.value ?? "")")
        keep.tap()
        XCTAssertFalse(app.buttons["compose.ai-undo"].waitForExistence(timeout: 2), app.debugDescription)
        XCTAssertTrue((body.value as? String)?.contains("Tuesday works for me") == true, "body: \(body.value ?? "")")
    }

    /// Aa formats the selection where it is, not at the end of the message.
    func testComposeBoldWrapsTheSelection() {
        let app = launchRealistic()
        let body = newMessage(typing: "Hello world", in: app)
        // Double-tap the first word to select it.
        body.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 20, dy: 18)).doubleTap()
        // Format is a submenu of the + menu.
        choosePlusItem("compose.format", in: app)
        let bold = app.buttons["Bold"]
        XCTAssertTrue(bold.waitForExistence(timeout: 5), app.debugDescription)
        bold.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value as? String) == "**Hello** world" }, "body: \(body.value ?? "")")
    }

    /// Typing ";" at the start of a word opens the snippet picker at the caret; picking one puts
    /// it in where the caret is, in place of the ";" word, and nowhere else.
    func testComposeSemicolonInsertsASnippetAtTheCaret() {
        let app = launchRealistic()
        createTemplate(named: "Thanks", body: "Thanks for the update", in: app)
        let body = newMessage(typing: "see you soon", in: app)
        // Move the caret to the start, then type the snippet word there.
        body.coordinate(withNormalizedOffset: .zero).withOffset(CGVector(dx: 2, dy: 18)).tap()
        body.typeText(";tha")
        let picker = app.descendants(matching: .any)["compose.snippet-picker"]
        XCTAssertTrue(picker.waitForExistence(timeout: 5), app.debugDescription)
        let row = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "compose.snippet-picker.row.")).firstMatch
        XCTAssertTrue(row.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(row.label, "Thanks")
        capture("snippet-picker", in: app)
        row.tap()
        XCTAssertTrue(
            waitUntil(timeout: 5) { (body.value as? String) == "Thanks for the updatesee you soon" },
            "body: \(body.value ?? "")"
        )
        XCTAssertFalse(picker.exists, "the picker closes once a snippet is in")
    }

    /// The snippets button toggles its panel: a second tap closes it, even when it only says
    /// there are no templates yet. Typing in another field closes it too.
    func testSnippetsButtonTogglesItsPanel() {
        let app = launchRealistic()
        app.buttons["mailbox.toolbar.compose"].tap()
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        body.tap()
        // + ▸ Add Snippet opens the panel; once it's open the item reads Hide Snippets.
        let panel = app.descendants(matching: .any)["compose.snippet-picker"]

        choosePlusItem("compose.insert-snippet", in: app)
        XCTAssertTrue(panel.waitForExistence(timeout: 5), "the first tap opens the panel: \(app.debugDescription)")
        app.buttons["compose.plus"].tap()
        let hide = app.buttons["compose.insert-snippet"]
        XCTAssertTrue(hide.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertEqual(hide.label, "Hide Snippets")
        hide.tap()
        XCTAssertTrue(panel.waitForNonExistence(timeout: 5), "a second tap closes it: \(app.debugDescription)")

        choosePlusItem("compose.insert-snippet", in: app)
        XCTAssertTrue(panel.waitForExistence(timeout: 5), app.debugDescription)
        let subject = app.textFields["Subject"]
        subject.tap()
        subject.typeText("Plans")
        XCTAssertTrue(panel.waitForNonExistence(timeout: 5), "typing elsewhere closes it: \(app.debugDescription)")
    }

    /// Writes a screenshot to `$PLAINPOST_CAPTURE_DIR/compose-b2-<name>.png` when the runner has
    /// it (`TEST_RUNNER_PLAINPOST_CAPTURE_DIR=/tmp xcodebuild test …`); otherwise does nothing.
    private func capture(_ name: String, in app: XCUIApplication) {
        guard let dir = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_DIR"] else { return }
        try? app.screenshot().pngRepresentation.write(to: URL(fileURLWithPath: dir).appendingPathComponent("compose-b2-\(name).png"))
    }

    /// Commits each address as a To chip in a new message, then a subject and `body`.
    private func newMessage(to addresses: [String], subject: String = "Plans", body text: String, in app: XCUIApplication) -> XCUIElement {
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        for address in addresses {
            to.typeText(address + ",")
            XCTAssertTrue(app.buttons["compose.token.to.\(address)"].waitForExistence(timeout: 5), app.debugDescription)
        }
        to.typeText("\n")
        app.typeText(subject + "\n")
        app.typeText(text)
        let body = app.textViews["compose.body"]
        XCTAssertTrue(waitUntil(timeout: 5) { (body.value as? String) == text }, "body: \(body.value ?? "")")
        return body
    }

    /// Three people across two domains who never wrote together get the banner; Keep hides it
    /// for that group only, and Move to Bcc keeps the first in To and moves the rest.
    func testComposeAsksBeforeIntroducingStrangers() {
        let app = launchRealistic()
        _ = newMessage(to: ["ana@north.example", "ben@north.example", "cy@south.example"], body: "Hello all", in: app)
        let banner = app.descendants(matching: .any)["compose.context-banner"]
        XCTAssertTrue(banner.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["These 3 will see each other's addresses."].exists, app.debugDescription)
        capture("several-people", in: app)

        app.buttons["compose.context-banner.keep"].tap()
        XCTAssertTrue(banner.waitForNonExistence(timeout: 5), "Keep hides it for this group")

        let to = app.textFields["To recipients"]
        to.tap()
        to.typeText("dee@west.example,")
        XCTAssertTrue(banner.waitForExistence(timeout: 10), "a different group asks again")
        app.buttons["compose.context-banner.move-to-bcc"].tap()
        XCTAssertTrue(banner.waitForNonExistence(timeout: 5))
        XCTAssertTrue(app.buttons["compose.token.to.ana@north.example"].exists)
        for address in ["ben@north.example", "cy@south.example", "dee@west.example"] {
            XCTAssertFalse(app.buttons["compose.token.to.\(address)"].exists)
        }
        // An unfocused row shows what fits and folds the rest into "+N".
        XCTAssertTrue(app.buttons["compose.token.bcc.ben@north.example"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["compose.token.bcc.dee@west.example"].exists
                      || app.descendants(matching: .any)["compose.token-more.bcc"].exists, app.debugDescription)
        capture("moved-to-bcc", in: app)
    }

    /// Send Separately from the banner puts one message per person behind one Undo; Undo brings
    /// the message back with everyone on it and sends nothing.
    func testSendSeparatelyFromTheBannerAndUndo() {
        let app = launchNode()
        _ = newMessage(to: ["ana@north.example", "ben@north.example", "cy@south.example"], body: "Hello all", in: app)
        let separately = app.buttons["compose.context-banner.send-separately"]
        XCTAssertTrue(separately.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(separately.isEnabled)
        separately.tap()

        // The snackbar ("Sending 3 messages in 5s") replaces the sheet.
        let undo = app.buttons["Undo"].firstMatch
        XCTAssertTrue(undo.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.buttons["compose.close"].exists, "the sheet closes once they're scheduled")
        capture("send-separately-undo", in: app)
        undo.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForExistence(timeout: 10), "Undo reopens the message")
        XCTAssertTrue(app.buttons["compose.token.to.ana@north.example"].waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["compose.token.to.ben@north.example"].exists, app.debugDescription)
        // An unfocused row folds what doesn't fit into "+N".
        XCTAssertTrue(app.buttons["compose.token.to.cy@south.example"].exists
                      || app.descendants(matching: .any)["compose.token-more.to"].exists, app.debugDescription)
        // The debug Node's last-mutation line shows only once one was recorded.
        let lastMutation = app.staticTexts["debug.node-mutation.last"]
        if lastMutation.exists { XCTAssertFalse(lastMutation.label.hasPrefix("send"), "nothing was sent") }
    }

    /// Left alone, the batch goes out once the Undo window ends and compose stays closed.
    func testSendSeparatelyDeliversWhenNotUndone() {
        let app = launchNode()
        _ = newMessage(to: ["ana@north.example", "ben@north.example", "cy@south.example"], body: "Hello all", in: app)
        let separately = app.buttons["compose.context-banner.send-separately"]
        XCTAssertTrue(separately.waitForExistence(timeout: 10), app.debugDescription)
        separately.tap()
        XCTAssertTrue(app.buttons["Undo"].firstMatch.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["Undo"].firstMatch.waitForNonExistence(timeout: 30), app.debugDescription)
        sleep(3)
        capture("send-separately-after-window", in: app)
        XCTAssertFalse(app.buttons["compose.close"].exists, "nothing came back to compose: \(app.debugDescription)")
        XCTAssertFalse(app.descendants(matching: .any)["composer.send-status.uncertain"].exists)
    }

    /// "See attached" with nothing attached asks on Send; Send Anyway goes ahead. The body runs
    /// on under the bottom row with the prompt up, which the capture shows covered, not through.
    func testSendAsksAboutAMentionedAttachment() {
        let app = launchNode()
        let body = (["See attached."] + (1...8).map { "Line \($0) of a longer message that wraps." })
            .joined(separator: "\n")
        _ = newMessage(to: ["someone@example.test"], body: body, in: app)
        app.buttons["compose.send"].tap()
        let prompt = app.descendants(matching: .any)["compose.attachment-prompt"]
        XCTAssertTrue(prompt.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(app.buttons["compose.attachment-prompt.attach"].exists)
        capture("attachment-prompt", in: app)
        XCTAssertTrue(app.buttons["compose.close"].exists, "nothing is sent while it asks")

        app.buttons["compose.attachment-prompt.send-anyway"].tap()
        let undo = app.buttons["Undo"].firstMatch
        XCTAssertTrue(undo.waitForExistence(timeout: 10), "Send Anyway sends")
        undo.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForExistence(timeout: 10))
    }

    /// Settings > Templates > + with `name` and `body`, then back to the mail list.
    private func createTemplate(named name: String, body text: String, in app: XCUIApplication) {
        back(in: app)
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.snippets"]
        for _ in 0..<4 where !section.isHittable { app.swipeUp() }
        section.tap()
        XCTAssertTrue(app.navigationBars["Snippets"].waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["snippets.add"].tap()
        let nameField = app.textFields["snippets.editor.name"]
        XCTAssertTrue(nameField.waitForExistence(timeout: 5), app.debugDescription)
        let bodyField = app.descendants(matching: .any)["snippets.editor.body"].firstMatch
        bodyField.tap()
        bodyField.typeText(text)
        nameField.tap()
        nameField.typeText(name)
        app.buttons["snippets.editor.save"].tap()
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", name)).firstMatch.waitForExistence(timeout: 5))
        back(in: app)
        back(in: app)
        XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].waitForExistence(timeout: 10), app.debugDescription)
    }

    /// A read-only account can't send, so Compose is disabled on Mailboxes and the list, and the
    /// Reply menu's reply items in a conversation.
    func testComposeIsDisabledWhileTheAccountIsReadOnly() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_READ_ONLY_MAIL": "1"])
        let compose = app.buttons["mailbox.toolbar.compose"]
        XCTAssertTrue(compose.waitForExistence(timeout: 10))
        XCTAssertFalse(compose.isEnabled, "the list's Compose")
        openMaria(in: app)
        // The list's Compose leaves with the push; the conversation has none of its own.
        XCTAssertTrue(compose.waitForNonExistence(timeout: 5), "the list's Compose isn't shown over a conversation")
        // The Reply menu still opens, with its reply items disabled.
        app.buttons["conversation.reply-mode"].tap()
        XCTAssertTrue(app.buttons["conversation.reply-menu.reply"].waitForExistence(timeout: 5))
        for item in ["reply", "forward"] {
            XCTAssertFalse(app.buttons["conversation.reply-menu.\(item)"].isEnabled, item)
        }
        // The read-only fixture has no AI provider, so Draft with AI is hidden; if it shows,
        // it's disabled like the others.
        let draftWithAI = app.buttons["conversation.reply-menu.draft-with-ai"]
        XCTAssertTrue(!draftWithAI.exists || !draftWithAI.isEnabled, "draft-with-ai")
        // Dismiss the menu by tapping the navigation bar's title area.
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.07)).tap()
        XCTAssertTrue(app.buttons["conversation.reply-menu.reply"].waitForNonExistence(timeout: 5))
        back(in: app)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 10))
        XCTAssertFalse(compose.isEnabled, "Mailboxes' Compose")
    }

    /// Final-review Minor 7: the read-only line names the actual reason. The debug flag opens the
    /// mail read-only as an offline lease does, with no known expiry.
    func testReadOnlyListNamesItsReason() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_READ_ONLY_MAIL": "1"])
        let line = app.descendants(matching: .any)["mailbox.read-only"]
        XCTAssertTrue(line.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(line.label, "Offline: cached mail is read-only until Plainpost reconnects.")
    }

    /// Final-review Minor 2: a notification tapped while the draft has unsaved changes waits,
    /// and the line saying so shows in the Compose sheet, which covers the screens that had it.
    func testDeferredNotificationLineShowsInCompose() {
        let app = launchNode(["PLAINPOST_UI_TEST_NOTIFICATION_TAP_WHILE_COMPOSING": "1"])
        app.buttons["mailbox.toolbar.compose"].tap()
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        subject.tap()
        subject.typeText("Unsaved")
        // The Mailboxes list behind the sheet shows the same line.
        let lines = app.staticTexts.matching(NSPredicate(format: "label == %@", "Save or close the draft to open the notification."))
        XCTAssertTrue(lines.firstMatch.waitForExistence(timeout: 10), app.debugDescription)
        let sheetTop = app.buttons["compose.close"].frame.minY
        XCTAssertTrue(
            lines.allElementsBoundByIndex.contains { $0.isHittable && $0.frame.minY > sheetTop },
            "the line is in the sheet, below its ✕, not only behind it"
        )
    }

    func testFailedSendOffersOpenDraft() {
        let app = launchNode(["PLAINPOST_DEBUG_NODE_FAILING_SEND": "1"])
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("someone@example.test,")
        app.textFields["Subject"].tap()
        app.textFields["Subject"].typeText("Rejected")
        app.textViews.firstMatch.tap()
        app.textViews.firstMatch.typeText("This send fails")
        app.buttons["compose.send"].tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("send rejected ada@example.test", timeout: 30))
        let openDraft = app.buttons["Open Draft"]
        XCTAssertTrue(openDraft.waitForExistence(timeout: 10))
        openDraft.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForExistence(timeout: 10))
    }

    /// A Send that failed never vanishes: Mailboxes lists it under Not Sent and under Drafts,
    /// with a "Not sent" line; opening it from there is how it's sent again. (The Sync Node
    /// fixture's account lists only INBOX, so its own folder list has no Drafts to look in.)
    func testAFailedSendStaysInDraftsMarkedNotSent() {
        let app = launchNode(["PLAINPOST_DEBUG_NODE_FAILING_SEND": "1"])
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("someone@example.test,")
        app.textFields["Subject"].tap()
        app.textFields["Subject"].typeText("Photo for Mary")
        app.textViews.firstMatch.tap()
        app.textViews.firstMatch.typeText("This send fails")
        app.buttons["compose.send"].tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("send rejected ada@example.test", timeout: 30))
        XCTAssertTrue(app.buttons["Open Draft"].waitForExistence(timeout: 10))

        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 10), app.debugDescription)
        let notSent = app.buttons["mailboxes.row.notSent"]
        XCTAssertTrue(notSent.waitForExistence(timeout: 15), "Mailboxes lists the failed send: \(app.debugDescription)")
        notSent.tap()
        let entry = app.buttons.matching(NSPredicate(format: "label CONTAINS %@ AND label CONTAINS %@", "Photo for Mary", "Not sent")).firstMatch
        XCTAssertTrue(entry.waitForExistence(timeout: 10), app.debugDescription)

        // Drafts on Mailboxes has it too, even for an account whose folders list no Drafts.
        back(in: app)
        showDrawer(in: app)
        let drafts = app.buttons["mailboxes.row.drafts"]
        XCTAssertTrue(drafts.waitForExistence(timeout: 10), app.debugDescription)
        drafts.tap()
        let saved = app.buttons.matching(NSPredicate(format: "label CONTAINS %@ AND label CONTAINS %@", "Photo for Mary", "Not sent")).firstMatch
        XCTAssertTrue(saved.waitForExistence(timeout: 15), "the draft is in Drafts, marked: \(app.debugDescription)")
        saved.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForExistence(timeout: 10), "it opens to be sent again")
    }

    func testReplySendAndUndoSend() {
        let app = launchNode()
        let ada = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(ada.waitForExistence(timeout: 30))
        ada.tap()
        app.buttons["conversation.toolbar.reply"].tap()
        let body = app.textViews.firstMatch
        XCTAssertTrue(body.waitForExistence(timeout: 10))
        body.tap()
        body.typeText("Sent, then undone")
        app.buttons["compose.send"].tap()
        let undo = app.buttons["Undo"].firstMatch
        XCTAssertTrue(undo.waitForExistence(timeout: 10), "the undo-send snackbar shows")
        undo.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForExistence(timeout: 10), "Undo reopens the draft")
        XCTAssertTrue((app.textViews.firstMatch.value as? String)?.contains("Sent, then undone") == true)
        XCTAssertFalse(app.staticTexts["debug.node-mutation.last"].label.hasPrefix("send"), "nothing was sent")
    }

    func testAskMailSheetOpensAndAnswers() {
        let app = launchRealisticWithScriptedAgent()
        _ = askMailListing("parcel", in: app)
        XCTAssertTrue(app.buttons["Show more like this"].waitForExistence(timeout: 10), app.debugDescription)
    }

    /// A read-only mailbox still answers in Ask Mail; it only refuses changes.
    func testAskMailAnswersWhenReadOnly() {
        let app = launchRealisticWithScriptedAgent(readOnly: true)
        _ = askMailListing("parcel", in: app)
        XCTAssertTrue(app.buttons["Show more like this"].waitForExistence(timeout: 10), app.debugDescription)
    }

    /// Task 21's review asked for this: Contacts access is asked only when a recipient field
    /// first gets focus, never just from opening the sheet. `launchRealistic()`'s
    /// `ContactDirectoryModel` starts `.notDetermined` (`PreviewContactDirectoryClient`, wired
    /// as `.designPreview()` for `PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE`), and Settings ▸
    /// Privacy's "Apple Contacts" row reads that same model's snapshot
    /// (`ContactDirectorySettingsGroup`), so its `settingsLabel` ("Not enabled" while
    /// undetermined, "Denied" once the fixture's `requestAccess()` — which always returns
    /// false — has been asked) is a visible witness of whether the client was asked yet.
    func contactsAuthorizationLabel(in app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any).matching(NSPredicate(format: "label == %@", "Apple Contacts")).firstMatch
    }

    func testContactsIsAskedOnlyOnFirstRecipientFocus() {
        let app = launchRealistic()
        back(in: app)

        func openPrivacy() {
            tapDrawerRow("settings", in: app)
            app.buttons["settings.section.privacy"].tap()
        }

        // Opening and closing a reply, which opens in the body and never focuses a recipient
        // field, must not ask Contacts (the sheet itself never calls prepareContactsIfNeeded).
        app.buttons["mailboxes.row.inbox"].tap()
        openMaria(in: app)
        // The reply's page (↗ from its card) shows the To field, still in the body.
        openReplyPage(in: app)
        Thread.sleep(forTimeInterval: 1)
        app.buttons["compose.close"].tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10))
        back(in: app)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5))
        openPrivacy()
        let contacts = contactsAuthorizationLabel(in: app)
        XCTAssertTrue(contacts.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(contacts.value as? String, "Not enabled", "opening the Compose sheet must not ask Contacts")
        back(in: app)
        back(in: app)

        // The first focus on a recipient field does ask: a new message opens on To.
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        XCTAssertTrue(waitUntil(timeout: 5) { (to.value(forKey: "hasKeyboardFocus") as? Bool) == true }, app.debugDescription)
        app.buttons["compose.close"].tap()
        showDrawer(in: app)
        openPrivacy()
        let contactsAfterFocus = contactsAuthorizationLabel(in: app)
        XCTAssertTrue(waitUntil(timeout: 10) { (contactsAfterFocus.value as? String) == "Denied" },
                      "the first recipient-field focus must ask; got \(contactsAfterFocus.value as? String ?? "<none>")")
    }

    // MARK: Milestone 4: paths

    /// Both of the Sync Node's accounts are in one list, and Mailboxes has no account switcher.
    func testSyncNodeAccountsShareOneListWithNoSwitcher() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launch()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 120))
        XCTAssertTrue(rowContaining("Analytical engine notes", in: app).waitForExistence(timeout: 30))
        XCTAssertTrue(rowContaining("Compiler review", in: app).waitForExistence(timeout: 30))
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5))
        XCTAssertFalse(app.buttons["mail-account.switcher"].exists)
        XCTAssertFalse(app.buttons["mailboxes.account-switcher"].exists)
    }

    /// A Sync Node account's settings offer no Google sign-in on this iPhone (Gmail mail doesn't sign in with
    /// Google, SPEC-H §8.1); the Direct-only rows aren't there.
    func testASyncNodeAccountsSettingsOfferNoGoogleSignInHere() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launch()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 120))
        XCTAssertTrue(rowContaining("Compiler review", in: app).waitForExistence(timeout: 30))
        back(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        let grace = app.buttons.matching(NSPredicate(
            format: "identifier BEGINSWITH 'settings.account.' AND label CONTAINS 'grace@example.test'"
        )).firstMatch
        XCTAssertTrue(grace.waitForExistence(timeout: 10), app.debugDescription)
        grace.tap()
        XCTAssertTrue(app.navigationBars["grace@example.test"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Syncs through"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.buttons["account.sync-node.sign-in"].exists)
        XCTAssertFalse(app.buttons["local-mail.attach-node"].exists)
        XCTAssertFalse(app.buttons["Change Password…"].exists)
    }

    /// A Sync Node push opens its message in place, whichever account it came to, with no
    /// account switch.
    func testANotificationTapOpensTheSecondSyncNodeAccountsMessageInPlace() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "gm2.00000000000000000000000000000000000000a2"
        app.launch()
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 120), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Compiler review"].firstMatch.exists, app.debugDescription)
        XCTAssertFalse(app.descendants(matching: .any)["mailbox.notice"].exists)
    }

    /// A push for a message this iPhone doesn't have says so, on All Inboxes.
    func testANotificationTapForMissingMailSaysSo() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_UI_TEST_NOTIFICATION_TAP_NODE_MESSAGE"] = "missing"
        app.launch()
        let notice = app.descendants(matching: .any)["mailbox.notice"]
        XCTAssertTrue(notice.waitForExistence(timeout: 120), app.debugDescription)
        XCTAssertTrue(notice.label.contains("This message is no longer on this iPhone."), notice.label)
    }

    /// The open-speed fixture: the production shell around the fixture Sync Node, whose every
    /// request takes `latencyMilliseconds`, with a push tap for a new message that reaches the
    /// Node only as it's tapped (the mirror doesn't have it yet). The database is kept between
    /// runs, like a phone's.
    func launchPushTap(latencyMilliseconds: Int, fresh: Bool = false) -> XCUIApplication {
        let app = XCUIApplication()
        if fresh { app.launchEnvironment["PLAINPOST_PERF_NODE_FRESH"] = "1" }
        let message = "late.\(UUID().uuidString.prefix(8).lowercased())"
        app.launchEnvironment["PLAINPOST_PERF_NODE"] = "ui-tests"
        app.launchEnvironment["PLAINPOST_DEBUG_NODE_LATENCY_MS"] = String(latencyMilliseconds)
        app.launchEnvironment["PLAINPOST_DEBUG_NODE_LATE_MESSAGE"] = message
        app.launchEnvironment["PLAINPOST_PERF_TAP_NODE_MESSAGE"] = message
        app.launchEnvironment["PLAINPOST_PERF_TAP_ON"] = "launch"
        app.launch()
        return app
    }

    /// A push tap that launches the app opens its message once the mirror brings it in, and
    /// the message stays open once the launch has settled.
    func testAPushTapThatLaunchesTheAppOpensMailTheMirrorDoesNotHaveYet() {
        let app = launchPushTap(latencyMilliseconds: 50)
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Compiler review (new)"].firstMatch.exists, app.debugDescription)
        XCTAssertFalse(app.descendants(matching: .any)["notification-opening"].exists)
        // Still open once the launch has settled.
        sleep(5)
        XCTAssertTrue(more.exists, app.debugDescription)
        XCTAssertTrue(app.staticTexts["Compiler review (new)"].firstMatch.exists, app.debugDescription)
    }

    /// While the message is on its way from a slow Sync Node, the tap shows at once what the
    /// alert said, laid out as the message will be.
    func testAPushTapShowsTheAlertsSenderAndSubjectWhileTheMessageLoads() {
        let app = launchPushTap(latencyMilliseconds: 1_500)
        let opening = app.descendants(matching: .any)["notification-opening"]
        XCTAssertTrue(opening.waitForExistence(timeout: 15), app.debugDescription)
        XCTAssertTrue(app.buttons["Grace Hopper"].firstMatch.exists, app.debugDescription)
        XCTAssertTrue(app.staticTexts["Compiler review (new)"].firstMatch.exists, app.debugDescription)
        XCTAssertFalse(app.buttons["conversation.toolbar.more"].exists)
        XCTAssertTrue(app.buttons["conversation.toolbar.more"].waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertFalse(opening.exists)
    }

    /// A cold phone (its database gone: a new install, a store reset) on a slow connection: the tap comes while the
    /// phone is still reading its Sync Node accounts, so it can't know yet whether the message exists. It keeps
    /// loading until its mirror has had a chance to bring the message, and opens it; it never calls it gone.
    /// (Before ForegroundMailWork, the phone's local-setup screen stopped the Node client within a second of launch,
    /// cancelling the first pass that would bring the accounts in, and the open, resolved on the runtime the accounts
    /// replaced, fell back to All Inboxes.)
    func testAPushTapOnAColdPhoneWaitsForItsAccountsAndOpens() {
        let app = launchPushTap(latencyMilliseconds: 4_000, fresh: true)
        XCTAssertTrue(app.buttons["conversation.toolbar.more"].waitForExistence(timeout: 150), app.debugDescription)
        XCTAssertFalse(any("mailbox.notice", in: app).exists, app.debugDescription)
    }

    /// A mirror pass that outlasts the wait, on a slow connection: the message is on its way,
    /// so it opens, and the phone doesn't call it gone.
    func testAPushTapOnASlowConnectionWaitsForTheMirrorPass() {
        let app = launchPushTap(latencyMilliseconds: 4_000)
        XCTAssertTrue(app.buttons["conversation.toolbar.more"].waitForExistence(timeout: 90), app.debugDescription)
        XCTAssertFalse(any("mailbox.notice", in: app).exists, app.debugDescription)
    }

    /// Back on that page gives up on the open: the mail shows, and the message doesn't open
    /// over it later.
    func testBackWhileAPushTapsMessageLoadsStaysOnTheMail() {
        let app = launchPushTap(latencyMilliseconds: 1_500)
        let back = app.buttons["notification-opening.back"]
        XCTAssertTrue(back.waitForExistence(timeout: 15), app.debugDescription)
        back.tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.descendants(matching: .any)["notification-opening"].exists)
        sleep(12)
        XCTAssertFalse(app.buttons["conversation.toolbar.more"].exists, app.debugDescription)
    }

    // MARK: Milestone 4: accessibility

    func testRowsWrapAtAccessibilitySizes() {
        let app = launchRealistic(arguments: ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL"])
        let tom = row("Tom Okafor, Dinner on Saturday?", in: app)
        let list = app.collectionViews.firstMatch
        for _ in 0..<10 where !tom.exists { list.swipeUp() }
        XCTAssertTrue(tom.exists)
        XCTAssertGreaterThan(tom.frame.height, 140, "at AX5 the row wraps its subject instead of cutting it to a word")
        XCTAssertLessThanOrEqual(tom.frame.maxX, app.windows.firstMatch.frame.maxX)
    }

    func assertControlsAreLabelledAndLargeEnough(in app: XCUIApplication, screen: String) {
        // iOS 26 draws navigation-bar and bottom-toolbar items itself: their frames are 36–38 pt
        // whatever frame the app gives the label, and their hit area is the system's (the
        // `.hitRegion` audit accepts them). Their labels are checked; their size is the system's.
        // Back from a screen with no bottom bar (a conversation, Settings), iOS 26 puts the
        // list's bar back drawn as before but exposes it as plain containers, not a Toolbar
        // (on main too, after Settings). Its items are the system's only if the bar is whole:
        // every item in the bottom band, none overlapping, no text drawn over them.
        var bottomBarChecked = false
        func isSystemBottomBarItem(_ button: XCUIElement) -> Bool {
            guard button.identifier.hasPrefix("mailbox.toolbar."), !app.navigationBars.buttons[button.identifier].exists
            else { return false }
            if !bottomBarChecked {
                bottomBarChecked = true
                assertBottomBarIsWhole(in: app)
            }
            return true
        }
        func isSystemBarItem(_ button: XCUIElement) -> Bool {
            if isSystemBottomBarItem(button) { return true }
            let barButtons = [app.navigationBars.buttons, app.toolbars.buttons]
            if !button.identifier.isEmpty { return barButtons.contains { $0[button.identifier].exists } }
            return barButtons.contains { $0.allElementsBoundByIndex.contains { $0.frame == button.frame } }
        }
        for button in app.buttons.allElementsBoundByIndex where button.exists && button.isHittable {
            XCTAssertFalse(button.label.trimmingCharacters(in: .whitespaces).isEmpty, "\(screen): unlabelled \(button.debugDescription)")
            if isSystemBarItem(button) { continue }
            // A 44 pt view at a fractional origin reads back as 43.99999…
            let minimum: CGFloat = 44 - 0.01
            XCTAssertGreaterThanOrEqual(button.frame.height, minimum, "\(screen): \(button.label) is \(button.frame.height) pt tall")
            XCTAssertGreaterThanOrEqual(button.frame.width, minimum, "\(screen): \(button.label) is \(button.frame.width) pt wide")
        }
    }

    func testEveryVisibleControlHasALabelAndA44PointTarget() {
        let app = launchRealistic()
        assertControlsAreLabelledAndLargeEnough(in: app, screen: "Smart Inbox")
        openMaria(in: app)
        assertControlsAreLabelledAndLargeEnough(in: app, screen: "Conversation")
        back(in: app)
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5), app.debugDescription)
        assertControlsAreLabelledAndLargeEnough(in: app, screen: "Mailboxes")
    }

    /// Dynamic Type findings on the mail list that are the audit's, not the app's; only these, on
    /// these elements, are tolerated:
    /// - The list's title sits in the navigation bar beside ☰ (fea22f2ac, 7db7de094). A bar caps
    ///   its items' text, as it does the system's own titles, so the audit calls it "partially
    ///   unsupported"; it offers the Large Content Viewer instead, as the bottom nav does.
    /// - The split pill (3b02c6aa3) becomes a Menu at accessibility sizes, so the audit, which
    ///   reads one element at each of its sizes, loses it there. Its texts are `.subheadline`;
    ///   testPillCollapsesToMenuAtAccessibilitySizes checks the Menu.
    /// - A date header low on the screen: the List artifact described in
    ///   testAccessibilityAuditPassesOnTheMainScreens (a section pushed below the screen at a
    ///   larger size isn't re-rendered). Headers are `.footnote`; testNoTextClipsAtAccessibilitySizes
    ///   audits them at AX5, where they show large.
    func isAToleratedListAuditFinding(_ issue: XCUIAccessibilityAuditIssue, in app: XCUIApplication) -> Bool {
        guard issue.auditType == .dynamicType,
              issue.compactDescription == "Dynamic Type font sizes are partially unsupported",
              let element = issue.element else { return false }
        if element.identifier.hasPrefix("mailbox.dateHeader.") { return true }
        let tolerated = ["mail.topbar.title", "mailbox.split-pill"]
        if tolerated.contains(element.identifier) { return true }
        // The finding can name a node inside them (the title's text, the pill's scroll view).
        return tolerated.contains { id in
            app.descendants(matching: .any).matching(identifier: id).allElementsBoundByIndex
                .contains { $0.frame.insetBy(dx: -2, dy: -2).contains(element.frame) }
        }
    }

    func testAccessibilityAuditPassesOnTheMainScreens() throws {
        let app = launchRealistic()
        // Clipping is audited at an accessibility size below: at the default size a row's
        // one-line subject and two-line preview truncate by design.
        let audit: XCUIAccessibilityAuditType = [.sufficientElementDescription, .hitRegion, .dynamicType]
        try app.performAccessibilityAudit(for: audit) { self.isAToleratedListAuditFinding($0, in: app) }
        openMaria(in: app)
        try app.performAccessibilityAudit(for: audit)
        back(in: app)
        back(in: app)
        // Audit artifact on a List (task-28b report): the Dynamic Type audit captures each text
        // once, then calls reloadData at each of its 12 sizes and reads the font again. A row
        // pushed below the screen at a larger size isn't re-rendered, so its text keeps the
        // last font and is called "partially unsupported". Which rows that hits depends on the
        // screen height: Activity on every iPhone, and Settings and the account title on a 17e.
        // Only that finding, on a text inside the Mailboxes list, is tolerated;
        // testMailboxesLabelsGrowAtAccessibilitySizes checks that those texts do grow.
        let list = app.collectionViews["mail.drawer.list"]
        try app.performAccessibilityAudit(for: audit) { issue in
            if self.isAToleratedListAuditFinding(issue, in: app) { return true }
            guard issue.auditType == .dynamicType,
                  issue.compactDescription == "Dynamic Type font sizes are partially unsupported",
                  let element = issue.element, element.elementType == .staticText else { return false }
            return list.staticTexts.matching(NSPredicate(format: "label == %@", element.label))
                .allElementsBoundByIndex.contains { $0.frame == element.frame }
        }
    }

    /// The text height of each Mailboxes label the audit can't follow, scrolling each into view.
    func mailboxesTextHeights(in app: XCUIApplication) -> [String: CGFloat] {
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5))
        let list = app.collectionViews["mail.drawer.list"]
        // Top to bottom, so the list only ever scrolls down.
        let labels: [(String, XCUIElement)] = [
            ("Trash", list.staticTexts["Trash"].firstMatch),
            ("Settings", app.buttons["mailboxes.row.settings"].staticTexts["Settings"].firstMatch),
            ("Activity", list.staticTexts["Activity"].firstMatch),
        ]
        var heights: [String: CGFloat] = [:]
        for (name, text) in labels {
            // Short drags without momentum, so a label can't skip past the screen.
            for _ in 0..<15 where !(text.exists && text.isHittable) {
                list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.7))
                    .press(forDuration: 0.05, thenDragTo: list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.45)))
            }
            XCTAssertTrue(text.isHittable, "\(name) is on screen: \(app.debugDescription)")
            heights[name] = text.frame.height
        }
        return heights
    }

    func testMailboxesLabelsGrowAtAccessibilitySizes() {
        let regular = mailboxesTextHeights(in: launchRealistic())
        let large = mailboxesTextHeights(in: launchRealistic(arguments: ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL"]))
        // At AX5 body rows are about 3× taller and the Activity header, whose frame carries
        // fixed padding, about 2.1×. A clamp at the largest non-accessibility size leaves every
        // label at 1.4× or less. Every label that doesn't grow is named at once.
        let clamped = regular.keys.sorted().filter { (large[$0] ?? 0) <= regular[$0]! * 1.6 }
            .map { "\($0): \(regular[$0]!) → \(large[$0] ?? 0)" }
        XCTAssertEqual(clamped, [], "Mailboxes labels grow with Dynamic Type")
    }

    func testNoTextClipsAtAccessibilitySizes() throws {
        let app = launchRealistic(arguments: ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXXXL"])
        let audit: XCUIAccessibilityAuditType = [.textClipped, .dynamicType]
        try app.performAccessibilityAudit(for: audit) { self.isAToleratedListAuditFinding($0, in: app) }
        let maria = row("Maria Chen, Re: Quarterly planning", in: app)
        let list = app.collectionViews.firstMatch
        for _ in 0..<10 where !(maria.exists && maria.isHittable) { list.swipeUp() }
        maria.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
        try app.performAccessibilityAudit(for: audit)
        back(in: app)
        back(in: app)
        try app.performAccessibilityAudit(for: audit) { self.isAToleratedListAuditFinding($0, in: app) }
    }

    func testApprovalReviewFitsAtAccessibilitySize() {
        let app = launchNode(
            ["PLAINPOST_APPROVAL_QUEUE_UI_ACCEPTANCE": UUID().uuidString],
            arguments: ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityXL"]
        )
        tapDrawerRow("approvals", in: app)
        let request = app.staticTexts["Review the quarterly plan"].firstMatch
        XCTAssertTrue(request.waitForExistence(timeout: 10))
        request.tap()
        let window = app.windows.firstMatch
        for action in [app.buttons["approvals.decline"], app.buttons["approvals.send"]] {
            XCTAssertTrue(action.waitForExistence(timeout: 10))
            XCTAssertTrue(action.isHittable)
            XCTAssertLessThanOrEqual(action.frame.maxX, window.frame.maxX)
            XCTAssertLessThanOrEqual(action.frame.maxY, window.frame.maxY)
        }
    }

    // MARK: Visual QA (Task 27)

    /// The Block sheet is as tall as its content (no empty band under the buttons), and its
    /// Cancel and Block buttons are large and share the sheet's width.
    func assertBlockSheetFitsWithLargeButtons(in app: XCUIApplication, file: StaticString = #filePath, line: UInt = #line) {
        let title = app.staticTexts["block.title"], cancel = app.buttons["block.cancel"], confirm = app.buttons["block.confirm"]
        let window = app.windows.firstMatch.frame
        attach(app, "block-sheet")
        XCTAssertGreaterThanOrEqual(confirm.frame.height, 48, "Block is a large button", file: file, line: line)
        XCTAssertEqual(cancel.frame.height, confirm.frame.height, accuracy: 1, file: file, line: line)
        XCTAssertGreaterThan(cancel.frame.width + confirm.frame.width, window.width * 0.7, "the buttons share the sheet's width", file: file, line: line)
        XCTAssertLessThan(window.maxY - confirm.frame.maxY, 80, "no empty band under the buttons", file: file, line: line)
    }

    func attach(_ app: XCUIApplication, _ name: String) {
        let shot = XCTAttachment(screenshot: app.screenshot())
        shot.name = name
        shot.lifetime = .keepAlways
        add(shot)
    }

    func testVisualQAScreens() {
        let app = launchRealistic()
        attach(app, "02-smart-inbox")
        back(in: app)
        attach(app, "01-mailboxes")
        app.buttons["mailboxes.row.inbox"].tap()
        openMaria(in: app)
        attach(app, "03-conversation")
        back(in: app)
        row("Tom Okafor", in: app).press(forDuration: 1.2)
        attach(app, "04-context-menu")
        // Dismiss on the menu's dimmed backdrop: a status-bar tap never reaches it, and the
        // close animation briefly covers the bottom bar.
        app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.2)).tap()
        XCTAssertTrue(waitUntil(timeout: 5) { app.buttons["mail.nav.search"].isHittable })
        _ = openSearch(in: app, typing: "parcel")
        _ = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "search.result.")).firstMatch.waitForExistence(timeout: 30)
        attach(app, "05-search")
        back(in: app)
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("mar")
        _ = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "maria.chen@northwind.example")).firstMatch.waitForExistence(timeout: 10)
        attach(app, "06-compose")
    }

    func testVisualQAAskMailSheet() {
        let app = launchRealisticWithScriptedAgent()
        _ = askMailListing("parcel", in: app)
        _ = app.buttons["Show more like this"].waitForExistence(timeout: 10)
        attach(app, "07-ask-mail")
    }

    // MARK: Ask Mail sources

    /// A message the agent listed opens over the chat, and closing it returns to the same chat:
    /// same height, same unsent text. Before the source reader, the chat dropped to half height
    /// and the message opened in the mailbox under it.
    func testASourceOpensOverTheChatAndClosesBackToIt() {
        let app = launchRealisticWithScriptedAgent()
        let row = askMailListing("parcel", in: app)
        XCTAssertTrue(app.buttons["Show more like this"].waitForExistence(timeout: 10), "follow-ups show under the answer")
        let field = chatField(in: app)
        field.tap()
        field.typeText("Keep this draft")
        let header = app.buttons["New chat"]
        let chatTop = header.frame.minY

        row.tap()
        let close = app.buttons["ask-mail.source-reader.close"]
        XCTAssertTrue(close.waitForExistence(timeout: 10), "the message opens over the chat: \(app.debugDescription)")
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10), app.debugDescription)
        attach(app, "source-reader-over-chat")
        close.tap()
        XCTAssertTrue(close.waitForNonExistence(timeout: 10))

        XCTAssertEqual(header.frame.minY, chatTop, accuracy: 2, "the chat keeps its height")
        XCTAssertEqual(field.value as? String, "Keep this draft", "the unsent text is still there")
    }

    /// The ✦ conversation chat behaves the same way. A listed message opens over the chat, even
    /// one from the thread already open underneath, and closing it leaves the chat open over the
    /// same conversation. Before the source reader, the message opened in the mailbox under
    /// the chat and replaced the conversation.
    func testASourceOpensOverTheConversationChatAndClosesBackToIt() {
        let app = launchRealisticWithScriptedAgent()
        openMaria(in: app)
        openConversationAI(in: app)
        ask("parcel", in: app)
        let row = sourceRow(in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)

        row.tap()
        let close = app.buttons["ask-mail.source-reader.close"]
        XCTAssertTrue(close.waitForExistence(timeout: 10), "the message opens over the ✦ chat: \(app.debugDescription)")
        attach(app, "source-reader-over-conversation-chat")
        close.tap()
        XCTAssertTrue(close.waitForNonExistence(timeout: 10))

        XCTAssertTrue(app.buttons["New chat"].exists, "the ✦ chat is still open")
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].label.contains("Quarterly planning"),
                      "the conversation under the chat is still Maria's: \(app.debugDescription)")
    }

    /// Show in Mailbox leaves the chat on purpose: the reader closes, the chat drops to half
    /// height, and the message opens in the mailbox under it.
    func testShowInMailboxOpensTheMessageUnderTheChat() {
        let app = launchRealisticWithScriptedAgent()
        let row = askMailListing("parcel", in: app)
        let header = app.buttons["New chat"]
        let chatTop = header.frame.minY
        row.tap()
        let show = app.buttons["ask-mail.source-reader.show-in-mailbox"]
        XCTAssertTrue(show.waitForExistence(timeout: 10), app.debugDescription)
        show.tap()
        XCTAssertTrue(show.waitForNonExistence(timeout: 10))
        XCTAssertTrue(waitUntil(timeout: 10) { header.frame.minY > chatTop + 100 }, "the chat drops to half height")
        XCTAssertTrue(app.buttons["conversation.toolbar.reply"].waitForExistence(timeout: 10),
                      "the conversation opens under the chat: \(app.debugDescription)")
    }

    /// Show in Mailbox opens the message once the reader has closed. Opened while it was still
    /// closing, the conversation kept the mailbox list's bottom bar, empty, under its own, and it
    /// stayed after the chat closed.
    func testShowInMailboxLeavesOneBottomBarOnceTheChatCloses() {
        let app = launchRealisticWithScriptedAgent()
        let row = askMailListing("parcel", in: app)
        row.tap()
        let show = app.buttons["ask-mail.source-reader.show-in-mailbox"]
        XCTAssertTrue(show.waitForExistence(timeout: 10), app.debugDescription)
        show.tap()
        XCTAssertTrue(app.buttons["conversation.toolbar.reply"].waitForExistence(timeout: 10), app.debugDescription)
        let close = app.buttons["Close"].firstMatch
        XCTAssertTrue(close.waitForExistence(timeout: 10), app.debugDescription)
        close.tap()
        XCTAssertTrue(app.buttons["New chat"].waitForNonExistence(timeout: 10), "the chat closes")
        // The conversation's controls are its own glass rows: no system bottom bar is left
        // under them from the list, and the capsule shows once.
        XCTAssertTrue(waitUntil(timeout: 5) { app.toolbars.count == 0 },
                      "no leftover bottom bar under the glass rows: \(app.debugDescription)")
        XCTAssertEqual(app.buttons.matching(identifier: "conversation.toolbar.done").count, 1, app.debugDescription)
        attach(app, "show-in-mailbox-after-chat-closes")
    }

    /// An expanded step lists the messages it found as rows that open them, not their IDs.
    func testAnExpandedStepListsItsMessagesAndARowOpensOne() {
        let app = launchRealisticWithScriptedAgent()
        _ = askMailListing("parcel", in: app)
        let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "ask-mail.source."))
        XCTAssertEqual(rows.count, 1, "only the shown list until a step expands")
        // The steps fold under one line; it opens to list them.
        let steps = app.buttons["parley.steps"].firstMatch
        XCTAssertTrue(steps.waitForExistence(timeout: 10), app.debugDescription)
        steps.tap()
        let step = app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", "Searched mail")).firstMatch
        XCTAssertTrue(step.waitForExistence(timeout: 10), app.debugDescription)
        step.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { rows.count == 2 }, "the step lists what it found: \(app.debugDescription)")
        XCTAssertFalse(app.staticTexts.matching(NSPredicate(format: "label MATCHES %@", "m[0-9]+")).firstMatch.exists,
                       "no alias IDs in the details")
        try? FileManager.default.createDirectory(atPath: "/tmp/steprows", withIntermediateDirectories: true)
        try? app.screenshot().pngRepresentation.write(to: URL(fileURLWithPath: "/tmp/steprows/expanded.png"))
        attach(app, "expanded-step")
        rows.element(boundBy: 0).tap()
        XCTAssertTrue(app.buttons["ask-mail.source-reader.close"].waitForExistence(timeout: 10), "a step's row opens its message")
    }

    /// Reply from the reader closes it first, then Compose opens over the chat.
    func testReplyFromTheReaderOpensComposeOverTheChat() {
        let app = launchRealisticWithScriptedAgent()
        let row = askMailListing("parcel", in: app)
        row.tap()
        let reply = app.buttons["ask-mail.source-reader.reply"]
        XCTAssertTrue(reply.waitForExistence(timeout: 10), app.debugDescription)
        reply.tap()
        app.buttons["ask-mail.source-reader.reply-menu.reply"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(app.buttons["ask-mail.source-reader.close"].exists, "the reader closed first")
        XCTAssertTrue(app.buttons["New chat"].exists, "the chat is still under Compose")
    }

    /// From the ✦ chat, Show in Mailbox for a message of the thread already open closes the
    /// chat and selects that message in the same thread.
    func testShowInMailboxFromTheConversationChatSelectsTheMessageInItsThread() {
        let app = launchRealisticWithScriptedAgent()
        openMaria(in: app)
        openConversationAI(in: app)
        ask("Quarterly planning", in: app)
        let row = sourceRow(in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)
        row.tap()
        let show = app.buttons["ask-mail.source-reader.show-in-mailbox"]
        XCTAssertTrue(show.waitForExistence(timeout: 10), app.debugDescription)
        show.tap()
        XCTAssertTrue(app.buttons["New chat"].waitForNonExistence(timeout: 10), "the ✦ chat closes")
        XCTAssertTrue(app.navigationBars["3 Messages"].waitForExistence(timeout: 10), "still Maria's thread: \(app.debugDescription)")
        back(in: app)
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 5), "one conversation level, not two")
    }

    /// From the ✦ chat, Show in Mailbox for a message from elsewhere closes the chat and opens it.
    func testShowInMailboxFromTheConversationChatOpensAnotherMessage() {
        let app = launchRealisticWithScriptedAgent()
        openMaria(in: app)
        openConversationAI(in: app)
        ask("parcel", in: app)
        let row = sourceRow(in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)
        row.tap()
        let show = app.buttons["ask-mail.source-reader.show-in-mailbox"]
        XCTAssertTrue(show.waitForExistence(timeout: 10), app.debugDescription)
        show.tap()
        XCTAssertTrue(app.buttons["New chat"].waitForNonExistence(timeout: 10), "the ✦ chat closes")
        let subject = app.staticTexts["mailbox.reader.subject"]
        XCTAssertTrue(waitUntil(timeout: 10) { subject.exists && subject.label.localizedCaseInsensitiveContains("parcel") },
                      "the parcel message opens: \(app.debugDescription)")
    }

    /// Reply from the ✦ chat's reader opens Compose over the ✦ chat, as it does over Ask Mail.
    func testReplyFromTheConversationChatsReaderOpensComposeOverTheChat() {
        let app = launchRealisticWithScriptedAgent()
        openMaria(in: app)
        openConversationAI(in: app)
        ask("parcel", in: app)
        let row = sourceRow(in: app)
        XCTAssertTrue(row.waitForExistence(timeout: 30), app.debugDescription)
        row.tap()
        let reply = app.buttons["ask-mail.source-reader.reply"]
        XCTAssertTrue(reply.waitForExistence(timeout: 10), app.debugDescription)
        reply.tap()
        app.buttons["ask-mail.source-reader.reply-menu.reply"].tap()
        XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10), app.debugDescription)
        // The half-height chat is covered by Compose, so it isn't reachable until Compose closes.
        app.buttons["compose.close"].tap()
        XCTAssertTrue(app.buttons["New chat"].waitForExistence(timeout: 10), "closing Compose shows the ✦ chat again: \(app.buttons.count)")
    }

    /// A read-only mailbox shows the reader, but its mail actions are off.
    func testTheSourceReaderOffersNoActionsWhenReadOnly() {
        let app = launchRealisticWithScriptedAgent(readOnly: true)
        let row = askMailListing("parcel", in: app)
        row.tap()
        let remove = app.buttons["ask-mail.source-reader.remove"]
        XCTAssertTrue(remove.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertFalse(remove.isEnabled)
        XCTAssertFalse(app.buttons["ask-mail.source-reader.more"].isEnabled)
    }


    /// Settings > Snippets saves a snippet whose variable came from the variables menu, and
    /// Insert Snippet in Compose fills in the recipient's first name from their mail.
    func testInsertSnippetFillsTheRecipientsFirstName() {
        let app = launchRealistic()
        back(in: app)
        tapDrawerRow("settings", in: app)
        let section = app.buttons["settings.section.snippets"]
        for _ in 0..<4 where !section.isHittable { app.swipeUp() }
        section.tap()
        XCTAssertTrue(app.navigationBars["Snippets"].waitForExistence(timeout: 5), app.debugDescription)

        app.buttons["snippets.add"].tap()
        let name = app.textFields["snippets.editor.name"]
        XCTAssertTrue(name.waitForExistence(timeout: 5), app.debugDescription)
        // The body goes first: once a field has the keyboard, its toolbar covers the body editor.
        let body = app.descendants(matching: .any)["snippets.editor.body"].firstMatch
        body.tap()
        body.typeText("Hi ")
        app.buttons["snippets.editor.variables"].tap()
        // A tap while the menu is still coming up highlights the item and is dropped (the menu stays open, nothing
        // inserted; seen once in a class run): tap it once it can be hit, and again if the menu is still there.
        let firstName = app.buttons["Recipient First Name"]
        XCTAssertTrue(waitUntil(timeout: 5) { firstName.isHittable }, app.debugDescription)
        firstName.tap()
        let inserted = { (body.value as? String) == "Hi {{recipient.first_name}}" }
        if !waitUntil(timeout: 2, inserted), firstName.exists, firstName.isHittable { firstName.tap() }
        XCTAssertTrue(waitUntil(timeout: 5, inserted), "body: \(body.value ?? "")")
        name.tap()
        name.typeText("Thanks")
        app.buttons["snippets.editor.save"].tap()
        let row = app.buttons.matching(NSPredicate(format: "label BEGINSWITH %@", "Thanks")).firstMatch
        XCTAssertTrue(row.waitForExistence(timeout: 5), app.debugDescription)

        back(in: app)
        back(in: app)
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("mar")
        let maria = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "maria.chen@northwind.example")).firstMatch
        XCTAssertTrue(maria.waitForExistence(timeout: 10), app.debugDescription)
        maria.tap()
        let composeBody = app.textViews.firstMatch
        composeBody.tap()
        choosePlusItem("compose.insert-snippet", in: app)
        let thanks = app.buttons["Thanks"]
        XCTAssertTrue(thanks.waitForExistence(timeout: 5), app.debugDescription)
        thanks.tap()
        XCTAssertTrue(
            waitUntil(timeout: 5) { (composeBody.value as? String)?.contains("Hi Maria") == true },
            composeBody.value as? String ?? app.debugDescription
        )
        let screenshot = XCTAttachment(screenshot: app.screenshot())
        screenshot.name = "insert-snippet"
        screenshot.lifetime = .keepAlways
        add(screenshot)
    }

    /// Block Sender from a message's menu makes an ordinary rule that Rules & Labels lists.
    func testBlockSenderFromTheMessageMenuAddsARule() {
        let app = launchRealistic()
        openMaria(in: app)
        // The opened message is Maria's (plan-3), so More offers Block for her.
        let more = app.buttons["conversation.toolbar.more"]
        XCTAssertTrue(more.waitForExistence(timeout: 10), app.debugDescription)
        more.tap()
        let block = app.buttons["message-menu.block"]
        XCTAssertTrue(block.waitForExistence(timeout: 5), app.debugDescription)
        block.tap()
        // A submenu: its items come after the menu's own animation, slower on a busy machine,
        // and a tap while the menu is still animating in can be lost: tap Block again then.
        let blockSender = app.buttons["message-menu.block-sender"]
        for _ in 0..<2 where !blockSender.waitForExistence(timeout: 4) && block.exists { block.tap() }
        XCTAssertTrue(blockSender.waitForExistence(timeout: 4), app.debugDescription)
        blockSender.tap()
        let confirm = app.buttons["block.confirm"]
        XCTAssertTrue(confirm.waitForExistence(timeout: 5), app.debugDescription)
        assertBlockSheetFitsWithLargeButtons(in: app)
        confirm.tap()
        XCTAssertTrue(app.buttons["block.undo"].waitForExistence(timeout: 5), "the Blocked \u{2026} \u{b7} Undo toast shows")

        back(in: app)
        back(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        let section = app.buttons["settings.section.rulesLabels"]
        for _ in 0..<4 where !section.isHittable { app.swipeUp() }
        section.tap()
        XCTAssertTrue(app.navigationBars["Rules & Labels"].waitForExistence(timeout: 5), app.debugDescription)
        let rule = app.staticTexts.matching(NSPredicate(format: "label BEGINSWITH %@", "Blocked: ")).firstMatch
        XCTAssertTrue(rule.waitForExistence(timeout: 5), app.debugDescription)
    }

    /// Composes "Plans" to ada@example.test and schedules it for tomorrow morning from the
    /// compose sheet's schedule menu. Leaves the app on the list compose opened over, with the
    /// "Scheduled for ..." toast showing.
    func scheduleTomorrowMorning(in app: XCUIApplication) {
        app.buttons["mailbox.toolbar.compose"].tap()
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("ada@example.test\n")
        app.typeText("Plans\n")
        app.typeText("See you then")

        // + ▸ Send Later shows just Send Later's choices; "pick a date and time" opens the picker.
        choosePlusItem("compose.plus.sendLater", in: app)
        XCTAssertTrue(app.buttons["compose.sendLater"].waitForExistence(timeout: 5), app.debugDescription)
        app.buttons["compose.sendLater"].tap()
        XCTAssertTrue(app.buttons["timePreset.tomorrowMorning"].waitForExistence(timeout: 5))
        app.buttons["timePreset.tomorrowMorning"].tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 10), "compose closes once scheduled")
    }

    /// The Scheduled mailbox, from the list a message was composed over.
    func openScheduled(in app: XCUIApplication) {
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 10))
        app.buttons["mailboxes.row.scheduled"].tap()
    }

    /// The row of a scheduled message by its subject (the seeded "Agenda from iPad" is another).
    func scheduledRow(containing subject: String, in app: XCUIApplication) -> XCUIElement {
        app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH 'scheduled.row.' AND label CONTAINS %@", subject)).firstMatch
    }

    /// Spec §6: schedule from compose against a fake Node, see the Scheduled row, edit it,
    /// cancel it; then edit a message scheduled on another device.
    func testSendLaterShowsInScheduledThenEditsAndCancels() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        scheduleTomorrowMorning(in: app)

        XCTAssertTrue(app.otherElements["scheduled.toast"].waitForExistence(timeout: 5), "the toast shows")
        XCTAssertTrue(app.buttons["scheduled.toast.undo"].exists, "with its Undo")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label BEGINSWITH 'Scheduled for'")).firstMatch.exists,
                      "and says when")

        openScheduled(in: app)
        // This message's row, found once by its subject so later steps keep following it.
        let found = scheduledRow(containing: "Plans", in: app)
        XCTAssertTrue(found.waitForExistence(timeout: 10), app.debugDescription)
        let row = app.descendants(matching: .any).matching(identifier: found.identifier).firstMatch

        row.press(forDuration: 1.0)
        app.buttons["scheduled.edit"].tap()
        XCTAssertTrue(app.buttons["compose.send"].waitForExistence(timeout: 10))
        XCTAssertEqual(app.buttons["compose.send"].label, "Save")
        let editedBody = app.textViews.firstMatch
        XCTAssertTrue(editedBody.waitForExistence(timeout: 5))
        editedBody.tap()
        editedBody.typeText(" Bring notes.")
        app.buttons["compose.send"].tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 20))

        // The edit was saved: the message reopens with it.
        row.press(forDuration: 1.0)
        app.buttons["scheduled.edit"].tap()
        let reopened = app.textViews.containing(NSPredicate(format: "value CONTAINS 'Bring notes.' AND value CONTAINS 'See you then'")).firstMatch
        XCTAssertTrue(reopened.waitForExistence(timeout: 10), "the saved edit is what reopens: \(app.debugDescription)")
        app.buttons["compose.close"].tap()
        let keepDraft = app.alerts.buttons["Save Draft"]
        if keepDraft.waitForExistence(timeout: 2) { keepDraft.tap() }
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 20))

        row.press(forDuration: 1.0)
        app.buttons["scheduled.cancel"].tap()
        XCTAssertTrue(row.waitForNonExistence(timeout: 20), "a cancelled message leaves Scheduled")

        // A message scheduled on another device: this iPhone never had it and still edits it.
        let elsewhere = scheduledRow(containing: "Agenda from iPad", in: app)
        XCTAssertTrue(elsewhere.waitForExistence(timeout: 10), app.debugDescription)
        let elsewhereID = elsewhere.identifier
        elsewhere.press(forDuration: 1.0)
        app.buttons["scheduled.edit"].tap()
        XCTAssertTrue(app.buttons["compose.send"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(app.buttons["compose.send"].label, "Save")
        XCTAssertTrue(app.textViews.containing(NSPredicate(format: "value CONTAINS 'Written on the **iPad**.'")).firstMatch
            .waitForExistence(timeout: 10), "the body, formatting included, came from the Node")
        let otherBody = app.textViews.firstMatch
        otherBody.tap()
        otherBody.typeText(" Edited on the iPhone.")
        app.buttons["compose.send"].tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 20), app.debugDescription)
        let stillThere = app.descendants(matching: .any).matching(identifier: elsewhereID).firstMatch
        XCTAssertTrue(stillThere.waitForExistence(timeout: 10), "still scheduled after the edit")

        stillThere.press(forDuration: 1.0)
        app.buttons["scheduled.edit"].tap()
        XCTAssertTrue(app.textViews.containing(NSPredicate(format: "value CONTAINS 'Edited on the iPhone.'")).firstMatch
            .waitForExistence(timeout: 10), "the other device's message keeps the edit saved from here")
    }

    /// The toast's Undo takes the message back: nothing left scheduled for it, and it is an
    /// ordinary draft again.
    func testUndoingTheScheduledToastReturnsTheMessageToDrafts() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        scheduleTomorrowMorning(in: app)
        let undo = app.buttons["scheduled.toast.undo"]
        XCTAssertTrue(undo.waitForExistence(timeout: 5), app.debugDescription)
        undo.tap()

        openScheduled(in: app)
        XCTAssertTrue(scheduledRow(containing: "Agenda from iPad", in: app).waitForExistence(timeout: 10),
                      "the list loaded: the message from another device is there")
        XCTAssertFalse(scheduledRow(containing: "Plans", in: app).exists, "Plans is no longer scheduled")
        let drafts = app.staticTexts["debug.scheduling.drafts"]
        XCTAssertTrue(drafts.exists, app.debugDescription)
        XCTAssertTrue(waitUntil(timeout: 10) { drafts.label.contains("Plans") }, "Plans is back in Drafts: \(drafts.label)")
    }

    /// Snooze spec §6: snooze from the row's menu against a fake Node; the conversation leaves
    /// the inbox, its Plainpost/Snoozed folder isn't listed, and Snoozed lists it with its time.
    func testSnoozeFromTheMenuMovesTheConversationToSnoozed() {
        let app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        let message = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(message.waitForExistence(timeout: 30), app.debugDescription)
        message.press(forDuration: 1.0)
        let snooze = app.buttons["mailbox.row.snooze"]
        XCTAssertTrue(snooze.waitForExistence(timeout: 5), app.debugDescription)
        snooze.tap()
        let tomorrow = app.buttons["remind.row.preset.tomorrow"]
        XCTAssertTrue(tomorrow.waitForExistence(timeout: 5), "the time sheet opens: \(app.debugDescription)")
        tomorrow.tap()

        XCTAssertTrue(app.otherElements["snooze.toast"].waitForExistence(timeout: 5), "the toast shows")
        XCTAssertTrue(app.buttons["snooze.toast.undo"].exists, "with its Undo")
        XCTAssertTrue(app.staticTexts.matching(NSPredicate(format: "label BEGINSWITH 'Reminder set for'")).firstMatch.exists,
                      "and says until when")
        XCTAssertTrue(rowContaining("Analytical engine notes", in: app).waitForNonExistence(timeout: 20),
                      "the conversation leaves the inbox: \(app.debugDescription)")

        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 10))
        let snoozedRow = app.buttons["mailboxes.row.reminders"]
        XCTAssertTrue(snoozedRow.waitForExistence(timeout: 10), app.debugDescription)
        // The folders show at the end of the list, above Settings; All Mail is the Done row.
        scrollDrawer(to: app.buttons["mailboxes.row.settings"], in: app)
        let folder = app.descendants(matching: .any)
            .matching(NSPredicate(format: "identifier BEGINSWITH 'mailboxes.folder.' AND identifier ENDSWITH '|Plainpost/Snoozed'"))
        XCTAssertEqual(folder.count, 0, "the Snoozed folder isn't listed: \(app.debugDescription)")
        for _ in 0..<6 where !snoozedRow.isHittable { app.collectionViews["mail.drawer.list"].swipeDown() }
        snoozedRow.tap()
        let snoozed = app.descendants(matching: .any).matching(NSPredicate(
            format: "identifier BEGINSWITH 'reminders.row.' AND label CONTAINS 'Analytical engine notes'"
        )).firstMatch
        XCTAssertTrue(snoozed.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(snoozed.label.components(separatedBy: ", ").count, 3, "sender, when it comes back, subject: \(snoozed.label)")
    }

    /// Block and Snooze from a message opened in the source reader over Ask Mail: each sheet
    /// opens at once, over the reader, and the snooze toast shows there too.
    func testBlockAndSnoozeFromTheSourceReaderOverAskMailOpenAtOnce() {
        let app = launchNode([
            "PLAINPOST_DEBUG_SCHEDULING": "1",
            "PLAINPOST_UI_TEST_AGENT": "scripted",
            "PLAINPOST_UI_TEST_AI_PROVIDER": "deterministic",
        ])
        XCTAssertTrue(rowContaining("Analytical engine notes", in: app).waitForExistence(timeout: 30), app.debugDescription)
        let row = askMailListing("Analytical engine", in: app)
        row.tap()
        XCTAssertTrue(app.buttons["ask-mail.source-reader.close"].waitForExistence(timeout: 10), app.debugDescription)
        let menu = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'conversation.message.menu.'")).firstMatch
        XCTAssertTrue(menu.waitForExistence(timeout: 10), app.debugDescription)

        menu.tap()
        let block = app.buttons["message-menu.block"]
        XCTAssertTrue(block.waitForExistence(timeout: 5), app.debugDescription)
        block.tap()
        app.buttons["message-menu.block-sender"].tap()
        XCTAssertTrue(app.buttons["block.confirm"].waitForExistence(timeout: 3), "the Block sheet opens over the reader: \(app.debugDescription)")
        attach(app, "source-reader-block")
        app.buttons["block.cancel"].tap()
        XCTAssertTrue(app.buttons["block.confirm"].waitForNonExistence(timeout: 5))
        XCTAssertTrue(app.buttons["ask-mail.source-reader.close"].exists, "the reader is still open")

        menu.tap()
        let snooze = app.buttons["message-menu.snooze"]
        XCTAssertTrue(snooze.waitForExistence(timeout: 5), app.debugDescription)
        snooze.tap()
        let tomorrow = app.buttons["remind.row.preset.tomorrow"]
        XCTAssertTrue(tomorrow.waitForExistence(timeout: 3), "the snooze time sheet opens over the reader: \(app.debugDescription)")
        tomorrow.tap()
        XCTAssertTrue(app.otherElements["snooze.toast"].waitForExistence(timeout: 5), "the toast shows over the reader: \(app.debugDescription)")
        attach(app, "source-reader-snooze-toast")
    }

    /// A Sync Node account's send options show every row, Remind Me included, without
    /// scrolling: the sheet is as tall as its content.
    func testNodeSendOptionsShowEveryRowInFull() throws {
        let node = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        node.buttons["mailbox.toolbar.compose"].tap()
        let nodeTo = node.textFields["To recipients"]
        XCTAssertTrue(nodeTo.waitForExistence(timeout: 10))
        nodeTo.tap()
        nodeTo.typeText("ada@example.test\n")
        node.typeText("Plans\n")
        node.typeText("See you then")
        // + ▸ Remind Me: its rows, in full.
        choosePlusItem("compose.plus.remindMe", in: node)
        let remind = node.buttons["compose.remindMe"]
        XCTAssertTrue(remind.waitForExistence(timeout: 5), node.debugDescription)
        XCTAssertFalse(node.staticTexts["Send Options"].exists, "the sheet is Remind Me's, not all the send options: \(node.debugDescription)")
        XCTAssertFalse(node.buttons["compose.sendLater"].exists, "only Remind Me's rows: \(node.debugDescription)")
        XCTAssertTrue(remind.isHittable, "Remind Me is on screen")
        XCTAssertTrue(node.buttons["compose.remindMe.noReply"].isHittable, "the 3-day reminder is on screen")
        XCTAssertFalse(node.buttons["compose.sendOptions.sendNow"].exists, "Send stays the send button only")
        node.buttons["compose.sendOptions.close"].tap()
        XCTAssertTrue(remind.waitForNonExistence(timeout: 5), node.debugDescription)

        // + ▸ Send Later: its presets and "pick a date and time", in full.
        choosePlusItem("compose.plus.sendLater", in: node)
        let pick = node.buttons["compose.sendLater"]
        XCTAssertTrue(pick.waitForExistence(timeout: 5), node.debugDescription)
        XCTAssertFalse(node.staticTexts["Send Options"].exists, "the sheet is Send Later's, not all the send options: \(node.debugDescription)")
        XCTAssertFalse(node.buttons["compose.remindMe"].exists, "only Send Later's rows: \(node.debugDescription)")
        XCTAssertTrue(waitUntil(timeout: 3) { pick.isHittable }, "pick a date and time is on screen")
        let presets = node.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'compose.sendLater.'"))
        XCTAssertGreaterThan(presets.count, 0, node.debugDescription)
        for index in 0..<presets.count {
            XCTAssertTrue(presets.element(boundBy: index).isHittable, "every preset is on screen: \(presets.element(boundBy: index).identifier)")
        }
        XCTAssertFalse(node.buttons["compose.sendOptions.sendNow"].exists, "Send stays the send button only")
        node.buttons["compose.sendOptions.close"].tap()
        XCTAssertTrue(pick.waitForNonExistence(timeout: 5), node.debugDescription)
    }

}

private extension XCUIElement {
    var labelIfExists: String {
        exists ? label : "<none>"
    }

    func waitForLabel(_ label: String, timeout: TimeInterval) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if exists, self.label == label { return true }
            RunLoop.current.run(until: Date().addingTimeInterval(0.1))
        }
        return false
    }
}

// MARK: Parity in the core (docs/plans/2026-11-29-parity-core-design.md)

extension MobileMailUITests {
    /// A reply's + menu offers Send & Done (the Mac's ⇧⌘↩), which the core then marks Done once the reply went.
    func testReplyOffersSendAndDoneInThePlusMenu() {
        let app = launchRealistic()
        openMaria(in: app)
        openReplyPage(in: app)
        app.typeText("Sounds good")
        let plus = app.buttons["compose.plus"]
        XCTAssertTrue(plus.waitForExistence(timeout: 10), app.debugDescription)
        plus.tap()
        let sendAndDone = app.buttons["compose.plus.sendAndDone"]
        XCTAssertTrue(sendAndDone.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(sendAndDone.isEnabled)
        attach(app, "parity-compose-plus-send-and-done")
    }

    /// Send & Done on the iPhone marks the conversation Done: it leaves at once, and once the core made the Done its
    /// toast offers the core's Undo, as the Mac's does, which brings the conversation back where it was (its reader).
    func testSendAndDoneMarksTheConversationDoneWithItsToast() {
        let app = launchNode()
        let conversation = rowContaining("Analytical engine notes", in: app)
        XCTAssertTrue(conversation.waitForExistence(timeout: 30), app.debugDescription)
        // Its centre: XCUITest can call the row unhittable under the list's top edge effect, though it shows whole.
        conversation.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)).tap()
        let reply = app.buttons["conversation.toolbar.reply"]
        XCTAssertTrue(reply.waitForExistence(timeout: 10), app.debugDescription)
        reply.tap()
        let body = app.textViews.firstMatch
        XCTAssertTrue(body.waitForExistence(timeout: 10), app.debugDescription)
        body.tap()
        body.typeText("Done with this one")
        let plus = app.buttons["compose.plus"]
        XCTAssertTrue(plus.waitForExistence(timeout: 10), app.debugDescription)
        plus.tap()
        let sendAndDone = app.buttons["compose.plus.sendAndDone"]
        XCTAssertTrue(sendAndDone.waitForExistence(timeout: 5), app.debugDescription)
        sendAndDone.tap()
        XCTAssertTrue(navItem("mail", in: app).waitForExistence(timeout: 15), "the reader gives way: \(app.debugDescription)")
        XCTAssertTrue(conversation.waitForNonExistence(timeout: 15), "shown Done at once: \(app.debugDescription)")
        // The core marks it Done once the reply left (its Undo window, then the Node's queue).
        let undo = app.buttons["mailbox.undo"]
        XCTAssertTrue(undo.waitForExistence(timeout: 60), "the Done toast: \(app.debugDescription)")
        XCTAssertTrue(app.staticTexts["Done"].exists, app.debugDescription)
        attach(app, "parity-send-and-done-toast")
        undo.tap()
        XCTAssertTrue(app.buttons["conversation.toolbar.reply"].waitForExistence(timeout: 15),
                      "Undo brings the conversation back, open where it was: \(app.debugDescription)")
    }

    /// Search's results show the result-type switch and the Refine chips (the core's SearchRefinements); a chip runs
    /// the search it leads to.
    func testSearchShowsResultTypeAndRefineChips() {
        let app = launchRealistic()
        let field = openSearch(in: app, typing: "parcel")
        field.typeText("\n")
        let hit = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "search.result.")).firstMatch
        XCTAssertTrue(hit.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue(any("search.mode", in: app).firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        XCTAssertTrue(any("search.refinements", in: app).firstMatch.waitForExistence(timeout: 5), app.debugDescription)
        let hasAttachment = app.buttons["Has attachment"].firstMatch
        XCTAssertTrue(hasAttachment.waitForExistence(timeout: 5), app.debugDescription)
        attach(app, "parity-search-refine-chips")
        hasAttachment.tap()
        XCTAssertTrue(waitUntil(timeout: 5) { (field.value as? String)?.contains("has:attachment") == true },
                      "the chip's search: \(String(describing: field.value))")
    }
}
