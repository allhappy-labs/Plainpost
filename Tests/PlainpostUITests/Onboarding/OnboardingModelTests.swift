import Combine
import Foundation
@testable import PlainpostUI
import XCTest

/// The onboarding state machine: the gate, persistence across a relaunch, Skip and Back, and
/// the Add your email page alone after onboarding when every account is gone.
@MainActor
final class OnboardingModelTests: XCTestCase {
    private var defaults: UserDefaults!
    private var suiteName = ""
    private var hasAccounts = false
    private var readFails = false
    private struct ReadFailure: Error {}

    override func setUp() {
        super.setUp()
        suiteName = "onboarding-tests-\(UUID().uuidString)"
        defaults = UserDefaults(suiteName: suiteName)
        hasAccounts = false
        readFails = false
    }

    override func tearDown() {
        defaults.removePersistentDomain(forName: suiteName)
        super.tearDown()
    }

    private func makeModel() -> OnboardingModel {
        OnboardingModel(defaults: defaults, hasAccounts: { [unowned self] in
            if self.readFails { throw ReadFailure() }
            return self.hasAccounts
        })
    }

    private var savedStep: String? { defaults.string(forKey: OnboardingModel.stepKey) }

    /// A session that passed the gate with accounts and then sees none for a moment (a Node
    /// rebind, a former Node's accounts released): Add your email alone, never Welcome, and
    /// nothing saved; it goes when the accounts come back.
    func testTransientZeroAccountsShowAddEmailAloneWithoutPersisting() {
        hasAccounts = true
        let model = makeModel()
        model.start()
        XCTAssertNil(model.step)

        hasAccounts = false
        model.accountsChanged()
        XCTAssertNil(model.step)
        XCTAssertTrue(model.showsAddEmailOnly)
        XCTAssertNil(savedStep)
        XCTAssertFalse(defaults.bool(forKey: OnboardingModel.completedKey))

        hasAccounts = true
        model.accountsChanged()
        XCTAssertFalse(model.showsAddEmailOnly)
        XCTAssertFalse(model.presentsPages)

        // Relaunch with the accounts back: nothing sticks.
        let relaunched = makeModel()
        relaunched.start()
        XCTAssertNil(relaunched.step)
        XCTAssertFalse(relaunched.presentsPages)
    }

    /// The first launch of a build read zero accounts for a moment (a Node rebind) and saved
    /// Welcome: when the accounts come back, Welcome goes and nothing stays saved, so later
    /// launches open the Inbox. Nobody can add an account on Welcome.
    func testFirstLaunchZeroReadThenAccountsReturnClearsSavedWelcome() {
        let model = makeModel()
        model.start()
        XCTAssertEqual(model.step, .welcome)
        XCTAssertEqual(savedStep, "welcome")

        hasAccounts = true
        model.accountsChanged()
        XCTAssertNil(model.step)
        XCTAssertFalse(model.presentsPages)
        XCTAssertNil(savedStep)

        let relaunched = makeModel()
        relaunched.start()
        XCTAssertNil(relaunched.step)
        XCTAssertFalse(relaunched.presentsPages, "the relaunch opens the Inbox")
        XCTAssertNil(savedStep)
    }

    /// A Welcome saved by an earlier zero read, read at launch with the accounts back: nothing
    /// shows and the saved step goes.
    func testLaunchWithAccountsAndSavedWelcomeShowsNothing() {
        defaults.set("welcome", forKey: OnboardingModel.stepKey)
        hasAccounts = true
        let model = makeModel()
        model.start()
        XCTAssertNil(model.step)
        XCTAssertFalse(model.presentsPages)
        XCTAssertNil(savedStep)
    }

    /// Every main window hears each store signal: a burst reads the accounts once, through the
    /// off-main reader.
    func testAccountSignalsInABurstReadTheAccountsOnce() async {
        var reads = 0
        let model = OnboardingModel(
            defaults: defaults, hasAccounts: { [unowned self] in self.hasAccounts },
            readAccountsInBackground: { [unowned self] in
                reads += 1
                await Task.yield()
                return self.hasAccounts
            }
        )
        model.start()
        XCTAssertEqual(model.step, .welcome)

        hasAccounts = true
        model.accountsMayHaveChanged()
        model.accountsMayHaveChanged()
        model.accountsMayHaveChanged()
        await model.accountsCheck?.value
        XCTAssertEqual(reads, 1)
        XCTAssertTrue(model.accountsExist)
        XCTAssertNil(model.step)
        XCTAssertNil(model.accountsCheck)
    }

    /// A signal while a read is under way reads again: that read may have missed the change.
    func testAnAccountSignalDuringTheReadReadsAgainAndTheLastAnswerWins() async throws {
        var reads = 0
        var release: CheckedContinuation<Void, Never>?
        let model = OnboardingModel(
            defaults: defaults, hasAccounts: { [unowned self] in self.hasAccounts },
            readAccountsInBackground: { [unowned self] in
                reads += 1
                let answer = self.hasAccounts
                if reads == 1 { await withCheckedContinuation { release = $0 } }
                return answer
            }
        )
        hasAccounts = true
        model.start()
        model.accountsMayHaveChanged()
        for _ in 0 ..< 200 where release == nil { try await Task.sleep(for: .milliseconds(5)) }
        let firstRead = try XCTUnwrap(release)

        hasAccounts = false
        model.accountsMayHaveChanged()
        firstRead.resume()
        await model.accountsCheck?.value
        XCTAssertEqual(reads, 2)
        XCTAssertFalse(model.accountsExist)
        XCTAssertTrue(model.showsAddEmailOnly)
    }

    /// Both app paths use the shared read, not one read per window.
    func testWindowsAskThroughTheCoalescedCheck() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
            .deletingLastPathComponent().deletingLastPathComponent()
        let view = try String(contentsOf: root.appendingPathComponent("Sources/PlainpostUI/PlainpostRootView.swift"), encoding: .utf8)
        XCTAssertFalse(view.contains(".accountsChanged()"))
        XCTAssertEqual(view.components(separatedBy: ".accountsMayHaveChanged()").count - 1, 2)
    }

    /// A failed account read isn't "no accounts": nothing starts and nothing is saved until a
    /// later read answers.
    func testFailedAccountReadDoesNotStartOnboarding() {
        readFails = true
        let model = makeModel()
        model.start()
        XCTAssertNil(model.step)
        XCTAssertFalse(model.presentsPages)
        XCTAssertNil(savedStep)
        model.accountsChanged()
        XCTAssertNil(savedStep)

        readFails = false
        model.accountsChanged()
        XCTAssertEqual(model.step, .welcome)
    }

    /// Continue with the accounts you added follows an account added elsewhere (Settings).
    func testAccountsExistIsPublished() {
        defaults.set("addEmail", forKey: OnboardingModel.stepKey)
        let model = makeModel()
        model.start()
        XCTAssertFalse(model.accountsExist)
        var changes = 0
        let observation = model.objectWillChange.sink { changes += 1 }
        defer { observation.cancel() }
        hasAccounts = true
        model.accountsChanged()
        XCTAssertTrue(model.accountsExist)
        XCTAssertGreaterThan(changes, 0)
        XCTAssertEqual(model.step, .addEmail)
    }

    func testFreshInstallStartsAtWelcome() {
        let model = makeModel()
        model.start()
        XCTAssertEqual(model.step, .welcome)
        XCTAssertTrue(model.presentsPages)
        XCTAssertEqual(savedStep, "welcome")
    }

    func testRelaunchResumesAtSavedStep() {
        let first = makeModel()
        first.start()
        first.advance()
        XCTAssertEqual(first.step, .addEmail)
        hasAccounts = true
        first.advance()
        XCTAssertEqual(first.step, .ai)

        // Quit and relaunch: the account exists now, but the saved step wins.
        let relaunched = makeModel()
        relaunched.start()
        XCTAssertEqual(relaunched.step, .ai)
        XCTAssertTrue(relaunched.presentsPages)
    }

    func testInstallWithAccountsAndNoSavedStepSkipsOnboarding() {
        hasAccounts = true
        let model = makeModel()
        model.start()
        XCTAssertNil(model.step)
        XCTAssertFalse(model.showsAddEmailOnly)
        XCTAssertFalse(model.presentsPages)
        XCTAssertNil(savedStep)
    }

    func testAddEmailCannotBeSkipped() {
        let model = makeModel()
        model.start()
        model.advance()
        XCTAssertEqual(model.step, .addEmail)
        XCTAssertFalse(OnboardingStep.addEmail.isSkippable)
        model.skip()
        XCTAssertEqual(model.step, .addEmail)
        XCTAssertEqual(savedStep, "addEmail")
    }

    func testSkipAdvancesAndPersists() {
        defaults.set("splits", forKey: OnboardingModel.stepKey)
        let model = makeModel()
        model.start()
        XCTAssertEqual(model.step, .splits)
        model.skip()
        XCTAssertEqual(model.step, .sync)
        XCTAssertEqual(savedStep, "sync")
        model.back()
        XCTAssertEqual(model.step, .splits)
        XCTAssertEqual(savedStep, "splits")
    }

    func testBackStopsAtWelcome() {
        let model = makeModel()
        model.start()
        model.back()
        XCTAssertEqual(model.step, .welcome)
        model.advance()
        model.back()
        XCTAssertEqual(model.step, .welcome)
    }

    func testFinishClearsStepAndMarksCompleted() {
        let model = makeModel()
        model.start()
        model.finish()
        XCTAssertNil(model.step)
        XCTAssertFalse(model.presentsPages)
        XCTAssertNil(savedStep)
        XCTAssertTrue(defaults.bool(forKey: OnboardingModel.completedKey))

        // Relaunch with no accounts: not Welcome again.
        let relaunched = makeModel()
        relaunched.start()
        XCTAssertNil(relaunched.step)
    }

    func testCompletedWithNoAccountsShowsAddEmailOnly() {
        defaults.set(true, forKey: OnboardingModel.completedKey)
        let model = makeModel()
        model.start()
        XCTAssertNil(model.step)
        XCTAssertTrue(model.showsAddEmailOnly)
        XCTAssertTrue(model.presentsPages)

        // Continue (an account was added) goes to the inbox.
        hasAccounts = true
        model.advance()
        XCTAssertFalse(model.showsAddEmailOnly)
        XCTAssertFalse(model.presentsPages)

        // The last account removed later: the page comes back.
        hasAccounts = false
        model.accountsChanged()
        XCTAssertTrue(model.showsAddEmailOnly)
    }

    func testReplayTourStartsAtTutorialWithoutPages() {
        hasAccounts = true
        defaults.set(true, forKey: OnboardingModel.completedKey)
        let model = makeModel()
        model.start()
        model.replayTour()
        XCTAssertEqual(model.step, .tutorial)
        XCTAssertFalse(model.presentsPages, "the tutorial runs over the mail shell")
        XCTAssertEqual(savedStep, "tutorial")
        XCTAssertTrue(defaults.bool(forKey: OnboardingModel.completedKey))
    }

    func testJoinWithCodeAccountsAdvance() {
        let model = makeModel()
        model.start()
        model.advance()
        XCTAssertEqual(model.step, .addEmail)
        // A joined Node's accounts count as accounts.
        model.joinedWithCode()
        XCTAssertEqual(model.step, .ai)

        defaults.removePersistentDomain(forName: suiteName)
        defaults.set(true, forKey: OnboardingModel.completedKey)
        let alone = makeModel()
        alone.start()
        XCTAssertTrue(alone.showsAddEmailOnly)
        alone.joinedWithCode()
        XCTAssertFalse(alone.presentsPages)
    }

    func testAdvancePastPagesRunsTheTourThenFinishes() {
        defaults.set("devices", forKey: OnboardingModel.stepKey)
        hasAccounts = true
        let model = makeModel()
        model.start()
        model.advance()
        XCTAssertEqual(model.step, .tutorial)
        XCTAssertFalse(model.presentsPages)
        model.advance()
        XCTAssertEqual(model.step, .getMeToZero)
        XCTAssertEqual(savedStep, "getMeToZero", "quitting in Get Me To Zero comes back to it")
        model.advance()
        XCTAssertNil(model.step)
        XCTAssertTrue(defaults.bool(forKey: OnboardingModel.completedKey))
    }

    func testPageStepsAndDots() {
        XCTAssertEqual(OnboardingModel.macSteps.filter(\.isPage), [.welcome, .addEmail, .ai, .splits, .sync, .devices])
        XCTAssertEqual(OnboardingStep.dotSteps, [.addEmail, .ai, .splits, .sync, .devices])
    }
    /// One model for the app: two main windows share it, only one shows the pages, and a
    /// step taken in it is the step for both.
    func testTwoWindowsShareOneOnboardingAndOnlyOneShowsThePages() {
        let model = makeModel()
        let first = UUID(), second = UUID()
        model.attach(window: first)
        model.attach(window: second)
        model.start()
        XCTAssertTrue(model.showsPages(in: first))
        XCTAssertFalse(model.showsPages(in: second), "the second window says setup continues elsewhere")
        XCTAssertTrue(model.presentsPages)

        model.advance()
        XCTAssertEqual(model.step, .addEmail, "one advance, one step, whichever window shows it")

        model.movePages(to: second)
        XCTAssertFalse(model.showsPages(in: first))
        XCTAssertTrue(model.showsPages(in: second))

        model.detach(window: first)
        XCTAssertEqual(model.pageWindow, second, "closing the other window leaves the pages where they are")
        model.detach(window: second)
        XCTAssertNil(model.pageWindow)
        model.attach(window: first)
        XCTAssertTrue(model.showsPages(in: first), "a remaining window takes the pages")

        model.finish()
        XCTAssertFalse(model.showsPages(in: first))
        XCTAssertFalse(model.presentsPages, "finishing in one window finishes it for all")
    }
}
