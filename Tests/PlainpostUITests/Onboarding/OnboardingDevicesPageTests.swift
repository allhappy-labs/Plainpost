import Foundation
import PlainpostCore
import PlainpostTestSupport
@testable import PlainpostDB
@testable import PlainpostUI
import XCTest

/// Your iPhone and this Mac: one notification choice for every account, the permission asked
/// from here, the iPhone code only with Sync (or a download link), the default mail app row
/// and the privacy promise. Nothing here touches the real notification center or mail handler.
@MainActor
final class OnboardingDevicesPageTests: XCTestCase {
    private var member = false
    private var codeCalls: [String] = []

    override func setUp() {
        super.setUp()
        member = false
        codeCalls = []
    }

    private func makeStore(accounts: [String]) throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("onboarding-devices")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        try store.cacheAccounts(accounts.map { id in
            Account(id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.com"),
                    imapHost: "imap.example.com", smtpHost: "smtp.example.com")
        })
        return store
    }

    private func makeModel(
        store: SQLiteMailStore? = nil,
        center: DevicesRecordingCenter = DevicesRecordingCenter(status: .notDetermined, requestResult: .authorized),
        defaultMailApp: FakeDefaultMailApp = FakeDefaultMailApp(),
        iPhoneApp: URL? = nil
    ) -> OnboardingDevicesModel {
        let suite = "onboarding-devices-\(UUID().uuidString)"
        let defaults = UserDefaults(suiteName: suite)!
        addTeardownBlock { defaults.removePersistentDomain(forName: suite) }
        return OnboardingDevicesModel(
            splits: InboxSplitsModel(store: store),
            permission: NotificationPermissionModel(center: center, defaults: defaults),
            defaultMailApp: defaultMailApp,
            code: OnboardingDevicesModel.JoinCodeHooks(
                hasMembership: { [unowned self] in self.member },
                start: { [unowned self] in self.codeCalls.append("start") },
                stop: { [unowned self] in self.codeCalls.append("stop") }
            ),
            iPhoneApp: iPhoneApp
        )
    }

    func testPolicyAppliedToEveryAccount() async throws {
        let store = try makeStore(accounts: ["home", "work"])
        let model = makeModel(store: store)
        await model.appear()
        XCTAssertEqual(model.policy, .important, "Important by default")

        model.choose(.all)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: AccountID("home")), .all)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: AccountID("work")), .all)
        XCTAssertNil(model.policyError)

        model.choose(.none)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: AccountID("home")), .none)
        XCTAssertEqual(try store.inboxNotificationPolicy(accountID: AccountID("work")), .none)

        // Coming back to the page shows what was chosen.
        let again = makeModel(store: store)
        await again.appear()
        XCTAssertEqual(again.policy, .none)
        XCTAssertEqual(OnboardingCopy.Devices.policyChoices.map(\.title), ["Important", "All mail", "None"])
    }

    func testNotificationsButtonRequestsAuthorization() async {
        let center = DevicesRecordingCenter(status: .notDetermined, requestResult: .authorized)
        let model = makeModel(center: center)
        await model.appear()
        XCTAssertFalse(model.notificationsOn)
        var calls = await center.requests()
        XCTAssertEqual(calls, 0, "appearing never asks")

        await model.turnOnNotifications()
        calls = await center.requests()
        XCTAssertEqual(calls, 1)
        XCTAssertTrue(model.notificationsOn, "Notifications are on once allowed")

        await model.turnOnNotifications()
        calls = await center.requests()
        XCTAssertEqual(calls, 1, "asked once")

        let denied = DevicesRecordingCenter(status: .denied, requestResult: .denied)
        let deniedModel = makeModel(center: denied)
        await deniedModel.appear()
        await deniedModel.turnOnNotifications()
        calls = await denied.requests()
        XCTAssertEqual(calls, 0, "a refusal is never asked again; System Settings is offered")
        XCTAssertTrue(deniedModel.notificationsDenied)
    }

    func testQRHiddenWithoutMembershipOrLink() async {
        XCTAssertNil(PlainpostLinks.iPhoneApp, "no App Store listing yet")
        let model = makeModel()
        XCTAssertEqual(model.qrCode, .hidden)
        await model.appear()
        model.disappear()
        XCTAssertEqual(codeCalls, [], "no code is made without Sync")

        let link = URL(string: "https://apps.apple.com/app/id1")!
        let withLink = makeModel(iPhoneApp: link)
        XCTAssertEqual(withLink.qrCode, .download(link))
    }

    func testJoinQRWithMembership() async {
        member = true
        let model = makeModel(iPhoneApp: URL(string: "https://apps.apple.com/app/id1"))
        XCTAssertEqual(model.qrCode, .join, "the join code wins over the download link")
        await model.appear()
        XCTAssertEqual(codeCalls, ["start"], "the code shows on the page")
        model.disappear()
        XCTAssertEqual(codeCalls, ["start", "stop"], "and is withdrawn when the page goes")
    }

    func testDefaultMailRowReflectsState() async {
        let app = FakeDefaultMailApp()
        let model = makeModel(defaultMailApp: app)
        await model.appear()
        XCTAssertFalse(model.isDefaultMailApp)

        await model.makeDefault()
        XCTAssertEqual(app.makeDefaultCalls, 1)
        XCTAssertTrue(model.isDefaultMailApp)
        XCTAssertNil(model.defaultMailError)

        let failing = FakeDefaultMailApp()
        failing.fails = true
        let failingModel = makeModel(defaultMailApp: failing)
        await failingModel.makeDefault()
        XCTAssertFalse(failingModel.isDefaultMailApp)
        XCTAssertEqual(failingModel.defaultMailError, OnboardingCopy.Devices.defaultMailFailed)

        let already = FakeDefaultMailApp()
        already.isDefault = true
        let alreadyModel = makeModel(defaultMailApp: already)
        await alreadyModel.appear()
        XCTAssertTrue(alreadyModel.isDefaultMailApp)
        XCTAssertEqual(OnboardingCopy.Devices.isDefaultMailApp, "Plainpost is your default mail app")
        XCTAssertEqual(OnboardingCopy.Devices.makeDefault, "Make Plainpost your default mail app")
    }

    func testPrivacyPromiseVerbatim() {
        XCTAssertEqual(
            OnboardingCopy.Devices.privacyPromise,
            "Plainpost never tells senders when you read their mail and never tracks the people you write to."
        )
        #if os(macOS)
        XCTAssertEqual(OnboardingCopy.title(.devices), "Your iPhone and this Mac")
        #else
        XCTAssertEqual(OnboardingCopy.title(.devices), "Notifications")
        #endif
        XCTAssertEqual(OnboardingCopy.Devices.scanWithIPhone, "Scan with Plainpost on your iPhone")
        XCTAssertTrue(OnboardingCopy.allStrings.contains(OnboardingCopy.Devices.privacyPromise), "the jargon audit reads it")
    }
}

@MainActor
final class FakeDefaultMailApp: DefaultMailAppSetting {
    var isDefault = false
    var fails = false
    private(set) var makeDefaultCalls = 0

    struct Refused: Error {}

    func makeDefault() async throws {
        makeDefaultCalls += 1
        if fails { throw Refused() }
        isDefault = true
    }
}

actor DevicesRecordingCenter: SystemNotificationCenterAdapting {
    private var status: LocalNotificationAuthorization
    private let requestResult: LocalNotificationAuthorization
    private var requestCount = 0

    init(status: LocalNotificationAuthorization, requestResult: LocalNotificationAuthorization) {
        self.status = status
        self.requestResult = requestResult
    }

    func authorizationStatus() async -> LocalNotificationAuthorization { status }

    func requestAuthorization() async throws -> LocalNotificationAuthorization {
        requestCount += 1
        status = requestResult
        return requestResult
    }

    func add(_ notification: PlainpostNotification) async throws {}

    func requests() -> Int { requestCount }
}
