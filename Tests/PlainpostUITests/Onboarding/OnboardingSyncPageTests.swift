import Foundation
@testable import PlainpostUI
import XCTest

/// The Plainpost Sync step: Turn on only with its hook, Use my own server's two choices,
/// Not now, and the on state for a device that already syncs.
@MainActor
final class OnboardingSyncPageTests: XCTestCase {
    private var calls: [String] = []
    private var member = false

    override func setUp() {
        super.setUp()
        calls = []
        member = false
    }

    private func makeModel(turnOn: Bool) -> OnboardingSyncModel {
        var turnOnHook: (@MainActor () -> Void)?
        if turnOn {
            turnOnHook = { [unowned self] in self.calls.append("turnOn.onboarding") }
        }
        return OnboardingSyncModel(
            hooks: OnboardingSyncHooks(
                hasMembership: { [unowned self] in self.member },
                turnOn: turnOnHook,
                useOwnServer: { [unowned self] in self.calls.append("setUp") },
                joinWithCode: { [unowned self] in self.calls.append("join") }
            ),
            advance: { [unowned self] in self.calls.append("advance") }
        )
    }

    func testTurnOnHiddenWithoutHook() {
        let model = makeModel(turnOn: false)
        XCTAssertFalse(model.offersTurnOn)
        model.turnOn()
        XCTAssertEqual(calls, [])
    }

    func testTurnOnShownAndPresentsOnboardingEntry() {
        let model = makeModel(turnOn: true)
        XCTAssertTrue(model.offersTurnOn)
        model.turnOn()
        XCTAssertEqual(calls, ["turnOn.onboarding"])
    }

    /// Beta flag on: the step's Turn on presents the flow from onboarding. Off: it isn't there.
    func testTurnOnShownInBetaBuilds() {
        let beta = PlainpostSyncAvailability.isTurnOnOffered(
            info: [PlainpostSyncAvailability.infoKey: true], environment: [:]
        )
        let sync = PlainpostSyncTurnOnPreview.makeModel(stepDelay: .zero, turnOnOffered: beta)
        let model = OnboardingSyncModel(
            hooks: OnboardingSyncHooks(
                hasMembership: { false },
                turnOn: OnboardingSyncHooks.turnOnHook(sync: sync),
                useOwnServer: {},
                joinWithCode: {}
            ),
            advance: {}
        )
        XCTAssertTrue(model.offersTurnOn)
        XCTAssertNil(sync.presentedEntry)
        model.turnOn()
        XCTAssertEqual(sync.presentedEntry, .onboarding)

        let release = PlainpostSyncAvailability.isTurnOnOffered(info: [:], environment: [:])
        let hidden = PlainpostSyncTurnOnPreview.makeModel(stepDelay: .zero, turnOnOffered: release)
        XCTAssertNil(OnboardingSyncHooks.turnOnHook(sync: hidden))
        XCTAssertNil(OnboardingSyncHooks.turnOnHook(sync: nil), "no flow on this device")
    }

    func testUseMyOwnServerOffersSetUpAndJoin() {
        let model = makeModel(turnOn: false)
        model.useOwnServer()
        XCTAssertTrue(model.showsOwnServer)
        model.setUpOwnServer()
        XCTAssertFalse(model.showsOwnServer, "the sheet closes for the file picker")
        XCTAssertEqual(calls, [], "nothing is presented while the sheet is still closing")
        model.sheetDismissed()
        XCTAssertEqual(calls, ["setUp"])
        model.useOwnServer()
        model.joinWithCode()
        model.sheetDismissed()
        model.sheetDismissed()
        XCTAssertEqual(calls, ["setUp", "join"], "each choice is presented once")
        model.useOwnServer()
        model.sheetDismissed()
        XCTAssertEqual(calls, ["setUp", "join"], "Cancel presents nothing")
    }

    func testExistingMembershipShowsOnState() {
        member = true
        let model = makeModel(turnOn: true)
        XCTAssertTrue(model.isOn)
        XCTAssertFalse(model.offersTurnOn, "on: Continue only")
        model.continueOn()
        XCTAssertEqual(calls, ["advance"])
    }

    func testNotNowAdvances() {
        let model = makeModel(turnOn: false)
        XCTAssertFalse(model.isOn)
        model.notNow()
        XCTAssertEqual(calls, ["advance"])
    }

    func testMembershipAdvancesOnlyAfterAFlowStartedHere() {
        let model = makeModel(turnOn: false)
        model.membershipChanged(isMember: true)
        XCTAssertEqual(calls, [], "a membership that loads late is not one set up here")
        model.useOwnServer()
        model.joinWithCode()
        model.sheetDismissed()
        model.membershipChanged(isMember: false)
        XCTAssertEqual(calls, ["join"])
        model.membershipChanged(isMember: true)
        XCTAssertEqual(calls, ["join", "advance"])
    }
}
