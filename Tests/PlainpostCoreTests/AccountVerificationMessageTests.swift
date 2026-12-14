import Foundation
import XCTest
@testable import PlainpostCore

final class AccountVerificationMessageTests: XCTestCase {
    private let email = EmailAddress("me@example.com")
    private let identifier = UUID(uuidString: "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")!

    func testRendersUniqueTaggedSelfAddressedMIME() {
        let message = AccountVerificationMessage(accountEmail: email, identifier: identifier)

        XCTAssertEqual(
            message.messageID,
            "<plainpost-account-verification-aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee@local.plainpost>"
        )
        XCTAssertTrue(message.smtpData.contains("From: <me@example.com>\r\n"))
        XCTAssertTrue(message.smtpData.contains("To: <me@example.com>\r\n"))
        XCTAssertTrue(message.smtpData.contains("Subject: Plainpost account verification\r\n"))
        XCTAssertTrue(message.smtpData.contains("Message-ID: \(message.messageID)\r\n"))
        XCTAssertTrue(message.smtpData.contains("X-Plainpost-Account-Verification: v1\r\n"))
        XCTAssertTrue(message.smtpData.hasSuffix("\r\n\r\nTesting local SMTP credentials."))
    }

}
