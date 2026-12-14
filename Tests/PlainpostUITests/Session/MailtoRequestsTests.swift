import Foundation
import PlainpostCore
@testable import PlainpostUI
import XCTest

/// mailto links wait in one queue for the mail that shows them.
@MainActor
final class MailtoRequestsTests: XCTestCase {
    /// A runtime swap retired the shell that took the link: it waits for the next shell.
    func testALinkTakenByARetiredShellWaitsAgain() throws {
        let requests = MailtoRequests()
        XCTAssertTrue(requests.open(try XCTUnwrap(URL(string: "mailto:ada@example.test?subject=Hello"))))
        var opened: [MailtoLink] = []
        for link in requests.takeAll() {
            requests.deliver(link, toLiveShell: false) { opened.append($0) }
        }
        XCTAssertEqual(opened, [])
        XCTAssertEqual(requests.pending.count, 1, "back in the queue")
        for link in requests.takeAll() {
            requests.deliver(link, toLiveShell: true) { opened.append($0) }
        }
        XCTAssertEqual(opened.count, 1)
        XCTAssertEqual(requests.pending, [])
    }
}
