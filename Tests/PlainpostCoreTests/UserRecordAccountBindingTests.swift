import Foundation
import XCTest
@testable import PlainpostCore

/// #76: a host user record about an account names it, so the core sends it to the membership owning the account.
final class UserRecordAccountBindingTests: XCTestCase {
    private let accounts: [(id: String, address: String)] = [
        (id: "acc-a", address: "a@example.test"), (id: "acc-b", address: "b@example.test"), (id: "acc-c", address: "B@example.test"),
    ]

    private func bound(_ kind: String, _ json: String?) -> String? {
        UserRecordAccountBinding.accountID(kind: kind, payload: json.map { Data($0.utf8) }) { address in
            UserRecordAccountBinding.account(forAddress: address, in: self.accounts)
        }
    }

    func testAccountScopedLabelNamesItsAccount() {
        XCTAssertEqual(bound(MailLabelRecordV1.kind, #"{"kind":"mail_label.v1","scope":{"type":"account","accountID":"acc-a"}}"#), "acc-a")
        XCTAssertNil(bound(MailLabelRecordV1.kind, #"{"kind":"mail_label.v1","scope":{"type":"allAccounts"}}"#))
    }

    func testCalendarLinkNamesItsAccount() {
        XCTAssertEqual(bound(CalendarEventLink.recordKind, #"{"kind":"calendar_event_link.v1","accountID":"acc-b"}"#), "acc-b")
    }

    func testSignatureDefaultsNameTheOneAccountWithTheAddress() {
        XCTAssertEqual(bound(SignatureDefaultsRecordV1.kind, #"{"kind":"signature_defaults.v1","accountAddress":"A@example.test"}"#), "acc-a")
        // Two local accounts have b@example.test: no account (the person's).
        XCTAssertNil(bound(SignatureDefaultsRecordV1.kind, #"{"kind":"signature_defaults.v1","accountAddress":"b@example.test"}"#))
        XCTAssertNil(bound(SignatureDefaultsRecordV1.kind, #"{"kind":"signature_defaults.v1","accountAddress":"z@example.test"}"#))
    }

    func testOtherKindsAndDeletionsNameNoAccount() {
        XCTAssertNil(bound(MailSignatureRecordV1.kind, #"{"kind":"signature.v1","accountID":"acc-a"}"#))
        XCTAssertNil(bound(WriterProfile.recordKind, #"{"accountID":"acc-a"}"#))
        XCTAssertNil(bound(CalendarEventLink.recordKind, nil))
        XCTAssertNil(bound(CalendarEventLink.recordKind, "not json"))
    }
}
