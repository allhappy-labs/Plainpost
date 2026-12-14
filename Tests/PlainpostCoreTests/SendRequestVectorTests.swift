import Foundation
@testable import PlainpostCore
import PlainpostTestSupport
import XCTest

/// Reads Protocol/send-request-v1: the pending request `SendRequestPolicy.requestSend` makes of a draft, and the
/// members `SQLiteMailStore` writes into `send_requests.payload_json` (a sorted-keys `JSONEncoder` of the request).
/// The Go twins are Services/PlainpostGo/core/policy/sendrequest/vector_test.go (the policy) and
/// Services/PlainpostGo/core/store/sqlite/send_request_vector_test.go (the payload the core writes).
final class SendRequestVectorTests: XCTestCase {
    private static let family = "send-request-v1"

    private struct ActorInput: Decodable {
        let id: String
        let kind: ActorKind
        let requestSend: Bool
    }

    private struct Input: Decodable {
        let draft: Draft
        let actor: ActorInput
        let reason: String?
    }

    func testVectorRequestSend() throws {
        let file = "request-send-v1.json"
        let result = try ProtocolVectors.forEachCase(family: Self.family, file: file) { vector in
            let input = try vector.decodeInput(Input.self)
            let permissions = AgentPermissions(
                readBody: false, createDrafts: false, requestSend: input.actor.requestSend,
                sendWithoutConfirmation: false, approveSend: false)
            let actor = Actor(id: input.actor.id, kind: input.actor.kind, displayName: "Vector", permissions: permissions)
            let before = Date()
            let actual: ProtocolJSON
            do {
                let request = try SendRequestPolicy().requestSend(draft: input.draft, actor: actor, reason: input.reason)
                let after = Date()
                guard let expiresAt = request.expiresAt,
                      expiresAt >= before.addingTimeInterval(SendRequestPolicy.approvalLifetime),
                      expiresAt <= after.addingTimeInterval(SendRequestPolicy.approvalLifetime) else {
                    throw SwiftCapturedVectors.Unreadable(description: "[\(vector.id)] expiresAt isn't now + the approval lifetime")
                }
                let encoder = JSONEncoder()
                encoder.outputFormatting = [.sortedKeys]
                let payload = try JSONSerialization.jsonObject(with: encoder.encode(request)) as? [String: Any] ?? [:]
                var object: [String: ProtocolJSON] = [
                    "id": .string(request.id.rawValue),
                    "draftID": .string(request.draftID.rawValue),
                    "requestedBy": .string(request.requestedBy),
                    "status": .string(request.status.rawValue),
                    "requestedDraftHash": .string(request.requestedDraftHash),
                    "riskScore": .integer(Int64(request.riskScore)),
                    "riskFlags": .array(request.riskFlags.map { .string($0.rawValue) }),
                    "expiresAfterSeconds": .integer(Int64(SendRequestPolicy.approvalLifetime)),
                    "payloadKeys": .array(payload.keys.sorted().map { .string($0) }),
                ]
                if let reason = request.reason { object["reason"] = .string(reason) }
                actual = .object(object)
            } catch PlainpostError.permissionDenied {
                actual = .object(["refused": .string("permission_denied")])
            }
            try SwiftCapturedVectors.check(actual, vector, family: Self.family, file: file)
        }
        XCTAssertGreaterThan(result.ran, 0)
        print("\(Self.family)/\(file): \(result.ran) case(s) run, \(result.skipped) pending skipped \(result.pendingIDs)")
    }
}
