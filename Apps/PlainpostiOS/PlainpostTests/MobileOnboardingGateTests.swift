import PlainpostAccounts
import PlainpostCore
@testable import Plainpost
@testable import PlainpostUI
import XCTest

private struct FixedRoute: ProviderDetecting {
    let route: MailSetupRoute
    func route(for email: EmailAddress) async -> MailSetupRoute { route }
}

private struct NoAccountSetup: AccountSetupHandling {
    func addAccount(_ request: AccountSetupRequest, progress: @escaping @Sendable (AccountSetupProgress) async -> Void) async throws -> AccountSetupResult {
        throw AccountSetupHandlingError.unsupported
    }
    func syncInbox(for account: Account, progress: @escaping @Sendable (IMAPSyncProgress) async -> Void) async throws -> IMAPSyncResult {
        throw AccountSetupHandlingError.unsupported
    }
}

/// The iPhone's onboarding gate, in an iOS host.
@MainActor
final class MobileOnboardingGateTests: XCTestCase {
    private func defaults() throws -> UserDefaults {
        try XCTUnwrap(UserDefaults(suiteName: "MobileOnboardingGateTests.\(UUID().uuidString)"))
    }

    private func model(_ defaults: UserDefaults, accounts: Bool) -> OnboardingModel {
        OnboardingModel(defaults: defaults, hasAccounts: { accounts }, steps: OnboardingModel.iPhoneSteps(mailClientEntitled: false))
    }

    func testExistingInstallNeverSeesOnboarding() throws {
        let model = model(try defaults(), accounts: true)
        model.start()
        XCTAssertNil(model.step)
        XCTAssertFalse(model.presentsPages)
    }

    func testFreshInstallStartsAtWelcome() throws {
        let model = model(try defaults(), accounts: false)
        model.start()
        XCTAssertEqual(model.step, .welcome)
        XCTAssertTrue(model.presentsPages)
    }

    func testRelaunchResumesAtSavedStep() throws {
        let store = try defaults()
        let first = model(store, accounts: false)
        first.start()
        first.advance()
        XCTAssertEqual(first.step, .addEmail)
        let second = model(store, accounts: true)
        second.start()
        XCTAssertEqual(second.step, .addEmail)
    }

    func testAReadThatFailedStartsNothing() throws {
        struct Unread: Error {}
        let model = OnboardingModel(defaults: try defaults(), hasAccounts: { throw Unread() }, steps: OnboardingModel.iPhoneSteps(mailClientEntitled: false))
        model.start()
        XCTAssertNil(model.step, "not known is never no accounts")
    }

    func testIPhoneOrderHasNoDesktopTour() {
        XCTAssertEqual(OnboardingModel.iPhoneSteps(mailClientEntitled: true), [.welcome, .addEmail, .ai, .splits, .sync, .devices, .swipeTutorial, .defaultMailApp, .getMeToZero])
    }

    func testCopySaysThisIPhone() {
        XCTAssertEqual(OnboardingCopy.AI.choiceTitle(.foundation), "On this iPhone")
        XCTAssertEqual(OnboardingCopy.title(.devices), "Notifications")
        XCTAssertEqual(OnboardingCopy.allStrings.filter { $0.contains("this Mac") }, [])
    }

    /// The iPad has no shell and so no cover: with no account, its root opens Settings on
    /// Accounts, where Add Account is the same email-first setup.
    func testIPadFirstRunStillAddsAnAccount() async throws {
        XCTAssertFalse(MobileMailRootView.usesMobileShell(idiom: .pad))
        XCTAssertTrue(MobileMailRootView.usesMobileShell(idiom: .phone))
        XCTAssertEqual(PlainpostRootView.Inputs.settingsSection(initial: nil, destination: nil, needsFirstAccount: true), .accounts)
        let setup = AccountSetupViewModel(setup: NoAccountSetup())
        let model = EmailFirstSetupModel(setup: setup, detector: FixedRoute(route: .google(workspace: false)))
        model.email = "reader@gmail.com"
        await model.continueWithEmail()
        // Gmail connects with a Google app password (SPEC-H §8.1).
        XCTAssertEqual(model.phase, .route(.appPassword(MailProviderCatalog.googleGuide)))
    }

    // MARK: Who the mail is from

    /// iOS names every device owner "Mobile User": a new account starts from its address.
    func testANewAccountsNameIsNotTheDevices() async throws {
        let setup = AccountSetupViewModel(setup: NoAccountSetup())
        let model = EmailFirstSetupModel(setup: setup, detector: FixedRoute(route: .google(workspace: false)))
        model.email = "reader@gmail.com"
        await model.continueWithEmail()
        XCTAssertEqual(setup.displayName, "reader")
        let services = OnboardingAIModel.Services(
            foundationAvailability: { .available }, loadProfile: { nil }, saveProfile: { _ in }, draftDemo: { _, _, _ in "" }
        )
        XCTAssertEqual(services.defaultName(), "")
    }

    // MARK: A runtime replaced under the gate

    /// A new shell over a runtime that reads no accounts for a moment moves nobody to Welcome.
    func testANewEmptyRuntimeKeepsAnExistingInstallOutOfWelcome() throws {
        let store = try defaults()
        var accounts = true
        let model = OnboardingModel(defaults: store, hasAccounts: { accounts }, steps: OnboardingModel.iPhoneSteps(mailClientEntitled: false))
        model.start()
        XCTAssertNil(model.step)
        accounts = false
        model.start()
        XCTAssertNil(model.step, "not Welcome")
        XCTAssertNil(store.string(forKey: OnboardingModel.stepKey), "nothing saved for the next launch")
        accounts = true
        model.accountsChanged()
        XCTAssertFalse(model.presentsPages, "the accounts are back: \(model.showsAddEmailOnly)")
    }

    /// Continue before the swap would open the next page on a runtime about to go.
    func testContinueWaitsForTheRuntimeSwap() throws {
        let model = model(try defaults(), accounts: false)
        model.start()
        model.advance()
        XCTAssertEqual(model.step, .addEmail)
        model.replacesRuntimeOnAccountAdded = true
        model.accountAdded(AccountID("a"))
        XCTAssertTrue(model.isRuntimeSwapPending)
        model.advance()
        XCTAssertEqual(model.step, .addEmail, "still waiting")
        model.runtimeReplaced()
        XCTAssertFalse(model.isRuntimeSwapPending)
        model.advance()
        XCTAssertEqual(model.step, .ai)
    }

    // MARK: Replay

    func testForceQuitDuringReplayOnAPreOnboardingInstallDoesntReopenSetup() throws {
        let store = try defaults()
        let first = model(store, accounts: true)
        first.start()
        XCTAssertTrue(first.replayTour())
        XCTAssertTrue(store.bool(forKey: OnboardingModel.completedKey), "completed as a replay starts")
        let second = model(store, accounts: true)
        second.start()
        XCTAssertEqual(second.step, .swipeTutorial, "the tour goes on")
        XCTAssertTrue(second.isReplaying)
        second.back()
        XCTAssertEqual(second.step, .swipeTutorial, "never back into setup")
        second.advance()
        XCTAssertEqual(second.step, .getMeToZero)
    }

    // MARK: Get Me To Zero's wait

    func testAReadErrorIsNotZero() async {
        struct Unread: Error {}
        let model = GetMeToZeroModel(select: { _, _, _ in throw Unread() }, markDone: { _, _ in })
        await model.refresh()
        XCTAssertNil(model.conversationCount, "a failed read says nothing about the mail")
        XCTAssertTrue(model.readFailed)
    }

    func testTheStepWaitsForTheFirstSyncToFinish() {
        XCTAssertEqual(GetMeToZeroStepWait.next(count: 0, firstSyncFinished: false), .wait, "no mail yet")
        XCTAssertEqual(GetMeToZeroStepWait.next(count: nil, firstSyncFinished: true), .wait, "a failed read")
        XCTAssertEqual(GetMeToZeroStepWait.next(count: nil, firstSyncFinished: false), .wait)
        XCTAssertEqual(GetMeToZeroStepWait.next(count: 3, firstSyncFinished: false), .show, "old mail already")
        XCTAssertEqual(GetMeToZeroStepWait.next(count: 0, firstSyncFinished: true), .finish, "synced, and nothing old")
    }

    /// A first sync that never finishes (offline, a stuck account) doesn't hold the step forever:
    /// after about two minutes it finishes quietly.
    func testTheStepStopsWaitingAfterTwoMinutes() {
        XCTAssertEqual(GetMeToZeroStepWait.next(count: 0, firstSyncFinished: false, waited: .seconds(119)), .wait)
        XCTAssertEqual(GetMeToZeroStepWait.next(count: 0, firstSyncFinished: false, waited: .seconds(120)), .finish)
        XCTAssertEqual(GetMeToZeroStepWait.next(count: nil, firstSyncFinished: false, waited: .seconds(121)), .finish)
        XCTAssertEqual(GetMeToZeroStepWait.next(count: 4, firstSyncFinished: false, waited: .seconds(200)), .show, "old mail still shows")
    }

    func testReplayStartsAtTutorialThenGetMeToZero() throws {
        let store = try defaults()
        store.set(true, forKey: OnboardingModel.completedKey)
        let model = model(store, accounts: true)
        model.start()
        XCTAssertTrue(model.replayTour())
        XCTAssertEqual(model.step, .swipeTutorial)
        model.back()
        XCTAssertEqual(model.step, .swipeTutorial, "never back into setup")
        model.advance()
        XCTAssertEqual(model.step, .getMeToZero, "not the default mail step")
        XCTAssertTrue(model.presentsPages, "Get Me To Zero is a page in the cover here")
        model.getMeToZeroDismissed()
        XCTAssertNil(model.step)
    }

    func testDefaultMailStepHiddenWithoutEntitlementFlag() {
        XCTAssertFalse(OnboardingModel.iPhoneSteps(mailClientEntitled: false).contains(.defaultMailApp))
        XCTAssertTrue(OnboardingModel.iPhoneSteps(mailClientEntitled: true).contains(.defaultMailApp))
    }
}
