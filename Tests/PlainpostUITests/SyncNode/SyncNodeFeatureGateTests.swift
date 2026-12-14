import Combine
import Foundation
import PlainpostCore
import PlainpostDB
import PlainpostProtocolTypes
@testable import PlainpostUI
import XCTest

@MainActor
final class SyncNodeFeatureGateTests: XCTestCase {
    private let direct = AccountID("direct")
    private let node = AccountID("node")

    /// The core's answer for the node account in node mode, in fallback, or for a Direct account.
    private enum World { case node, fallback }

    private func answers(_ world: @escaping () -> World, asked: @escaping () -> Void = {}) -> SyncNodeFeatureGate.Answers {
        { [direct] accountID, _ in
            asked()
            let answer: SyncNodeFeatureAnswer = accountID == direct ? .hidden(.needsSync, definite: true)
                : world() == .node ? .available : .fallback
            return SyncNodeFeature.allCases.map { CoreAPIV1.FeatureAnswer(answer, accountID: accountID, feature: $0) }
        }
    }

    func testAvailabilityIsPerAccount() {
        let gate = SyncNodeFeatureGate(answers: answers { .node })
        XCTAssertEqual(gate.availability(of: .snooze, for: direct), .hidden)
        XCTAssertEqual(gate.availability(of: .snooze, for: node), .available)
    }

    func testAnswersAreAskedAgainAfterTheThrottleInterval() {
        var clock = Date(timeIntervalSince1970: 1_900_000_000)
        var world = World.node
        var asks = 0
        let gate = SyncNodeFeatureGate(answers: answers({ world }, asked: { asks += 1 }), reloadInterval: 5, now: { clock })
        XCTAssertEqual(gate.availability(of: .snooze, for: node), .available)
        world = .fallback
        clock.addTimeInterval(1)
        XCTAssertEqual(gate.availability(of: .snooze, for: node), .available, "within the interval the kept answer stands")
        XCTAssertEqual(gate.availability(of: .rules, for: node), .available, "one ask answers every feature")
        XCTAssertEqual(asks, 1)
        clock.addTimeInterval(5)
        XCTAssertEqual(gate.availability(of: .snooze, for: node), .unavailable(reason: SyncNodeFeatureAvailability.unreachableReason))
    }

    func testAnswersNeverPublishButARefreshAnnouncesAChange() {
        var world = World.node
        let gate = SyncNodeFeatureGate(answers: answers { world })
        var announcements = 0
        var objectChanges = 0
        let subscriptions = [gate.changes.sink { announcements += 1 }, gate.objectWillChange.sink { objectChanges += 1 }]
        defer { subscriptions.forEach { $0.cancel() } }

        XCTAssertEqual(gate.availability(of: .snooze, for: node), .available)
        XCTAssertEqual(announcements + objectChanges, 0, "answering from a view body publishes nothing")
        gate.refresh()
        XCTAssertEqual(announcements, 0, "an unchanged answer stays quiet")
        world = .fallback
        gate.refresh()
        XCTAssertEqual(announcements, 1, "the Node going away is announced")
        world = .node
        gate.refresh()
        XCTAssertEqual(announcements, 2, "the Node coming back is announced")
        XCTAssertEqual(objectChanges, 2)
    }

    /// A Node's changed feature list emits no event of its own: the gate asks again when the core says the Node
    /// client's state moved or a mirror pass committed, and when the accounts change.
    func testTheCoresNodeSignalsAndAnAccountChangeAskAgain() {
        var world = World.node
        let center = NotificationCenter()
        let gate = SyncNodeFeatureGate(answers: answers { world })
        gate.reloadOnCoreSignals(center: center)
        gate.reloadOnAccountChanges(center: center)
        var announcements = 0
        let subscription = gate.changes.sink { announcements += 1 }
        defer { subscription.cancel() }
        XCTAssertEqual(gate.availability(of: .snooze, for: node), .available)

        world = .fallback
        center.post(name: CoreChangeSignal.notificationName, object: nil, userInfo: CoreChangeSignal.userInfo(for: .newMail))
        XCTAssertEqual(announcements, 0, "other core events don't ask again")
        center.post(name: CoreChangeSignal.notificationName, object: nil, userInfo: CoreChangeSignal.userInfo(for: .nodeStatusChanged))
        XCTAssertEqual(announcements, 1)
        XCTAssertEqual(gate.availability(of: .snooze, for: node), .unavailable(reason: SyncNodeFeatureAvailability.unreachableReason))

        world = .node
        center.post(name: CoreChangeSignal.notificationName, object: nil, userInfo: CoreChangeSignal.userInfo(for: .nodeMirrorCommitted))
        XCTAssertEqual(announcements, 2)
        world = .fallback
        center.post(name: MailStoreChangeSignal.notificationName, object: nil,
                    userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.mailbox.rawValue])
        XCTAssertEqual(announcements, 2, "a mailbox change doesn't")
        center.post(name: MailStoreChangeSignal.notificationName, object: nil,
                    userInfo: [MailStoreChangeSignal.scopeUserInfoKey: MailStoreChangeScope.accounts.rawValue])
        XCTAssertEqual(announcements, 3)
    }

    /// A read that fails is a failed check for every feature: hidden, never definite, so nothing moves on it.
    func testAFailedReadIsNeverDefinite() {
        let gate = SyncNodeFeatureGate(answers: { _, _ in throw CancellationError() })
        XCTAssertEqual(gate.answer(of: .scheduledSend, for: node), .checkFailed)
        XCTAssertFalse(gate.isDefinitelyHidden(.scheduledSend, for: node))
    }

    /// The device's membership goes with the ask: the core picks a Direct account's offer by it.
    func testTheMembershipGoesWithTheAsk() {
        var sent: [CoreAPIV1.FeatureMembership?] = []
        var membership: CoreAPIV1.FeatureMembership? = .member
        let gate = SyncNodeFeatureGate(answers: { _, asked in sent.append(asked); return [] }, membership: { membership }, reloadInterval: 0)
        _ = gate.answer(of: .snooze, for: direct)
        membership = .unknown
        _ = gate.answer(of: .snooze, for: direct)
        XCTAssertEqual(sent, [.member, .unknown])
    }

    func testFailedFeatureRefreshKeepsLastKnownFeatures() async {
        let answers = FeatureAnswers([["snooze.v1"], nil])
        let model = SyncNodeSettingsViewModel(refreshFeatures: { await answers.next() })
        await model.refreshFeatures()
        XCTAssertEqual(model.nodeFeatures, ["snooze.v1"])
        await model.refreshFeatures()
        XCTAssertEqual(model.nodeFeatures, ["snooze.v1"], "an unreachable Node keeps the last known list (spec D3 needs it)")
    }

    func testHiddenGateHidesEverything() {
        let gate = HiddenSyncNodeFeatureGate()
        for feature in SyncNodeFeature.allCases { XCTAssertEqual(gate.availability(of: feature, for: node), .hidden) }
    }

    func testFakeGateAnswersEveryAccountAlikeAndHidesUnlistedFeatures() {
        let fake = FakeSyncNodeFeatureGate([.rules: .available])
        XCTAssertEqual(fake.availability(of: .rules, for: node), .available)
        XCTAssertEqual(fake.availability(of: .rules, for: direct), .available)
        XCTAssertEqual(fake.availability(of: .snooze, for: node), .hidden)
    }

    func testMailSessionGateCanBeSwapped() {
        let session = MailSession.make()
        XCTAssertTrue(session.syncNodeFeatures is HiddenSyncNodeFeatureGate)
        session.syncNodeFeatures = FakeSyncNodeFeatureGate([.snooze: .available])
        XCTAssertEqual(session.syncNodeFeatures.availability(of: .snooze, for: node), .available)
    }
}

private actor FeatureAnswers {
    private var values: [[String]?]
    init(_ values: [[String]?]) { self.values = values }
    func next() -> [String]? { values.isEmpty ? nil : values.removeFirst() }
}
