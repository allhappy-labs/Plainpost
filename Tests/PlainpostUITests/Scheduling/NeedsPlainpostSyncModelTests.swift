import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

@MainActor
final class NeedsPlainpostSyncModelTests: XCTestCase {
    private let request = NeedsPlainpostSyncModel.PendingRequest(feature: .remindMe, messageIDs: [MessageID("m1"), MessageID("m2")], accountID: AccountID("acc"))
    private var route = RemindMeRoute.needsSync(.remindMe)
    private var opened: [NeedsPlainpostSyncModel.PendingRequest] = []
    private var turnedOn: [RemindMeFeature] = []
    private var finished = 0
    private var ownServer = 0
    private var accountSync: [AccountID] = []

    override func setUp() async throws {
        route = .needsSync(.remindMe)
        opened = []
        turnedOn = []
        finished = 0
        ownServer = 0
        accountSync = []
    }

    private func model(withP1Hooks: Bool = false) -> NeedsPlainpostSyncModel {
        NeedsPlainpostSyncModel(
            hooks: NeedsPlainpostSyncHooks(
                turnOn: withP1Hooks ? { [unowned self] in turnedOn.append($0) } : nil,
                finishConnecting: withP1Hooks ? { [unowned self] in finished += 1 } : nil,
                openOwnServer: { [unowned self] in ownServer += 1 },
                openAccountSync: { [unowned self] in accountSync.append($0) }
            ),
            routeFor: { [unowned self] _ in route },
            openPicker: { [unowned self] in opened.append($0) }
        )
    }

    func testTurnOnHiddenWithoutHook() {
        let subject = model()
        subject.present(.needsSync(.remindMe), for: request)
        XCTAssertEqual(subject.buttons, [.ownServer, .notNow])
    }

    func testTurnOnPresentsNeedsSyncEntryForFeature() {
        let subject = model(withP1Hooks: true)
        subject.present(.needsSync(.sendLater), for: request)
        XCTAssertEqual(subject.buttons, [.turnOn, .ownServer, .notNow])
        subject.turnOn()
        XCTAssertEqual(turnedOn, [.remindMe], "the request's feature")
        XCTAssertNil(subject.presented, "the sheet closes for the flow")
    }

    func testHostedAccountNotOnSyncOffersFinishConnecting() {
        let subject = model(withP1Hooks: true)
        subject.present(.accountNotOnSync(.remindMe, email: "a@b.test", hosted: true), for: request)
        XCTAssertEqual(subject.buttons, [.finishConnecting, .notNow])
        subject.finishConnecting()
        XCTAssertEqual(finished, 1)
    }

    func testOwnServerAccountNotOnSyncOffersSyncThisAccount() {
        let subject = model()
        subject.present(.accountNotOnSync(.remindMe, email: "a@b.test", hosted: false), for: request)
        XCTAssertEqual(subject.buttons, [.accountSync, .notNow])
        subject.syncThisAccount()
        XCTAssertEqual(accountSync, [AccountID("acc")])
    }

    func testServerNeedsUpdateOffersOKOnly() {
        let subject = model(withP1Hooks: true)
        subject.present(.serverNeedsUpdate(.remindMe), for: request)
        XCTAssertEqual(subject.buttons, [.ok])
    }

    func testResumeOpensPickerOnlyWhenAccountBecameAvailable() {
        let subject = model()
        subject.present(.needsSync(.remindMe), for: request)
        subject.useOwnServer()
        XCTAssertEqual(ownServer, 1)
        route = .picker
        subject.flowDidClose()
        XCTAssertEqual(opened, [request], "the same conversations")
        subject.flowDidClose()
        XCTAssertEqual(opened, [request], "once")
    }

    func testResumeDropsRequestOtherwise() {
        let subject = model()
        subject.present(.needsSync(.remindMe), for: request)
        subject.useOwnServer()
        subject.flowDidClose()
        route = .picker
        subject.flowDidClose()
        XCTAssertEqual(opened, [], "dropped at the first close")

        subject.present(.needsSync(.remindMe), for: request)
        subject.notNow()
        subject.flowDidClose()
        XCTAssertEqual(opened, [], "Not now drops it")
    }

    func testAFlowClosingWhileTheSheetIsUpResumesNothing() {
        let subject = model()
        subject.present(.needsSync(.remindMe), for: request)
        route = .picker
        subject.flowDidClose()
        XCTAssertEqual(opened, [])
        XCTAssertEqual(subject.presented, .needsSync(.remindMe))
    }

    func testAToastRouteShowsTheToastAndHoldsNothing() {
        let subject = model()
        subject.present(.toast("Plainpost Sync is still connecting."), for: request)
        XCTAssertNil(subject.presented)
        XCTAssertEqual(subject.toast?.title, "Plainpost Sync is still connecting.")
        route = .picker
        subject.flowDidClose()
        XCTAssertEqual(opened, [])
    }

    func testAFailedCheckOffersRetryAndNeverTheSheet() {
        var refreshes = 0
        route = .checkFailed
        let subject = NeedsPlainpostSyncModel(
            hooks: NeedsPlainpostSyncHooks(turnOn: nil, finishConnecting: nil, openOwnServer: {}, openAccountSync: { _ in }),
            routeFor: { [unowned self] _ in route }, openPicker: { [unowned self] in opened.append($0) },
            refreshFacts: { refreshes += 1 }
        )
        subject.present(.checkFailed, for: request)
        XCTAssertNil(subject.presented)
        XCTAssertEqual(subject.toast?.offersRetry, true)
        route = .picker
        subject.retry()
        XCTAssertEqual(refreshes, 1, "reads again first")
        XCTAssertEqual(opened, [request])
        XCTAssertNil(subject.toast)
    }

    func testResumeRefreshesBeforeItAsks() {
        var events: [String] = []
        let subject = NeedsPlainpostSyncModel(
            hooks: NeedsPlainpostSyncHooks(turnOn: nil, finishConnecting: nil, openOwnServer: {}, openAccountSync: { _ in }),
            routeFor: { _ in events.append("route"); return .picker }, openPicker: { _ in },
            refreshFacts: { events.append("refresh") }
        )
        subject.present(.needsSync(.remindMe), for: request)
        subject.useOwnServer()
        subject.flowDidClose()
        XCTAssertEqual(events, ["refresh", "route"])
    }

    func testEscClosesEveryVariant() throws {
        let source = try String(contentsOfFile: #filePath.replacingOccurrences(of: "Tests/PlainpostUITests/Scheduling/NeedsPlainpostSyncModelTests.swift", with: "Sources/PlainpostUI/Scheduling/NeedsPlainpostSyncSheet.swift"), encoding: .utf8)
        XCTAssertTrue(source.contains("Button(\"\", action: model.notNow)\n                .keyboardShortcut(.cancelAction)"), "one cancel, whichever button is primary")
        let subject = model()
        for route in [RemindMeRoute.serverNeedsUpdate(.remindMe), .needsSync(.remindMe), .accountNotOnSync(.remindMe, email: "a@b.test", hosted: false)] {
            subject.present(route, for: request)
            subject.notNow()
            XCTAssertNil(subject.presented)
        }
    }

    func testCopyPerFeature() {
        func copy(_ route: RemindMeRoute) -> [String] {
            let copy = NeedsPlainpostSyncCopy(route: route)
            return [copy?.title, copy?.body].compactMap { $0 }
        }
        XCTAssertEqual(copy(.needsSync(.remindMe)), ["Remind Me needs Plainpost Sync", "It brings this conversation back even when your devices are off."])
        XCTAssertEqual(copy(.needsSync(.sendLater)), ["Send Later needs Plainpost Sync", "It sends your message at the right time even when your devices are off."])
        XCTAssertEqual(copy(.needsSync(.followUps)), ["Follow-up reminders need Plainpost Sync", "It tells you when nobody replied, even when your devices are off."])
        XCTAssertEqual(copy(.accountNotOnSync(.remindMe, email: "a@b.test", hosted: false)),
                       ["a@b.test isn't on Plainpost Sync yet", "Remind Me works once this account syncs with Plainpost Sync."])
        XCTAssertEqual(copy(.accountNotOnSync(.followUps, email: "a@b.test", hosted: false)),
                       ["a@b.test isn't on Plainpost Sync yet", "Follow-up reminders work once this account syncs with Plainpost Sync."])
        XCTAssertEqual(copy(.serverNeedsUpdate(.remindMe)), ["Your server needs an update for Remind Me."])
        XCTAssertEqual(copy(.serverNeedsUpdate(.followUps)), ["Your server needs an update for follow-up reminders."])
    }

    /// The Reminders view offers the same buttons with no sheet, and no conversation to resume on.
    func testTheRemindersViewsContentAsksForItsOwnServerWithoutASheet() {
        var opened = 0
        var picked: [NeedsPlainpostSyncModel.PendingRequest] = []
        let subject = NeedsPlainpostSyncModel(
            hooks: NeedsPlainpostSyncHooks(turnOn: nil, finishConnecting: nil, openOwnServer: { opened += 1 }, openAccountSync: { _ in }),
            routeFor: { _ in .needsSync(.remindMe) }, openPicker: { picked.append($0) }
        )
        XCTAssertEqual(subject.buttons(for: .needsSync(.remindMe)), [.ownServer, .notNow])
        subject.perform(.ownServer, for: .init(feature: .remindMe, messageIDs: [], accountID: AccountID("d")))
        XCTAssertEqual(opened, 1)
        XCTAssertNil(subject.presented)
        subject.flowDidClose()
        XCTAssertTrue(picked.isEmpty, "still Direct: nothing resumes")
    }

    func testTheRemindersBodySpeaksOfConversations() {
        XCTAssertEqual(NeedsPlainpostSyncCopy.remindersBody(route: .needsSync(.remindMe)), "It brings conversations back even when your devices are off.")
        XCTAssertNil(NeedsPlainpostSyncCopy.remindersBody(route: .accountNotOnSync(.remindMe, email: "a@b", hosted: false)))
    }
}
