import XCTest

@MainActor
final class PlainpostUITests: XCTestCase {
    /// Generous: under host load (a parallel iPad run, other simulators) the
    /// first accessibility snapshot after a launch can stall for well over a
    /// minute. `waitForLaunch` stops early, and fails, once the app is no
    /// longer running, so the budget never hides a crash at launch.
    static let launchTimeout: TimeInterval = 120
    /// How long one existence poll inside `waitForLaunch` lasts.
    private static let launchPollInterval: TimeInterval = 5

    enum LaunchWaitDecision: Equatable {
        case keepWaiting
        case appStopped
        case timedOut
    }

    /// Whether a launch wait goes on: only while the app still runs and the
    /// budget is not spent.
    static func launchWaitDecision(appIsRunning: Bool, elapsed: TimeInterval) -> LaunchWaitDecision {
        guard appIsRunning else { return .appStopped }
        return elapsed < launchTimeout ? .keepWaiting : .timedOut
    }

    /// Waits for the element that proves `app` finished launching. Every test
    /// uses this one wait, so launch tolerance is set in one place.
    @discardableResult
    private func waitForLaunch(
        _ element: XCUIElement, in app: XCUIApplication,
        file: StaticString = #filePath, line: UInt = #line
    ) -> Bool {
        let start = Date()
        while true {
            if element.waitForExistence(timeout: Self.launchPollInterval) { return true }
            let running = [.runningForeground, .runningBackground, .runningBackgroundSuspended].contains(app.state)
            switch Self.launchWaitDecision(appIsRunning: running, elapsed: Date().timeIntervalSince(start)) {
            case .keepWaiting:
                continue
            case .appStopped:
                XCTFail("The app stopped running (state \(app.state.rawValue)) before \(element) appeared.", file: file, line: line)
                return false
            case .timedOut:
                XCTFail("\(element) did not appear within \(Int(Self.launchTimeout)) s of launch.\n\(app.debugDescription)", file: file, line: line)
                return false
            }
        }
    }

    /// Moving accounts to the Sync Node shows a centered card over the page, not a spinner
    /// above the navigation bar: "Moving … to your Sync Node…" with "1 of 2", no way to close
    /// it mid-move, then a summary with Done. The page lists each account once.
    func testSyncNodeMoveShowsACenteredProgressCard() throws {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_SYNC_NODE_MOVE_PREVIEW"] = "1"
        app.launch()
        let move = app.buttons["sync-node.move-all"]
        waitForLaunch(move, in: app)
        XCTAssertEqual(app.staticTexts.matching(identifier: "sync-node.account.oleg@gmail.example").count, 1,
                       "an account on the Node and on this iPhone shows once")
        XCTAssertFalse(app.staticTexts["Checking Sync Node…"].exists)
        attachScreenshot(app, named: "sync-node-page")
        move.tap()
        let confirm = app.buttons.matching(identifier: "sync-node.move-all.confirm").firstMatch
        XCTAssertTrue(confirm.waitForExistence(timeout: 10), app.debugDescription)
        confirm.tap()
        let card = app.otherElements["sync-node.move.card"]
        XCTAssertTrue(app.staticTexts["Moving o@olhapi.example to your own server…"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["1 of 2"].exists)
        XCTAssertFalse(app.buttons["sync-node.move.card.done"].exists, "it can't be closed mid-move")
        attachScreenshot(app, named: "sync-node-move-card")
        let done = app.buttons["sync-node.move.card.done"]
        XCTAssertTrue(done.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Moved 1 of 2 accounts"].exists, app.debugDescription)
        attachScreenshot(app, named: "sync-node-move-summary")
        done.tap()
        XCTAssertTrue(card.waitForNonExistence(timeout: 10))
        XCTAssertTrue(app.staticTexts["Will switch when your own server has caught up"].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Details: lease_not_verified"].exists, app.debugDescription)
        attachScreenshot(app, named: "sync-node-page-after-move")
    }

    /// Turning on Plainpost Sync over a fake server: the sign-in sheet's Apple, the invite code, setting
    /// up, the search question, then the checklist with Outlook staying on this iPhone and the
    /// Gmail app-password step, until Ready.
    func testPlainpostSyncTurnOnShowsTheStepsAndTheChecklist() throws {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_SYNC_TURN_ON_PREVIEW"] = "1"
        app.launchEnvironment["PLAINPOST_HOSTED_SYNC_BETA"] = "1"
        app.launch()
        let open = app.buttons["plainpost-sync.preview.turn-on"]
        waitForLaunch(open, in: app)
        XCTAssertEqual(open.label, "Turn on Plainpost Sync")
        open.tap()

        let turnOn = app.buttons["plainpost-sync.intro.turn-on"]
        XCTAssertTrue(turnOn.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(turnOn.label, "Turn on Plainpost Sync")
        attachScreenshot(app, named: "plainpost-sync-intro")
        turnOn.tap()

        // The progress card: its four steps in order.
        let stages = (0 ..< 4).map { app.descendants(matching: .any).matching(identifier: "plainpost-sync.stage.\($0)").firstMatch }
        XCTAssertTrue(stages[0].waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(stages.map(\.label), ["Signing in", "Setting up Plainpost Sync", "Connecting your accounts", "Ready"])
        // The sign-in sheet (email-passkey sign-in design §8): Apple, email, a passkey. The fake signs in with Apple.
        let apple = app.buttons["hosted-sign-in.apple"]
        XCTAssertTrue(apple.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertTrue(app.buttons["hosted-sign-in.email"].exists)
        attachScreenshot(app, named: "plainpost-sync-signing-in")
        apple.tap()
        let code = app.textFields["plainpost-sync.invite.code"]
        XCTAssertTrue(code.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Enter your invite code"].exists)
        code.tap()
        code.typeText("BETA-1")
        attachScreenshot(app, named: "plainpost-sync-invite")
        app.buttons["plainpost-sync.invite.continue"].tap()

        XCTAssertTrue(app.descendants(matching: .any)["plainpost-sync.working"].waitForExistence(timeout: 10), app.debugDescription)
        attachScreenshot(app, named: "plainpost-sync-setting-up")
        let searchContinue = app.buttons["plainpost-sync.search.continue"]
        XCTAssertTrue(searchContinue.waitForExistence(timeout: 30), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Search inside messages"].exists)
        attachScreenshot(app, named: "plainpost-sync-search")
        searchContinue.tap()

        // Turn-on offers a recovery key once (P2-6); this run leaves it for later.
        let recoveryKeyLater = app.buttons["plainpost-sync.recovery-key.not-now"]
        XCTAssertTrue(recoveryKeyLater.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Save a recovery key"].exists)
        attachScreenshot(app, named: "plainpost-sync-recovery-key")
        recoveryKeyLater.tap()

        // An Outlook account moves to Plainpost Sync like the others (P2-5): it is listed
        // with no "stays on this device" note.
        let outlook = app.descendants(matching: .any)["plainpost-sync.account.ada@outlook.example"]
        XCTAssertTrue(outlook.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertFalse(app.staticTexts["Outlook · stays on this device for now"].exists)
        attachScreenshot(app, named: "plainpost-sync-checklist")
        app.buttons["plainpost-sync.accounts.continue"].tap()

        let password = app.secureTextFields["plainpost-sync.gmail.password"]
        XCTAssertTrue(password.waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Gmail needs an app password for Plainpost Sync. Google asks for 2-Step Verification first."].exists)
        attachScreenshot(app, named: "plainpost-sync-gmail-step")
        password.tap()
        password.typeText("abcd efgh ijkl mnop")
        app.buttons["plainpost-sync.gmail.continue"].tap()

        // The Google Calendar row, as on the Mac: Ready waits for it (or Continue).
        let calendar = app.buttons["plainpost-sync.calendar.connect"]
        XCTAssertTrue(calendar.waitForExistence(timeout: 20), app.debugDescription)
        attachScreenshot(app, named: "plainpost-sync-calendar-row")
        calendar.tap()

        XCTAssertTrue(app.staticTexts["Remind Me and Send Later are on."].waitForExistence(timeout: 20), app.debugDescription)
        XCTAssertTrue(app.staticTexts["Syncing your mail"].exists)
        attachScreenshot(app, named: "plainpost-sync-ready")
        app.buttons["plainpost-sync.done"].tap()
        XCTAssertTrue(app.staticTexts["Remind Me and Send Later are on."].waitForNonExistence(timeout: 10), "Done closes the flow")
    }

    private func attachScreenshot(_ app: XCUIApplication, named name: String) {
        let attachment = XCTAttachment(screenshot: app.screenshot())
        attachment.name = name
        attachment.lifetime = .keepAlways
        add(attachment)
    }

    /// The split-view root is iPad-only until sub-project 3; iPhone runs the native shell,
    /// covered by MobileMailUITests.
    private func requireSplitViewRoot() throws {
        try XCTSkipIf(isPhone, "The split-view root is iPad-only; MobileMailUITests covers iPhone")
    }

    /// A mailbox row by its subject: a combined button on iPhone, a text on iPad.
    private func mailRow(_ subject: String, in app: XCUIApplication) -> XCUIElement {
        isPhone
            ? app.buttons.matching(NSPredicate(format: "label CONTAINS %@", subject)).firstMatch
            : app.staticTexts[subject]
    }

    /// Back until Mailboxes is on screen (iPhone).
    private func showMailboxes(in app: XCUIApplication) {
        for _ in 0..<4 where !app.navigationBars["Mailboxes"].exists {
            app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()
        }
        XCTAssertTrue(app.navigationBars["Mailboxes"].waitForExistence(timeout: 5))
    }

    private func pullToRefresh(in app: XCUIApplication) {
        // Start on the first mail row: the top of the list's frame is under the category chips,
        // a horizontal scroll view that never reaches the list's pull. Straight down is Refresh
        // (`MobilePullMenu.mailboxList`: left on the way is Search, right Command).
        // An empty list ("You're all done") has no row: start a third of the way down the screen.
        let firstRow = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH %@", "mailbox.row.")).firstMatch
        let start = firstRow.exists
            ? firstRow.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: 0.5))
            : app.windows.firstMatch.coordinate(withNormalizedOffset: CGVector(dx: 0.6, dy: 0.3))
        start.press(forDuration: 0.05, thenDragTo: start.withOffset(CGVector(dx: 0, dy: 320)),
                    withVelocity: .slow, thenHoldForDuration: 0.3)
        XCTAssertFalse(app.descendants(matching: .any)["search.field"].firstMatch.waitForExistence(timeout: 1),
                       "the pull opened Search, not Refresh: the pull menu's order changed")
    }

    private func waitForArchivedCount(_ count: Int) async throws -> Bool {
        for _ in 0..<30 {
            if try await mailFixture("state").archivedCount == count { return true }
            try await Task.sleep(for: .seconds(1))
        }
        return false
    }

    /// Another simulator session can temporarily foreground a different app
    /// while accessibility queries are in flight. Re-activate Plainpost and
    /// wait for the requested control to become tappable before interacting.
    private func waitForHittable(_ element: XCUIElement, in app: XCUIApplication) -> Bool {
        app.activate()
        let expectation = XCTNSPredicateExpectation(
            predicate: NSPredicate(format: "exists == true AND hittable == true"),
            object: element
        )
        return XCTWaiter.wait(for: [expectation], timeout: 15) == .completed
    }

    override func setUpWithError() throws {
        continueAfterFailure = false
    }

    override func tearDownWithError() throws {
        XCUIDevice.shared.orientation = .portrait
    }

    /// The launch wait tolerates a loaded host but never hides a real
    /// failure: an app that stops running fails at once, and an app that runs
    /// but never shows its first screen fails at the budget.
    func testLaunchWaitKeepsWaitingOnlyWhileTheAppRunsWithinItsBudget() {
        XCTAssertEqual(Self.launchWaitDecision(appIsRunning: true, elapsed: 0), .keepWaiting)
        XCTAssertEqual(Self.launchWaitDecision(appIsRunning: true, elapsed: 60), .keepWaiting,
                       "a loaded host can take longer than the old 45 s")
        XCTAssertEqual(Self.launchWaitDecision(appIsRunning: false, elapsed: 1), .appStopped,
                       "a crash at launch must fail now, not after the budget")
        XCTAssertEqual(Self.launchWaitDecision(appIsRunning: true, elapsed: Self.launchTimeout), .timedOut)
        XCTAssertEqual(Self.launchWaitDecision(appIsRunning: false, elapsed: Self.launchTimeout), .appStopped)
    }

    func testCleanLocalLaunchOffersProviderSetupWithoutPlainpostSignIn() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_LOCAL_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launch()

        XCTAssertTrue(waitForLaunch(app.buttons["onboarding.welcome.start"], in: app))
        XCTAssertFalse(app.buttons["account.sign-in-with-apple"].exists)
    }

    func testLocalRouteFailureCanRetryWithoutPlainpostSignIn() {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_LOCAL_MAIL_UI_ACCEPTANCE"] = UUID().uuidString
        app.launchEnvironment["PLAINPOST_LOCAL_ROUTE_FAIL_ONCE"] = "1"
        app.launch()

        let retry = app.buttons["local-mail.retry-route"]
        XCTAssertTrue(waitForLaunch(retry, in: app))
        XCTAssertTrue(app.staticTexts["Mail unavailable"].exists)
        retry.tap()

        XCTAssertTrue(waitForLaunch(app.buttons["onboarding.welcome.start"], in: app))
        XCTAssertFalse(app.buttons["account.sign-in-with-apple"].exists)
    }

    func testStandaloneDirectMailCleanInstallToRestart() async throws {
        try XCTSkipUnless(isPhone, "The Direct end-to-end run targets the iPhone shell")
        // Only Scripts/test-ios-standalone-mail-e2e.sh starts the IMAP/SMTP fixture this run
        // talks to; that script fails on a skip, so the gate itself still has to pass.
        try XCTSkipUnless(ProcessInfo.processInfo.environment["PLAINPOST_MAIL_FIXTURE_CONTROL"] != nil,
                          "Run by Scripts/test-ios-standalone-mail-e2e.sh, which starts the mail fixture")
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_STANDALONE_MAIL_E2E"] = "1"
        app.launchEnvironment["PLAINPOST_AI_AVAILABILITY_UI_ACCEPTANCE"] = "model-not-ready"
        for key in ["IMAP_PORT", "SMTP_PORT", "IMAP_ANCHOR", "SMTP_ANCHOR"] {
            let name = "PLAINPOST_MAIL_FIXTURE_\(key)"
            app.launchEnvironment[name] = try XCTUnwrap(ProcessInfo.processInfo.environment[name])
        }
        app.launch()
        XCTAssertTrue(waitForLaunch(app.buttons["onboarding.welcome.start"], in: app))
        XCTAssertFalse(app.buttons["account.sign-in-with-apple"].exists)
        XCTAssertFalse(app.staticTexts["Sync Node required"].exists)
        XCTAssertFalse(app.navigationBars["Notification Producer"].exists,
                       "Standalone local mail must not present Node notification enrollment")

        let initial = try await mailFixture("state")
        XCTAssertEqual(initial.smtpDataCount, 0)
        app.buttons["onboarding.welcome.start"].tap()
        let connect = try connectFixtureAccount("reader@example.test", in: app)
        snap("00-account-connecting")
        finishOnboarding(in: app, allowingNotifications: true)
        let setupFailure = app.staticTexts.matching(
            NSPredicate(format: "label BEGINSWITH %@", "Account verification failed.")
        ).firstMatch
        for attempt in 0..<120 where !app.staticTexts["Availability"].exists {
            if setupFailure.exists { XCTFail(setupFailure.label); return }
            if attempt == 30, connect.exists, connect.isEnabled {
                XCTFail("Connect Account remained enabled after tapping; setup did not start")
                return
            }
            try await Task.sleep(for: .seconds(1))
        }
        XCTAssertTrue(app.staticTexts["Availability"].exists, app.debugDescription)
        let afterSetup = try await mailFixture("state")
        XCTAssertEqual(afterSetup.smtpDataCount, 0, "setup logs in to SMTP and sends nothing")
        if ProcessInfo.processInfo.environment["PLAINPOST_SETUP_ONLY"] == "1" {
            app.terminate()
            return
        }
        let passwordPrompt = XCUIApplication(bundleIdentifier: "com.apple.springboard").buttons["Not Now"]
        if passwordPrompt.waitForExistence(timeout: 5) { passwordPrompt.tap() }
        else if app.buttons["Not Now"].exists { app.buttons["Not Now"].tap() }

        // First sync: the core imported the fixture's one message.
        let availability = app.buttons["Alice, Availability"]
        XCTAssertTrue(waitForLaunch(availability, in: app),
                      "the cached message is not reachable after Direct account setup")
        snap("01-first-sync-inbox")
        availability.tap()
        let messageSubject = app.staticTexts["mailbox.reader.subject"]
        XCTAssertTrue(messageSubject.waitForExistence(timeout: 10))
        XCTAssertEqual(messageSubject.label, "Availability")
        XCTAssertEqual(app.staticTexts.matching(identifier: "mailbox.reader.subject").count, 1,
                       "the reader must show the subject once on iPhone")
        XCTAssertGreaterThanOrEqual(messageSubject.frame.minY, app.navigationBars.firstMatch.frame.maxY,
                                    "the subject must clear the navigation bar")
        snap("02-conversation-open")
        // Opening reads it, on the server too (the core's seen push).
        let readOnServer = try await waitForFixture { $0.flags("INBOX", "Availability")?.contains("\\Seen") == true }
        XCTAssertTrue(readOnServer, "opening the message did not set \\Seen on the server")

        // Mark Unread (the bar's button, or ⌃⌄ when Customize Actions moved it) leaves the reader.
        let markUnread = app.buttons["conversation.toolbar.mark-unread"]
        if markUnread.waitForExistence(timeout: 3) {
            markUnread.tap()
        } else {
            app.buttons["conversation.toolbar.actions"].tap()
            app.buttons["conversation.more.markUnread"].tap()
        }
        let unreadOnServer = try await waitForFixture { $0.flags("INBOX", "Availability")?.contains("\\Seen") == false }
        XCTAssertTrue(unreadOnServer, "Mark Unread did not clear \\Seen on the server")
        snap("03-marked-unread")
        if !messageSubject.exists {
            XCTAssertTrue(availability.waitForHittable(timeout: 10), "the list is missing after Mark Unread")
            availability.tap()
            XCTAssertTrue(messageSubject.waitForExistence(timeout: 10))
        }
        let readAgain = try await waitForFixture { $0.flags("INBOX", "Availability")?.contains("\\Seen") == true }
        XCTAssertTrue(readAgain, "opening it again did not mark it read")
        snap("04-read-again")

        // Flag and unflag through the core's MailboxAction, on the server too.
        let star = app.buttons["conversation.toolbar.star"]
        XCTAssertTrue(star.waitForExistence(timeout: 5), "the conversation has no Star")
        star.tap()
        XCTAssertTrue(waitForValue("Starred", of: star, timeout: 15), "flag did not apply: \(star.debugDescription)")
        let flagged = try await waitForFixture { $0.flags("INBOX", "Availability")?.contains("\\Flagged") == true }
        XCTAssertTrue(flagged, "Star did not set \\Flagged on the server")
        snap("05-flagged")
        star.tap()
        XCTAssertTrue(waitForValue("Not starred", of: star, timeout: 15), "unflag did not apply")
        let unflagged = try await waitForFixture { $0.flags("INBOX", "Availability")?.contains("\\Flagged") == false }
        XCTAssertTrue(unflagged, "Unstar did not clear \\Flagged on the server")
        snap("06-unflagged")

        app.buttons["conversation.toolbar.ai"].tap()
        let chat = app.buttons["ask-mail.close"]
        XCTAssertTrue(chat.waitForExistence(timeout: 10), "the conversation chat is missing")
        chat.tap()
        XCTAssertTrue(chat.waitForNonExistence(timeout: 10), "the ✦ sheet closes")
        app.buttons["conversation.toolbar.reply"].tap()
        // Reply opens as a card; the full page has the To token (a reply keeps its subject unshown).
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForExistence(timeout: 10), app.debugDescription)
        app.buttons["compose.expand"].tap()
        XCTAssertTrue(app.buttons["compose.token.to.alice@example.com"].waitForExistence(timeout: 10), app.debugDescription)
        // Contacts authorization can interrupt the first tap as the composer
        // loads its local address book. Retry the editor tap after the alert.
        let replyBody = app.textViews.firstMatch
        XCTAssertTrue(replyBody.waitForExistence(timeout: 10))
        focusComposerBody(replyBody, in: app)
        replyBody.typeText("Standalone reply body")
        XCTAssertTrue((replyBody.value as? String)?.contains("Standalone reply body") == true,
                      "reply editor did not accept text after a tap in its blank area")
        let sendReply = app.buttons["compose.send"]
        XCTAssertTrue(sendReply.waitForEnabled(timeout: 10))
        sendReply.tap()
        XCTAssertTrue(app.buttons["compose.close"].waitForNonExistence(timeout: 15),
                      "the reply composer remained open after scheduling Send")
        // A send that went is no toast ("Sent" is gone): the countdown ends and SMTP gets the message.
        XCTAssertTrue(app.descendants(matching: .any)["composer.send-status.pending"].waitForNonExistence(timeout: 60),
                      "direct-account reply did not leave its Undo window")
        let replySendArrived = try await waitForSMTPData(1)
        XCTAssertTrue(replySendArrived, "reply did not submit exactly one SMTP DATA")
        snap("07-reply-sent")
        app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 10),
                      "reader Back did not return to the mailbox list")
        XCTAssertTrue(app.buttons["Alice, Availability"].waitForHittable(timeout: 10),
                      "message list is not visible after reading")

        // New mail on the server, fetched by pull to refresh.
        let afterInjection = try await mailFixture("inject")
        XCTAssertTrue(afterInjection.injected)
        let injectedMessage = app.buttons["Sender, Incremental fixture"]
        pullToRefresh(in: app)
        snap("08-pull-to-refresh")
        XCTAssertTrue(injectedMessage.waitForExistence(timeout: 30),
                      "the injected message did not arrive through Direct mail sync")
        snap("09-pull-to-refresh-new-mail")
        app.buttons["mail.nav.search"].tap()
        let search = app.descendants(matching: .any)["search.field"].firstMatch
        XCTAssertTrue(search.waitForExistence(timeout: 10))
        search.typeText("Incremental")
        let searchResult = app.descendants(matching: .any)
            .matching(NSPredicate(format: "label == %@", "Incremental fixture")).firstMatch
        XCTAssertTrue(searchResult.waitForExistence(timeout: 30), "incremental message missing from local search")
        XCTAssertFalse(app.buttons["Alice, Availability"].exists)
        search.buttons["Clear text"].tap()
        XCTAssertTrue(searchResult.waitForNonExistence(timeout: 10),
                      "the previous result remained after clearing search")
        search.typeText("Post")
        XCTAssertEqual(search.value as? String, "Post")
        XCTAssertTrue(searchResult.waitForExistence(timeout: 30),
                      "Post sender address did not find the seeded message: \(app.debugDescription)")
        XCTAssertFalse(app.staticTexts["Check your search"].exists,
                       "Post search reached query validation instead of local results")
        app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()

        // Archive (Done) from the row's swipe: the server moves it to Archive after the Undo window.
        let incremental = app.buttons["Sender, Incremental fixture"]
        incremental.swipeLeft()
        app.buttons["mailbox.row.swipe.done"].firstMatch.tap()
        let archived = try await waitForArchivedCount(1)
        XCTAssertTrue(archived, "archive committed after the Undo window")
        snap("10-archived")
        let afterArchive = try await mailFixture("state")
        XCTAssertEqual(afterArchive.deletedCount, 1, "archive must take the message out of INBOX")

        // Delete, Undo inside the window (nothing reaches the server), then delete for real.
        app.buttons["Alice, Availability"].tap()
        // Delete is in the conversation's ⌃⌄; Done archives.
        app.buttons["conversation.toolbar.actions"].tap()
        app.buttons["conversation.more.delete"].tap()
        let undoDelete = app.buttons["mailbox.undo"]
        XCTAssertTrue(undoDelete.waitForExistence(timeout: 5), "Delete offered no Undo")
        snap("11-delete-undo-offered")
        undoDelete.tap()
        // Undo brings the row back, and the reader the delete left when nothing moved since.
        for _ in 0..<15 where !messageSubject.exists && !app.buttons["Alice, Availability"].exists {
            try await Task.sleep(for: .seconds(1))
        }
        snap("12-delete-undone")
        if messageSubject.exists {
            XCTAssertEqual(messageSubject.label, "Availability", "Undo reopened another message")
            app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()
        }
        XCTAssertTrue(app.buttons["Alice, Availability"].waitForExistence(timeout: 15), "Undo did not restore the message")
        let afterUndo = try await mailFixture("state")
        XCTAssertEqual(afterUndo.deletedCount, 1, "an undone delete must not reach the server")
        app.buttons["Alice, Availability"].tap()
        app.buttons["conversation.toolbar.actions"].tap()
        app.buttons["conversation.more.delete"].tap()
        let deleteArrived = try await waitForDeletedCount(2)
        XCTAssertTrue(deleteArrived, "explicit delete did not take a second message out of INBOX")
        let trashed = try await waitForFixture { $0.trashCount == 1 }
        XCTAssertTrue(trashed, "the deleted message is not in the server's Trash")
        let deleteFailure = app.alerts.firstMatch
        if deleteFailure.waitForExistence(timeout: 3) {
            XCTFail("delete showed a failure: \(deleteFailure.label) — \(deleteFailure.staticTexts.allElementsBoundByIndex.map(\.label))")
            deleteFailure.buttons.firstMatch.tap()
        }
        XCTAssertTrue(app.buttons["Alice, Availability"].waitForNonExistence(timeout: 15),
                      "deleted message remained in the inbox")
        snap("13-deleted")

        // Move to Junk (Mark Spam): the server moves it to the \Junk folder.
        _ = try await mailFixture("deliver?subject=Junk%20candidate")
        let junkCandidate = app.buttons["Sender, Junk candidate"]
        if !junkCandidate.waitForExistence(timeout: 5) { pullToRefresh(in: app) }
        XCTAssertTrue(junkCandidate.waitForExistence(timeout: 30), "the Junk candidate did not arrive")
        junkCandidate.tap()
        XCTAssertTrue(messageSubject.waitForExistence(timeout: 10))
        app.buttons["conversation.toolbar.actions"].tap()
        let markSpam = app.buttons["conversation.more.spam"]
        XCTAssertTrue(markSpam.waitForExistence(timeout: 5), "⌃⌄ has no Mark Spam: \(app.debugDescription)")
        markSpam.tap()
        let junked = try await waitForFixture { $0.junkCount == 1 }
        XCTAssertTrue(junked, "Mark Spam did not move the message to the server's Junk")
        XCTAssertTrue(app.buttons["Sender, Junk candidate"].waitForNonExistence(timeout: 15),
                      "the junked message remained in the inbox")
        snap("14-moved-to-junk")
        if messageSubject.exists { app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap() }
        tapDrawerRow("spam", in: app)
        XCTAssertTrue(app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "Junk candidate"))
            .firstMatch.waitForExistence(timeout: 30), "the junked message is not in Spam")
        snap("15-spam-mailbox")

        // Compose, close (the draft saves), find it in Drafts, open it and send it.
        try composeFixtureMessage(subject: "Accepted fixture send", app: app, send: false)
        let close = app.buttons["compose.close"]
        XCTAssertTrue(close.waitForHittable(timeout: 10))
        close.tap()
        XCTAssertTrue(close.waitForNonExistence(timeout: 10), "Close did not close the composer")
        tapDrawerRow("drafts", in: app)
        let draftRow = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "Accepted fixture send")).firstMatch
        XCTAssertTrue(draftRow.waitForExistence(timeout: 15), "the closed composer's draft is not in Drafts: \(app.debugDescription)")
        snap("16-draft-saved")
        draftRow.tap()
        let sendDraft = app.buttons["compose.send"]
        XCTAssertTrue(sendDraft.waitForEnabled(timeout: 15), "the draft did not open in the composer: \(app.debugDescription)")
        snap("17-draft-reopened")
        sendDraft.tap()
        // A send that went is no toast ("Sent" is gone): the countdown ends and SMTP gets the message.
        XCTAssertTrue(app.descendants(matching: .any)["composer.send-status.pending"].waitForNonExistence(timeout: 60),
                      "accepted send did not leave its Undo window")
        let acceptedSendArrived = try await waitForSMTPData(2)
        XCTAssertTrue(acceptedSendArrived)
        let sentCopy = try await waitForFixture { $0.subjects("Sent").contains("Accepted fixture send") }
        XCTAssertTrue(sentCopy, "the send left no copy in the server's Sent")

        // A relaunch: the Sent copy is there once. From here, leaving for the background runs
        // the background refresh (the Simulator never launches a BGTask).
        app.terminate()
        app.launchEnvironment["PLAINPOST_E2E_BACKGROUND_REFRESH"] = "1"
        // Compose opens with a small PDF attached from here on (UI tests can't drive the picker).
        app.launchEnvironment["PLAINPOST_UI_TEST_COMPOSE_ATTACHMENT"] = "dossier.pdf"
        app.launch()
        XCTAssertTrue(waitForLaunch(app.navigationBars["Inbox"], in: app))
        XCTAssertFalse(app.buttons["account.sign-in-with-apple"].exists)
        openSentMailbox(in: app)
        let acceptedRow = app.buttons.matching(
            NSPredicate(format: "label CONTAINS %@", "Accepted fixture send")
        )
        XCTAssertTrue(acceptedRow.firstMatch.waitForExistence(timeout: 30),
                      "accepted send is missing from Sent after restart")
        XCTAssertEqual(acceptedRow.count, 1, "accepted send appears more than once in Sent")
        snap("18-sent-copy-after-restart")

        // What was sent shows in Sent as it went out, at once: its attachment, listed once,
        // under the folder's chip and no "Sent" label beside it.
        try composeFixtureMessage(subject: "Attached fixture send", app: app)
        // A send that went is no toast ("Sent" is gone): the countdown ends and SMTP gets the message.
        XCTAssertTrue(app.descendants(matching: .any)["composer.send-status.pending"].waitForNonExistence(timeout: 60),
                      "the attached send did not leave its Undo window")
        let attachedSendArrived = try await waitForSMTPData(3)
        XCTAssertTrue(attachedSendArrived, "the attached send did not submit exactly one SMTP DATA")
        openSentMailbox(in: app)
        let attachedRow = app.buttons.matching(NSPredicate(format: "label CONTAINS %@", "Attached fixture send"))
        XCTAssertTrue(attachedRow.firstMatch.waitForExistence(timeout: 30), "the attached send is missing from Sent")
        XCTAssertEqual(attachedRow.count, 1, "the attached send appears more than once in Sent")
        attachedRow.firstMatch.tap()
        let attachedFile = app.descendants(matching: .any).matching(NSPredicate(format: "label CONTAINS %@", "dossier.pdf")).firstMatch
        XCTAssertTrue(attachedFile.waitForExistence(timeout: 20), "Sent shows no attachment: \(app.debugDescription)")
        XCTAssertFalse(app.descendants(matching: .any)["Label Sent"].exists, "a \"Sent\" label beside the folder: \(app.debugDescription)")
        snap("18b-sent-copy-with-attachment")
        app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()

        // New mail found by a background pass raises a local notification.
        XCUIDevice.shared.press(.home)
        _ = try await mailFixture("deliver?subject=Background%20fixture")
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let banner = springboard.descendants(matching: .any)
            .matching(NSPredicate(format: "label CONTAINS %@", "Background fixture")).firstMatch
        XCTAssertTrue(banner.waitForExistence(timeout: 60), "the background pass raised no notification: \(springboard.debugDescription)")
        snap("19-background-notification")
        app.activate()
        tapDrawerRow("inbox", in: app)
        XCTAssertTrue(app.buttons["Sender, Background fixture"].waitForExistence(timeout: 20),
                      "the background pass's message is not in the inbox")
        snap("20-background-mail-in-inbox")

        _ = try await mailFixture("ambiguous")
        try composeFixtureMessage(subject: "Uncertain fixture send", app: app)
        XCTAssertTrue(app.descendants(matching: .any)["composer.send-status.uncertain"].waitForExistence(timeout: 60),
                      "ambiguous SMTP acknowledgement did not reach uncertain status")
        let uncertainSendArrived = try await waitForSMTPData(4)
        XCTAssertTrue(uncertainSendArrived)
        snap("21-uncertain-send")
        app.terminate()
        app.launch()
        XCTAssertTrue(app.descendants(matching: .any)["composer.send-status.uncertain"].waitForExistence(timeout: 30),
                      "uncertain send status was not restored from durable storage")
        openSentMailbox(in: app)
        XCTAssertEqual(app.buttons.matching(
            NSPredicate(format: "label CONTAINS %@", "Accepted fixture send")
        ).count, 1)
        XCTAssertEqual(app.buttons.matching(
            NSPredicate(format: "label CONTAINS %@", "Uncertain fixture send")
        ).count, 0, "uncertain SMTP outcome must not be shown as Sent")
        let afterUncertainRelaunch = try await mailFixture("state")
        XCTAssertEqual(afterUncertainRelaunch.smtpDataCount, 4, "uncertain send must not submit DATA again on relaunch")
        _ = try await mailFixture("offline")
        // Foregrounding a cached Direct account triggers its normal sync even
        // when the compact toolbar hides the manual Sync action.
        app.terminate()
        app.launch()
        XCTAssertTrue(waitForLaunch(app.navigationBars["Inbox"], in: app))
        let retrySync = app.buttons["direct-mail.retry-sync"]
        XCTAssertTrue(retrySync.waitForExistence(timeout: 90),
                      "offline sync did not show a visible retry state")
        snap("22-offline-retry")
        retrySync.tap()
        XCTAssertTrue(retrySync.waitForExistence(timeout: 90),
                      "retry did not return to a visible offline state")
        showMailboxes(in: app)
        // Activity is the last section of a list taller than the screen: scroll to it, then back.
        let mailboxList = app.collectionViews.firstMatch
        let syncFailure = app.descendants(matching: .any)["mailboxes.activity.host-sync-failure"]
        for _ in 0..<3 where !syncFailure.exists { mailboxList.swipeUp() }
        XCTAssertTrue(syncFailure.waitForExistence(timeout: 30),
                      "the Activity section shows the failed sync")
        let smartInboxRow = app.buttons["mailboxes.row.inbox"]
        for _ in 0..<3 where !smartInboxRow.isHittable { mailboxList.swipeDown() }
        smartInboxRow.tap()
        XCTAssertTrue(app.navigationBars["Inbox"].exists,
                      "retry left the selected Direct account")
        XCTAssertFalse(app.buttons["account.sign-in-with-apple"].exists)
        // A relaunch can restore the default mailbox. Open Sent explicitly
        // before checking that its accepted message is still cached offline.
        openSentMailbox(in: app)
        let cachedSent = app.buttons.matching(
            NSPredicate(format: "label CONTAINS %@", "Accepted fixture send")
        ).firstMatch
        XCTAssertTrue(cachedSent.waitForExistence(timeout: 10), "offline Sent row is unavailable")
        cachedSent.tap()
        XCTAssertTrue(app.staticTexts["Fixture body"].waitForExistence(timeout: 10),
                      "confirmed Sent message cannot be read from cache while offline")
        let afterOffline = try await mailFixture("state")
        XCTAssertEqual(afterOffline.smtpDataCount, 4)
    }

    private struct MailFixtureState: Decodable {
        struct Message: Decodable {
            let subject: String
            let flags: [String]
        }

        let smtpDataCount: Int
        let imapLoginCount: Int
        let archivedCount: Int
        /// Messages that left INBOX (archived, deleted, moved to Junk).
        let deletedCount: Int
        let trashCount: Int
        let junkCount: Int
        let injected: Bool
        let offline: Bool
        /// Every mailbox's messages on the server, by name.
        let mailboxes: [String: [Message]]

        /// The flags of the message with `subject` in `mailbox`, nil when it isn't there.
        func flags(_ mailbox: String, _ subject: String) -> [String]? {
            mailboxes[mailbox]?.first { $0.subject == subject }?.flags
        }

        func subjects(_ mailbox: String) -> [String] { mailboxes[mailbox]?.map(\.subject) ?? [] }
    }

    /// Polls the fixture's state until `condition` holds, for up to `timeout` seconds.
    private func waitForFixture(timeout: Int = 30, _ condition: (MailFixtureState) -> Bool) async throws -> Bool {
        for _ in 0..<timeout {
            if condition(try await mailFixture("state")) { return true }
            try await Task.sleep(for: .seconds(1))
        }
        return false
    }

    /// A screenshot of the run's step into PLAINPOST_E2E_SCREENSHOTS (a host folder), when set.
    private func snap(_ name: String) {
        guard let folder = ProcessInfo.processInfo.environment["PLAINPOST_E2E_SCREENSHOTS"], !folder.isEmpty else { return }
        let data = XCUIScreen.main.screenshot().pngRepresentation
        try? FileManager.default.createDirectory(atPath: folder, withIntermediateDirectories: true)
        try? data.write(to: URL(fileURLWithPath: folder).appendingPathComponent("\(name).png"))
    }

    private func mailFixture(_ command: String) async throws -> MailFixtureState {
        let port = try XCTUnwrap(ProcessInfo.processInfo.environment["PLAINPOST_MAIL_FIXTURE_CONTROL"])
        let url = try XCTUnwrap(URL(string: "http://127.0.0.1:\(port)/\(command)"))
        let (data, _) = try await URLSession.shared.data(from: url)
        return try JSONDecoder().decode(MailFixtureState.self, from: data)
    }

    private func waitForSMTPData(_ count: Int) async throws -> Bool {
        for _ in 0..<60 {
            let state = try await mailFixture("state")
            if state.smtpDataCount == count { return true }
            try await Task.sleep(for: .seconds(1))
        }
        return false
    }

    private func waitForDeletedCount(_ count: Int) async throws -> Bool {
        for _ in 0..<30 {
            let state = try await mailFixture("state")
            if state.deletedCount == count { return true }
            try await Task.sleep(for: .seconds(1))
        }
        return false
    }

    /// Add Another Account after the first add replaced the runtime: the second account joins
    /// the running one, not the runtime the first was added on.
    func testTwoAccountsAddedInOnboardingBothArrive() throws {
        try XCTSkipUnless(ProcessInfo.processInfo.environment["PLAINPOST_MAIL_FIXTURE_CONTROL"] != nil,
                          "Run by Scripts/test-ios-standalone-mail-e2e.sh, which starts the mail fixture")
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_STANDALONE_MAIL_E2E"] = "1"
        app.launchEnvironment["PLAINPOST_AI_AVAILABILITY_UI_ACCEPTANCE"] = "model-not-ready"
        for key in ["IMAP_PORT", "SMTP_PORT", "IMAP_ANCHOR", "SMTP_ANCHOR"] {
            let name = "PLAINPOST_MAIL_FIXTURE_\(key)"
            app.launchEnvironment[name] = try XCTUnwrap(ProcessInfo.processInfo.environment[name])
        }
        app.launch()
        XCTAssertTrue(waitForLaunch(app.buttons["onboarding.welcome.start"], in: app))
        app.buttons["onboarding.welcome.start"].tap()
        _ = try connectFixtureAccount("reader@example.test", in: app)
        let ready = app.descendants(matching: .any)["setup.ready"]
        XCTAssertTrue(ready.waitForExistence(timeout: 60), app.debugDescription)
        // Continue comes only once the new runtime is in: the next page belongs to it.
        XCTAssertTrue(app.buttons["setup.connected.continue"].waitForEnabled(timeout: 30), app.debugDescription)
        app.buttons["setup.addAnother"].tap()
        _ = try connectFixtureAccount("second@example.test", in: app)
        let secondReady = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "second@example.test")).firstMatch
        XCTAssertTrue(secondReady.waitForExistence(timeout: 60), app.debugDescription)
        XCTAssertFalse(app.descendants(matching: .any)["setup.error"].exists, app.debugDescription)
        finishOnboarding(in: app)
        let avatar = app.descendants(matching: .any)["mail.nav.avatar"]
        XCTAssertTrue(avatar.waitForExistence(timeout: 60), app.debugDescription)
        avatar.tap()
        for address in ["reader@example.test", "second@example.test"] {
            let row = app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", address)).firstMatch
            XCTAssertTrue(row.waitForExistence(timeout: 20), "\(address) is in the running runtime: \(app.debugDescription)")
        }
    }

    /// Add your email for an address on the mail fixture, through Server settings, up to Connect.
    @discardableResult
    private func connectFixtureAccount(_ address: String, in app: XCUIApplication) throws -> XCUIElement {
        let other = app.buttons["setup.provider.other"]
        if other.waitForExistence(timeout: 10) { other.tap() }
        let email = app.textFields["setup.email"]
        XCTAssertTrue(email.waitForExistence(timeout: 10), app.debugDescription)
        email.tap()
        email.typeText(address)
        app.buttons["setup.continue"].tap()
        XCTAssertTrue(app.descendants(matching: .any)["setup.serverSettings"].waitForExistence(timeout: 30), app.debugDescription)
        // A route with its own password keeps Server settings collapsed.
        if !app.textFields["setup.server.username"].waitForExistence(timeout: 2) {
            app.buttons["Server settings"].firstMatch.tap()
        }
        enterServerField("reader@example.test", identifier: "setup.server.username", in: app, replacing: true)
        enterServerField("127.0.0.1", identifier: "setup.server.imapHost", in: app, replacing: true)
        enterServerField(try XCTUnwrap(ProcessInfo.processInfo.environment["PLAINPOST_MAIL_FIXTURE_IMAP_PORT"]), identifier: "setup.server.imapPort", in: app, replacing: true)
        enterServerField("incoming", identifier: "setup.server.imapPassword", in: app, secure: true)
        enterServerField("127.0.0.1", identifier: "setup.server.smtpHost", in: app, replacing: true)
        enterServerField(try XCTUnwrap(ProcessInfo.processInfo.environment["PLAINPOST_MAIL_FIXTURE_SMTP_PORT"]), identifier: "setup.server.smtpPort", in: app, replacing: true)
        let same = app.switches["setup.server.sameAsIncoming"]
        for _ in 0..<6 where !same.isHittable { app.scrollViews.firstMatch.swipeUp() }
        if (same.value as? String) == "1" { same.switches.firstMatch.tap() }
        enterServerField("outgoing", identifier: "setup.server.smtpPassword", in: app, secure: true)
        let connect = app.buttons["setup.connect"]
        for _ in 0..<6 where !connect.isHittable { app.scrollViews.firstMatch.swipeUp() }
        XCTAssertTrue(connect.waitForEnabled(timeout: 10), app.debugDescription)
        connect.tap()
        return connect
    }

    /// A field of Server settings, scrolled to and typed in.
    private func enterServerField(
        _ value: String, identifier: String, in app: XCUIApplication, secure: Bool = false, replacing: Bool = false
    ) {
        let field = (secure ? app.secureTextFields : app.textFields)[identifier]
        for _ in 0..<8 where !field.exists || !field.isHittable { app.scrollViews.firstMatch.swipeUp() }
        XCTAssertTrue(field.waitForExistence(timeout: 5), "setup field \(identifier): \(app.debugDescription)")
        field.tap()
        guard replacing else {
            field.typeText(value)
            return
        }
        // The cursor lands where the tap fell, and a prefilled value has to go from its end. A tap
        // can still land mid-text (the delete then leaves a prefix): check, and try again.
        for _ in 0..<3 {
            field.coordinate(withNormalizedOffset: CGVector(dx: 0.97, dy: 0.5)).tap()
            field.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: 40) + value)
            if secure || (field.value as? String) == value { return }
        }
        XCTFail("setup field \(identifier) holds \(String(describing: field.value)), not \(value)")
    }

    /// Past the steps after Add your email: each has Skip. With `allowingNotifications`, the
    /// notifications step is answered on the way: All mail, Turn On Notifications, and Allow.
    private func finishOnboarding(in app: XCUIApplication, allowingNotifications: Bool = false) {
        // You're all set's Continue (Add your email's is setup.continue).
        let continueButton = app.buttons["setup.connected.continue"]
        let problem = app.descendants(matching: .any)["setup.error"]
        for _ in 0..<60 where !continueButton.exists && !problem.exists { Thread.sleep(forTimeInterval: 1) }
        XCTAssertFalse(problem.exists, "setup failed: \(problem.label) \(app.debugDescription)")
        XCTAssertTrue(continueButton.exists, "setup never finished: \(app.debugDescription)")
        XCTAssertTrue(continueButton.waitForEnabled(timeout: 30), app.debugDescription)
        continueButton.tap()
        let skip = app.buttons["onboarding.skip"]
        // Get Me To Zero has Skip only while it waits; with mail in, its way out is Do this later.
        let later = app.buttons["getMeToZero.cancel"]
        let turnOn = app.buttons["onboarding.devices.notifications"]
        for _ in 0..<8 {
            if allowingNotifications, turnOn.waitForExistence(timeout: 2) {
                let allMail = app.descendants(matching: .any)["onboarding.devices.notify"].buttons["All mail"]
                if allMail.exists { allMail.tap() }
                turnOn.tap()
                let allow = XCUIApplication(bundleIdentifier: "com.apple.springboard").alerts.buttons["Allow"]
                if allow.waitForExistence(timeout: 10) { allow.tap() }
                XCTAssertTrue(app.descendants(matching: .any)["onboarding.devices.notifications.on"].waitForExistence(timeout: 10),
                              "notifications did not turn on: \(app.debugDescription)")
                snap("00b-notifications-on")
            }
            // Sync has no Skip: its Not now moves on.
            let syncNotNow = app.buttons["onboarding.sync.notNow"]
            if skip.waitForExistence(timeout: 5) { skip.tap() }
            else if syncNotNow.exists { syncNotNow.tap() }
            else if later.exists { later.tap() }
            else { break }
            Thread.sleep(forTimeInterval: 0.5)
        }
    }

    private func enterSetup(
        _ value: String, identifier: String, in app: XCUIApplication,
        secure: Bool = false, replacing: Bool = false
    ) {
        if app.keyboards.firstMatch.exists {
            let dismiss = app.buttons["account-setup.dismiss-keyboard"].firstMatch
            if dismiss.waitForHittable(timeout: 3) {
                dismiss.tap()
                XCTAssertTrue(app.keyboards.firstMatch.waitForNonExistence(timeout: 5),
                              "setup keyboard stayed open before \(identifier)")
                // SwiftUI Form may still be finishing its keyboard-driven
                // relayout after the keyboard disappears from accessibility.
                Thread.sleep(forTimeInterval: 0.3)
            }
        }
        // iOS Form lazily removes rows from accessibility as they scroll out.
        // Resolve a new element after every scroll and keyboard-driven layout.
        let fields = secure ? app.secureTextFields : app.textFields
        let query = fields.matching(identifier: identifier)
        let form = app.collectionViews.firstMatch
        guard form.waitForExistence(timeout: 5) else {
            XCTFail("account setup Form is missing")
            return
        }
        let fieldOrder = [
            "account-setup.display-name", "account-setup.email", "account-setup.username",
            "account-setup.imap-host", "account-setup.imap-port", "account-setup.imap-password",
            "account-setup.smtp-host", "account-setup.smtp-port", "account-setup.smtp-password",
        ]
        guard let targetIndex = fieldOrder.firstIndex(of: identifier) else {
            XCTFail("unknown account setup field \(identifier)")
            return
        }
        var missedFocusCount = 0
        for _ in 0..<20 {
            if let visible = query.allElementsBoundByIndex.first(where: { $0.isHittable }) {
                visible.tap()
                let keyboard = app.keyboards.firstMatch
                if !keyboard.waitForExistence(timeout: 2) {
                    missedFocusCount += 1
                    if missedFocusCount < 4 {
                        Thread.sleep(forTimeInterval: 0.3)
                        continue
                    }
                    XCTFail("setup field \(identifier) did not receive keyboard focus")
                    return
                }
                let input = (replacing
                    ? String(repeating: XCUIKeyboardKey.delete.rawValue, count: 8)
                    : "") + value
                visible.typeText(input)
                return
            }
            let visibleIdentifiers = (
                app.textFields.allElementsBoundByIndex + app.secureTextFields.allElementsBoundByIndex
            ).filter(\.isHittable).map(\.identifier)
            let firstVisibleIndex = fieldOrder.firstIndex(where: visibleIdentifiers.contains)
            let pastTarget = firstVisibleIndex.map { $0 > targetIndex }
                ?? app.buttons["Connect Account"].isHittable
            let frame = form.frame
            let keyboardTop = app.keyboards.firstMatch.exists ? app.keyboards.firstMatch.frame.minY : frame.maxY
            let bottom = min(frame.maxY, keyboardTop) - 20
            let top = frame.minY + 20
            guard bottom - top > 80 else {
                // SwiftUI can briefly report the keyboard as covering the
                // whole Form while focus moves to the next row. A Form swipe
                // still scrolls and avoids treating that transient geometry
                // as a setup failure.
                if pastTarget { form.swipeDown() } else { form.swipeUp() }
                continue
            }
            let startY = pastTarget ? top + 35 : bottom - 35
            let endY = pastTarget ? min(startY + 100, bottom) : max(startY - 100, top)
            let start = form.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: (startY - frame.minY) / frame.height))
            let end = form.coordinate(withNormalizedOffset: CGVector(dx: 0.5, dy: (endY - frame.minY) / frame.height))
            start.press(forDuration: 0.05, thenDragTo: end, withVelocity: .slow, thenHoldForDuration: 0.1)
        }
        let visibleIdentifiers = (
            app.textFields.allElementsBoundByIndex + app.secureTextFields.allElementsBoundByIndex
        ).map(\.identifier).filter { $0.hasPrefix("account-setup.") }
        XCTContext.runActivity(named: "Setup field \(identifier) unavailable") { activity in
            let screenshot = XCTAttachment(screenshot: app.screenshot())
            screenshot.lifetime = .keepAlways
            activity.add(screenshot)
        }
        XCTFail("setup field \(identifier) did not become tappable; visible setup identifiers: \(visibleIdentifiers); keyboard: \(app.keyboards.firstMatch.exists)")
    }

    private func enter(_ value: String, in field: XCUIElement, replacing: Bool = false) {
        XCTAssertTrue(field.waitForExistence(timeout: 10))
        field.tap()
        let keyboard = XCUIApplication().keyboards.firstMatch
        if !keyboard.waitForExistence(timeout: 2) {
            field.tap()
            XCTAssertTrue(keyboard.waitForExistence(timeout: 5), "text field did not receive keyboard focus")
        }
        if replacing {
            field.typeText(String(repeating: XCUIKeyboardKey.delete.rawValue, count: 8))
        }
        field.typeText(value)
    }

    /// New Message to receiver@example.test with "Fixture body", sent unless `send` is false (left
    /// open in the composer).
    private func composeFixtureMessage(subject: String, app: XCUIApplication, send shouldSend: Bool = true) throws {
        if isPhone {
            app.buttons["mailbox.toolbar.compose"].tap()
            let recipient = app.textFields["To recipients"]
            XCTAssertTrue(recipient.waitForExistence(timeout: 5))
            // The shell asks for Contacts access on the To field's first focus, not when the
            // reply composer opens; answer it before typing, as focusComposerBody does.
            recipient.tap()
            answerContactsPrompt(waitingUpTo: 3)
            enter("receiver@example.test,", in: recipient)
            enter(subject, in: app.textFields["Subject"])
            enter("Fixture body", in: app.textViews.firstMatch)
            let send = app.buttons["compose.send"]
            XCTAssertTrue(send.waitForEnabled(timeout: 10))
            if shouldSend { send.tap() }
            return
        }
        tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        let recipient = app.textFields["To recipients"]
        if !recipient.waitForExistence(timeout: 5) {
            // A foreground sync can insert its retry banner while XCTest is
            // synthesizing the first toolbar tap. Retry after that layout
            // settles, while still failing if Compose remains unavailable.
            tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        }
        if !recipient.waitForExistence(timeout: 5) {
            XCTContext.runActivity(named: "Composer did not open after Compose") { activity in
                let screenshot = XCTAttachment(screenshot: app.screenshot())
                screenshot.lifetime = .keepAlways
                activity.add(screenshot)
                let hierarchy = XCTAttachment(string: app.debugDescription)
                hierarchy.lifetime = .keepAlways
                activity.add(hierarchy)
            }
        }
        enter("receiver@example.test", in: recipient)
        enter(subject, in: app.textFields["Subject"])
        enter("Fixture body", in: app.textViews.firstMatch)
        let send = app.buttons["Send"]
        XCTAssertTrue(send.waitForEnabled(timeout: 10))
        if shouldSend { send.tap() }
    }

    private func openSentMailbox(in app: XCUIApplication) {
        if isPhone {
            tapDrawerRow("sent", in: app)
            return
        }
        let sent = app.descendants(matching: .any)["mailbox.sidebar.sent"].firstMatch
        if !sent.isHittable {
            let backToSidebar = app.navigationBars.buttons["BackButton"].firstMatch
            if backToSidebar.exists && backToSidebar.isHittable {
                backToSidebar.tap()
            } else {
                app.swipeRight()
            }
        }
        let sidebarList = app.collectionViews.firstMatch
        // Sidebar rows are lazy: Sent may not exist in the accessibility tree
        // until its section scrolls into view on a compact iPhone display.
        for _ in 0..<12 where !sent.isHittable {
            if sidebarList.exists { sidebarList.swipeUp() }
            else { app.swipeUp() }
        }
        if !sent.isHittable {
            XCTContext.runActivity(named: "Sent sidebar row is unavailable") { activity in
                let screenshot = XCTAttachment(screenshot: app.screenshot())
                screenshot.lifetime = .keepAlways
                activity.add(screenshot)
                let hierarchy = XCTAttachment(string: app.debugDescription)
                hierarchy.lifetime = .keepAlways
                activity.add(hierarchy)
            }
            XCTFail("Sent navigation is not reachable")
            return
        }
        sent.tap()
    }

    // Retain the historical failure identifiers, with the phone's current
    // Mailboxes → inbox → conversation contract rather than desktop toolbar labels.
    /// Both Sync Node accounts are in one list; each one's actions reach its own account.
    func testNavigationBarActionsReachEachSyncNodeAccount() throws {
        try XCTSkipUnless(isPhone, "This regression exercises the iPhone shell")
        let app = launchPhoneMultiAccountFixture()
        for (account, subject) in [("ada@example.test", "Analytical engine notes"), ("grace@example.test", "Compiler review")] {
            XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 15))
            let row = mailRow(subject, in: app)
            XCTAssertTrue(row.waitForExistence(timeout: 15))
            XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].isHittable)
            row.tap()
            XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
            for identifier in ["conversation.toolbar.done", "conversation.toolbar.reply"] {
                XCTAssertTrue(app.buttons[identifier].isHittable, "\(identifier) must be reachable for \(account)")
            }
            attachScreenshot(of: app, named: "Phone conversation actions for \(account)")
            // Done archives, then opens the next conversation when there is one.
            app.buttons["conversation.toolbar.done"].tap()
            XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("archive \(account)", timeout: 15),
                          "Done must reach the displayed account's runtime")
            if app.buttons["conversation.toolbar.done"].exists {
                app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()
            }
            XCTAssertTrue(app.buttons["mailbox.toolbar.compose"].waitForExistence(timeout: 10))
            app.buttons["mailbox.toolbar.compose"].tap()
            XCTAssertTrue(app.textFields["To recipients"].waitForExistence(timeout: 10))
            app.buttons["compose.close"].tap()
        }
    }

    /// A reply to the second Sync Node account's message goes out from that account.
    func testAReplyToTheSecondSyncNodeAccountSendsFromIt() throws {
        try XCTSkipUnless(isPhone, "This regression exercises the iPhone shell")
        let app = launchPhoneMultiAccountFixture()
        let grace = mailRow("Compiler review", in: app)
        XCTAssertTrue(grace.waitForExistence(timeout: 15))
        grace.tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
        app.buttons["conversation.toolbar.reply"].tap()
        XCTAssertTrue(app.buttons["compose.card.recipients"].waitForExistence(timeout: 10), app.debugDescription)
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10))
        focusComposerBody(body, in: app)
        body.typeText("Reply from grace")
        XCTAssertTrue(app.buttons["compose.send"].isHittable)
        app.buttons["compose.send"].tap()
        XCTAssertTrue(app.staticTexts["debug.node-mutation.last"].waitForLabel("send grace@example.test", timeout: 30),
                      "The reply goes out from grace's account once Undo ends")
    }

    func testNotificationSettingsUseDeviceCopyOnCompactIPhone() throws {
        try XCTSkipUnless(isPhone, "This regression exercises the iPhone shell")
        let app = launchPhoneMultiAccountFixture()
        showMailboxes(in: app)
        tapDrawerRow("settings", in: app)
        app.buttons["settings.section.ai"].tap()
        let mode = app.descendants(matching: .any)["settings.smartInbox.mode"].firstMatch
        XCTAssertTrue(mode.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertLessThanOrEqual(mode.frame.maxX, app.windows.firstMatch.frame.maxX)
        app.navigationBars.firstMatch.buttons.element(boundBy: 0).tap()
        app.buttons["settings.section.inbox"].tap()
        XCTAssertTrue(app.navigationBars["Inbox"].waitForExistence(timeout: 10))
        XCTAssertFalse(app.staticTexts["macOS notifications"].exists)
        XCTAssertFalse(app.staticTexts.matching(NSPredicate(format: "label CONTAINS %@", "macOS notification access")).firstMatch.exists)
    }

    /// With no writing style, the section explains itself and offers Learn and Write It Yourself:
    /// no empty editor, no repeated "Not learned yet", no Clear.
    func testWritingStyleEmptyStateExplainsAndOffersToLearn() throws {
        try XCTSkipUnless(isPhone, "This regression exercises the iPhone shell")
        let app = launchPhoneMultiAccountFixture()
        showMailboxes(in: app)
        tapDrawerRow("settings", in: app)
        app.buttons["settings.section.ai"].tap()
        let explanation = app.staticTexts["settings.writing-style.empty"]
        for _ in 0..<6 where !explanation.exists { app.swipeUp() }
        XCTAssertTrue(explanation.waitForExistence(timeout: 10), app.debugDescription)
        // The list builds rows as they come on screen; the section's last button may be below it.
        for _ in 0..<3 where !app.buttons["settings.writing-style.write"].exists { app.swipeUp() }
        XCTAssertTrue(app.buttons["settings.writing-style.learn"].exists)
        XCTAssertTrue(app.buttons["settings.writing-style.write"].exists)
        XCTAssertFalse(app.buttons["settings.writing-style.clear"].exists)
        XCTAssertFalse(app.textFields["settings.writing-style.text"].exists)
        let shot = XCTAttachment(screenshot: app.screenshot())
        shot.name = "writing-style-empty"
        shot.lifetime = .keepAlways
        add(shot)

        app.buttons["settings.writing-style.write"].tap()
        XCTAssertTrue(app.textFields["settings.writing-style.text"].waitForExistence(timeout: 5), app.debugDescription)
        let editing = XCTAttachment(screenshot: app.screenshot())
        editing.name = "writing-style-write-yourself"
        editing.lifetime = .keepAlways
        add(editing)
    }

    func testReplyComposerBlankBodyTapAcceptsTyping() throws {
        try XCTSkipUnless(isPhone, "This regression exercises the iPhone shell")
        let app = launchPhoneMultiAccountFixture()
        mailRow("Analytical engine notes", in: app).tap()
        XCTAssertTrue(app.staticTexts["mailbox.reader.subject"].waitForExistence(timeout: 10))
        app.buttons["conversation.toolbar.reply"].tap()
        let body = app.textViews["compose.body"]
        XCTAssertTrue(body.waitForExistence(timeout: 10))
        focusComposerBody(body, in: app)
        body.typeText("A typed reply")
        XCTAssertTrue((body.value as? String ?? "").contains("A typed reply"))
        XCTAssertTrue(app.buttons["compose.close"].isHittable)
        XCTAssertTrue(app.buttons["compose.send"].isHittable)
    }

    private func launchPhoneMultiAccountFixture() -> XCUIApplication {
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launch()
        XCTAssertTrue(waitForLaunch(app.navigationBars["Inbox"], in: app))
        XCTAssertTrue(mailRow("Analytical engine notes", in: app).waitForExistence(timeout: 15))
        return app
    }

    func testMailboxLeadingSwipeMarksMessageRead() throws {
        try requireSplitViewRoot()
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launch()

        let message = app.staticTexts["Analytical engine notes"]
        XCTAssertTrue(waitForLaunch(message, in: app))
        message.press(forDuration: 1.2)
        let read = app.buttons["Mark as Read"]
        XCTAssertTrue(read.waitForExistence(timeout: 5), app.debugDescription)
        read.tap()
        let mutation = app.staticTexts["debug.node-mutation.last"]
        XCTAssertTrue(mutation.waitForLabel("markRead ada@example.test", timeout: 10))
    }

    /// The fixture account is Gmail: its trailing swipe archives.
    func testMailboxTrailingSwipeArchivesMessage() throws {
        try requireSplitViewRoot()
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launch()

        let message = app.staticTexts["Analytical engine notes"]
        XCTAssertTrue(waitForLaunch(message, in: app))
        message.swipeLeft()
        let done = app.buttons["Done"]
        XCTAssertTrue(done.waitForExistence(timeout: 5), app.debugDescription)
        done.tap()
        let mutation = app.staticTexts["debug.node-mutation.last"]
        XCTAssertTrue(mutation.waitForLabel("archive ada@example.test", timeout: 10))
    }

    /// Runs on iPhone and iPad: with two Sync Node accounts in the list, the inbox's
    /// Compose opens the composer.
    func testMultiAccountInboxComposeIsReachable() throws {
        try requireSplitViewRoot()
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launch()

        XCTAssertTrue(waitForLaunch(app.staticTexts["Analytical engine notes"], in: app))
        XCTAssertFalse(app.buttons["Close composer"].exists)
        tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        XCTAssertTrue(app.buttons["Close composer"].waitForExistence(timeout: 10), app.debugDescription)
    }

    func testSingleAccountChromeLeavesNavigationBarAndComposerReachable() throws {
        try requireSplitViewRoot()
        let app = launchSingleAccount()

        XCTAssertFalse(app.descendants(matching: .any)["mail-account.header"].exists)
        let navigationBar = app.navigationBars.firstMatch
        XCTAssertTrue(navigationBar.waitForExistence(timeout: 10))
        assertNavigationBarReachable(in: app, clearOf: [])
        attachScreenshot(of: app, named: "Single account inbox")

        tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        let close = app.buttons["Close composer"]
        XCTAssertTrue(close.waitForExistence(timeout: 5))
        XCTAssertFalse(app.buttons["Save Draft"].exists)
        XCTAssertFalse(app.staticTexts["New local draft"].exists)
        for control in [close, app.buttons["Send"]] {
            XCTAssertTrue(control.exists, "\(control) is missing")
        }
        XCTAssertTrue(close.isHittable, "Close composer is not hittable")
        // Without the keyboard the composer reaches the bottom of the screen
        // rather than floating above it with the mail showing through a gap.
        let window = app.windows.firstMatch
        if !app.keyboards.firstMatch.exists {
            XCTAssertLessThanOrEqual(
                window.frame.maxY - app.buttons["Send"].frame.maxY, 70,
                "Send \(app.buttons["Send"].frame) floats far above the bottom of \(window.frame)"
            )
        }
        attachScreenshot(of: app, named: "Single account composer")
        close.tap()
        XCTAssertTrue(close.waitForNonExistence(timeout: 10), "Close composer did not close it")
    }

    func testUnsentComposerCloseOffersCancelAndDelete() throws {
        try requireSplitViewRoot()
        let app = launchSingleAccount()
        tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 10))
        subject.tap()
        subject.typeText("An unfinished note")

        let close = app.buttons["Close composer"]
        close.tap()
        XCTAssertTrue(app.buttons["Keep Draft"].waitForExistence(timeout: 5))
        app.buttons["Cancel"].tap()
        XCTAssertTrue(close.isHittable)
        XCTAssertEqual(subject.value as? String, "An unfinished note")

        close.tap()
        let delete = app.buttons["Delete Draft"]
        XCTAssertTrue(delete.waitForExistence(timeout: 5))
        delete.tap()
        XCTAssertTrue(close.waitForNonExistence(timeout: 10))
    }

    func testPopulatedLocalPostSearchFindsSeededMail() throws {
        try requireSplitViewRoot()
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_LOCAL_SEARCH_UI_ACCEPTANCE"] = UUID().uuidString
        app.launch()

        let seededMail = app.staticTexts["Parcel update"]
        XCTAssertTrue(waitForLaunch(seededMail, in: app),
                      "the populated Direct fixture did not open its cached inbox")
        tapNavigationBarButton("mailbox.toolbar.command-center", in: app)
        let searchCommand = app.buttons["command-center.search_mail"]
        XCTAssertTrue(searchCommand.waitForExistence(timeout: 10))
        searchCommand.tap()
        let search = app.textFields["Search emails"]
        XCTAssertTrue(search.waitForExistence(timeout: 10))
        XCTAssertTrue(seededMail.waitForNonExistence(timeout: 10))
        enter("Post", in: search)

        XCTAssertEqual(search.value as? String, "Post")
        XCTAssertTrue(seededMail.waitForExistence(timeout: 30),
                      "Post search did not return the seeded sender: \(app.debugDescription)")
        XCTAssertFalse(app.staticTexts["Check your search"].exists,
                       "Post search reached query validation instead of local results")
        attachScreenshot(of: app, named: "Populated local Post search")
    }

    func testDirectAccountSettingsShowsKeepOnDeviceOnCompactIPhone() throws {
        try XCTSkipUnless(isPhone, "This settings path is retargeted to the iPhone shell")
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_LOCAL_SEARCH_UI_ACCEPTANCE"] = UUID().uuidString
        app.launch()

        XCTAssertTrue(waitForLaunch(app.navigationBars["Inbox"], in: app))
        showMailboxes(in: app)
        tapDrawerRow("settings", in: app)
        let account = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'settings.account.'")).firstMatch
        XCTAssertTrue(account.waitForExistence(timeout: 10), app.debugDescription)
        account.tap()
        // The picker replaces the old history button and status line.
        let keepOnDevice = app.buttons
            .matching(NSPredicate(format: "label BEGINSWITH %@", "Keep on this device")).firstMatch
        XCTAssertTrue(keepOnDevice.waitForExistence(timeout: 10), app.debugDescription)
        for _ in 0..<4 where !keepOnDevice.isHittable { app.swipeUp() }
        attachScreenshot(of: app, named: "Direct account settings")
        XCTAssertTrue(keepOnDevice.isHittable, "Keep on this device must be visible on the account page")
        XCTAssertFalse(app.staticTexts["Account ID"].exists, "the account page shows no raw account ID")
    }

    /// A folder turned off can be turned back on: the switch of an off folder stays enabled.
    func testAccountFolderTurnedOffCanBeTurnedBackOn() throws {
        try XCTSkipUnless(isPhone, "This settings path is retargeted to the iPhone shell")
        let app = XCUIApplication()
        app.launchEnvironment["PLAINPOST_LOCAL_SEARCH_UI_ACCEPTANCE"] = UUID().uuidString
        app.launch()

        XCTAssertTrue(waitForLaunch(app.navigationBars["Inbox"], in: app))
        showMailboxes(in: app)
        tapDrawerRow("settings", in: app)
        let account = app.buttons.matching(NSPredicate(format: "identifier BEGINSWITH 'settings.account.'")).firstMatch
        XCTAssertTrue(account.waitForExistence(timeout: 10), app.debugDescription)
        account.tap()
        let folders = app.buttons["settings.account.folders"]
        XCTAssertTrue(folders.waitForExistence(timeout: 10), app.debugDescription)
        for _ in 0..<4 where !folders.isHittable { app.swipeUp() }
        folders.tap()

        let inbox = app.switches["settings.account.folder.INBOX"]
        XCTAssertTrue(inbox.waitForExistence(timeout: 10), app.debugDescription)
        XCTAssertEqual(inbox.value as? String, "1")
        // The switch itself sits at the row's trailing edge.
        let flip = { inbox.coordinate(withNormalizedOffset: CGVector(dx: 0.93, dy: 0.5)).tap() }
        flip()
        XCTAssertTrue(waitForValue("0", of: inbox), "Inbox did not turn off")
        XCTAssertTrue(inbox.isEnabled, "an off folder's switch must stay enabled")
        flip()
        XCTAssertTrue(waitForValue("1", of: inbox), "Inbox could not be turned back on")
        attachScreenshot(of: app, named: "Account folders")
    }

    private func waitForValue(_ value: String, of element: XCUIElement, timeout: TimeInterval = 5) -> Bool {
        let expectation = XCTNSPredicateExpectation(predicate: NSPredicate(format: "value == %@", value), object: element)
        return XCTWaiter.wait(for: [expectation], timeout: timeout) == .completed
    }

    /// While the body is being typed, Close and Send stay above the
    /// software keyboard and can be tapped without ending editing first.
    func testComposerActionsStayAboveTheKeyboardWhileTyping() throws {
        try requireSplitViewRoot()
        try assertComposerActionsStayAboveTheKeyboard(launchSingleAccount())
    }

    func testComposerBlankBodyTapAcceptsTyping() throws {
        try requireSplitViewRoot()
        let app = launchSingleAccount()
        tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        let body = app.textViews.firstMatch
        XCTAssertTrue(body.waitForExistence(timeout: 10))
        body.tap()
        body.typeText("Typed into blank body")
        XCTAssertTrue((body.value as? String)?.contains("Typed into blank body") == true,
                      "the full composer body should accept a tap below its placeholder")
    }

    private func focusComposerBody(_ body: XCUIElement, in app: XCUIApplication) {
        body.tap()
        answerContactsPrompt(waitingUpTo: 0)
        if !app.keyboards.firstMatch.waitForExistence(timeout: 2) {
            // The system may have consumed the first tap while granting
            // Contacts access. A second blank-area tap must focus the editor.
            body.tap()
        }
    }

    /// Grants the Contacts prompt (and iOS 18+'s follow-up share sheet) if it is showing, or
    /// appears within `timeout`. This fixture runs only on a fresh Simulator with synthetic contacts.
    private func answerContactsPrompt(waitingUpTo timeout: TimeInterval) {
        let springboard = XCUIApplication(bundleIdentifier: "com.apple.springboard")
        let contactsAlert = springboard.alerts.matching(
            NSPredicate(format: "label CONTAINS[c] %@", "Contacts")
        ).firstMatch
        if contactsAlert.exists || (timeout > 0 && contactsAlert.waitForExistence(timeout: timeout)) {
            let continueButton = contactsAlert.buttons["Continue"]
            XCTAssertTrue(continueButton.waitForExistence(timeout: 5))
            continueButton.tap()
        }
        // iOS 18+ can follow the alert with a second SpringBoard sheet
        // asking which contacts to share. This fixture runs only on a fresh
        // Simulator with synthetic contacts; authorize them for autocomplete.
        let shareAll = springboard.buttons.matching(
            NSPredicate(format: "label BEGINSWITH %@", "Share All")
        ).firstMatch
        if shareAll.waitForExistence(timeout: 3) {
            shareAll.tap()
        }
    }

    private func assertComposerActionsStayAboveTheKeyboard(_ app: XCUIApplication, file: StaticString = #filePath, line: UInt = #line) throws {
        let lastMutation = app.staticTexts["debug.node-mutation.last"]

        tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("someone@example.test")
        let subject = app.textFields["Subject"]
        XCTAssertTrue(subject.waitForExistence(timeout: 5))
        subject.tap()
        subject.typeText("Typed with the keyboard up")
        let keyboard = try requireSoftwareKeyboard(in: app)
        let body = app.textViews.firstMatch
        XCTAssertTrue(body.waitForExistence(timeout: 5))
        body.tap()
        body.typeText("Still typing")

        let close = app.buttons["Close composer"]
        let send = app.buttons["Send"]
        XCTAssertTrue(close.waitForEnabled(timeout: 10))
        XCTAssertTrue(keyboard.exists, "the keyboard went away while typing", file: file, line: line)
        for control in [close, send] {
            XCTAssertLessThanOrEqual(
                control.frame.maxY, keyboard.frame.minY,
                "\(control.label) \(control.frame) lies under the keyboard \(keyboard.frame)",
                file: file, line: line
            )
            XCTAssertTrue(control.isHittable, "\(control.label) is not hittable while typing", file: file, line: line)
        }
        attachScreenshot(of: app, named: "Composer while typing")
        close.tap()
        let keepDraft = app.buttons["Keep Draft"]
        XCTAssertTrue(keepDraft.waitForExistence(timeout: 10))
        keepDraft.tap()
        XCTAssertTrue(lastMutation.waitForLabel("saveDraft ada@example.test", timeout: 10), "last mutation: \(lastMutation.labelIfExists)", file: file, line: line)
    }

    /// The failed-send snackbar's Open Draft is not covered by other chrome.
    func testFailedSendSnackbarOpenDraftIsReachable() throws {
        try requireSplitViewRoot()
        let app = launchSingleAccount(["PLAINPOST_DEBUG_NODE_FAILING_SEND": "1"])
        let lastMutation = app.staticTexts["debug.node-mutation.last"]

        tapNavigationBarButton("mailbox.toolbar.compose", in: app)
        let to = app.textFields["To recipients"]
        XCTAssertTrue(to.waitForExistence(timeout: 10))
        to.tap()
        to.typeText("someone@example.test")
        let subject = app.textFields["Subject"]
        subject.tap()
        subject.typeText("Rejected")
        let body = app.textViews.firstMatch
        body.tap()
        body.typeText("This send fails")
        let send = app.buttons["Send"]
        XCTAssertTrue(send.waitForEnabled(timeout: 10))
        XCTAssertTrue(send.isHittable, "Send is not hittable while typing")
        send.tap()
        XCTAssertTrue(lastMutation.waitForLabel("send rejected ada@example.test", timeout: 30), "last mutation: \(lastMutation.labelIfExists)")

        let openDraft = app.buttons["Open Draft"]
        XCTAssertTrue(openDraft.waitForExistence(timeout: 10))
        XCTAssertTrue(openDraft.isHittable, "Open Draft is not hittable")
        attachScreenshot(of: app, named: "Failed send snackbar")
        openDraft.tap()
        XCTAssertTrue(app.buttons["Close composer"].waitForExistence(timeout: 10), "Open Draft did not reopen the composer")
    }

    /// At accessibility text sizes (AX3 and the largest, AX5) Settings ▸ Inbox's alert rows fit
    /// the screen and its Sounds switch works.
    func testNotificationSettingsFitAtAccessibilityTextSizes() throws {
        for (name, category) in [("AX3", "UICTContentSizeCategoryAccessibilityXL"), ("AX5", "UICTContentSizeCategoryAccessibilityXXXL")] {
            let app = launchSingleAccount(arguments: ["-UIPreferredContentSizeCategoryName", category])
            let window = app.windows.firstMatch
            XCTAssertTrue(window.waitForExistence(timeout: 5))
            try openSettingsSection("inbox", in: app)
            let sounds = app.switches["settings.inbox.alerts.sounds"].firstMatch
            for _ in 0..<10 where !(sounds.exists && sounds.isHittable) { app.swipeUp() }
            XCTAssertTrue(sounds.waitForExistence(timeout: 10), "Sounds is missing at \(name)")
            XCTAssertTrue(sounds.isHittable, "Sounds is not hittable at \(name)")
            XCTAssertGreaterThanOrEqual(sounds.frame.minX, window.frame.minX, "\(sounds.frame) starts off screen at \(name)")
            XCTAssertLessThanOrEqual(sounds.frame.maxX, window.frame.maxX, "\(sounds.frame) ends off screen at \(name)")
            app.terminate()
        }
    }

    private func launchSingleAccount(_ environment: [String: String] = [:], arguments: [String] = []) -> XCUIApplication {
        let app = XCUIApplication()
        app.launchArguments += arguments
        app.launchEnvironment["PLAINPOST_MULTI_ACCOUNT_UI_ACCEPTANCE"] = "1"
        app.launchEnvironment["PLAINPOST_DEBUG_NODE_SINGLE_ACCOUNT"] = "1"
        for (key, value) in environment {
            app.launchEnvironment[key] = value
        }
        app.launch()
        XCTAssertTrue(waitForLaunch(isPhone ? app.navigationBars["Inbox"] : app.staticTexts["Analytical engine notes"], in: app))
        return app
    }

    /// The software keyboard, or a skip: with a hardware keyboard connected
    /// the simulator shows none, and keyboard checks would pass vacuously.
    private func requireSoftwareKeyboard(in app: XCUIApplication) throws -> XCUIElement {
        let keyboard = app.keyboards.firstMatch
        guard keyboard.waitForExistence(timeout: 5) else {
            throw XCTSkip("No software keyboard is shown (a hardware keyboard is connected), so keyboard overlap cannot be measured.")
        }
        return keyboard
    }

    /// Opens a Settings section through the iPhone shell: Mailboxes ▸ Settings ▸ section.
    private func openSettingsSection(_ raw: String, in app: XCUIApplication) throws {
        try XCTSkipUnless(isPhone, "This Settings path is the iPhone shell's")
        showMailboxes(in: app)
        tapDrawerRow("settings", in: app)
        XCTAssertTrue(app.navigationBars["Settings"].waitForExistence(timeout: 5))
        let section = app.buttons["settings.section.\(raw)"]
        for _ in 0..<4 where !section.isHittable { app.swipeUp() }
        section.tap()
    }

    private func attachScreenshot(of app: XCUIApplication, named name: String) {
        let screenshot = XCTAttachment(screenshot: app.screenshot())
        screenshot.name = name
        screenshot.lifetime = .keepAlways
        add(screenshot)
    }

    /// Fails when `element` overlaps any of `covers` that exist on screen.
    private func assertClear(_ element: XCUIElement, of covers: [XCUIElement], file: StaticString = #filePath, line: UInt = #line) {
        let frame = element.frame
        for cover in covers where cover.exists {
            XCTAssertFalse(
                frame.intersects(cover.frame),
                "\(element.identifier.isEmpty ? element.label : element.identifier) \(frame) overlaps \(cover.identifier.isEmpty ? cover.label : cover.identifier) \(cover.frame)",
                file: file, line: line
            )
        }
    }

    /// Every visible navigation-bar control is hittable and clear of `covers`.
    private func assertNavigationBarReachable(in app: XCUIApplication, clearOf covers: [XCUIElement], file: StaticString = #filePath, line: UInt = #line) {
        let bars = app.navigationBars.allElementsBoundByIndex.filter { $0.exists && !$0.frame.isEmpty }
        XCTAssertFalse(bars.isEmpty, "no navigation bar", file: file, line: line)
        var checked = 0
        for bar in bars {
            assertClear(bar, of: covers, file: file, line: line)
            for button in bar.buttons.allElementsBoundByIndex where button.exists && !button.frame.isEmpty {
                XCTAssertTrue(button.isHittable, "navigation-bar button \(button.identifier) \(button.label) \(button.frame) is not hittable", file: file, line: line)
                checked += 1
            }
        }
        XCTAssertGreaterThan(checked, 0, "no navigation-bar buttons were found", file: file, line: line)
    }

    /// Taps a navigation-bar button once it is hittable. XCUITest taps at the button's hit
    /// point, so a covered button would pass the tap to whatever covers it; callers therefore
    /// also assert the action's effect.
    private func tapNavigationBarButton(_ identifier: String, in app: XCUIApplication) {
        let button = app.navigationBars.buttons[identifier].firstMatch
        if !button.exists || !button.isHittable {
            // iPhone may move trailing toolbar actions into its system More
            // menu without keeping navigation-bar elements discoverable.
            let more = app.navigationBars.buttons["OverflowBarButtonItem"].firstMatch
            if more.exists && more.isHittable {
                more.tap()
                let menuAction = app.buttons[identifier].firstMatch
                XCTAssertTrue(menuAction.waitForHittable(timeout: 5),
                              "\(identifier) is missing from the toolbar More menu")
                menuAction.tap()
                return
            }
        }
        XCTAssertTrue(button.waitForExistence(timeout: 10), "navigation action \(identifier) is missing")
        XCTAssertTrue(button.waitForEnabled(timeout: 10), "\(identifier) is disabled")
        for _ in 0..<40 where !button.isHittable {
            Thread.sleep(forTimeInterval: 0.25)
        }
        if !button.isHittable {
            XCTContext.runActivity(named: "Navigation action \(identifier) was not hittable") { activity in
                let screenshot = XCTAttachment(screenshot: app.screenshot())
                screenshot.lifetime = .keepAlways
                activity.add(screenshot)
                let hierarchy = XCTAttachment(string: app.debugDescription)
                hierarchy.lifetime = .keepAlways
                activity.add(hierarchy)
            }
        }
        XCTAssertTrue(button.isHittable, "\(identifier) is not hittable")
        button.tap()
    }
}

private extension XCUIElement {
    var labelIfExists: String {
        exists ? label : "<none>"
    }

    func waitForHittable(timeout: TimeInterval) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if exists, isHittable { return true }
            RunLoop.current.run(until: Date().addingTimeInterval(0.1))
        }
        return false
    }

    func waitForEnabled(timeout: TimeInterval) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if exists, isEnabled { return true }
            RunLoop.current.run(until: Date().addingTimeInterval(0.1))
        }
        return false
    }

    func waitForDisabled(timeout: TimeInterval) -> Bool {
        let deadline = Date().addingTimeInterval(timeout)
        while Date() < deadline {
            if exists, !isEnabled { return true }
            RunLoop.current.run(until: Date().addingTimeInterval(0.1))
        }
        return false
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
