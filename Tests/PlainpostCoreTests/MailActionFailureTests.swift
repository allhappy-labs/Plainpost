import Foundation
import PlainpostCoreBridge
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostCore

/// The one mapping behind both apps' mail-action failure copy and log line.
final class MailActionFailureTests: XCTestCase {
    func testAPlainpostErrorKeepsItsOwnMessage() {
        XCTAssertEqual(MailActionFailure.message(for: PlainpostError.validationFailed("No Trash.")), "No Trash.")
        XCTAssertEqual(MailActionFailure.message(for: PlainpostError.notFound("Message not found.")), "Message not found.")
    }

    func testNetworkErrorsSayWhatHappened() {
        XCTAssertEqual(MailActionFailure.kind(of: URLError(.notConnectedToInternet)), .offline)
        XCTAssertEqual(MailActionFailure.kind(of: URLError(.networkConnectionLost)), .offline)
        XCTAssertEqual(MailActionFailure.kind(of: URLError(.timedOut)), .timedOut)
        XCTAssertEqual(MailActionFailure.kind(of: URLError(.cannotFindHost)), .serverUnreachable)
        XCTAssertEqual(MailActionFailure.kind(of: NSError(domain: NSPOSIXErrorDomain, code: Int(POSIXErrorCode.ECONNREFUSED.rawValue))), .serverUnreachable)
        XCTAssertEqual(MailActionFailure.kind(of: NSError(domain: NSPOSIXErrorDomain, code: Int(POSIXErrorCode.ENETUNREACH.rawValue))), .offline)
        XCTAssertNil(MailActionFailure.kind(of: URLError(.cancelled)))
    }

    func testTheCoresAnswersMapByCodeNeverByMessage() {
        func core(_ code: CoreAPIV1.CoreErrorCode) -> Error {
            PlainpostCore.CoreError.failed(code: code, message: "IMAP said no to ceo@acme.test")
        }
        XCTAssertEqual(MailActionFailure.kind(of: core(.nodeUnavailable)), .nodeUnreachable)
        XCTAssertEqual(MailActionFailure.kind(of: core(.nodeFailure)), .nodeFailed)
        XCTAssertEqual(MailActionFailure.kind(of: core(.providerFailure)), .serverFailed)
        XCTAssertEqual(MailActionFailure.kind(of: core(.hostTimeout)), .timedOut)
        XCTAssertEqual(MailActionFailure.kind(of: core(.credentialUnavailable)), .signInNeeded)
        XCTAssertEqual(MailActionFailure.kind(of: core(.storeUnavailable)), .storageUnavailable, "this device's storage, not the Node")
        XCTAssertNil(MailActionFailure.kind(of: core(.storeCorrupt)))
        // A reply over the core's bound (issue #7) has its own copy, not "Mail action failed".
        XCTAssertEqual(MailActionFailure.kind(of: core(.replyTooLarge)), .tooLargeToLoad)
        XCTAssertEqual(
            MailActionFailure.message(for: core(.replyTooLarge)),
            "This is too large for Plainpost to load at once.")
        // The log line has the code, never the core's message.
        let diagnostic = MailActionFailure.diagnostic(core(.providerFailure))
        XCTAssertTrue(diagnostic.contains("provider_failure"), diagnostic)
        XCTAssertFalse(diagnostic.contains("acme"), diagnostic)
    }

    func testAnUnknownErrorIsGenericAndLoggedByTypeAndCode() {
        struct Opaque: Error {}
        XCTAssertEqual(MailActionFailure.message(for: Opaque()), MailActionFailure.genericMessage)
        XCTAssertTrue(MailActionFailure.diagnostic(Opaque()).hasPrefix("Opaque domain="))
        XCTAssertTrue(MailActionFailure.forTransport(Opaque(), action: "test") is Opaque)
    }

    func testAKnownKindCrossesXPCAsItsKindNotItsText() {
        let transported = MailActionFailure.forTransport(URLError(.timedOut), action: "test")
        XCTAssertEqual(transported as? MailActionKnownFailure, MailActionKnownFailure(.timedOut))
        XCTAssertEqual(MailActionFailure.kind(of: transported), .timedOut)
        XCTAssertTrue(MailActionFailure.forTransport(PlainpostError.validationFailed("No Trash."), action: "test") is PlainpostError)
    }

    func testRefusalCodesStayDistinct() {
        let codes = MailActionRefusal.allCases.map(\.rawValue)
        XCTAssertEqual(Set(codes).count, codes.count)
        XCTAssertTrue(codes.allSatisfy { $0 < 100 })
        XCTAssertEqual(Set(MailActionFailureKind.allCases.map(\.refusal)).count, MailActionFailureKind.allCases.count)
    }
}
