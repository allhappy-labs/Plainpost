import XCTest

/// Screens other work reshapes, written as PNGs to compare one branch with another by eye:
/// `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir> xcodebuild test … -only-testing:PlainpostUITests/MobileMailUITests/testCaptureParityScreens`.
/// Without the variable it only walks the screens. A screen that can't be reached is skipped,
/// so one moved control doesn't lose the other shots.
extension MobileMailUITests {
    func testCaptureParityScreens() {
        continueAfterFailure = true

        // Calendar: Week, Day and Agenda on the seeded calendar.
        var app = launchCalendar()
        if any("calendar.event.soon-a", in: app).waitForExistence(timeout: 15) {
            settle()
            parityShot("agenda", in: app)
            chooseCalendarMode("Week", in: app)
            if any("calendar.week.day.0", in: app).waitForExistence(timeout: 10) { settle(); parityShot("week", in: app) }
            chooseCalendarMode("Day", in: app)
            if any("calendar.day.grid", in: app).waitForExistence(timeout: 10) { settle(); parityShot("day", in: app) }
        } else {
            XCTFail("calendar: \(app.debugDescription)")
        }
        app.terminate()

        // The drawer, open over the list.
        app = launchRealistic()
        showDrawer(in: app)
        settle()
        parityShot("drawer", in: app)
        app.terminate()

        // The list with label chips: two labels on Maria's conversation.
        app = launchRealistic()
        openMaria(in: app)
        app.buttons["conversation.toolbar.actions"].tap()
        let label = app.buttons["conversation.more.label"]
        if label.waitForExistence(timeout: 5) {
            label.tap()
            let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'label.row.'"))
            XCTAssertTrue(rows.firstMatch.waitForExistence(timeout: 10), app.debugDescription)
            var added = 0
            for row in rows.allElementsBoundByIndex where added < 2 && !row.isSelected && row.isHittable {
                row.tap()
                _ = waitUntil(timeout: 5) { row.isSelected }
                added += 1
            }
            app.buttons["label.close"].tap()
            _ = app.buttons["mailbox.label-undo"].waitForNonExistence(timeout: 10)
            back(in: app)
            XCTAssertTrue(row("Maria Chen", in: app).waitForExistence(timeout: 10), app.debugDescription)
            settle()
            parityShot("list-labels", in: app)
        } else {
            XCTFail("label sheet: \(app.debugDescription)")
        }
        app.terminate()

        // The selection bar with two rows selected.
        app = launchRealistic()
        select(row("Maria Chen, Re: Quarterly planning", in: app), in: app)
        rowContaining("Dinner on Saturday?", in: app).tap()
        let count = app.staticTexts["mail.selection.count"]
        XCTAssertTrue(waitUntil(timeout: 3) { count.label == "2 selected" }, count.label)
        settle()
        parityShot("selection", in: app)
        app.terminate()

        // The reply card with its ↩ ▾ menu open.
        app = launchRealistic()
        openMaria(in: app)
        openReplyCard(in: app)
        app.buttons["compose.card.mode"].tap()
        XCTAssertTrue(app.buttons["compose.card.mode.reply"].waitForExistence(timeout: 5), app.debugDescription)
        settle()
        parityShot("reply-menu", in: app)
        app.terminate()

        // Reminders on the Sync Node, with one conversation coming back tomorrow.
        app = launchNode(["PLAINPOST_DEBUG_SCHEDULING": "1"])
        let notes = rowContaining("Analytical engine notes", in: app)
        if notes.waitForExistence(timeout: 30) {
            revealRemindMe(on: notes, in: app)
            let tomorrow = app.buttons["remind.row.preset.tomorrow"]
            if tomorrow.waitForExistence(timeout: 10) {
                tomorrow.tap()
                _ = notes.waitForNonExistence(timeout: 10)
            }
        }
        _ = app.otherElements["snooze.toast"].waitForNonExistence(timeout: 10)
        tapDrawerRow("reminders", in: app)
        XCTAssertTrue(app.navigationBars["Reminders"].waitForExistence(timeout: 5), app.debugDescription)
        _ = app.descendants(matching: .any)["reminders.section.comingBack"].waitForExistence(timeout: 10)
        settle()
        parityShot("reminders", in: app)
        app.terminate()

        // Agent Approvals, on its list, and the Sync Node's drawer.
        app = launchNode(["PLAINPOST_APPROVAL_QUEUE_UI_ACCEPTANCE": UUID().uuidString])
        back(in: app)
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5), app.debugDescription)
        _ = app.buttons["mailboxes.row.reminders"].waitForExistence(timeout: 30)
        settle()
        parityShot("drawer-node", in: app)
        app.buttons["mailboxes.row.approvals"].tap()
        XCTAssertTrue(app.navigationBars["Agent Approvals"].waitForExistence(timeout: 10), app.debugDescription)
        _ = app.staticTexts["Review the quarterly plan"].firstMatch.waitForExistence(timeout: 10)
        settle()
        parityShot("approvals", in: app)
        app.terminate()
    }

    /// The design kit gallery (`DesignKitGallery`), page by page: every primitive in every
    /// role, size and state, to review the kit on the iPhone beside the Mac's seeded window.
    func testCaptureDesignKit() {
        continueAfterFailure = true
        let app = launchFresh(environment: ["PLAINPOST_DESIGN_KIT_PREVIEW": "1"])
        let gallery = any("designKit.title", in: app)
        XCTAssertTrue(gallery.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(gallery.isHittable, "the gallery is on top: \(app.debugDescription)")
        settle()
        parityShot("design-kit-1", in: app)
        let scroll = app.scrollViews["designKit"].firstMatch
        let target = scroll.exists ? scroll : app.windows.firstMatch
        for page in 2...6 {
            target.swipeUp(velocity: .slow)
            settle()
            parityShot("design-kit-\(page)", in: app)
        }
        app.terminate()
    }

    /// The list's top: the bar's backdrop over the buttons and the date header under them, at
    /// rest, then scrolled to the end and back up a little at a time, so rows pass under the bar
    /// and the pinned header (the backdrop runs past the buttons and fades out above the title).
    func testCaptureInboxTop() {
        continueAfterFailure = true
        let app = launchRealistic()
        settle(); baselineShot("inbox-top", in: app)
        let start = app.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.6))
        start.press(forDuration: 0.05, thenDragTo: start.withOffset(CGVector(dx: 0, dy: -190)),
                    withVelocity: .slow, thenHoldForDuration: 0.3)
        settle(); baselineShot("inbox-top-scrolled", in: app)
        for step in 1...3 {
            start.press(forDuration: 0.05, thenDragTo: start.withOffset(CGVector(dx: 0, dy: 22)),
                        withVelocity: .slow, thenHoldForDuration: 0.3)
            settle(); baselineShot("inbox-top-scrolled-\(step)", in: app)
        }
        app.terminate()
    }

    /// Baseline set for UI-consistency comparisons: inbox, reader, compose, search, drawer, settings pages, onboarding.
    func testCaptureBaselineScreens() {
        continueAfterFailure = true
        var app = launchRealistic()
        settle(); baselineShot("inbox", in: app)
        showDrawer(in: app); settle(); baselineShot("drawer", in: app)
        app.terminate()

        app = launchRealistic()
        openMaria(in: app); settle(); baselineShot("reader", in: app)
        app.terminate()

        app = launchRealistic()
        if app.buttons["mailbox.toolbar.compose"].waitForExistence(timeout: 10) {
            app.buttons["mailbox.toolbar.compose"].tap()
            _ = app.textFields["Subject"].waitForExistence(timeout: 10)
            settle(); baselineShot("compose", in: app)
        }
        app.terminate()

        app = launchRealistic()
        if app.buttons["mail.nav.search"].waitForExistence(timeout: 10) {
            _ = openSearch(in: app, typing: "parcel")
            _ = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "search.result.")).firstMatch.waitForExistence(timeout: 30)
            settle(); baselineShot("search", in: app)
        }
        app.terminate()

        app = launchRealistic()
        showDrawer(in: app)
        tapDrawerRow("settings", in: app)
        if app.navigationBars["Settings"].waitForExistence(timeout: 5) {
            settle(); baselineShot("settings-root", in: app)
            for section in ["general", "inbox", "ai", "rulesLabels", "signatures", "calendars"] {
                let button = app.buttons["settings.section.\(section)"]
                for _ in 0..<5 where !(button.exists && button.isHittable) { app.swipeUp() }
                guard button.exists, button.isHittable else { continue }
                button.tap()
                settle(); baselineShot("settings-\(section)", in: app)
                back(in: app)
                _ = app.navigationBars["Settings"].waitForExistence(timeout: 5)
            }
        }
        app.terminate()

        app = launchFresh()
        if any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60) {
            settle(); baselineShot("onboarding-welcome", in: app)
        }
        app.terminate()
    }

    /// Settings › AI with Anthropic chosen: its key, model (preset placeholder and suggestions
    /// menu), Ask Mail model, Check Connection and privacy footer.
    func testCaptureAISettingsRemoteVendor() {
        continueAfterFailure = true
        let app = launchRealistic()
        back(in: app)
        tapDrawerRow("settings", in: app)
        app.buttons["settings.section.ai"].tap()
        XCTAssertTrue(app.navigationBars["AI"].waitForExistence(timeout: 5), app.debugDescription)
        let provider = any("settings.ai.provider", in: app).firstMatch
        for _ in 0..<4 where !(provider.exists && provider.isHittable) { app.swipeUp() }
        provider.tap()
        let anthropic = app.buttons["Anthropic"].firstMatch
        XCTAssertTrue(anthropic.waitForExistence(timeout: 5), app.debugDescription)
        settle()
        parityShot("ai-settings-picker", in: app)
        anthropic.tap()
        let key = any("settings.ai.anthropic.key", in: app).firstMatch
        XCTAssertTrue(key.waitForExistence(timeout: 5), app.debugDescription)
        settle()
        parityShot("ai-settings-anthropic", in: app)
        app.swipeUp()
        settle()
        parityShot("ai-settings-anthropic-2", in: app)
        let suggestions = any("settings.ai.anthropic.model-suggestions", in: app).firstMatch
        for _ in 0..<3 where !(suggestions.exists && suggestions.isHittable) { app.swipeDown() }
        if suggestions.exists, suggestions.isHittable {
            suggestions.tap()
            settle()
            parityShot("ai-settings-anthropic-models", in: app)
        }
        app.terminate()
    }

    private func baselineShot(_ name: String, in app: XCUIApplication) {
        let screenshot = app.screenshot()
        let attachment = XCTAttachment(screenshot: screenshot)
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
        guard let dir = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_DIR"] else { return }
        try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        try? screenshot.pngRepresentation.write(to: URL(fileURLWithPath: dir).appendingPathComponent("\(name).png"))
    }


    /// Lets animations finish before a shot.
    private func settle() { RunLoop.current.run(until: Date().addingTimeInterval(1.5)) }

    /// Writes `$PLAINPOST_CAPTURE_DIR/<name>.png` when the runner has it, and attaches the shot.
    /// The conversation's state under its top: labels added from ⌃⌄ › Label show as chips at once,
    /// and the starred star stays lit in the capsule beside Done.
    /// `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir>` keeps `conversation-controls.png`.
    func testConversationStateLineShowsLabelsAndStar() {
        let app = launchRealistic()
        openMaria(in: app)
        let star = app.buttons["conversation.toolbar.star"]
        XCTAssertTrue(star.waitForExistence(timeout: 10), app.debugDescription)
        if star.label == "Star" { star.tap() }
        XCTAssertTrue(waitUntil(timeout: 5) { star.label == "Unstar" }, star.debugDescription)
        app.buttons["conversation.toolbar.actions"].tap()
        let label = app.buttons["conversation.more.label"]
        XCTAssertTrue(label.waitForExistence(timeout: 5), app.debugDescription)
        label.tap()
        let rows = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'label.row.'"))
        XCTAssertTrue(rows.firstMatch.waitForExistence(timeout: 10), app.debugDescription)
        var added = 0
        for row in rows.allElementsBoundByIndex where added < 2 && !row.isSelected && row.isHittable {
            row.tap()
            _ = waitUntil(timeout: 5) { row.isSelected }
            added += 1
        }
        app.buttons["label.close"].tap()
        let chips = app.descendants(matching: .any).matching(NSPredicate(format: "identifier BEGINSWITH 'conversation.state.label.'"))
        XCTAssertTrue(waitUntil(timeout: 10) { chips.count >= 2 }, app.debugDescription)
        // Under the subject, as on the Mac, not above the newest message's sender.
        let subject = any("mailbox.reader.subject", in: app).firstMatch
        XCTAssertTrue(subject.exists, app.debugDescription)
        XCTAssertGreaterThanOrEqual(chips.firstMatch.frame.midY, subject.frame.maxY, "\(subject.frame) \(chips.firstMatch.frame)")
        _ = app.buttons["mailbox.label-undo"].waitForNonExistence(timeout: 10)
        settle()
        parityShot("conversation-controls", in: app)
        // A label chip opens Labels, where it can be taken off.
        chips.firstMatch.tap()
        XCTAssertTrue(rows.firstMatch.waitForExistence(timeout: 10), app.debugDescription)
        app.buttons["label.close"].tap()
    }

    /// Every onboarding state, for the onboarding design review: Welcome, the provider picker,
    /// each provider's steps on the scripted setup (`PLAINPOST_SETUP_PREVIEW`: typing, checking,
    /// failed, ready), Add Another Account, and the pages after Add your email with the Sync
    /// step's sheets. `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir>` keeps them as `<dir>/<state>.png`;
    /// `TEST_RUNNER_PLAINPOST_CAPTURE_LARGE_TEXT=1` takes a smaller set at an accessibility size.
    func testCaptureOnboarding() {
        continueAfterFailure = true
        let large = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_LARGE_TEXT"] == "1"
        let arguments = large ? ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityL"] : []
        let suffix = large ? "-axl" : ""

        func fresh(_ environment: [String: String] = [:]) -> XCUIApplication {
            let app = XCUIApplication()
            app.launchArguments += arguments
            app.launchEnvironment["PLAINPOST_LOCAL_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
            for (key, value) in environment { app.launchEnvironment[key] = value }
            app.launch()
            return app
        }
        func shot(_ name: String, _ app: XCUIApplication) {
            RunLoop.current.run(until: Date().addingTimeInterval(1.5))
            parityShot("\(name)\(suffix)", in: app)
        }
        /// The page scrolled to its end, when it scrolls.
        func shotEnd(_ name: String, _ app: XCUIApplication) {
            let scroll = app.scrollViews.firstMatch
            guard scroll.exists else { return }
            if app.keyboards.firstMatch.exists { scroll.swipeDown(); RunLoop.current.run(until: Date().addingTimeInterval(0.5)) }
            for _ in 0..<3 { scroll.swipeUp(velocity: .fast) }
            shot(name, app)
        }

        // Welcome over the scripted setup: a simulator that has used the app may hold accounts.
        var app = fresh(["PLAINPOST_SETUP_PREVIEW": "welcome"])
        if any("onboarding.welcome.start", in: app).waitForExistence(timeout: 60) {
            shot("01-welcome", app)
            any("onboarding.welcome.start", in: app).firstMatch.tap()
            if app.buttons["setup.provider.google"].waitForExistence(timeout: 10) { shot("02-picker", app) }
        } else {
            XCTFail("no welcome: \(app.debugDescription)")
        }
        app.terminate()

        let scenarios: [(String, String, Bool)] = large
            ? [("gmail-guide", "12-gmail-guide", true), ("gmail-connecting", "13-gmail-connecting", true),
               ("gmail-ready", "15-gmail-ready", false), ("microsoft-error", "23-microsoft-error", false),
               ("password", "33-password", true)]
            : [("gmail", "11-gmail-typing", false), ("gmail-guide", "12-gmail-guide", true),
               ("gmail-connecting", "13-gmail-connecting", true), ("gmail-error", "14-gmail-error", true),
               ("gmail-ready", "15-gmail-ready", false), ("microsoft", "21-microsoft-typing", false),
               ("microsoft-waiting", "22-microsoft-waiting", false), ("microsoft-error", "23-microsoft-error", false),
               ("other", "31-other-typing", false), ("other-detecting", "32-other-detecting", false),
               ("password", "33-password", true), ("password-error", "34-password-error", true),
               ("icloud-guide", "35-icloud-guide", true), ("server-settings", "36-server-settings", true)]
        for (scenario, name, scrolls) in scenarios {
            // Checking and failed: the password typed and Return pressed, as a person does.
            let types = scenario == "gmail-connecting" || scenario == "gmail-error"
            var environment = ["PLAINPOST_SETUP_PREVIEW": scenario]
            if types { environment["PLAINPOST_SETUP_PREVIEW_TYPED"] = "1" }
            app = fresh(environment)
            guard any("onboarding.page.addEmail", in: app).waitForExistence(timeout: 60) else {
                XCTFail("\(scenario): \(app.debugDescription)")
                app.terminate()
                continue
            }
            if types {
                let field = app.secureTextFields["setup.appPassword"]
                if field.waitForExistence(timeout: 20) {
                    field.tap()
                    field.typeText("abcdefghijklmnop")
                    // Typed, before Connect: how the field itself draws its dots in a capture.
                    if scenario == "gmail-connecting" {
                        shot("13a-gmail-password-typed", app)
                        // What the field holds, as the capture can't always show it.
                        XCTAssertFalse((field.value as? String ?? "").isEmpty, "typed: \(String(describing: field.value))")
                    }
                    field.typeText("\n")
                } else {
                    XCTFail("\(scenario): no password field")
                }
            }
            RunLoop.current.run(until: Date().addingTimeInterval(1.5))
            shot(name, app)
            if scrolls { shotEnd("\(name)-end", app) }
            if scenario == "gmail-ready", !large {
                let another = any("setup.addAnother", in: app).firstMatch
                if another.waitForExistence(timeout: 5) {
                    another.tap()
                    shot("16-add-another", app)
                }
            }
            app.terminate()
        }

        // The pages after Add your email, over accounts already in place.
        let pages: [(String, String)] = large ? [("sync", "41-sync")]
            : [("ai", "40-ai"), ("splits", "40-splits"), ("sync", "41-sync"), ("devices", "45-notifications")]
        for (step, name) in pages {
            app = XCUIApplication()
            app.launchArguments += arguments
            app.launchEnvironment["PLAINPOST_REALISTIC_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
            app.launchEnvironment["PLAINPOST_UI_TEST_ONBOARDING_STEP"] = step
            app.launch()
            guard any("onboarding.page.\(step)", in: app).waitForExistence(timeout: 120) else {
                XCTFail("\(step): \(app.debugDescription)")
                app.terminate()
                continue
            }
            shot(name, app)
            if step == "sync", !large {
                let own = any("onboarding.sync.ownServer", in: app).firstMatch
                if own.waitForExistence(timeout: 5) {
                    own.tap()
                    if any("onboarding.sync.ownServer.join", in: app).waitForExistence(timeout: 5) {
                        shot("42-sync-own-server", app)
                        any("onboarding.sync.ownServer.join", in: app).firstMatch.tap()
                        RunLoop.current.run(until: Date().addingTimeInterval(1.5))
                        shot("43-sync-join", app)
                    }
                }
            }
            app.terminate()
        }
    }

    /// Settings › Plainpost Sync's own-server entry (Set Up, Join, Recovery Key), at the default
    /// size and at accessibility L, light and dark: `sync-entry[-axl][-dark].png` (scrolled to its
    /// last choice) and `…-top.png` (the page's top) under
    /// `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir>`.
    func testCaptureSyncEntry() {
        continueAfterFailure = true
        defer { XCUIDevice.shared.appearance = .light }
        for large in [false, true] {
            for dark in [false, true] {
                XCUIDevice.shared.appearance = dark ? .dark : .light
                let arguments = large ? ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityL"] : []
                let app = launchRealistic(arguments: arguments)
                back(in: app)
                tapDrawerRow("settings", in: app)
                let section = app.buttons["settings.section.syncNode"]
                for _ in 0..<8 where !section.exists || !section.isHittable { app.collectionViews.firstMatch.swipeUp() }
                section.tap()
                let setUp = app.buttons["sync-node.entry.set-up"]
                guard setUp.waitForExistence(timeout: 10) else {
                    XCTFail("no entry: \(app.debugDescription)")
                    app.terminate()
                    continue
                }
                settle()
                let name = "sync-entry\(large ? "-axl" : "")\(dark ? "-dark" : "")"
                parityShot("\(name)-top", in: app)
                // The whole entry on screen: its last choice (or Join, without a recovery key) in view.
                let last = app.buttons["sync-node.entry.recovery-key"].exists
                    ? app.buttons["sync-node.entry.recovery-key"] : app.buttons["sync-node.entry.join"]
                let list = app.collectionViews.firstMatch
                for _ in 0..<6 where !last.isHittable || last.frame.maxY > app.frame.maxY - 120 {
                    list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.7))
                        .press(forDuration: 0.05, thenDragTo: list.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5)))
                }
                settle()
                parityShot(name, in: app)
                app.terminate()
            }
        }
    }

    /// The conversation header's people, at the default size and at accessibility L, light and
    /// dark: the message with a long sender address (`conversation…`), its People sheet
    /// (`people…`), a person's card pushed in it (`people-card…`) and the sender's card from the
    /// name (`sender-card…`), under `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir>`.
    func testCaptureConversationPeople() {
        continueAfterFailure = true
        defer { XCUIDevice.shared.appearance = .light }
        for large in [false, true] {
            for dark in [false, true] {
                XCUIDevice.shared.appearance = dark ? .dark : .light
                let arguments = large ? ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityL"] : []
                let app = launchRealistic(arguments: arguments, environment: ["PLAINPOST_UI_TEST_PEOPLE_MAIL": "1"])
                let suffix = "\(large ? "-axl" : "")\(dark ? "-dark" : "")"
                openPeopleMail(in: app)
                settle()
                parityShot("conversation\(suffix)", in: app)
                let summary = app.buttons.matching(identifier: "conversation.message.recipients-summary").firstMatch
                if summary.waitForExistence(timeout: 5) {
                    summary.tap()
                    if app.navigationBars["People"].waitForExistence(timeout: 5) {
                        settle()
                        parityShot("people\(suffix)", in: app)
                        app.swipeUp()
                        settle()
                        parityShot("people-end\(suffix)", in: app)
                        let me = app.descendants(matching: .any).matching(identifier: "people.person.reader@example.test").firstMatch
                        app.swipeDown()
                        if me.waitForExistence(timeout: 5) {
                            me.tap()
                            _ = app.descendants(matching: .any)["contact.sheet"].waitForExistence(timeout: 5)
                            settle()
                            parityShot("people-card\(suffix)", in: app)
                        }
                        app.buttons["people.close"].tap()
                        _ = app.navigationBars["People"].waitForNonExistence(timeout: 5)
                    } else {
                        XCTFail("no People sheet: \(app.debugDescription)")
                    }
                }
                let name = app.buttons.matching(identifier: "conversation.message.sender").firstMatch
                if name.waitForExistence(timeout: 5) {
                    name.tap()
                    _ = app.descendants(matching: .any)["contact.sheet"].waitForExistence(timeout: 5)
                    settle()
                    parityShot("sender-card\(suffix)", in: app)
                }
                app.terminate()
            }
        }
    }

    /// A drag on the split pill held part of the way to the next split (`PLAINPOST_UI_TEST_SPLIT_DRAG`): the list slid
    /// with the neighbour's page beside it and the names part way under the lens, light and dark. Written as
    /// `split-drag-<fraction>-<look>.png` under `TEST_RUNNER_PLAINPOST_CAPTURE_DIR`.
    func testCaptureSplitDrag() {
        continueAfterFailure = true
        defer { XCUIDevice.shared.appearance = .light }
        for (look, appearance) in [("light", XCUIDevice.Appearance.light), ("dark", .dark)] {
            XCUIDevice.shared.appearance = appearance
            for fraction in ["0", "0.35", "0.6"] {
                let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SPLIT_DRAG": fraction])
                RunLoop.current.run(until: Date().addingTimeInterval(6))
                parityShot("split-drag-\(fraction)-\(look)", in: app)
                app.terminate()
            }
        }
    }

    /// A drag held part of the way back from the last split (`PLAINPOST_UI_TEST_SPLIT_FROM`), whose list may be empty:
    /// its empty state slides with it. Written as `split-drag-from-last.png`.
    func testCaptureSplitDragFromLast() {
        let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_SPLIT_FROM": "last", "PLAINPOST_UI_TEST_SPLIT_DRAG": "-0.45"])
        RunLoop.current.run(until: Date().addingTimeInterval(9))
        parityShot("split-drag-from-last", in: app)
        app.terminate()
    }

    /// Every toast kind in the inbox, above the bars: light, dark, and the ones that wrap at Accessibility L, each
    /// through its feature's own item (`PLAINPOST_UI_TEST_TOAST`, `MailSession.showSampleToast`), plus a real one
    /// (Draft discarded · Undo). `TEST_RUNNER_PLAINPOST_CAPTURE_DIR=<dir>` writes them as `toast-<kind>-<look>.png`.
    func testCaptureToasts() {
        continueAfterFailure = true
        let kinds = ["done", "trash", "mute", "mute-long", "block", "unsubscribe", "scheduled", "reminder", "remindMe",
                     "undoSend", "sendFailed", "dictation", "calendar"]
        let large = ["-UIPreferredContentSizeCategoryName", "UICTContentSizeCategoryAccessibilityL"]
        defer { XCUIDevice.shared.appearance = .light }
        for (look, appearance) in [("light", XCUIDevice.Appearance.light), ("dark", .dark)] {
            XCUIDevice.shared.appearance = appearance
            for kind in kinds {
                let app = launchRealistic(environment: ["PLAINPOST_UI_TEST_TOAST": kind])
                RunLoop.current.run(until: Date().addingTimeInterval(4))
                parityShot("toast-\(kind)-\(look)", in: app)
                app.terminate()
            }
        }
        XCUIDevice.shared.appearance = .light
        for kind in ["mute", "mute-long", "remindMe", "sendFailed", "undoSend"] {
            let app = launchRealistic(arguments: large, environment: ["PLAINPOST_UI_TEST_TOAST": kind])
            RunLoop.current.run(until: Date().addingTimeInterval(4))
            parityShot("toast-\(kind)-axl", in: app)
            app.terminate()
        }

        // A real one: discarding a draft puts the ledger's toast in the slot.
        let app = launchRealistic()
        _ = openNewMessage(in: app)
        let subject = app.textFields["Subject"]
        subject.tap()
        subject.typeText("Keep this note")
        app.buttons["compose.close"].press(forDuration: 1.2)
        let discard = app.buttons["Discard Draft"]
        if discard.waitForExistence(timeout: 5) {
            discard.tap()
            XCTAssertTrue(app.buttons["mailbox.undo"].waitForExistence(timeout: 10), app.debugDescription)
            RunLoop.current.run(until: Date().addingTimeInterval(1))
            parityShot("toast-real-draft-discarded-light", in: app)
        }
        app.terminate()
    }

    private func parityShot(_ name: String, in app: XCUIApplication) {
        let screenshot = app.screenshot()
        let attachment = XCTAttachment(screenshot: screenshot)
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
        guard let dir = ProcessInfo.processInfo.environment["PLAINPOST_CAPTURE_DIR"] else { return }
        try? FileManager.default.createDirectory(atPath: dir, withIntermediateDirectories: true)
        try? screenshot.pngRepresentation.write(to: URL(fileURLWithPath: dir).appendingPathComponent("\(name).png"))
    }
}
