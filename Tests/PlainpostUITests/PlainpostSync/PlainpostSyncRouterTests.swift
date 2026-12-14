import Foundation
import XCTest
@testable import PlainpostAccountRuntime
@testable import PlainpostUI

final class PlainpostSyncRouterTests: XCTestCase {
    private static let file = #"{"capability":"paWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaWlpaU","capabilityID":"AQIDBAUGBwgJCgsMDQ4PEA","canonicalOrigin":"https://t-7f3a.eu.plainpost.dev:443","kind":"sync-node.bootstrap-profile.v3","nodeDeviceID":"11111111-1111-4111-8111-111111111111","purpose":"genesis","signingKeyDigest":"ERERERERERERERERERERERERERERERERERERERERERE"}"# + "\n"
    private let profile = try! SyncNodeBootstrapProfile.decode(Data(PlainpostSyncRouterTests.file.utf8))
    private let erasesAt = Date(timeIntervalSince1970: 1_800_000_000)

    private func tenant(_ state: HostedTenant.State, bootstrap: Bool = false, nodeID: String? = "node-1", failure: HostedTenant.Failure? = nil, schedule: Date? = nil) -> HostedTenant {
        HostedTenant(id: "t-1", state: state, step: nil, failure: failure, origin: nil, nodeID: nodeID, bootstrap: bootstrap ? profile : nil, erase: nil, eraseScheduledAt: schedule, createdAt: Date(timeIntervalSince1970: 0))
    }

    private func route(_ account: HostedAccountState = .trial, _ tenant: HostedTenant?, node: String? = nil, pending: Bool = false, linked: Bool? = nil, journal given: PlainpostSyncJournal = PlainpostSyncJournal(), tapped: Bool = true, offersRecoveryKey: Bool = false) -> PlainpostSyncRoute {
        var journal = given
        if !offersRecoveryKey { journal.recoveryKeyAsked = true }
        return PlainpostSyncRouter.next(status: HostedStatus(account: account, entitlements: [], tenant: tenant, trialEndsAt: nil, renewsAt: nil), localNodeID: node, genesisPending: pending, linked: linked, journal: journal, turnOnTapped: tapped)
    }

    func testSecondDeviceRouteOffersARecoveryKey() {
        // A device with no Node on a ready tenant lands on the screen with Use a Recovery Key.
        XCTAssertEqual(route(.active, tenant(.ready), node: nil), .secondDevice)
        XCTAssertFalse(PlainpostSyncCopy.useRecoveryKey.isEmpty)
    }

    func testARecoveryKeyIsOfferedOnceBeforeTheAccounts() {
        var journal = PlainpostSyncJournal(searchAnswered: true)
        XCTAssertEqual(route(.trial, tenant(.ready), node: "node-1", linked: true, journal: journal, offersRecoveryKey: true), .recoveryKey)
        journal.recoveryKeyAsked = true
        XCTAssertEqual(route(.trial, tenant(.ready), node: "node-1", linked: true, journal: journal, offersRecoveryKey: true), .accounts)
        var newRequest = journal
        newRequest.resetForNewRequest(id: UUID())
        XCTAssertFalse(newRequest.recoveryKeyAsked, "a new tenant asks again")
    }

    func testTheRouterFollowsEveryStatusInOrder() {
        XCTAssertEqual(route(.inviteRequired, nil), .invite)
        XCTAssertEqual(route(.inviteRequired, tenant(.erasing)), .invite)
        XCTAssertEqual(route(.erasing, nil, journal: PlainpostSyncJournal(erasingTenantID: "t-9")), .erasing(tenantID: "t-9"))
        XCTAssertEqual(route(.erasing, nil), .erasing(tenantID: nil))
        XCTAssertEqual(route(.erasing, tenant(.ready)), .erasing(tenantID: "t-1"))
        XCTAssertEqual(route(.none, tenant(.ready), node: "node-1", linked: false), .link)
        XCTAssertEqual(route(.grace, tenant(.ready), node: "node-1", linked: true, journal: PlainpostSyncJournal(searchAnswered: true, accountsOffered: true)), .ready)
        XCTAssertEqual(route(.active, tenant(.ready), node: "node-1", linked: true, journal: PlainpostSyncJournal(searchAnswered: true, accountsOffered: true)), .ready)
        XCTAssertEqual(route(.active, tenant(.erasing)), .erasing(tenantID: "t-1"))
        XCTAssertEqual(route(.suspended, tenant(.ready)), .suspended)
        XCTAssertEqual(route(.paused, nil), .paused(erasesAt: nil))
        XCTAssertEqual(route(.trial, nil, pending: true), .resumeGenesis)
        XCTAssertEqual(route(.none, nil), .provision(newRequest: false))
        XCTAssertEqual(route(.trial, tenant(.erased)), .provision(newRequest: true))
        XCTAssertEqual(route(.trial, tenant(.failed, failure: .init(code: "x", retryable: true))), .failed(retryable: true))
        XCTAssertEqual(route(.trial, tenant(.failed)), .failed(retryable: false))
        XCTAssertEqual(route(.trial, tenant(.provisioning)), .waitForTenant(id: "t-1"))
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), journal: PlainpostSyncJournal(clientRequestID: UUID(), started: true)), .genesis(profile))
        XCTAssertEqual(route(.trial, tenant(.ready, schedule: erasesAt), node: "other"), .startOverScheduled(erasesAt: erasesAt))
        XCTAssertEqual(route(.trial, tenant(.ready), node: "other"), .secondDevice)
        XCTAssertEqual(route(.trial, tenant(.ready), node: "node-1", linked: false), .link)
        XCTAssertEqual(route(.trial, tenant(.ready), node: "node-1", linked: true), .search)
        XCTAssertEqual(route(.trial, tenant(.ready), node: "node-1", linked: nil, journal: PlainpostSyncJournal(searchAnswered: true)), .accounts)
        XCTAssertEqual(route(.trial, tenant(.ready), node: "node-1", linked: true, journal: PlainpostSyncJournal(searchAnswered: true, accountsOffered: true)), .ready)
    }

    func testPausedAccountRoutesToPausedNotSuspended() {
        let status = HostedStatus(account: .paused, entitlements: [], tenant: tenant(.ready), trialEndsAt: nil, renewsAt: nil, erasesAt: erasesAt)
        for node in [nil, "node-1", "other"] as [String?] {
            XCTAssertEqual(PlainpostSyncRouter.next(status: status, localNodeID: node, genesisPending: true, linked: nil, journal: PlainpostSyncJournal(), turnOnTapped: true), .paused(erasesAt: erasesAt))
        }
    }

    func testSuspendedStillRoutesToSuspended() {
        XCTAssertEqual(route(.suspended, tenant(.ready), node: "node-1"), .suspended)
        XCTAssertEqual(route(.suspended, nil), .suspended)
    }

    func testGraceAccountStaysOnTheNormalRoute() {
        var answered = PlainpostSyncJournal(searchAnswered: true, accountsOffered: true)
        answered.recoveryKeyAsked = true
        XCTAssertEqual(route(.grace, tenant(.ready), node: "node-1", linked: true, journal: answered), .ready)
        XCTAssertEqual(route(.grace, tenant(.ready)), .secondDevice)
    }

    func testPausedWithErasedTenantOffersNoMove() {
        let status = HostedStatus(account: .paused, entitlements: [], tenant: tenant(.erased), trialEndsAt: nil, renewsAt: nil, erasesAt: erasesAt)
        XCTAssertEqual(PlainpostSyncRouter.next(status: status, localNodeID: nil, genesisPending: false, linked: nil, journal: PlainpostSyncJournal(), turnOnTapped: true), .paused(erasesAt: nil))
    }

    func testASecondDeviceIsNeverProvisioned() {
        XCTAssertEqual(route(.trial, tenant(.ready)), .secondDevice)
        XCTAssertEqual(route(.trial, tenant(.ready), node: "another-node"), .secondDevice)
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), node: "another-node"), .secondDevice)
    }

    func testAScheduledStartOverShowsOnTheDeviceThatAskedForIt() {
        XCTAssertEqual(route(.trial, tenant(.ready, schedule: erasesAt)), .startOverScheduled(erasesAt: erasesAt))
        XCTAssertEqual(route(.trial, tenant(.ready, schedule: erasesAt), node: "node-1", linked: true), .search)
    }

    /// Ruling: only the device that started the turn-on runs genesis. Another device without a Node
    /// that sees the bootstrap (no request in its journal) is a second device, never a founder.
    func testOnlyTheDeviceThatStartedTheTurnOnRunsGenesis() {
        let founder = PlainpostSyncJournal(clientRequestID: UUID(), started: true)
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), journal: founder), .genesis(profile))
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true)), .secondDevice)
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), journal: PlainpostSyncJournal(started: true)), .secondDevice)
        // A genesis this device already sent still finishes first.
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), pending: true), .resumeGenesis)
    }

    func testAnExpiredUnusedTenantIsProvisionedWithANewRequest() {
        XCTAssertEqual(route(.trial, tenant(.erased)), .provision(newRequest: true))
    }

    /// C1: only the person's tap ever creates a tenant: at a launch or a foreground (an erased
    /// tenant, or none) the route asks for Turn on instead.
    func testNothingIsProvisionedWithoutATap() {
        let founder = PlainpostSyncJournal(clientRequestID: UUID(), started: true)
        XCTAssertEqual(route(.active, tenant(.erased), journal: founder, tapped: false), .turnOn)
        XCTAssertEqual(route(.trial, nil, journal: founder, tapped: false), .turnOn)
        XCTAssertEqual(route(.trial, nil, journal: founder), .provision(newRequest: false))
    }

    func testTheFoundingDeviceWaitsWhileCentralStillSaysProvisioning() {
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), node: "node-1"), .waitForTenant(id: "t-1"))
    }

    func testADeviceOnAnotherNodeThatStartedTurningOnEndsWithAFailure() {
        let started = PlainpostSyncJournal(clientRequestID: UUID(), started: true)
        XCTAssertEqual(route(.trial, tenant(.ready), node: "my-own-server", journal: started), .failed(retryable: false))
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), node: "my-own-server", journal: started), .failed(retryable: false))
        XCTAssertEqual(route(.trial, tenant(.ready), node: "my-own-server"), .secondDevice)
    }

    /// Task 7 review: the founder is the device whose journal shows a turn-on it started and still
    /// runs (`started` and its request), as in the model and the Ruling.
    func testAFinishedTurnOnIsNoLongerTheFounder() {
        let finished = PlainpostSyncJournal(clientRequestID: UUID(), started: false)
        XCTAssertEqual(route(.trial, tenant(.provisioning, bootstrap: true), journal: finished), .secondDevice, "never genesis")
        XCTAssertEqual(route(.trial, tenant(.ready), node: "my-own-server", journal: finished), .secondDevice)
    }

    // MARK: Subscribe (P3-6 Task 2)

    private let offered = HostedBilling(accountID: nil, offered: true, products: ["hosted_monthly"], sources: [], payingTwice: false, manage: nil)

    private func billingRoute(_ account: HostedAccountState, _ billing: HostedBilling?, tenant: HostedTenant? = nil, tapped: Bool = true) -> PlainpostSyncRoute {
        var journal = PlainpostSyncJournal()
        journal.recoveryKeyAsked = true
        return PlainpostSyncRouter.next(status: HostedStatus(account: account, entitlements: [], tenant: tenant, trialEndsAt: nil, renewsAt: nil, billing: billing), localNodeID: nil, genesisPending: false, linked: nil, journal: journal, turnOnTapped: tapped)
    }

    func testNoneWithOfferRoutesToSubscribe() {
        XCTAssertEqual(billingRoute(.none, offered), .subscribe)
    }

    /// A launch never asks anyone to pay: only a tap on Turn on does.
    func testNoneWithOfferAtALaunchStaysAtTurnOn() {
        XCTAssertEqual(billingRoute(.none, offered, tapped: false), .turnOn)
    }

    func testNoneWithoutOfferShowsNothing() {
        XCTAssertEqual(billingRoute(.none, nil, tapped: false), .turnOn)
    }

    func testInviteRequiredStillRoutesToInvite() {
        XCTAssertEqual(billingRoute(.inviteRequired, offered), .invite)
    }

    func testPurchaseContinuesToProvision() {
        XCTAssertEqual(billingRoute(.trial, offered), .provision(newRequest: false))
        XCTAssertEqual(billingRoute(.active, offered), .provision(newRequest: false))
    }

    func testTrialReadsAsActiveForRouting() {
        XCTAssertEqual(billingRoute(.trial, nil, tenant: tenant(.ready)), billingRoute(.active, nil, tenant: tenant(.ready)))
    }

    /// With billing off, no state's route depends on it: the P2 build's routing, whatever the rest says.
    func testBillingOffStatusIsUnchangedRouting() {
        let states: [HostedAccountState] = [.inviteRequired, .trial, .active, .grace, .paused, .suspended, .erasing]
        let tenants: [HostedTenant?] = [nil, tenant(.provisioning), tenant(.ready), tenant(.erased), tenant(.failed)]
        for state in states {
            for current in tenants {
                for tapped in [true, false] {
                    XCTAssertEqual(billingRoute(state, nil, tenant: current, tapped: tapped), billingRoute(state, HostedBilling(accountID: nil, offered: false, products: [], sources: [], payingTwice: false, manage: nil), tenant: current, tapped: tapped), "\(state)")
                }
            }
        }
    }
}
