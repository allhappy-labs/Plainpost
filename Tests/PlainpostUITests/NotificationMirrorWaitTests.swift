import PlainpostCore
import XCTest
@testable import PlainpostUI

/// A Sync Node push's open on the iPhone (the only runtime with an in-app Node mirror; the Mac's Node alerts come from
/// its service after the commit): never "gone" before a mirror pass that could have brought the message has ended.
final class NotificationMirrorWaitTests: XCTestCase {
    private let start = ContinuousClock.now
    private func at(_ seconds: Double) -> ContinuousClock.Instant { start + .milliseconds(Int(seconds * 1000)) }
    private func passes(_ finished: Int, running: Bool = false) -> DeviceNodeMirrorPasses {
        DeviceNodeMirrorPasses(inFlight: running, finished: finished)
    }

    /// A cold store still reading its Node accounts: no pass has ended, so the open keeps loading past the base wait
    /// (and keeps asking for a pass), until the cap.
    func testAColdStoreKeepsLoadingUntilAPassCouldHaveBroughtTheMessage() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: false, passes: passes(0))
        XCTAssertEqual(wait.decide(now: at(5), accountKnown: false, passes: passes(0, running: true)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(30), accountKnown: false, passes: passes(0, running: true)), .keepLooking, "not gone at the base wait")
        XCTAssertTrue(wait.asksForPasses(now: at(30), passes: passes(0, running: true)))
        XCTAssertEqual(wait.decide(now: at(119), accountKnown: false, passes: passes(0)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(120), accountKnown: false, passes: passes(0)), .stop, "the cap ends it")
    }

    /// The account turns up while a pass runs: that pass may have started before it, so the one after it decides.
    func testAnAccountThatTurnsUpNeedsAPassStartedAfterIt() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: false, passes: passes(0))
        XCTAssertEqual(wait.decide(now: at(8), accountKnown: true, passes: passes(1, running: true)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(12), accountKnown: true, passes: passes(2)), .keepLooking, "the pass running when it turned up")
        XCTAssertFalse(wait.couldHaveArrived(passes(2)))
        XCTAssertEqual(wait.decide(now: at(14), accountKnown: true, passes: passes(3)), .stop, "a pass after it ended: now it's gone")
    }

    /// The account known and a pass ended since the mirror started: the base wait, as before.
    func testAKnownAccountAfterAPassStopsAtTheBaseWait() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: true, passes: passes(4))
        XCTAssertEqual(wait.decide(now: at(9), accountKnown: true, passes: passes(5)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(10), accountKnown: true, passes: passes(5)), .stop)
        XCTAssertFalse(wait.asksForPasses(now: at(10), passes: passes(5)))
    }

    /// Past the base wait only the pass running then is waited out.
    func testOnlyThePassRunningAtTheBaseWaitIsWaitedOut() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: true, passes: passes(1))
        XCTAssertEqual(wait.decide(now: at(10), accountKnown: true, passes: passes(2, running: true)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(13), accountKnown: true, passes: passes(2, running: true)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(15), accountKnown: true, passes: passes(3, running: true)), .stop)
    }

    /// A phone launched by the tap: its accounts are in the store, but its mirror hasn't ended a pass since it
    /// started (the lane isn't ready yet). It keeps loading until one has.
    func testAKnownAccountWithNoPassSinceLaunchKeepsLoading() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: true, passes: passes(0))
        XCTAssertEqual(wait.decide(now: at(20), accountKnown: true, passes: passes(0)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(21), accountKnown: true, passes: passes(1)), .stop)
    }

    /// An account gone from this device: one pass after the tap, then "gone" (not the cap).
    func testAnAccountGoneFromThisDeviceIsGoneAfterOnePass() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: false, passes: passes(3))
        XCTAssertEqual(wait.decide(now: at(10), accountKnown: false, passes: passes(3)), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(11), accountKnown: false, passes: passes(4)), .stop)
    }

    /// A mirror that can't be read (the client not running yet, or stopped in the background) never counts as a pass
    /// ended.
    func testAMirrorThatCantBeReadKeepsLoadingUntilTheCap() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: true, passes: nil)
        XCTAssertEqual(wait.decide(now: at(30), accountKnown: true, passes: nil), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(31), accountKnown: true, passes: passes(1)), .stop, "read again, with a pass since the start")
        var unread = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: true, passes: nil)
        XCTAssertEqual(unread.decide(now: at(120), accountKnown: true, passes: nil), .stop)
    }

    /// A client stopped in the background reads as unknown; once it runs again its count carries on from before its
    /// stop (the core's mirror keeps it). For an account the device doesn't have yet, that count is the baseline: a
    /// pass that ended before the tap doesn't make the message "gone" at the base wait.
    func testTheBaselineIsTheFirstLiveReading() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: false, passes: nil)
        XCTAssertEqual(wait.decide(now: at(3), accountKnown: false, passes: nil), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(11), accountKnown: false, passes: passes(7)), .keepLooking,
                       "seven passes from before the stop are not passes since the tap")
        XCTAssertFalse(wait.couldHaveArrived(passes(7)))
        XCTAssertEqual(wait.decide(now: at(12), accountKnown: false, passes: passes(8)), .stop)
    }

    /// The account turns up while the client can't be read: the first live reading after it sets the baseline.
    func testAnAccountThatTurnsUpWhileUnreadNeedsAPassAfterTheNextLiveReading() {
        var wait = NotificationMirrorWait(now: start, wait: .seconds(10), accountKnown: false, passes: passes(2))
        XCTAssertEqual(wait.decide(now: at(5), accountKnown: true, passes: nil), .keepLooking)
        XCTAssertEqual(wait.decide(now: at(11), accountKnown: true, passes: passes(7)), .keepLooking,
                       "a pass from before the reading doesn't count for the account that just turned up")
        XCTAssertEqual(wait.decide(now: at(12), accountKnown: true, passes: passes(8)), .stop)
    }
}
