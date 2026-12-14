import XCTest
@testable import PlainpostUI

final class ComposeFieldTests: XCTestCase {
    func testReturnWalksToCcBccSubjectThenBody() {
        XCTAssertEqual(ComposeField.to.next(showsCcBcc: true), .cc)
        XCTAssertEqual(ComposeField.cc.next(showsCcBcc: true), .bcc)
        XCTAssertEqual(ComposeField.bcc.next(showsCcBcc: true), .subject)
        XCTAssertEqual(ComposeField.subject.next(showsCcBcc: true), .body)
        XCTAssertEqual(ComposeField.body.next(showsCcBcc: true), .body)
    }

    func testReturnSkipsCcAndBccWhileTheyAreCollapsed() {
        XCTAssertEqual(ComposeField.to.next(showsCcBcc: false), .subject)
        XCTAssertEqual(ComposeField.subject.next(showsCcBcc: false), .body)
    }
}

/// Tab on the Mac walks To → Subject → the body, with Cc and Bcc between To and Subject once shown.
final class ComposeTabOrderTests: XCTestCase {
    func testTabWalksToSubjectThenTheBody() {
        XCTAssertEqual(ComposeField.tabOrder(showsCcBcc: false), [.to, .subject, .body])
        XCTAssertEqual(ComposeField.tabOrder(showsCcBcc: true), [.to, .cc, .bcc, .subject, .body])
    }
}
