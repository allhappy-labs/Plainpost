import XCTest
import SwiftUI
@testable import PlainpostUI

/// Settings › Advanced's Agent Approvals and AI Index Status reach one mail window, once its
/// shell shows, and never a second window.
@MainActor
final class MailDestinationRequestsTests: XCTestCase {
    func testTheNamedWindowTakesTheRequestOnce() {
        let requests = MailDestinationRequests()
        requests.request(.approvalQueue, inWindowNumber: 7)
        XCTAssertNil(requests.take(windowNumber: 3), "another window leaves it")
        XCTAssertNil(requests.take(windowNumber: nil), "a window that doesn't know its number yet waits")
        XCTAssertEqual(requests.take(windowNumber: 7), .approvalQueue)
        XCTAssertNil(requests.take(windowNumber: 7), "handed out once")
    }

    func testAWindowOpenedForItTakesIt() {
        let requests = MailDestinationRequests()
        requests.request(.aiIndexStatus, inWindowNumber: nil)
        XCTAssertEqual(requests.take(windowNumber: 12), .aiIndexStatus)
        XCTAssertNil(requests.pending)
    }

    func testANewerRequestReplacesTheWaitingOne() {
        let requests = MailDestinationRequests()
        requests.request(.approvalQueue, inWindowNumber: nil)
        requests.request(.aiIndexStatus, inWindowNumber: nil)
        XCTAssertEqual(requests.take(windowNumber: 1), .aiIndexStatus)
    }

    func testTheFrontVisibleMailWindowElseAMinimisedOne() {
        typealias C = MailWindowTarget.Candidate
        let settings = C(number: 1, isMail: false, isVisible: true, isMiniaturized: false)
        let back = C(number: 2, isMail: true, isVisible: true, isMiniaturized: false)
        let minimised = C(number: 3, isMail: true, isVisible: false, isMiniaturized: true)
        XCTAssertEqual(MailWindowTarget.choose([settings, minimised, back]), back)
        XCTAssertEqual(MailWindowTarget.choose([settings, minimised]), minimised, "restored, not a second window")
        XCTAssertNil(MailWindowTarget.choose([settings]), "none: open one")
    }

    #if os(macOS)
    /// The handler shows the destination only in the window it names, once the window is known.
    func testHandlerShowsItInTheNamedWindowOnly() async {
        let requests = MailDestinationRequests()
        var shownIn: [String] = []
        func host(_ name: String, number: Int?) -> AcceptanceHost {
            AcceptanceHost(
                Color.clear.modifier(MailDestinationRequestHandler(
                    requests: requests, windowNumber: { number }, show: { _ in shownIn.append(name) }
                )),
                size: NSSize(width: 100, height: 100)
            )
        }
        let other = host("other", number: 5)
        let target = host("target", number: 9)
        defer { other.close(); target.close() }
        requests.request(.approvalQueue, inWindowNumber: 9)
        await target.settle()
        XCTAssertEqual(shownIn, ["target"])
        XCTAssertNil(requests.pending)
    }
    #endif

    /// The Mail rail returns to the mail from Agent Approvals and AI Index Status.
    func testMailRailReturnsFromUtilityPages() {
        XCTAssertTrue(MailRailItem.mailReturns(from: .approvalQueue))
        XCTAssertTrue(MailRailItem.mailReturns(from: .aiIndexStatus))
        XCTAssertFalse(MailRailItem.mailReturns(from: .smartInbox))
    }
}
