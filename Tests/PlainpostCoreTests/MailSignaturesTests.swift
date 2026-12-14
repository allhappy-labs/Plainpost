import Foundation
import XCTest
@testable import PlainpostCore

final class MailSignaturesTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)

    func testValidationLimits() throws {
        XCTAssertThrowsError(try MailSignature.validated(id: "sig_a", name: "  ", bodyMarkdown: "x", updatedAt: now)) {
            XCTAssertEqual($0 as? MailSignatureValidationError, .missingName)
        }
        XCTAssertThrowsError(try MailSignature.validated(id: "sig_a", name: String(repeating: "n", count: 41), bodyMarkdown: "x", updatedAt: now)) {
            XCTAssertEqual($0 as? MailSignatureValidationError, .nameTooLong)
        }
        XCTAssertThrowsError(try MailSignature.validated(id: "sig_a", name: "Work", bodyMarkdown: " \n", updatedAt: now)) {
            XCTAssertEqual($0 as? MailSignatureValidationError, .missingBody)
        }
        XCTAssertThrowsError(try MailSignature.validated(id: "sig_a", name: "Work", bodyMarkdown: String(repeating: "b", count: 4_001), updatedAt: now)) {
            XCTAssertEqual($0 as? MailSignatureValidationError, .bodyTooLong)
        }
        let longest = try MailSignature.validated(
            id: "sig_a", name: " " + String(repeating: "n", count: 40) + " ",
            bodyMarkdown: "\n" + String(repeating: "b", count: 4_000) + "\n", updatedAt: now
        )
        XCTAssertEqual(longest.name.count, 40, "trimmed before it is measured")
        XCTAssertEqual(longest.bodyMarkdown.count, 4_000)
    }

    func testRecordIDIsHashOfNormalizedAddress() throws {
        let upper = SignatureDefaults(accountAddress: "Anna@Acme.com", newMailSignatureID: nil, replySignatureID: nil, updatedAt: now)
        let lower = SignatureDefaults(accountAddress: "anna@acme.com", newMailSignatureID: nil, replySignatureID: nil, updatedAt: now)
        XCTAssertEqual(upper.accountAddress, "anna@acme.com")
        XCTAssertEqual(upper.recordID, lower.recordID)
        XCTAssertNotNil(upper.recordID.range(of: "^a_[0-9a-f]{64}$", options: .regularExpression))
        XCTAssertNotNil(upper.recordID.range(of: "^[A-Za-z0-9._-]{1,128}$", options: .regularExpression))
    }

    func testSignatureForMode() {
        let defaults = SignatureDefaults(accountAddress: "a@b.co", newMailSignatureID: "sig_new", replySignatureID: "sig_reply", updatedAt: now)
        XCTAssertEqual(defaults.signatureID(for: .newMail), "sig_new")
        XCTAssertEqual(defaults.signatureID(for: .replyOrForward), "sig_reply")
    }

    func testCodecsRoundTripByteExact() throws {
        let signature = try MailSignature.validated(id: "sig_a", name: "Work", bodyMarkdown: "Anna Li\nAcme/Rockets", updatedAt: now)
        let data = try MailSignatureRecordV1.encode(signature)
        XCTAssertEqual(
            String(decoding: data, as: UTF8.self),
            #"{"bodyMarkdown":"Anna Li\nAcme/Rockets","id":"sig_a","kind":"signature.v1","name":"Work","updatedAt":"2027-01-15T08:00:00Z"}"#
        )
        XCTAssertEqual(try MailSignatureRecordV1.decode(data), signature)
        XCTAssertEqual(try MailSignatureRecordV1.encode(try MailSignatureRecordV1.decode(data)), data)
        XCTAssertThrowsError(try MailSignatureRecordV1.decode(Data(#"{"kind":"other.v1"}"#.utf8)))

        let defaults = SignatureDefaults(accountAddress: "anna@acme.com", newMailSignatureID: "sig_a", replySignatureID: nil, updatedAt: now)
        let defaultsData = try SignatureDefaultsRecordV1.encode(defaults)
        XCTAssertEqual(
            String(decoding: defaultsData, as: UTF8.self),
            #"{"accountAddress":"anna@acme.com","kind":"signature_defaults.v1","newMail":"sig_a","reply":null,"updatedAt":"2027-01-15T08:00:00Z"}"#
        )
        XCTAssertEqual(try SignatureDefaultsRecordV1.decode(defaultsData), defaults)
        XCTAssertEqual(try SignatureDefaultsRecordV1.encode(try SignatureDefaultsRecordV1.decode(defaultsData)), defaultsData)
        XCTAssertThrowsError(try SignatureDefaultsRecordV1.decode(Data(
            #"{"accountAddress":"Anna@Acme.com","kind":"signature_defaults.v1","newMail":null,"reply":null,"updatedAt":"2027-01-15T08:00:00Z"}"#.utf8
        )), "an address that isn't normalized isn't ours")
    }
}
