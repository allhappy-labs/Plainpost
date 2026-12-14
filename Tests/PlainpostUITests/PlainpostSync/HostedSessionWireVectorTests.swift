import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccountRuntime

/// Reads Protocol/hosted-session-v1 (written by Go, `hostedwire`'s strict decoders): Swift builds exactly the
/// accepted requests and can't build a refused one; its answer readers accept and refuse the answers as Go does;
/// addresses and typed codes follow `hostedemail.ValidateAddress`/`MaskAddress` and
/// `hostedwire.NormalizeEmailSignInCode`. In the gate's VECTOR_TESTS, on macOS and iOS.
final class HostedSessionWireVectorTests: XCTestCase {
    private struct DocumentInput: Decodable { let kind: String; let direction: String; let wire: String }
    private struct DocumentExpect: Decodable { let accepted: Bool }

    func testDocuments() throws {
        let run = try ProtocolVectors.forEachCase(family: "hosted-session-v1", file: "documents.json") { item in
            let input = try item.decodeInput(DocumentInput.self)
            let expect = try item.decodeExpect(DocumentExpect.self)
            let wire = Data(input.wire.utf8)
            let accepted: Bool
            switch input.direction {
            case "request": accepted = (try? Self.rebuild(kind: input.kind, wire)) == wire
            case "answer": accepted = (try? Self.read(kind: input.kind, wire)) != nil
            default: throw ProtocolVectorError.failed(caseID: item.id, underlying: "direction \(input.direction)")
            }
            try item.expectEqual(accepted, expect.accepted, "\(input.direction) \(input.kind) accepted")
        }
        XCTAssertEqual(run.skipped, 0)
        XCTAssertGreaterThanOrEqual(run.ran, 39)
    }

    private struct AddressInput: Decodable { let address: String }
    private struct AddressExpect: Decodable { let valid: Bool; let normalized: String?; let label: String? }

    func testAddresses() throws {
        let run = try ProtocolVectors.forEachCase(family: "hosted-session-v1", file: "address.json") { item in
            let input = try item.decodeInput(AddressInput.self)
            let expect = try item.decodeExpect(AddressExpect.self)
            try item.expectEqual(HostedSignInText.isValidAddress(input.address), expect.valid, "valid")
            try item.expectEqual(HostedSignInText.normalizedAddress(input.address), expect.normalized, "normalized")
            try item.expectEqual(HostedSignInText.maskedAddress(input.address), expect.label, "label")
        }
        XCTAssertEqual(run.skipped, 0)
        XCTAssertGreaterThan(run.ran, 0)
    }

    private struct CodeInput: Decodable { let typed: String }
    private struct CodeExpect: Decodable { let code: String? }

    func testCodeInput() throws {
        let run = try ProtocolVectors.forEachCase(family: "hosted-session-v1", file: "code-input.json") { item in
            let input = try item.decodeInput(CodeInput.self)
            let expect = try item.decodeExpect(CodeExpect.self)
            try item.expectEqual(HostedSignInText.normalizedCode(input.typed), expect.code, "code")
        }
        XCTAssertEqual(run.skipped, 0)
        XCTAssertGreaterThan(run.ran, 0)
    }

    private struct ClientInput: Decodable { let platform: String; let version: String }
    private struct ClientExpect: Decodable { let headers: [String: String] }

    /// What the app tells Central of itself (#100): `NodeHandshake.central`'s values, which `HostedCentralClient` sends.
    func testClientHeaders() throws {
        let run = try ProtocolVectors.forEachCase(family: "hosted-session-v1", file: "client-headers.json") { item in
            let input = try item.decodeInput(ClientInput.self)
            let expect = try item.decodeExpect(ClientExpect.self)
            let client = NodeHandshake.centralClient(platform: input.platform, version: input.version)
            try item.expectEqual(client.clientValue, expect.headers[NodeHandshake.clientHeader], "Plainpost-Client")
            try item.expectEqual(client.featuresValue, expect.headers[NodeHandshake.featuresHeader], "Plainpost-Features")
        }
        XCTAssertEqual(run.ran + run.skipped, 4)
    }

    /// The listed passkeys of an account past the 20-passkey cap: every one of them, so each can be removed.
    func testSignInMethodsPastTheCapListEveryPasskey() throws {
        let vectors = try ProtocolVectors.load(family: "hosted-session-v1", file: "documents.json")
        let item = try XCTUnwrap(vectors.cases.first { $0.id == "sign-in-methods-past-the-cap" })
        let methods = try HostedSyncWire.decodeSignInMethods(Data(item.decodeInput(DocumentInput.self).wire.utf8))
        XCTAssertEqual(methods.passkeys.count, 21)
        XCTAssertEqual(HostedSyncWire.maximumListedPasskeys, 64)
    }

    // MARK: Requests

    /// Swift's request for the members a case's wire holds, through the encoder the client uses; it throws for a
    /// value the encoder refuses (so a refused case can't be built), and member order or an unknown member
    /// rebuilds as different bytes.
    private static func rebuild(kind: String, _ wire: Data) throws -> Data {
        let members = try NodeAccountRawJSON.members(wire)
        func string(_ name: String) throws -> String {
            guard let member = members[name], member.first == 0x22 else { throw AccountProtocolError.malformedWire }
            return try NodeAccountRawJSON.string(member)
        }
        func bytes(_ name: String) throws -> Data { try AccountWireCodec.decodeBase64URL(string(name)) }
        guard try string("kind") == kind else { throw AccountProtocolError.malformedWire }
        switch kind {
        case HostedSyncWire.emailSignInBeginKind:
            return try HostedSyncWire.emailSignInBegin(platform: string("platform"), address: string("address"))
        case HostedSyncWire.emailSignInFinalizeKind:
            return try HostedSyncWire.emailSignInFinalize(challengeID: string("challengeID"), code: string("code"), create: members["create"] == nil ? nil : string("create"))
        case HostedSyncWire.passkeySignInBeginKind:
            return try HostedSyncWire.passkeySignInBegin(platform: string("platform"))
        case HostedSyncWire.passkeyAssertionKind:
            let assertion = HostedPasskeyAssertion(
                credentialID: try bytes("credentialID"), clientDataJSON: try bytes("clientDataJSON"), authenticatorData: try bytes("authenticatorData"),
                signature: try bytes("signature"), userHandle: try bytes("userHandle"))
            return try HostedSyncWire.passkeyAssertion(challengeID: string("challengeID"), assertion)
        case HostedSyncWire.passkeyRegistrationBeginKind:
            return HostedSyncWire.passkeyRegistrationBegin
        case HostedSyncWire.passkeyRegistrationKind:
            guard let member = members["transports"] else { throw AccountProtocolError.malformedWire }
            let transports = try NodeAccountRawJSON.elements(member, maximumCount: 64).map { element -> String in
                guard element.first == 0x22 else { throw AccountProtocolError.malformedWire }
                return try NodeAccountRawJSON.string(element)
            }
            let registration = HostedPasskeyRegistration(credentialID: try bytes("credentialID"), clientDataJSON: try bytes("clientDataJSON"), attestationObject: try bytes("attestationObject"), transports: transports)
            return try HostedSyncWire.passkeyRegistration(challengeID: string("challengeID"), registration)
        default:
            throw ProtocolVectorError.failed(caseID: kind, underlying: "no Swift request for \(kind)")
        }
    }

    // MARK: Answers

    private static func read(kind: String, _ wire: Data) throws -> Any {
        switch kind {
        case HostedSyncWire.emailSignInChallengeKind: return try HostedSyncWire.decodeEmailSignInChallenge(wire)
        case HostedSyncWire.emailSignInNoAccountKind: return try HostedSyncWire.decodeEmailSignInNoAccount(wire)
        case HostedSyncWire.sessionKind: return try HostedSyncWire.decodeSession(wire)
        case HostedSyncWire.passkeyRequestOptionsKind: return try HostedSyncWire.decodePasskeyRequestOptions(wire)
        case HostedSyncWire.passkeyCreationOptionsKind: return try HostedSyncWire.decodePasskeyCreationOptions(wire)
        case HostedSyncWire.signInMethodsKind: return try HostedSyncWire.decodeSignInMethods(wire)
        case HostedSyncWire.problemKind:
            guard let problem = HostedSyncWire.decodeProblem(wire) else { throw HostedCentralError.untrusted }
            return problem
        default:
            throw ProtocolVectorError.failed(caseID: kind, underlying: "no Swift reader for \(kind)")
        }
    }

    // MARK: Beyond the vectors

    func testAnAnswerIsReadForwardCompatibly() throws {
        // An unknown member is set aside; an event of a kind this build doesn't know is left out.
        let methods = try HostedSyncWire.decodeSignInMethods(Data(#"{"events":[{"at":"2026-11-22T10:00:00Z","kind":"session_ended"}],"identities":[],"kind":"hosted.sign-in-methods.v1","later":1,"passkeys":[]}"#.utf8))
        XCTAssertEqual(methods.events, [])
        let session = try HostedSyncWire.decodeSession(Data(#"{"accountID":"2d3e4f5a-6b7c-4d8e-9fa0-b1c2d3e4f5a6","expiresAt":"2026-11-22T11:00:00Z","kind":"hosted.session.v1","provider":"apple","refreshExpiresAt":"2026-12-22T10:00:00Z","refreshToken":"BwgJCgsMDQ4PEBESExQVFhcYGRobHB0eHyAhIiMkJSY","sessionToken":"CAkKCwwNDg8QERITFBUWFxgZGhscHR4fICEiIyQlJic","strongAuthAt":"2026-11-22T10:00:00Z"}"#.utf8))
        // A Central older than email and passkey sign-in: Apple's sessions, strong.
        XCTAssertNil(session.assurance)
        XCTAssertTrue(session.isStrong)
        XCTAssertFalse(session.accountCreated)
    }

    func testRequestsAreRefusedBeforeSending() {
        XCTAssertThrowsError(try HostedSyncWire.emailSignInBegin(platform: "sync_node", address: "a@example.com"))
        XCTAssertThrowsError(try HostedSyncWire.emailSignInFinalize(challengeID: "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b", code: "", create: nil))
        XCTAssertThrowsError(try HostedSyncWire.identityPath(id: "../status"))
        XCTAssertThrowsError(try HostedSyncWire.passkeyHoldCancelPath(id: "0B7E2A51-3C4D-4E5F-8A9B-0C1D2E3F4A5B"))
        XCTAssertEqual(try HostedSyncWire.passkeyHoldCancelPath(id: "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b"), "/v1/hosted/passkeys/holds/0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b/cancel")
        // Transport hints go sorted and unique, as hostedwire requires.
        let registration = HostedPasskeyRegistration(credentialID: Data(repeating: 1, count: 16), clientDataJSON: Data([1]), attestationObject: Data([2]), transports: ["internal", "hybrid", "internal"])
        let wire = try? HostedSyncWire.passkeyRegistration(challengeID: "0b7e2a51-3c4d-4e5f-8a9b-0c1d2e3f4a5b", registration)
        XCTAssertTrue(wire.map { String(decoding: $0, as: UTF8.self).hasSuffix(#""transports":["hybrid","internal"]}"#) } ?? false)
    }
}
