import Foundation
import XCTest
import PlainpostServiceIPC

final class MicrosoftAccountForegroundOperationTests: XCTestCase {
    private let code = "M.C-code-secret"
    private let verifier = String(repeating: "verifier-secret-", count: 4)
    private let redirect = "http://127.0.0.1:53123/oauth/mail/microsoft"

    func testMicrosoftOperationsRoundTripAndRedact() throws {
        let add = PlainpostMicrosoftAccountSetupPayload(
            displayName: "Ada", email: "ada@outlook.com", code: code, verifier: verifier, redirectURI: redirect)
        let addOperation = PlainpostForegroundOperation.microsoftAccountAdd(add)
        try addOperation.validate()
        let addRequest = try addOperation.requestDTO()
        XCTAssertEqual(addRequest.kind, .microsoftAccountAdd)
        guard case .microsoftAccountAdd(let decodedAdd) = try PlainpostForegroundOperation(requestDTO: addRequest) else {
            return XCTFail("Expected a Microsoft account setup request.")
        }
        XCTAssertEqual(decodedAdd.email, "ada@outlook.com")
        XCTAssertEqual(decodedAdd.code, code)
        XCTAssertEqual(decodedAdd.verifier, verifier)
        XCTAssertEqual(decodedAdd.redirectURI, redirect)

        let addResult = PlainpostForegroundOperationResult.microsoftAccountAdd(
            PlainpostAccountSetupSemanticResult(
                accountID: "acc_ada_outlook_com", email: "ada@outlook.com", isIMAPVerified: true,
                isSMTPVerified: true, syncedMessageCount: 2))
        guard case .microsoftAccountAdd(let semantic) = try PlainpostForegroundOperationResult(
            responseDTO: addResult.responseDTO()) else { return XCTFail("Expected a Microsoft setup result.") }
        XCTAssertEqual(semantic.accountID, "acc_ada_outlook_com")
        XCTAssertTrue(addResult.isSemanticallyCorrelated(with: addOperation))

        let replace = PlainpostMicrosoftCredentialReplacementPayload(
            accountID: "acc_ada_outlook_com", email: "ada@outlook.com", code: code, verifier: verifier,
            redirectURI: redirect)
        let replaceOperation = PlainpostForegroundOperation.replaceMicrosoftAccountCredential(replace)
        try replaceOperation.validate()
        let replaceRequest = try replaceOperation.requestDTO()
        XCTAssertEqual(replaceRequest.kind, .replaceMicrosoftAccountCredential)
        guard case .replaceMicrosoftAccountCredential(let decodedReplace) = try PlainpostForegroundOperation(
            requestDTO: replaceRequest) else { return XCTFail("Expected a Microsoft replacement request.") }
        XCTAssertEqual(decodedReplace.accountID, "acc_ada_outlook_com")
        XCTAssertEqual(decodedReplace.code, code)
        let replaceResponse = try PlainpostForegroundOperationResult.replaceMicrosoftAccountCredential.responseDTO()
        XCTAssertEqual(String(decoding: replaceResponse.archivedPayload, as: UTF8.self), "{}")
        guard case .replaceMicrosoftAccountCredential = try PlainpostForegroundOperationResult(
            responseDTO: replaceResponse) else { return XCTFail("Expected an empty replacement result.") }

        for rendering in [
            String(describing: add), String(reflecting: add), dumped(add),
            String(describing: replace), String(reflecting: replace), dumped(replace),
            String(describing: addOperation), String(reflecting: replaceOperation),
            Mirror(reflecting: add).children.map { String(describing: $0.value) }.joined(separator: "|"),
        ] {
            XCTAssertFalse(rendering.contains("code-secret"), rendering)
            XCTAssertFalse(rendering.contains("verifier-secret"), rendering)
        }

        for invalid in [
            PlainpostMicrosoftAccountSetupPayload(displayName: "Ada", email: "ada@outlook.com", code: "", verifier: verifier, redirectURI: redirect),
            PlainpostMicrosoftAccountSetupPayload(displayName: "Ada", email: "ada@outlook.com", code: "a b", verifier: verifier, redirectURI: redirect),
            PlainpostMicrosoftAccountSetupPayload(displayName: "Ada", email: "ada@outlook.com", code: code, verifier: "short", redirectURI: redirect),
            PlainpostMicrosoftAccountSetupPayload(displayName: "Ada", email: "ada@outlook.com", code: code, verifier: verifier, redirectURI: ""),
            PlainpostMicrosoftAccountSetupPayload(displayName: "Ada", email: "", code: code, verifier: verifier, redirectURI: redirect),
        ] {
            XCTAssertThrowsError(try PlainpostForegroundOperation.microsoftAccountAdd(invalid).validate())
        }
    }

    private func dumped<T>(_ value: T) -> String {
        var output = ""
        dump(value, to: &output)
        return output
    }
}
