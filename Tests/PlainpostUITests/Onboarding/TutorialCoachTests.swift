#if os(macOS)
import Foundation
@testable import PlainpostCore
@testable import PlainpostUI
import XCTest

/// The keyboard tour over the real Inbox: E, then H (with Sync) or S, ↩ to open and reply,
/// ⌘K, the recap and Get Me To Zero. It never traps keys: only ↩ on a Continue line and Esc
/// outside text are its own, and after it ends nothing is.
@MainActor
final class TutorialCoachTests: XCTestCase {
    private var snooze = false
    private var rows = true
    private var syncing = false
    private var readerOpen = false
    private var composeFocused = false
    private var endings: [TutorialCoach.Ending] = []
    private var focusedCanReply = true
    private var candidate: String?
    private var focused: [String] = []
    private var replyGoesToAll = false

    override func setUp() {
        super.setUp()
        snooze = false
        rows = true
        syncing = false
        readerOpen = false
        composeFocused = false
        endings = []
        focusedCanReply = true
        candidate = nil
        focused = []
        replyGoesToAll = false
    }

    /// H shows on every account, so the tour asks whether it can run: a Direct account gets S.
    func testTutorialUsesCanRunNowNotVisibility() throws {
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        let coach = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/Onboarding/TutorialCoach.swift"), encoding: .utf8)
        XCTAssertFalse(root.contains("snoozeAvailable"))
        XCTAssertFalse(coach.contains("snoozeAvailable"))
        XCTAssertFalse(root.contains("keySnoozeAvailable"))
        XCTAssertTrue(root.contains("remindCanRunNow: { keyRemindCanRunNow }"))

        let account = Account(id: AccountID("direct"), displayName: "D", email: EmailAddress("d@example.test"), imapHost: "i", smtpHost: "s")
        let session = MailSession.make(accountForMessage: { _ in account })
        session.syncNodeFeatures = PerAccountFeatureGate { _, _ in .hidden }
        XCTAssertEqual(session.remindMeRoute(for: [MessageID("m")]), .needsSync(.remindMe), "H is shown, and opens the sheet")
        XCTAssertFalse(session.remindMeRoute(for: [MessageID("m")]).canRunNow)
    }

    private func makeCoach() -> TutorialCoach {
        TutorialCoach(
            remindCanRunNow: { [unowned self] in self.snooze },
            inboxHasRows: { [unowned self] in self.rows },
            isSyncing: { [unowned self] in self.syncing },
            readerIsOpen: { [unowned self] in self.readerOpen },
            composeFocused: { [unowned self] in self.composeFocused },
            focusedCanReply: { [unowned self] in self.focusedCanReply },
            replyCandidate: { [unowned self] in self.candidate },
            focusConversation: { [unowned self] in self.focused.append($0) },
            replyGoesToAll: { [unowned self] in self.replyGoesToAll },
            onFinish: { [unowned self] in self.endings.append($0) }
        )
    }

    /// A key as the root offers it: the tour first, then (if it passed) performed.
    @discardableResult
    private func press(_ command: MailKeyCommand, on coach: TutorialCoach, focus: MailKeyFocus = .list, text: Bool = false) -> Bool {
        let consumed = coach.consume(command, focus: focus, textInputFocused: text)
        if !consumed { coach.didPerform(command) }
        return consumed
    }

    func testDoneThenExplainsWhereItWent() {
        let coach = makeCoach()
        coach.start()
        XCTAssertEqual(coach.stage, .done)
        XCTAssertEqual(coach.line, TutorialCoachLine(text: "Hit E to mark Done.", keys: ["E"], showsContinue: false))
        XCTAssertFalse(press(.done, on: coach), "E really marks Done")
        XCTAssertEqual(coach.stage, .doneExplained)
        XCTAssertEqual(coach.line?.text, "Marked Done. It's in Done — G then E takes you there.")
        XCTAssertEqual(coach.line?.keys, ["G", "E"])
        XCTAssertEqual(coach.line?.showsContinue, true)
    }

    func testRemindWithSyncStarWithout() {
        snooze = true
        let withSync = makeCoach()
        withSync.start()
        press(.done, on: withSync)
        press(.open, on: withSync)
        XCTAssertEqual(withSync.stage, .remindOrStar)
        XCTAssertEqual(withSync.line?.text, "Hit H to come back to it later")
        press(.star, on: withSync)
        XCTAssertEqual(withSync.stage, .remindOrStar, "the key the line names")
        press(.remind, on: withSync)
        XCTAssertEqual(withSync.stage, .open)
        XCTAssertEqual(withSync.recapRows.map(\.keys), ["E", "H", "⌘K", "?"])

        snooze = false
        let without = makeCoach()
        without.start()
        press(.done, on: without)
        press(.open, on: without)
        XCTAssertEqual(without.line?.text, "Hit S to star it")
        XCTAssertEqual(without.line?.keys, ["S"])
        press(.star, on: without)
        XCTAssertEqual(without.stage, .open)
        XCTAssertEqual(without.recapRows.map(\.keys), ["E", "S", "⌘K", "?"])
        XCTAssertEqual(without.recapRows.map(\.title), ["Done", "Star", "Everything else", "All shortcuts"])
    }

    private func coachAtOpen() -> TutorialCoach {
        let coach = makeCoach()
        coach.start()
        press(.done, on: coach)
        press(.open, on: coach)
        press(.star, on: coach)
        return coach
    }

    func testReturnOpensThenReplyCompletes() {
        let coach = coachAtOpen()
        XCTAssertEqual(coach.line?.text, "Hit ↩ to open it")
        XCTAssertFalse(press(.open, on: coach), "↩ opens the conversation for real")
        XCTAssertEqual(coach.stage, .reply)
        XCTAssertEqual(coach.line?.text, "Hit ↩ to reply")
        XCTAssertFalse(press(.replyAll, on: coach, focus: .reader))
        XCTAssertEqual(coach.stage, .reply, "done once the composer is open")
        coach.didOpenComposer()
        XCTAssertEqual(coach.stage, .commandCenter)

        // Already in the conversation when the step starts: straight to reply.
        readerOpen = true
        let inReader = coachAtOpen()
        XCTAssertEqual(inReader.stage, .reply)
    }

    /// The open and reply steps use the first conversation that can be replied to, not whatever
    /// row has the focus.
    func testOpenStepFocusesTheFirstConversationThatCanBeReplied() {
        candidate = "tom"
        focusedCanReply = false
        let coach = coachAtOpen()
        XCTAssertEqual(coach.stage, .open)
        XCTAssertEqual(focused, ["tom"])
        focusedCanReply = true
        XCTAssertFalse(press(.open, on: coach))
        XCTAssertEqual(coach.stage, .reply)
    }

    /// Nothing in Important can be replied to: the reply step is skipped, the tour goes on.
    func testNoConversationToReplyToSkipsTheReplyStep() {
        candidate = nil
        focusedCanReply = false
        let coach = coachAtOpen()
        XCTAssertEqual(coach.stage, .open, "↩ to open still works")
        XCTAssertEqual(focused, [])
        press(.open, on: coach)
        XCTAssertEqual(coach.stage, .commandCenter, "never \"Hit ↩ to reply\" where ↩ does nothing")
        coach.didOpenCommandCenter()
        XCTAssertEqual(coach.stage, .recap)
    }

    /// In a conversation that can't be replied to when the step starts: back to one that can,
    /// or on to ⌘K without one.
    func testStepStartingInAConversationThatCantBeReplied() {
        readerOpen = true
        focusedCanReply = false
        candidate = "tom"
        let backToList = coachAtOpen()
        XCTAssertEqual(backToList.stage, .open)
        XCTAssertEqual(focused, ["tom"])

        candidate = nil
        XCTAssertEqual(coachAtOpen().stage, .commandCenter)
    }

    /// Opened by a click, or moved on with J: the coach follows and never stalls.
    func testReaderChangesNeverStallTheCoach() {
        let clicked = coachAtOpen()
        XCTAssertEqual(clicked.stage, .open)
        clicked.readerChanged()
        XCTAssertEqual(clicked.stage, .open, "still in the list")
        readerOpen = true
        focusedCanReply = false
        clicked.readerChanged()
        XCTAssertEqual(clicked.stage, .commandCenter)

        focusedCanReply = true
        readerOpen = false
        let moved = coachAtOpen()
        press(.open, on: moved)
        XCTAssertEqual(moved.stage, .reply)
        readerOpen = true
        focusedCanReply = false
        moved.readerChanged()
        XCTAssertEqual(moved.stage, .commandCenter)
    }

    /// The line says what ↩ does in this conversation, as the footer does.
    func testReplyLineSaysWhatReturnDoes() {
        let one = coachAtOpen()
        press(.open, on: one)
        XCTAssertEqual(one.line?.text, "Hit ↩ to reply")
        replyGoesToAll = true
        let many = coachAtOpen()
        press(.open, on: many)
        XCTAssertEqual(many.line?.text, "Hit ↩ to reply all")
        XCTAssertEqual(many.line?.keys, ["↩"])
    }

    /// In the composer Esc closes the reply: the strip doesn't also call it End Tour.
    func testEscHasOneMeaningInTheComposer() {
        let coach = coachAtOpen()
        press(.open, on: coach)
        composeFocused = true
        coach.didOpenComposer()
        XCTAssertEqual(coach.line?.escEndsTour, false)
        composeFocused = false
        coach.composeFocusChanged()
        XCTAssertEqual(coach.line?.escEndsTour, true)
    }

    func testCommandCenterStepCompletesOnPalette() {
        let coach = coachAtOpen()
        press(.open, on: coach)
        composeFocused = true
        coach.didOpenComposer()
        XCTAssertEqual(coach.line?.text, "Esc closes the reply. Then hit ⌘K for everything else.")
        composeFocused = false
        coach.composeFocusChanged()
        XCTAssertEqual(coach.line?.text, "Hit ⌘K for everything else.")
        XCTAssertEqual(coach.line?.keys, ["⌘K"])
        coach.didOpenCommandCenter()
        XCTAssertEqual(coach.stage, .recap)
        XCTAssertNil(coach.line, "the recap card takes over")
    }

    func testContinueOnlySwallowsReturnBetweenSteps() {
        let coach = makeCoach()
        coach.start()
        XCTAssertFalse(coach.consume(.open, focus: .list, textInputFocused: false), "no Continue on the E line")
        press(.done, on: coach)
        XCTAssertTrue(coach.consume(.open, focus: .list, textInputFocused: false), "↩ Continue")
        XCTAssertEqual(coach.stage, .remindOrStar)
        for command: MailKeyCommand in [.open, .replyAll, .next, .done, .reply] {
            XCTAssertFalse(coach.consume(command, focus: .list, textInputFocused: false), "\(command)")
        }
    }

    func testEscEndsTutorialAndKeysPassThrough() {
        let coach = makeCoach()
        coach.start()
        XCTAssertTrue(coach.consume(.back, focus: .list, textInputFocused: false))
        XCTAssertEqual(coach.stage, .finished)
        XCTAssertNil(coach.line)
        XCTAssertEqual(endings, [.ended])
        XCTAssertFalse(coach.isActive)
        for command: MailKeyCommand in [.done, .remind, .star, .open, .replyAll, .back] {
            XCTAssertFalse(coach.consume(command, focus: .list, textInputFocused: false), "\(command) acts normally after the tour")
            coach.didPerform(command)
        }
        XCTAssertEqual(coach.stage, .finished)
        XCTAssertEqual(endings, [.ended], "ends once")

        // Also from a Continue line, and from the reader.
        let other = makeCoach()
        other.start()
        press(.done, on: other)
        XCTAssertTrue(other.consume(.back, focus: .reader, textInputFocused: false))
        XCTAssertEqual(other.stage, .finished)
    }

    func testEscInComposerDoesNotEndTutorial() {
        let coach = coachAtOpen()
        press(.open, on: coach)
        coach.didOpenComposer()
        XCTAssertFalse(coach.consume(.back, focus: .reader, textInputFocused: true), "Esc closes the draft")
        XCTAssertEqual(coach.stage, .commandCenter)
        XCTAssertEqual(endings, [])
    }

    func testWaitsForMailWhileSyncing() {
        rows = false
        syncing = true
        let coach = makeCoach()
        coach.start()
        XCTAssertEqual(coach.stage, .waitingForMail)
        XCTAssertEqual(coach.line, TutorialCoachLine(text: "Your mail is on its way…", keys: [], showsContinue: false))
        coach.inboxChanged()
        XCTAssertEqual(coach.stage, .waitingForMail)
        rows = true
        coach.inboxChanged()
        XCTAssertEqual(coach.stage, .done)
        coach.inboxChanged()
        XCTAssertEqual(coach.stage, .done, "only the wait reacts")
    }

    func testEmptyAfterSyncSkipsToCommandCenter() {
        rows = false
        syncing = false
        let empty = makeCoach()
        empty.start()
        XCTAssertEqual(empty.stage, .commandCenter)

        syncing = true
        let waiting = makeCoach()
        waiting.start()
        syncing = false
        waiting.inboxChanged()
        XCTAssertEqual(waiting.stage, .commandCenter)

        // The Inbox empties after E: Continue goes to ⌘K.
        rows = true
        let last = makeCoach()
        last.start()
        press(.done, on: last)
        rows = false
        press(.open, on: last)
        XCTAssertEqual(last.stage, .commandCenter)
    }

    func testRecapLeadsToGetMeToZeroThenFinish() {
        let suite = "tutorial-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        defaults.set(OnboardingStep.devices.rawValue, forKey: OnboardingModel.stepKey)
        let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { true })
        onboarding.start()
        onboarding.advance()
        XCTAssertEqual(onboarding.step, .tutorial, "Your iPhone and this Mac leads to the tour")

        let coach = TutorialCoach(
            remindCanRunNow: { false }, inboxHasRows: { false }, isSyncing: { false },
            onFinish: { ending in onboarding.tourEnded(ending) }
        )
        coach.start()
        coach.didOpenCommandCenter()
        XCTAssertEqual(coach.stage, .recap)
        XCTAssertTrue(coach.consume(.open, focus: .list, textInputFocused: false), "↩ is Get started")
        XCTAssertEqual(coach.stage, .finished)
        XCTAssertEqual(onboarding.step, .getMeToZero)
        XCTAssertEqual(defaults.string(forKey: OnboardingModel.stepKey), "getMeToZero")
        XCTAssertFalse(defaults.bool(forKey: OnboardingModel.completedKey))

        onboarding.getMeToZeroDismissed()
        XCTAssertNil(onboarding.step)
        XCTAssertTrue(defaults.bool(forKey: OnboardingModel.completedKey))
        XCTAssertNil(defaults.string(forKey: OnboardingModel.stepKey))

        // Esc ends the whole tour: no Get Me To Zero.
        defaults.set(OnboardingStep.tutorial.rawValue, forKey: OnboardingModel.stepKey)
        defaults.set(false, forKey: OnboardingModel.completedKey)
        let again = OnboardingModel(defaults: defaults, hasAccounts: { true })
        again.start()
        again.tourEnded(.ended)
        XCTAssertNil(again.step)
        XCTAssertTrue(defaults.bool(forKey: OnboardingModel.completedKey))
    }

    func testReplayTourFromSettings() throws {
        let suite = "tutorial-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        defaults.set(true, forKey: OnboardingModel.completedKey)
        let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { true })
        onboarding.start()
        XCTAssertNil(onboarding.step)
        XCTAssertTrue(onboarding.canReplayTour)
        XCTAssertTrue(onboarding.replayTour())
        XCTAssertEqual(onboarding.step, .tutorial)
        XCTAssertFalse(onboarding.presentsPages)
        XCTAssertEqual(OnboardingCopy.Tutorial.replayTour, "Replay the tour")
        XCTAssertFalse(onboarding.canReplayTour)

        XCTAssertFalse(onboarding.replayTour(), "not while the tour runs")

        // Only one window runs the tour.
        let first = UUID(), second = UUID()
        XCTAssertTrue(onboarding.claimTour(window: first))
        XCTAssertFalse(onboarding.claimTour(window: second))
        XCTAssertTrue(onboarding.claimTour(window: first))
        onboarding.releaseTour(window: first)
        XCTAssertTrue(onboarding.claimTour(window: second))

        let page = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/Settings/GeneralSettingsPage.swift"), encoding: .utf8)
        XCTAssertTrue(page.contains("identifier: \"settings.general.replayTour\""))
        XCTAssertTrue(page.contains(".disabled(!replayTourAvailable)"))
    }

    /// Replay the tour only after onboarding, with accounts, and nothing saved mid-way.
    func testReplayTourNeedsCompletedOnboardingAndAccounts() {
        let suite = "tutorial-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        var accounts = false
        let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { accounts })
        onboarding.start()
        accounts = true
        XCTAssertNotNil(onboarding.step, "first run: onboarding, not a replay")
        XCTAssertFalse(onboarding.canReplayTour)
        XCTAssertFalse(onboarding.replayTour())

        defaults.set(true, forKey: OnboardingModel.completedKey)
        defaults.set(OnboardingStep.getMeToZero.rawValue, forKey: OnboardingModel.stepKey)
        let saved = OnboardingModel(defaults: defaults, hasAccounts: { accounts })
        XCTAssertFalse(saved.canReplayTour, "a replay quit mid-way resumes instead")

        defaults.removeObject(forKey: OnboardingModel.stepKey)
        let done = OnboardingModel(defaults: defaults, hasAccounts: { accounts })
        done.start()
        XCTAssertTrue(done.canReplayTour)
        accounts = false
        let none = OnboardingModel(defaults: defaults, hasAccounts: { accounts })
        none.start()
        XCTAssertFalse(none.canReplayTour, "no accounts: Add your email shows")
        XCTAssertFalse(none.replayTour())
        XCTAssertNil(none.step)
    }

    /// An install that had accounts before onboarding existed never wrote completed: Replay
    /// is offered there too.
    func testReplayTourOfferedOnExistingAccountsInstallWithNoFlags() {
        let suite = "tutorial-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { true })
        onboarding.start()
        XCTAssertNil(onboarding.step)
        XCTAssertTrue(onboarding.canReplayTour)
        XCTAssertTrue(onboarding.replayTour())
        XCTAssertEqual(onboarding.step, .tutorial)
    }

    /// The window Replay brings to the front runs the tour, whichever window notices first.
    func testReplayClaimsTheWindowBroughtToFront() {
        let suite = "tutorial-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        defer { defaults.removePersistentDomain(forName: suite) }
        defaults.set(true, forKey: OnboardingModel.completedKey)
        let onboarding = OnboardingModel(defaults: defaults, hasAccounts: { true })
        onboarding.start()
        XCTAssertTrue(onboarding.replayTour(inWindowNumber: 42))
        let other = UUID(), front = UUID()
        XCTAssertFalse(onboarding.claimTour(window: other, windowNumber: 7), "another window noticed first")
        XCTAssertTrue(onboarding.claimTour(window: front, windowNumber: 42))
        XCTAssertFalse(onboarding.claimTour(window: other, windowNumber: 7))
    }

    /// While the recap card shows, only ↩ (Get started) and Esc act; the mail keys don't
    /// reach the mail behind it.
    func testRecapSwallowsMailKeys() {
        rows = false
        let coach = makeCoach()
        coach.start()
        coach.didOpenCommandCenter()
        XCTAssertEqual(coach.stage, .recap)
        for command: MailKeyCommand in [.done, .star, .remind, .next, .reply, .compose, .trash, .go(.inbox)] {
            XCTAssertTrue(coach.consume(command, focus: .list, textInputFocused: false), "\(command)")
        }
        XCTAssertEqual(coach.stage, .recap)
        XCTAssertTrue(coach.consume(.back, focus: .list, textInputFocused: false))
        XCTAssertEqual(endings, [.ended])
    }

    /// The toolbar's Command Center button, ⌘K and the menu all open it through one path the
    /// tour hears; the tour starts with no multi-selection (it hides the line and widens E).
    func testEveryCommandCenterOpenerAndCleanStart() throws {
        let root = try String(contentsOf: URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertEqual(root.components(separatedBy: "commandSurfaces.openGlobalCommandCenter()").count - 1, 1,
                       "one opener, which tells the tour")
        XCTAssertFalse(root.contains("action: commandSurfaces.openGlobalCommandCenter"))
        XCTAssertTrue(root.contains("""
            private func openCommandCenter() {
                commandSurfaces.openGlobalCommandCenter()
                #if os(macOS)
                tutorial.didOpenCommandCenter()
                #endif
            }
        """))
        let start = try XCTUnwrap(root.range(of: "private func startTour("))
        XCTAssertTrue(root[start.upperBound...].prefix(3_000).contains("mailbox.clearSelection()"))
    }

    /// The polish round's strings and rows, where a view can't be asserted more directly.
    func testPolishRoundSources() throws {
        XCTAssertEqual(OnboardingCopy.AI.modelPrompt, "anthropic/claude-sonnet-5.5")
        let root = URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let source: (String) throws -> String = { try String(contentsOf: root.appendingPathComponent("Sources/PlainpostUI/\($0)"), encoding: .utf8) }
        let advanced = try source("Settings/AdvancedSettingsPage.swift")
        XCTAssertTrue(advanced.contains("FormLink(\"Agent Approvals\")"))
        XCTAssertTrue(advanced.contains("FormLink(\"AI Index Status\")"))
        XCTAssertTrue(try source("Settings/AccountSettingsPage.swift").contains("SettingsHeaderSection("))
        // Every onboarding page is anchored at the top and scrolls under the bar (fix/onboarding-polish).
        let sync = try source("Onboarding/OnboardingSyncPage.swift")
        XCTAssertFalse(sync.contains("maxHeight: .infinity, alignment: .center"), "no page floats mid-screen")
        XCTAssertTrue(sync.contains(".reportsOnboardingScroll()"))
        XCTAssertFalse(try source("Onboarding/OnboardingDevicesPage.swift").contains(".segmented"))
    }

    func testCoachLineSegmentsKeysInText() {
        XCTAssertEqual(
            TutorialCoachLine(text: "Marked Done. It's in Done — G then E takes you there.", keys: ["G", "E"], showsContinue: true).segments,
            [.text("Marked Done. It's in Done — "), .key("G"), .text(" then "), .key("E"), .text(" takes you there.")]
        )
        XCTAssertEqual(
            TutorialCoachLine(text: "Hit ⌘K for everything else.", keys: ["⌘K"], showsContinue: false).segments,
            [.text("Hit "), .key("⌘K"), .text(" for everything else.")]
        )
        XCTAssertEqual(TutorialCoachLine(text: "Your mail is on its way…", keys: [], showsContinue: false).segments,
                       [.text("Your mail is on its way…")])
    }
}
#endif
