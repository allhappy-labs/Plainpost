import Foundation
import PlainpostCore
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccounts

/// The apps' reader of Protocol/provider-failure-v1: each case's `ProviderFailure` (the Go core's
/// facts, which `core/provider`'s TestVectorProviderFailure produces from the same outcome)
/// through `ProviderFailureAdapter` must be the error today's Swift code throws for it. The
/// adapter's context (SMTP mechanism, Graph, OAuth issuer and call) comes from the input; a
/// transcript's mechanism from Protocol/provider-fixtures/smtp-transcripts.json.
final class ProviderFailureVectorTests: XCTestCase {
    private struct Input: Decodable {
        struct SMTP: Decodable { let condition: String; let mechanism: ProviderFailureAdapter.SMTPMechanism }
        struct Graph: Decodable { let transport: String }
        struct OAuth: Decodable { let provider: String; let call: ProviderFailureAdapter.OAuthCall }
        let transcript: String?
        let smtp: SMTP?
        let graph: Graph?
        let oauth: OAuth?
    }

    private struct Expect: Decodable {
        let failure: ProviderFailure
        let swift: String
    }

    func testVectorProviderFailure() throws {
        let mechanisms = try Self.transcriptMechanisms()
        let run = try ProtocolVectors.forEachCase(family: "provider-failure-v1", file: "provider-failure-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            let error: any Error
            if let transcript = input.transcript {
                guard let mechanism = mechanisms[transcript] else {
                    throw ProtocolVectorError.failed(caseID: vector.id, underlying: "no transcript \(transcript)")
                }
                error = ProviderFailureAdapter.smtpError(expect.failure, mechanism: mechanism)
            } else if let smtp = input.smtp {
                error = ProviderFailureAdapter.smtpError(expect.failure, mechanism: smtp.mechanism)
            } else if input.graph != nil {
                error = ProviderFailureAdapter.graphSendError(expect.failure)
            } else if let oauth = input.oauth {
                error = oauth.provider == "google"
                    ? ProviderFailureAdapter.googleOAuthError(expect.failure, call: oauth.call)
                    : ProviderFailureAdapter.microsoftOAuthError(expect.failure, call: oauth.call)
            } else {
                throw ProtocolVectorError.failed(caseID: vector.id, underlying: "no input")
            }
            try vector.expectEqual(Self.name(of: error), expect.swift, "swift error")
            // The facts each error carries today.
            switch error {
            case SMTPClientError.recipientRejected(let address, let code, let message):
                try vector.expectEqual(address.rawValue, expect.failure.address ?? "", "recipient")
                try vector.expectEqual(code, expect.failure.smtpCode ?? 0, "code")
                try vector.expectEqual(message.isEmpty, false, "message is empty")
            case SMTPClientError.unexpectedResponse(let raw), SMTPClientError.refusedBeforeData(let raw):
                if let message = expect.failure.message {
                    try vector.expectEqual(raw, message.replacingOccurrences(of: "\r\n", with: "\n"), "reply")
                }
            default:
                break
            }
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 39, skipped: 0, pendingIDs: []))
    }

    /// The `MicrosoftSMTPAuthentication.isDisabled` reading survives the adapter:
    /// Exchange's 5.7.139 still selects "Graph was the only way".
    func testAuthDisabledStaysRecognisable() {
        let failure = ProviderFailure(kind: .authDisabled, phase: .auth, smtpCode: 535, enhancedCode: "5.7.139",
                                      message: "535 5.7.139 Authentication unsuccessful, SmtpClientAuthentication is disabled for the Mailbox.")
        guard let error = ProviderFailureAdapter.smtpError(failure, mechanism: .xoauth2) as? SMTPClientError else {
            return XCTFail("not an SMTPClientError")
        }
        XCTAssertTrue(MicrosoftSMTPAuthentication.isDisabled(error))
    }

    /// Every kind maps for both mechanisms (the adapter is total), and only `.final` refusals and
    /// `.uncertain` are the ambiguous "may have been sent" errors.
    func testOnlyAmbiguousOutcomesMayHaveBeenSent() {
        for kind in ProviderFailure.Kind.allCases {
            for phase in ProviderFailure.Phase.allCases {
                for mechanism in [ProviderFailureAdapter.SMTPMechanism.plain, .xoauth2] {
                    let error = ProviderFailureAdapter.smtpError(ProviderFailure(kind: kind, phase: phase, smtpCode: 550, address: "a@example.invalid", message: "550 x"), mechanism: mechanism)
                    let ambiguous: Bool = switch error {
                    case SMTPClientError.deliveryUncertain, SMTPClientError.unexpectedResponse: true
                    default: false
                    }
                    let expected = kind == .uncertain || (kind == .rejected && phase == .final)
                    XCTAssertEqual(ambiguous, expected, "\(kind) at \(phase) over \(mechanism): \(error)")
                }
            }
        }
    }

    static func name(of error: any Error) -> String {
        switch error {
        case is CancellationError: return "CancellationError"
        case let error as SMTPClientError:
            let name: String = switch error {
            case .connectionFailed: "connectionFailed"
            case .tlsFailed: "tlsFailed"
            case .authenticationFailed: "authenticationFailed"
            case .resourceLimit: "resourceLimit"
            case .smtpUTF8Unavailable: "smtpUTF8Unavailable"
            case .deliveryUncertain: "deliveryUncertain"
            case .recipientRejected: "recipientRejected"
            case .unexpectedResponse: "unexpectedResponse"
            case .refusedBeforeData: "refusedBeforeData"
            case .unreachableBeforeData: "unreachableBeforeData"
            }
            return "SMTPClientError.\(name)"
        case let error as MailAuthenticationError: return "MailAuthenticationError.\(error)"
        case let error as GoogleOAuthError: return "GoogleOAuthError.\(error)"
        case let error as MicrosoftOAuthError: return "MicrosoftOAuthError.\(error)"
        default: return "\(type(of: error)).\(error)"
        }
    }

    /// Each SMTP transcript's mechanism: a submit case's request, or a semantic case's authentication.
    static func transcriptMechanisms() throws -> [String: ProviderFailureAdapter.SMTPMechanism] {
        let url = ProtocolVectors.protocolDirectory.appendingPathComponent("provider-fixtures/smtp-transcripts.json")
        guard let root = try JSONSerialization.jsonObject(with: Data(contentsOf: url)) as? [String: Any] else { return [:] }
        var mechanisms: [String: ProviderFailureAdapter.SMTPMechanism] = [:]
        for case let entry as [String: Any] in root["submitCases"] as? [Any] ?? [] {
            if let id = entry["id"] as? String, let request = entry["request"] as? [String: Any],
               let mechanism = (request["mechanism"] as? String).flatMap(ProviderFailureAdapter.SMTPMechanism.init(rawValue:)) {
                mechanisms[id] = mechanism
            }
        }
        for case let entry as [String: Any] in root["cases"] as? [Any] ?? [] {
            if let id = entry["id"] as? String, let authentication = entry["authentication"] as? String {
                mechanisms[id] = authentication == "password" ? .plain : .xoauth2
            }
        }
        return mechanisms
    }
}

