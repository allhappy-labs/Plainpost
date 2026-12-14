import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// Compose's Remind Me (⇧⌘H) and Send Later (⇧⌘L) stay listed on every account; on one that can't
/// run them now they go through `RemindMeRoute`, and nothing is queued.
@MainActor
final class ComposeRemindGatingTests: XCTestCase {
    private let node = ComposerSchedulingFixtures.node.id
    private let direct = ComposerSchedulingFixtures.direct.id
    private var availability: [AccountID: SyncNodeFeatureAvailability] = [:]
    private var box = SchedulingDraftBox()

    override func setUp() async throws {
        availability = [node: .available, direct: .hidden]
        box = SchedulingDraftBox()
    }

    private func fixture(from account: AccountID, hooks: (turnOn: ((RemindMeFeature) -> Void)?, finish: (() -> Void)?)? = nil) -> (ComposerViewModel, MailSession) {
        let gate = PerAccountFeatureGate { [unowned self] _, id in availability[id] ?? .hidden }
        let session = MailSession.make(accountForMessage: { _ in nil })
        session.syncNodeFeatures = gate
        if let hooks { session.connectHostedSync(turnOn: hooks.turnOn, finishConnecting: hooks.finish, isHosted: { false }) }
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: account, box: box)
        composer.schedulingRouter = session.composeSchedulingRouter
        let service = ScheduledSendService(scheduling: FakeNodeSchedulingClient(), uploader: FakeNodeDraftUploader(), heldDrafts: FakeNodeHeldDraftReader())
        let box = box
        let localDrafts = HeldLocalDrafts(
            draft: { box.drafts[$0] }, held: { [] }, save: { box.drafts[$0.id] = $0 }, discard: { box.drafts[$0.id] = nil },
            snapshot: { ComposerRestoreSnapshot(savedDraft: $0, sourceMessageID: nil) }
        )
        composer.configureScheduling(gate: gate, scheduledMail: ScheduledMailModel(
            service: service, gate: gate, accounts: { [] }, localDrafts: localDrafts, sentMessageID: { _, _ in nil }
        ))
        return (composer, session)
    }

    func testComposeRemindMeOnDirectAccountOpensSheetForFollowUps() {
        let (composer, session) = fixture(from: direct)
        XCTAssertFalse(composer.requestScheduling(.followUps, resume: {}))
        XCTAssertEqual(session.needsPlainpostSync.presented, .needsSync(.followUps))
        XCTAssertEqual(NeedsPlainpostSyncCopy(route: .needsSync(.followUps))?.title, "Follow-up reminders need Plainpost Sync")
    }

    func testComposeSendLaterOnDirectAccountOpensSheetForSendLater() {
        let (composer, session) = fixture(from: direct)
        XCTAssertFalse(composer.requestScheduling(.sendLater, resume: {}))
        XCTAssertEqual(session.needsPlainpostSync.presented, .needsSync(.sendLater))
    }

    func testComposeOnNodeAccountUnchanged() {
        let (composer, session) = fixture(from: node)
        XCTAssertTrue(composer.requestScheduling(.followUps, resume: {}))
        XCTAssertTrue(composer.requestScheduling(.sendLater, resume: {}))
        XCTAssertNil(session.needsPlainpostSync.presented)
    }

    func testAnUnreachableNodeIsSaidInComposeAndOpensNothing() {
        availability[direct] = .unavailable(reason: "down")
        let (composer, session) = fixture(from: direct)
        XCTAssertFalse(composer.requestScheduling(.followUps, resume: {}))
        XCTAssertNil(session.needsPlainpostSync.presented)
        XCTAssertEqual(composer.schedulingNotice, RemindMeRoute.unreachableToast, "beside compose: its own window may be in front")
    }

    /// The menu and palette: listed on every account once routed, whether or not there's a
    /// message yet, since the answer is the sheet.
    func testBothStayListedOnADirectAccountEvenWithAnEmptyDraft() {
        let (composer, _) = fixture(from: direct)
        XCTAssertFalse(composer.canSend)
        for feature in [RemindMeFeature.followUps, .sendLater] {
            XCTAssertTrue(composer.offersScheduling(feature))
            XCTAssertTrue(composer.canRunSchedulingCommand(feature))
        }
    }

    func testANodeAccountStillNeedsAMessageToSchedule() {
        let (composer, _) = fixture(from: node)
        XCTAssertFalse(composer.canSend)
        XCTAssertTrue(composer.offersScheduling(.followUps))
        XCTAssertFalse(composer.canRunSchedulingCommand(.sendLater), "the picker has nothing to schedule yet")
        XCTAssertFalse(composer.canRunSchedulingCommand(.followUps))
    }

    /// A composer with no router (a preview, a test) hides them on Direct accounts: every app
    /// composer has one.
    func testAComposerWithoutARouterHidesThem() {
        let composer = ComposerSchedulingFixtures.twoAccountComposer(defaultAccount: direct, box: box)
        XCTAssertFalse(composer.offersScheduling(.followUps))
        XCTAssertFalse(composer.canRunSchedulingCommand(.sendLater))
        XCTAssertTrue(composer.requestScheduling(.followUps, resume: {}), "nothing routes it")
    }

    func testTheSheetResumesComposesOwnPickerWhenTheAccountBecameAvailable() {
        var turnedOn: [RemindMeFeature] = []
        let (composer, session) = fixture(from: direct, hooks: (turnOn: { turnedOn.append($0) }, finish: nil))
        var resumed = 0
        _ = composer.requestScheduling(.sendLater, resume: { resumed += 1 })
        XCTAssertEqual(session.needsPlainpostSync.buttons, [.turnOn, .ownServer, .notNow], "the P1 seam adds Turn on")
        session.needsPlainpostSync.turnOn()
        XCTAssertEqual(turnedOn, [.sendLater])
        session.needsPlainpostSync.flowDidClose()
        XCTAssertEqual(resumed, 0, "still Direct: dropped")

        _ = composer.requestScheduling(.sendLater, resume: { resumed += 1 })
        session.needsPlainpostSync.turnOn()
        availability[direct] = .available
        session.needsPlainpostSync.flowDidClose()
        XCTAssertEqual(resumed, 1)
        session.needsPlainpostSync.flowDidClose()
        XCTAssertEqual(resumed, 1, "once")
    }

    /// A compose window's sheet shows on that window, not behind it on the mail window.
    func testASheetShowsOnTheWindowThatAskedForIt() {
        let (composer, session) = fixture(from: direct)
        let window = UUID()
        _ = composer.requestScheduling(.followUps, host: window, resume: {})
        XCTAssertTrue(session.needsPlainpostSync.isPresenting(in: window))
        XCTAssertFalse(session.needsPlainpostSync.isPresenting(in: nil))
        session.needsPlainpostSync.notNow()
        _ = composer.requestScheduling(.followUps, resume: {})
        XCTAssertTrue(session.needsPlainpostSync.isPresenting(in: nil), "inline: the mail window's")
        XCTAssertFalse(session.needsPlainpostSync.isPresenting(in: window))
    }

    func testTurnOnCallsNeedsSyncEntry() {
        let (composer, session) = fixture(from: direct)
        let sync = PlainpostSyncTurnOnPreview.makeModel(stepDelay: .zero, turnOnOffered: true)
        session.connectHostedSync(sync, turnOnOffered: false)
        _ = composer.requestScheduling(.sendLater, resume: {})
        XCTAssertEqual(session.needsPlainpostSync.buttons, [.ownServer, .notNow], "not offered in this build")
        session.needsPlainpostSync.notNow()

        session.connectHostedSync(sync, turnOnOffered: true)
        _ = composer.requestScheduling(.sendLater, resume: {})
        XCTAssertEqual(session.needsPlainpostSync.buttons, [.turnOn, .ownServer, .notNow])
        session.needsPlainpostSync.turnOn()
        XCTAssertEqual(sync.presentedEntry, .needsSyncSheet(.sendLater))
        XCTAssertNil(session.needsPlainpostSync.presented)
    }

    func testChecklistCloseResumesPicker() async {
        let (_, session) = fixture(from: direct)
        let sync = PlainpostSyncTurnOnPreview.makeModel(stepDelay: .zero, turnOnOffered: true)
        session.connectHostedSync(sync, turnOnOffered: true)
        var resumed = 0
        session.needsPlainpostSync.present(
            .accountNotOnSync(.remindMe, email: "a@b.test", hosted: true),
            for: .init(feature: .remindMe, messageIDs: [], accountID: direct), resume: { resumed += 1 }
        )
        XCTAssertEqual(session.needsPlainpostSync.buttons, [.finishConnecting, .notNow])
        session.needsPlainpostSync.finishConnecting()
        XCTAssertEqual(sync.presentedEntry, .settings, "the flow, at the checklist")
        XCTAssertEqual(sync.step, .accounts)
        try? await Task.sleep(for: .milliseconds(20))
        XCTAssertEqual(resumed, 0, "not while the flow is open")

        availability[direct] = .available
        sync.dismiss()
        let end = Date().addingTimeInterval(5)
        while resumed == 0, Date() < end { try? await Task.sleep(for: .milliseconds(10)) }
        XCTAssertEqual(resumed, 1)
    }

    /// A checklist with nothing to open never closes: the request must not wait for a later flow.
    func testAFlowThatDoesNotOpenDropsTheRequest() async {
        let (_, session) = fixture(from: direct)
        let sync = PlainpostSyncTurnOnPreview.makeModel(stepDelay: .zero, turnOnOffered: true)
        sync.attach(moves: nil, connectCalendar: nil)
        session.connectHostedSync(sync, turnOnOffered: true)
        var resumed = 0
        session.needsPlainpostSync.present(
            .accountNotOnSync(.remindMe, email: "a@b.test", hosted: true),
            for: .init(feature: .remindMe, messageIDs: [], accountID: direct), resume: { resumed += 1 }
        )
        session.needsPlainpostSync.finishConnecting()
        XCTAssertNil(sync.presentedEntry)
        availability[direct] = .available
        session.needsPlainpostSync.flowDidClose()
        XCTAssertEqual(resumed, 0, "dropped when the flow didn't open")
    }

    func testTheHostedSeamAnswersTheRoute() {
        let session = MailSession.make(accountForMessage: { _ in nil })
        var hosted = false
        session.connectHostedSync(turnOn: nil, finishConnecting: nil, isHosted: { hosted })
        XCTAssertFalse(session.isHostedSync())
        hosted = true
        XCTAssertTrue(session.isHostedSync())
    }
}
