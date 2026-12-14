import Foundation
@testable import PlainpostUI
import XCTest

/// Auto Done runs in the core (its behaviour tests are core/ffi's auto_done_test.go); the app's part is
/// `AutoDoneHost`: the AI switch and the conversations held, for the core, and the core's failure line.
@MainActor
final class AutoDoneTests: XCTestCase {
    private final class Core: @unchecked Sendable {
        private let lock = NSLock()
        private var _sent: [AutoDoneHost.State] = []
        private var _failing = false
        private var _refuses = false
        var sent: [AutoDoneHost.State] { lock.withLock { _sent } }
        var failing: Bool {
            get { lock.withLock { _failing } }
            set { lock.withLock { _failing = newValue } }
        }
        var refuses: Bool {
            get { lock.withLock { _refuses } }
            set { lock.withLock { _refuses = newValue } }
        }
        func take(_ state: AutoDoneHost.State) -> Bool {
            lock.withLock {
                _sent.append(state)
                return !_refuses
            }
        }
    }

    private func makeHost(
        core: Core, aiOn: @escaping () -> Bool = { true }, holdSeconds: Int? = nil, renew: Duration = .seconds(3600),
        now: @escaping () -> ContinuousClock.Instant = { ContinuousClock.now }, center: NotificationCenter = NotificationCenter()
    ) -> AutoDoneHost {
        AutoDoneHost(
            isAIEnabled: aiOn, send: { core.take($0) }, readFailing: { core.failing }, holdSeconds: holdSeconds,
            renewInterval: renew, now: now, center: center
        )
    }

    func testTellsTheCoreTheSwitchOnceUntilItChanges() async {
        let core = Core()
        var aiOn = true
        let host = makeHost(core: core, aiOn: { aiOn })
        host.refresh()
        host.refresh()
        await host.settle()
        XCTAssertEqual(core.sent, [.init(enabled: true, messageIDs: [], conversationKeys: [])], "unchanged: sent once")
        aiOn = false
        host.refresh()
        await host.settle()
        XCTAssertEqual(core.sent.last?.enabled, false, "AI off: no Auto Done")
        XCTAssertEqual(core.sent.count, 2)
    }

    func testARefusedSendGoesAgain() async {
        let core = Core()
        core.refuses = true
        let host = makeHost(core: core)
        host.refresh()
        await host.settle()
        core.refuses = false
        host.refresh()
        await host.settle()
        XCTAssertEqual(core.sent.count, 2, "the core didn't take it, so the same state goes again")
    }

    func testRenewsTheHoldsWhileItRuns() async throws {
        let core = Core()
        let host = makeHost(core: core, holdSeconds: 180, renew: .milliseconds(20))
        host.refresh()
        for _ in 0..<400 where core.sent.count < 3 { try await Task.sleep(for: .milliseconds(5)) }
        XCTAssertGreaterThanOrEqual(core.sent.count, 3, "renewed though nothing changed, so the core's lease doesn't end")
        XCTAssertEqual(core.sent.last?.holdSeconds, 180)
        XCTAssertLessThan(Duration.seconds(AutoDoneHost.holdSeconds), .seconds(600))
        XCTAssertGreaterThan(Duration.seconds(AutoDoneHost.holdSeconds), AutoDoneHost.renewInterval * 2)
    }

    /// The iPhone's core is in the app's own process: a suspended app can't renew while the core still runs passes in
    /// its background windows, so its holds have no lease (they last until the host lets them go) and nothing renews.
    /// The Mac app's core is its service's, so its holds are a lease.
    func testTheIPhonesHoldsHaveNoLeaseTheMacsDo() async throws {
        #if os(iOS)
        XCTAssertNil(AutoDoneHost.platformHoldSeconds, "the iPhone's in-process core: no lease to lapse while suspended")
        #else
        XCTAssertEqual(AutoDoneHost.platformHoldSeconds, AutoDoneHost.holdSeconds, "the Mac app over its service: a lease")
        #endif
        let core = Core()
        let center = NotificationCenter()
        let host = makeHost(core: core, holdSeconds: nil, renew: .milliseconds(10), center: center)
        host.refresh()
        try await Task.sleep(for: .milliseconds(100))
        host.storeChanged()
        center.post(name: AutoDoneHost.becameActive, object: nil)
        await host.settle()
        XCTAssertEqual(core.sent, [.init(enabled: true, messageIDs: [], conversationKeys: [], holdSeconds: nil)],
                       "without a lease: sent once, never renewed")
    }

    /// A lease is renewed as the store changes and when the app becomes active, so a timer App Nap throttles can't let
    /// it lapse; no more often than every half renewal.
    func testALeaseIsRenewedAsTheStoreChangesAndOnActivation() async {
        let core = Core()
        let center = NotificationCenter()
        let start = ContinuousClock.now
        var elapsed = Duration.zero
        let host = makeHost(core: core, holdSeconds: 180, renew: .seconds(60), now: { start + elapsed }, center: center)
        host.refresh()
        host.storeChanged()
        await host.settle()
        XCTAssertEqual(core.sent.count, 1, "a fresh lease isn't sent again")
        elapsed = .seconds(31)
        host.storeChanged()
        await host.settle()
        XCTAssertEqual(core.sent.count, 2, "a store change renews an aging lease (the timer may be napping)")
        elapsed = .seconds(62)
        center.post(name: AutoDoneHost.becameActive, object: nil)
        for _ in 0..<200 where core.sent.count < 3 { await Task.yield() }
        await host.settle()
        XCTAssertEqual(core.sent.count, 3, "becoming active renews it")
        XCTAssertEqual(Set(core.sent.map(\.holdSeconds)), [180])
    }

    func testReadsTheCoresFailureLineAsTheStoreChanges() async {
        let core = Core()
        let host = makeHost(core: core)
        core.failing = true
        host.storeChanged()
        await host.settle()
        XCTAssertEqual(host.failureStatus, "Auto Done couldn't mark some mail Done. It will try again.")
        core.failing = false
        host.storeChanged()
        await host.settle()
        XCTAssertNil(host.failureStatus)
    }

    // MARK: - Where it is offered

    func testOfferedWhereverTheStoreIsWritableOnBothApps() {
        XCTAssertTrue(PlainpostAppRuntime.offersAutoDone(canWrite: true))
        XCTAssertFalse(PlainpostAppRuntime.offersAutoDone(canWrite: false))
    }

    func testEditorNoLongerSaysTheMac() {
        XCTAssertEqual(MailLabelEditorText.autoDoneFooter, "New mail with this label skips the Inbox and is marked Done.")
        XCTAssertFalse(MailLabelEditorText.autoDoneFooter.contains("Mac"))
    }

    #if os(macOS)
    func testGoToLabelSaysWhyWhenThereIsNowhereToGo() {
        XCTAssertNil(CommandRegistry.labelPickerNotice(aiOff: false, hasLabels: true))
        XCTAssertEqual(CommandRegistry.labelPickerNotice(aiOff: true, hasLabels: false), "Turn on AI to use Auto Labels.")
        XCTAssertEqual(CommandRegistry.labelPickerNotice(aiOff: false, hasLabels: false), "No Auto Labels yet. Add one in Settings › Rules & Labels.")
    }
    #endif
}
