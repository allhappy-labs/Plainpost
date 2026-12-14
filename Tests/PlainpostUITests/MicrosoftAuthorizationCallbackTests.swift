import Foundation
import PlainpostAccounts
import PlainpostUI
import XCTest

/// The Microsoft redirect classifier both apps share: the iPhone's `msauth.<bundle id>://auth`
/// return and the Mac's loopback receiver read a callback the same way.
final class MicrosoftAuthorizationCallbackTests: XCTestCase {
    private let redirect = "msauth.com.marynavdovenko.plainpost.ios://auth"

    private func classify(_ text: String, state: String = "s") -> MicrosoftAuthorizationCallback.Outcome {
        MicrosoftAuthorizationCallback.classify(callback: URL(string: text)!, redirectURI: redirect, expectedState: state)
    }

    func testACodeComesBackWithOrWithoutATrailingSlashAndInAnyCase() {
        XCTAssertEqual(classify("\(redirect)?code=M.C5_BAY.2.U.abc&state=s"), .code("M.C5_BAY.2.U.abc"))
        XCTAssertEqual(classify("\(redirect)/?code=c&state=s"), .code("c"))
        XCTAssertEqual(classify("MSAUTH.com.marynavdovenko.plainpost.ios://AUTH?code=c&state=s"), .code("c"))
        XCTAssertEqual(classify("\(redirect)?code=c&state=s&session_state=x&client_info=y"), .code("c"))
    }

    func testAnythingElseIsNotThisSignIn() {
        for text in [
            "\(redirect)/x?code=c&state=s",
            "msauth.com.marynavdovenko.plainpost.ios://other?code=c&state=s",
            "msauth.other://auth?code=c&state=s",
            "\(redirect)?code=c&state=other",
            "\(redirect)?code=c",
            "\(redirect)?code=c&state=s&state=s",
            "\(redirect)?code=c&code=d&state=s",
            "\(redirect)?state=s",
            "\(redirect)?code=&state=s",
            "\(redirect)?code=a%20b&state=s",
            "\(redirect)?code=c&state=s#fragment",
            "\(redirect)",
            "\(redirect)?error=invalid_request&code=c&state=s",
            "\(redirect)?error=invalid_request&error=server_error&state=s",
            // An error is only read when the state is this attempt's.
            "\(redirect)?error=invalid_request&error_description=AADSTS50011&state=other",
        ] {
            XCTAssertEqual(classify(text), .invalid, text)
        }
    }

    func testMicrosoftsErrorsAreReadNotSwallowed() {
        XCTAssertEqual(classify("\(redirect)?error=access_denied&error_description=AADSTS65004%3A%20declined&state=s"), .denied)
        XCTAssertEqual(classify("\(redirect)?error=consent_required&state=s"), .consentBlocked(MicrosoftConsentBlocked(tenant: nil)))
        guard case .refused(let refused) = classify(
            "\(redirect)/?error=invalid_request&error_description=AADSTS50011%3A%20The%20redirect%20URI%20specified%20in%20the%20request%20does%20not%20match.%20Trace%20ID%3A%20123&state=s")
        else { return XCTFail("a Microsoft error wasn't a refusal") }
        XCTAssertEqual(refused.error, "invalid_request")
        XCTAssertEqual(refused.code, "AADSTS50011")
        XCTAssertEqual(refused.reason, .appRegistration)
        XCTAssertEqual(refused.detail, "AADSTS50011")
    }

    func testTheLoopbackReadsTheSameQuery() {
        let items = [URLQueryItem(name: "error", value: "server_error"), URLQueryItem(name: "state", value: "s")]
        XCTAssertEqual(MicrosoftAuthorizationCallback.classify(queryItems: items, expectedState: "s"),
                       .refused(MicrosoftAuthorizationRefused(error: "server_error", description: nil)))
        let long = [URLQueryItem(name: "code", value: String(repeating: "c", count: 4097)), URLQueryItem(name: "state", value: "s")]
        XCTAssertEqual(MicrosoftAuthorizationCallback.classify(queryItems: long, expectedState: "s", maximumCodeBytes: 4096), .invalid)
    }

    func testOnlyTheCodesAreKept() {
        let odd = MicrosoftAuthorizationRefused(error: "Bad Error<script>", description: "see AADSTS1234567890 and AADSTS700016 here")
        XCTAssertEqual(odd.error, "unknown")
        XCTAssertEqual(odd.code, "AADSTS700016")
        XCTAssertEqual(MicrosoftAuthorizationRefused(error: "invalid_scope", description: "no code").code, nil)
        XCTAssertEqual(MicrosoftAuthorizationRefused(error: "invalid_scope", description: "no code").detail, "invalid_scope")
    }

    func testEveryReasonHasShortHumanCopyNamingTheCode() {
        let samples: [(MicrosoftAuthorizationRefused, MicrosoftAuthorizationRefused.Reason)] = [
            (.init(error: "unauthorized_client", description: "AADSTS700016"), .appRegistration),
            (.init(error: "invalid_request", description: "AADSTS500200: personal accounts"), .accountNotSupported),
            (.init(error: "access_denied_x", description: "AADSTS53003"), .organizationPolicy),
            (.init(error: "invalid_request", description: "AADSTS50053 locked"), .accountLocked),
            (.init(error: "interaction_required", description: nil), .signInIncomplete),
            (.init(error: "server_error", description: nil), .serviceUnavailable),
            (.init(error: "something_new", description: nil), .other),
        ]
        for (refused, reason) in samples {
            XCTAssertEqual(refused.reason, reason, refused.detail)
            let message = MicrosoftSignInFailureCopy.message(for: refused)
            XCTAssertTrue(message.contains("(\(refused.detail))"), message)
            XCTAssertLessThanOrEqual(message.count, 140, message)
            XCTAssertFalse(message.contains("unexpected response"), message)
        }
    }
}
