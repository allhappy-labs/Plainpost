import CryptoKit
import Foundation
import PlainpostProtocolTypes
import PlainpostServiceIPC
import PlainpostTestSupport
import XCTest

/// The CLI's request signer against `Protocol/core-api-v1/fixtures/agent-requests.json` (agent-actions slice 7;
/// README, "Agent grants"): each case's request, as the MCP client sends it without its signature, has the canonical
/// body, the body digest and the `Plainpost.CoreAgentRequest.v1` transcript the core checks; the vector key's public
/// half is the case's; the case's signature verifies over the transcript and the Node domain's doesn't; and the
/// signer's own (randomized) signature verifies too. The Go reader is `core/agentgrants` TestVectorCoreAgentRequests.
final class CoreAgentRequestVectorTests: XCTestCase {
    private struct Input: Decodable {
        let issuedAt: String
        let privateKey: String
        let request: CoreAPIV1.PerformAction
        let sequence: Int
    }

    private struct Expect: Decodable {
        let bodySHA256: String
        let canonicalBody: String
        let nodeDomainSignature: String
        let publicKey: String
        let signature: String
        let transcript: String
    }

    func testTheSignerMeetsTheAgentRequestVectors() throws {
        let file = try ProtocolVectors.load(family: "core-api-v1", file: "agent-requests.json")
        var ran = 0
        for vector in file.cases {
            XCTAssertNil(vector.pendingOnSwift, "\(vector.id): the Swift signer reads this case")
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)

            let body = try AgentRequestSigning.signedBody(input.request)
            XCTAssertEqual(String(decoding: body, as: UTF8.self), expect.canonicalBody, vector.id)
            XCTAssertEqual(Base64URL.encode(Data(SHA256.hash(data: body))), expect.bodySHA256, vector.id)
            let transcript = try AgentRequestSigning.transcript(of: input.request, sequence: input.sequence, issuedAt: input.issuedAt)
            XCTAssertEqual(Base64URL.encode(transcript), expect.transcript, vector.id)

            let key = try P256.Signing.PrivateKey(rawRepresentation: XCTUnwrap(Base64URL.decode(input.privateKey)))
            XCTAssertEqual(Base64URL.encode(key.publicKey.x963Representation), expect.publicKey, vector.id)
            let pinned = try P256.Signing.ECDSASignature(rawRepresentation: XCTUnwrap(Base64URL.decode(expect.signature)))
            XCTAssertTrue(key.publicKey.isValidSignature(pinned, for: transcript), vector.id)
            let foreign = try P256.Signing.ECDSASignature(rawRepresentation: XCTUnwrap(Base64URL.decode(expect.nodeDomainSignature)))
            XCTAssertFalse(key.publicKey.isValidSignature(foreign, for: transcript), "\(vector.id): the Node's domain")

            // The signer: the same members, its own signature over the same transcript.
            let issuedAt = try XCTUnwrap(ISO8601DateFormatter().date(from: input.issuedAt))
            var unsigned = input.request
            let grantID = try XCTUnwrap(unsigned.grantID)
            unsigned.grantID = nil
            let signed = try AgentRequestSigning.signed(unsigned, grantID: grantID, sequence: input.sequence, issuedAt: issuedAt, key: key)
            XCTAssertEqual(signed.signature?.issuedAt, input.issuedAt, vector.id)
            XCTAssertEqual(signed.signature?.sequence, input.sequence, vector.id)
            XCTAssertEqual(try AgentRequestSigning.signedBody(signed), body, "\(vector.id): the signature member isn't signed")
            let value = try P256.Signing.ECDSASignature(rawRepresentation: XCTUnwrap(Base64URL.decode(XCTUnwrap(signed.signature?.value))))
            XCTAssertTrue(key.publicKey.isValidSignature(value, for: transcript), vector.id)
            // What the service forwards (the request re-encoded from what it decoded) signs the same body.
            let forwarded = try JSONDecoder().decode(CoreAPIV1.PerformAction.self, from: JSONEncoder().encode(signed))
            XCTAssertEqual(try AgentRequestSigning.signedBody(forwarded), body, vector.id)
            ran += 1
        }
        XCTAssertEqual(ran, 2)
    }

    /// The grant ID the core derives from an issue's idempotency key (`agentgrants.GrantIDFor`), as the call vectors
    /// pin it: the CLI knows its grant from its own key this way.
    func testTheGrantIDDerivesFromTheIdempotencyKeyAsTheCoreDerivesIt() throws {
        let file = try ProtocolVectors.load(family: "core-api-v1", file: "calls-agent-grants.json")
        var checked = 0
        for vector in file.cases {
            guard case .object(let input) = vector.input, case .object(let request)? = input["request"],
                  case .object(let inner)? = request["request"], inner["kind"] == .string("IssueAgentGrant"),
                  case .string(let key)? = inner["idempotencyKey"],
                  case .object(let expect) = vector.expect, case .object(let result)? = expect["result"],
                  case .object(let grant)? = result["grant"], case .string(let grantID)? = grant["grantID"] else { continue }
            XCTAssertEqual(AgentGrantIdentity.grantID(idempotencyKey: key), grantID, vector.id)
            checked += 1
        }
        XCTAssertGreaterThan(checked, 0)
    }

    /// Canonical JSON refuses what the core's form doesn't write: a fraction, and an integer beyond 2^53 - 1.
    func testCanonicalJSONTakesIntegersOnly() throws {
        XCTAssertEqual(String(decoding: try AgentRequestSigning.canonicalJSON(Data(#"{"b":[1,-2,true,null],"a":" "}"#.utf8)), as: UTF8.self),
                       "{\"a\":\"\u{2028}\",\"b\":[1,-2,true,null]}")
        XCTAssertThrowsError(try AgentRequestSigning.canonicalJSON(Data(#"{"a":1.5}"#.utf8)))
        XCTAssertThrowsError(try AgentRequestSigning.canonicalJSON(Data(#"{"a":9007199254740992}"#.utf8)))
        // Members sort by UTF-16 code units: U+E000 (one unit) after U+1F600 (a surrogate pair from 0xD83D).
        XCTAssertEqual(String(decoding: try AgentRequestSigning.canonicalJSON(Data(#"{"":1,"😀":2}"#.utf8)), as: UTF8.self),
                       "{\"😀\":2,\"\u{E000}\":1}")
    }

    /// A pairing code carries the client and its key there and back; anything else is refused.
    func testAPairingCodeRoundTripsAndRefusesOtherText() throws {
        let key = P256.Signing.PrivateKey()
        let agentKey = Base64URL.encode(key.publicKey.x963Representation)
        let code = try XCTUnwrap(AgentClientPairingCode(clientName: "Claude Desktop", agentKey: agentKey))
        XCTAssertEqual(AgentClientPairingCode(text: "  \(code.text)\n"), code)
        XCTAssertEqual(code.grantID, AgentGrantIdentity.grantID(idempotencyKey: AgentGrantIdentity.idempotencyKey(agentKey: agentKey)))
        XCTAssertEqual(code.fingerprint.count, 24)
        XCTAssertNil(AgentClientPairingCode(text: "plainpost-mcp-client:not-base64!"))
        XCTAssertNil(AgentClientPairingCode(text: code.text.replacingOccurrences(of: "plainpost-mcp-client:", with: "other:")))
        XCTAssertNil(AgentClientPairingCode(clientName: "", agentKey: agentKey))
        XCTAssertNil(AgentClientPairingCode(clientName: "a\nb", agentKey: agentKey))
        XCTAssertNil(AgentClientPairingCode(clientName: "x", agentKey: String(agentKey.dropLast())))
    }
}
