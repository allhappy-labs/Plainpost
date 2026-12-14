import Foundation
import XCTest
import PlainpostAccountProtocol
@testable import PlainpostNodeTransport

/// A Sync Node newer than the app grows its read-only answers: new members, problem
/// categories, account, status and receipt states. The app keeps reading them; the families
/// whose bytes are signed, replayed or stored stay strict.
final class NodeSyncReaderToleranceTests: XCTestCase {
    private let url = URL(string: "https://node.example.ts.net:443")!

    // MARK: - Relaxed families

    func testProblemReadsAnUnknownCategoryAndSetsAsideDetail() throws {
        XCTAssertEqual(try NodeSyncCodec.decodeProblem(json(#"{"category":"rate_limited","kind":"node-sync.problem.v1"}"#)).category, .unknown)
        XCTAssertEqual(try NodeSyncCodec.decodeProblem(json(#"{"category":"invalid_request","detail":{"code":"resource_limit"},"kind":"node-sync.problem.v1"}"#)).category, .invalidRequest)
        XCTAssertEqual(try NodeSyncCodec.decodeProblem(json(#"{"category":"unknown","kind":"node-sync.problem.v1"}"#)).category, .unknown)
        XCTAssertThrowsError(try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unknown)), "the app never writes a category it made up")
        XCTAssertEqual(NodeSyncProblem(wireCategory: "conflict"), .conflict)
    }

    func testProblemReadsItsReasonAndAnUnknownOneAsUnknown() throws {
        let dns = try NodeSyncCodec.decodeProblem(json(#"{"category":"unavailable","kind":"node-sync.problem.v1","reason":"provider_dns"}"#))
        XCTAssertEqual(dns, NodeSyncProblemResult(category: .unavailable, reason: .providerDNS))
        XCTAssertNil(try NodeSyncCodec.decodeProblem(json(#"{"category":"unavailable","kind":"node-sync.problem.v1"}"#)).reason)
        for reason in NodeSyncProblemReason.allCases where reason != .unknown {
            // One reason carries a member of its own: the lowest protocol level the Node serves this app.
            let minimum: Int? = reason == .clientUpdateRequired ? 2 : nil
            let member = minimum.map { #""minimumProtocol":\#($0),"# } ?? ""
            let wire = json(#"{"category":"unavailable","kind":"node-sync.problem.v1",\#(member)"reason":"\#(reason.rawValue)"}"#)
            XCTAssertEqual(try NodeSyncCodec.decodeProblem(wire), NodeSyncProblemResult(category: .unavailable, reason: reason, minimumProtocol: minimum))
            XCTAssertEqual(try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unavailable, reason: reason, minimumProtocol: minimum)), wire, "the strict codec writes \(reason.rawValue)")
        }
        // The minimum level and its reason go together, in what this app writes and in what it reads.
        XCTAssertThrowsError(try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .invalidRequest, reason: .clientUpdateRequired)))
        XCTAssertThrowsError(try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unavailable, reason: .providerDNS, minimumProtocol: 2)))
        XCTAssertThrowsError(try NodeSyncCodec.decodeProblem(json(#"{"category":"invalid_request","kind":"node-sync.problem.v1","reason":"client_update_required"}"#)))
        for unknown in ["provider_on_fire", "", "PROVIDER_DNS", "unknown"] {
            let wire = json(#"{"category":"unavailable","kind":"node-sync.problem.v1","reason":"\#(unknown)"}"#)
            XCTAssertEqual(try NodeSyncCodec.decodeProblem(wire).reason, .unknown, unknown)
        }
        XCTAssertThrowsError(try NodeSyncCodec.decodeProblem(json(#"{"category":"unavailable","kind":"node-sync.problem.v1","reason":null}"#)), "omitted, never null")
        XCTAssertThrowsError(try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .unavailable, reason: .unknown)), "the app never writes a reason it made up")
        XCTAssertEqual(NodeSyncProblemReason(wireReason: "node_misconfigured"), .nodeMisconfigured)
        XCTAssertEqual(NodeSyncProblemReason(wireReason: "provider_method_unavailable"), .providerMethodUnavailable)
        XCTAssertEqual(NodeSyncProblemReason(wireReason: "hosted_paused"), .hostedPaused)
        XCTAssertEqual(NodeSyncProblemReason(wireReason: "hosted_suspended"), .hostedSuspended)
        XCTAssertEqual(NodeSyncProblemReason(wireReason: "provider_sign_in_mismatch"), .providerSignInMismatch)
        let mismatch = try NodeSyncCodec.encodeProblem(NodeSyncProblemResult(category: .conflict, reason: .providerSignInMismatch))
        XCTAssertEqual(String(decoding: mismatch, as: UTF8.self), #"{"category":"conflict","kind":"node-sync.problem.v1","reason":"provider_sign_in_mismatch"}"#)
        XCTAssertEqual(try NodeSyncCodec.decodeProblem(mismatch), NodeSyncProblemResult(category: .conflict, reason: .providerSignInMismatch))
    }

    func testAnAccountReadsItsReasonAndAnUnknownOneAsUnknown() throws {
        let grace = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 8, count: 32)))
        let result = try NodeSyncMailAccountsResult(accounts: [
            NodeSyncMailAccount(assignments: [], logicalMailboxID: grace, primary: true, providerIdentity: "grace@example.test", providerKind: "generic", state: .authenticationRequired, reason: .providerAuthentication),
        ], primaryState: .available)
        let wire = try NodeSyncMailModeCodec.encodeMailAccountsResult(result)
        XCTAssertTrue(String(decoding: wire, as: UTF8.self).contains(#""reason":"provider_authentication""#))
        XCTAssertEqual(try NodeSyncMailModeCodec.decodeMailAccountsResult(wire), result)
        let newer = String(decoding: wire, as: UTF8.self).replacingOccurrences(of: "provider_authentication", with: "provider_on_fire")
        let read = try NodeSyncMailModeCodec.decodeMailAccountsResult(json(newer))
        XCTAssertEqual(read.accounts.map(\.reason), [.unknown])
        XCTAssertEqual(read.accounts.map(\.state), [.authenticationRequired])
        XCTAssertThrowsError(try NodeSyncMailModeCodec.encodeMailAccountsResult(read), "the app never writes a reason it made up")
    }

    func testRelaxedFamiliesStillRejectNonCanonicalBytesAndBadKnownMembers() {
        for wire in [
            #"{"category": "rate_limited","kind":"node-sync.problem.v1"}"#,
            #"{"category":"rate_limited","kind":"node-sync.problem.v1"}"# + "\n",
            #"{"kind":"node-sync.problem.v1","category":"rate_limited"}"#,
            #"{"category":"conflict","category":"conflict","kind":"node-sync.problem.v1"}"#,
            #"{"category":"","kind":"node-sync.problem.v1"}"#,
            #"{"category":"conflict","kind":"node-sync.problem.v2"}"#,
            #"{"kind":"node-sync.problem.v1"}"#,
            #"{"category":"conflict","detail":"a\u0000b","kind":"node-sync.problem.v1"}"#,
        ] {
            XCTAssertThrowsError(try NodeSyncCodec.decodeProblem(json(wire)), wire)
        }
    }

    func testMutationReceiptReadsAnUnknownStateAndMembers() throws {
        let deferred = try NodeSyncCodec.decodeMutationResult(json(#"{"idempotencyKey":"key-001","kind":"node-sync.mutation-result.v1","state":"deferred"}"#))
        XCTAssertEqual(deferred.state, "deferred")
        XCTAssertFalse(deferred.isKnownState)
        let coded = try NodeSyncCodec.decodeMutationResult(json(#"{"code":"provider_timeout","idempotencyKey":"key-001","kind":"node-sync.mutation-result.v1","state":"rejected"}"#))
        XCTAssertEqual(coded, try NodeSyncMutationResult(idempotencyKey: "key-001", state: "rejected"))
        XCTAssertTrue(coded.isKnownState)
    }

    func testStatusReadsAnUnknownStateAndMembersInBothShapes() throws {
        let legacy = try NodeSyncCodec.decodeStatusResult(json(#"{"kind":"node-sync.status-result.v1","revision":"2","state":"starting","uptime":"5"}"#))
        XCTAssertEqual(legacy.state, "starting")
        XCTAssertEqual(legacy.version, "unknown")
        let rich = try NodeSyncCodec.encodeStatusResult(NodeSyncStatusResult(revision: "4", state: "ready", version: "1.2", reachability: "reachable", storage: "1/2 bytes"))
        let extended = String(decoding: rich, as: UTF8.self).replacingOccurrences(of: #"{"assignments":"#, with: #"{"accountsNeedingAttention":"1","assignments":"#)
        XCTAssertEqual(try NodeSyncCodec.decodeStatusResult(json(extended)).version, "1.2")
        // A partial rich shape stays invalid, unknown members or not.
        XCTAssertThrowsError(try NodeSyncCodec.decodeStatusResult(json(#"{"assignments":[],"kind":"node-sync.status-result.v1","revision":"2","state":"ready","uptime":"5"}"#)))
        XCTAssertThrowsError(try NodeSyncCodec.decodeStatusResult(json(#"{"kind":"node-sync.status-result.v1","providerIdentity":"ada@example.test","revision":"2","state":"ready"}"#)))
    }

    func testStatusWithHostedMemberIsReadAndShown() throws {
        let vector = try XCTUnwrap(try ReaderVectors.load().first { $0.name == "statusResult.hosted" })
        let status = try NodeSyncCodec.decodeStatusResult(json(vector.wire))
        let hosted = try XCTUnwrap(status.hosted)
        XCTAssertEqual(hosted.state, "paused")
        XCTAssertNil(hosted.pausesAt)
        XCTAssertEqual(hosted.erasesAt, Date(timeIntervalSince1970: 1_795_996_800)) // 2026-11-30T00:00:00Z
        XCTAssertEqual(status.version, "node-sync-v1")
        // The strict codec writes it back byte for byte.
        XCTAssertEqual(try NodeSyncCodec.encodeStatusResult(status), json(vector.wire))
        // A Node without hosted.v1 sends none.
        let families = try XCTUnwrap(vectorRoot("protocol-v1.json")["families"] as? [String: String])
        XCTAssertNil(try NodeSyncCodec.decodeStatusResult(json(try XCTUnwrap(families["statusResult"]))).hosted)
    }

    func testStatusWithUnreadableHostedIsStillRead() throws {
        let vector = try XCTUnwrap(try ReaderVectors.load().first { $0.name == "statusResult.hostedUnreadable" })
        XCTAssertTrue(vector.wire.contains(#""hosted":{"state":7}"#))
        let status = try NodeSyncCodec.decodeStatusResult(json(vector.wire))
        XCTAssertNil(status.hosted)
        XCTAssertEqual(status.state, "ready")
        let base = try XCTUnwrap(try ReaderVectors.load().first { $0.name == "statusResult.hosted" }).wire
        for member in [#""hosted":{"state":"closing"}"#, #""hosted":{"pausesAt":"soon","state":"paused"}"#, #""hosted":"paused""#] {
            let wire = base.replacingOccurrences(of: #""hosted":{"erasesAt":"2026-11-30T00:00:00Z","state":"paused"}"#, with: member)
            let read = try NodeSyncCodec.decodeStatusResult(json(wire))
            XCTAssertEqual(read.hosted?.state, member.contains("closing") ? "closing" : nil, member)
        }
    }

    func testCapabilityListSetsAsideNewMembers() throws {
        let read = try NodeSyncPlatformCodec.decodeCapabilities(json(#"{"features":["snooze.v1"],"kind":"node-sync.capabilities.v1","limits":{"rules":"50"}}"#))
        XCTAssertEqual(read.features, ["snooze.v1"])
        XCTAssertThrowsError(try NodeSyncPlatformCodec.decodeCapabilities(json(#"{"features":["snooze.v1"],"kind":"node-sync.capabilities.v2"}"#)))
    }

    func testSearchSettingsReaderSetsAsideUnknownMembers() throws {
        let logical = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
        let newer = #"{"accounts":[{"bodyIndex":false,"logicalMailboxID":""# + logical + #"","override":"inherit","rebuilding":true,"scope":"headers"}],"bodyIndex":false,"kind":"node-sync.search-settings.v1","limits":{"accounts":"200"}}"#
        let read = try NodeSyncPlatformCodec.decodeSearchSettings(json(newer))
        XCTAssertFalse(read.bodyIndex)
        XCTAssertEqual(read.accounts.map(\.override), [.inherit])
        XCTAssertEqual(read.accounts.map(\.rebuilding), [true])
        // What the reader knows stays strict: the version, every known member, its values and
        // the canonical bytes.
        for wire in [
            #"{"accounts":[],"bodyIndex":false,"kind":"node-sync.search-settings.v2"}"#,
            #"{"accounts":[],"kind":"node-sync.search-settings.v1"}"#,
            #"{"accounts":[], "bodyIndex":false,"kind":"node-sync.search-settings.v1"}"#,
            #"{"accounts":[{"bodyIndex":false,"logicalMailboxID":""# + logical + #"","override":"auto","rebuilding":false}],"bodyIndex":false,"kind":"node-sync.search-settings.v1"}"#,
            #"{"accounts":[{"bodyIndex":false,"logicalMailboxID":""# + logical + #"","override":"inherit"}],"bodyIndex":false,"kind":"node-sync.search-settings.v1"}"#,
            #"{"accounts":[{"bodyIndex":false,"logicalMailboxID":""# + logical + #"","override":"inherit","rebuilding":false},{"bodyIndex":false,"logicalMailboxID":""# + logical + #"","override":"inherit","rebuilding":false}],"bodyIndex":false,"kind":"node-sync.search-settings.v1"}"#,
        ] {
            XCTAssertThrowsError(try NodeSyncPlatformCodec.decodeSearchSettings(json(wire)), wire)
        }
        // The update the app writes is strict.
        XCTAssertThrowsError(try NodeSyncPlatformCodec.decodeSearchSettingsUpdate(json(#"{"accounts":[],"bodyIndex":true,"extra":true,"kind":"node-sync.search-settings-update.v1"}"#)))
    }

    func testAccountListKeepsEveryAccountWhenOneHasAnUnknownState() throws {
        let ada = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 7, count: 32)))
        let grace = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 8, count: 32)))
        let inbox = try NodeSyncDiscoveredMailbox(displayName: "Inbox", logicalMailboxID: grace, mailboxHandle: "handle-1", role: "inbox", authorityEpoch: "2")
        let result = try NodeSyncMailAccountsResult(accounts: [
            NodeSyncMailAccount(assignments: [], logicalMailboxID: ada, primary: true, providerIdentity: "ada@example.test", providerKind: "gmail", state: .ready),
            NodeSyncMailAccount(assignments: [inbox], logicalMailboxID: grace, primary: false, providerIdentity: "grace@example.test", providerKind: "generic", state: .degraded),
        ], primaryState: .available)
        let wire = String(decoding: try NodeSyncMailModeCodec.encodeMailAccountsResult(result), as: UTF8.self)
            .replacingOccurrences(of: #""state":"degraded""#, with: #""state":"importing","stateDetail":{"code":"provider_rate_limited"}"#)
            .replacingOccurrences(of: #""role":"inbox""#, with: #""role":"inbox","unreadCount":"3""#)
        let read = try NodeSyncMailModeCodec.decodeMailAccountsResult(json(wire))
        XCTAssertEqual(read.accounts.map(\.providerIdentity), ["ada@example.test", "grace@example.test"])
        XCTAssertEqual(read.accounts.map(\.state), [.ready, .unknown])
        XCTAssertEqual(read.accounts[1].assignments, [inbox])
        XCTAssertThrowsError(try NodeSyncMailModeCodec.encodeMailAccountsResult(read), "the app never writes a state it made up")
        // A null for a member this reader knows is still not the canonical omission.
        let nullEpoch = wire.replacingOccurrences(of: #""authorityEpoch":"2""#, with: #""authorityEpoch":null"#)
        XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMailAccountsResult(json(nullEpoch)))
    }

    func testReaderVectorsPinTheIntendedAnswers() throws {
        let vectors = try ReaderVectors.load()
        XCTAssertFalse(vectors.isEmpty)
        for vector in vectors {
            // The strict answer: an accepted vector round-trips to its exact bytes; a rejected
            // one doesn't, even where the reader reads it.
            let strict = (try? Self.roundTrip(vector.family, json(vector.wire))) == json(vector.wire)
            switch vector.expect {
            case "accept": XCTAssertTrue(strict, "\(vector.name): the strict codec rejected it")
            case "reject": XCTAssertFalse(strict, "\(vector.name): the strict codec accepted it")
            default: XCTFail("\(vector.name): unknown expectation \(vector.expect)")
            }
            let read = Result { try Self.decode(vector.family, json(vector.wire)) }
            switch (vector.reader, read) {
            case ("accept", .failure(let error)): XCTFail("\(vector.name): the reader rejected it: \(error)")
            case ("reject", .success): XCTFail("\(vector.name): the reader accepted it")
            case ("accept", .success), ("reject", .failure): break
            default: XCTFail("\(vector.name): unknown reader expectation \(vector.reader)")
            }
        }
    }

    // MARK: - The client

    func testClientMapsAnUnknownProblemByItsStatusCode() async throws {
        let unknown = json(#"{"category":"rate_limited","detail":"slow down","kind":"node-sync.problem.v1"}"#)
        for (status, expected) in [(429, NodeSyncClientError.problem(.unknown)), (503, .problem(.unavailable)), (409, .conflict), (401, .problem(.unauthorized))] {
            let sender = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: status, url: url, headers: [:], body: unknown)])
            do {
                _ = try await NodeSyncClient(sender: sender, maximumAttempts: 1).status()
                XCTFail("\(status) is a failure")
            } catch let error as NodeSyncClientError {
                XCTAssertEqual(error, expected, "\(status)")
            }
        }
        // A known category with detail keeps its meaning.
        let detailed = json(#"{"category":"invalid_request","detail":{"code":"resource_limit"},"kind":"node-sync.problem.v1"}"#)
        let sender = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 400, url: url, headers: [:], body: detailed)])
        do {
            _ = try await NodeSyncClient(sender: sender, maximumAttempts: 1).status()
            XCTFail("400 is a failure")
        } catch let error as NodeSyncClientError {
            XCTAssertEqual(error, .problem(.invalidRequest))
        }
    }

    func testClientKeepsTheReasonAProblemGives() async throws {
        let dns = json(#"{"category":"unavailable","kind":"node-sync.problem.v1","reason":"provider_dns"}"#)
        let newer = json(#"{"category":"rate_limited","kind":"node-sync.problem.v1","reason":"provider_rate_limited"}"#)
        let odd = json(#"{"category":"unavailable","kind":"node-sync.problem.v1","reason":"provider_on_fire"}"#)
        for (status, body, expected) in [
            (503, dns, NodeSyncClientError.problem(.unavailable, reason: .providerDNS)),
            (429, newer, .problem(.unknown, reason: .providerRateLimited)),
            (503, newer, .problem(.unavailable, reason: .providerRateLimited)),
            (503, odd, .problem(.unavailable, reason: .unknown)),
        ] {
            let sender = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: status, url: url, headers: [:], body: body)])
            do {
                _ = try await NodeSyncClient(sender: sender, maximumAttempts: 1).status()
                XCTFail("\(status) is a failure")
            } catch let error as NodeSyncClientError {
                XCTAssertEqual(error, expected, "\(status)")
            }
        }
        // A reason never changes what the category means for retrying.
        let retried = RecordingNodeSessionSender(responses: [
            NodeHTTPResponse(statusCode: 503, url: url, headers: [:], body: dns),
            NodeHTTPResponse(statusCode: 503, url: url, headers: [:], body: dns),
        ])
        do {
            _ = try await NodeSyncClient(sender: retried, maximumAttempts: 2).status()
            XCTFail("both attempts fail")
        } catch let error as NodeSyncClientError {
            XCTAssertEqual(error, .problem(.unavailable, reason: .providerDNS))
        }
        let attempts = await retried.requests().count
        XCTAssertEqual(attempts, 2)
    }

    func testClientReadsANewerNodesAccountListAndReceipt() async throws {
        let wire = #"{"accounts":[{"assignments":[],"logicalMailboxID":"BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc","primary":true,"providerIdentity":"ada@example.test","providerKind":"gmail","state":"paused"}],"kind":"node-sync.mail-accounts-result.v1","primaryState":"available","syncedAt":"2026-10-18T10:00:00Z"}"#
        let sender = RecordingNodeSessionSender(responses: [NodeHTTPResponse(statusCode: 200, url: url, headers: [:], body: json(wire))])
        let accounts = try await NodeSyncClient(sender: sender).mailAccounts()
        XCTAssertEqual(accounts.accounts.map(\.state), [.unknown])
    }

    // MARK: - Strict families

    func testSignedReplayedAndStoredFamiliesStayStrict() throws {
        let mutation = try vectorRoot("mutation-v2.json")
        let human = try XCTUnwrap((mutation["cases"] as? [[String: Any]])?.first { $0["id"] as? String == "operation-v2-transcript-human" })
        let operation = Data(try XCTUnwrap((human["input"] as? [String: Any])?["operation"] as? String).utf8)
        XCTAssertNoThrow(try NodeSyncCodec.decodeOperation(operation))
        XCTAssertThrowsError(try NodeSyncCodec.decodeOperation(adding(#""zz":true"#, to: operation)), "a signed operation is byte-exact")
        let request = try NodeSyncCodec.encodeMutationRequest(NodeSyncMutationRequest(canonicalOperation: operation))
        XCTAssertThrowsError(try NodeSyncCodec.decodeMutationRequest(adding(#""zz":true"#, to: request)))
        let families = try XCTUnwrap(vectorRoot("protocol-v1.json")["families"] as? [String: String])
        for (name, decode) in [
            ("deltaPage", { (data: Data) in _ = try NodeSyncCodec.decodeDeltaPage(data) }),
            ("snapshotPage", { _ = try NodeSyncCodec.decodeSnapshotPage($0) }),
            ("messageResult", { _ = try NodeSyncCodec.decodeMessageResult($0) }),
            ("mailboxAssignmentsResult", { _ = try NodeSyncCodec.decodeMailboxAssignmentsResult($0) }),
            ("snapshotRequest", { _ = try NodeSyncCodec.decodeSnapshotRequest($0) }),
        ] {
            let wire = Data(try XCTUnwrap(families[name]).utf8)
            XCTAssertNoThrow(try decode(wire), name)
            XCTAssertThrowsError(try decode(adding(#""zz":true"#, to: wire)), "\(name) stays strict")
        }
        let page = try NodeSyncMailModeCodec.encodeMailDeltaPage(NodeSyncMailDeltaPage(changes: [], nextCursor: "tail", revision: "1", waitingAccounts: []))
        XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMailDeltaPage(adding(#""zz":true"#, to: page)))
    }

    // MARK: - Helpers

    private static func decode(_ family: String, _ data: Data) throws {
        switch family {
        case "problem": _ = try NodeSyncCodec.decodeProblem(data)
        case "mutationResult": _ = try NodeSyncCodec.decodeMutationResult(data)
        case "statusResult": _ = try NodeSyncCodec.decodeStatusResult(data)
        case "deltaPage": _ = try NodeSyncCodec.decodeDeltaPage(data)
        case "messageResult": _ = try NodeSyncCodec.decodeMessageResult(data)
        default: throw NodeSyncError.invalidValue
        }
    }

    /// What the strict codec writes back for what was read; the families without an encoder
    /// here fall back to "rejected".
    private static func roundTrip(_ family: String, _ data: Data) throws -> Data {
        switch family {
        case "problem": return try NodeSyncCodec.encodeProblem(NodeSyncCodec.decodeProblem(data))
        case "deltaPage": return try NodeSyncCodec.encodeDeltaPage(NodeSyncCodec.decodeDeltaPage(data))
        case "statusResult": return try NodeSyncCodec.encodeStatusResult(NodeSyncCodec.decodeStatusResult(data))
        case "messageResult": return try NodeSyncCodec.encodeMessageResult(NodeSyncCodec.decodeMessageResult(data))
        default: throw NodeSyncError.invalidValue
        }
    }

    private func json(_ text: String) -> Data { Data(text.utf8) }

    /// Adds a member that sorts last, keeping the bytes otherwise canonical.
    private func adding(_ member: String, to data: Data) -> Data {
        var text = String(decoding: data, as: UTF8.self)
        text.removeLast()
        return Data((text + "," + member + "}").utf8)
    }
}

private struct ReaderVectors {
    /// `reader` defaults to the strict answer when a vector doesn't give its own.
    struct Vector { let name, family, expect, reader, wire: String }

    static func load() throws -> [Vector] {
        let raw = try XCTUnwrap(vectorRoot("protocol-v1.json")["readerVectors"] as? [[String: String]])
        return try raw.map {
            let expect = try XCTUnwrap($0["expect"])
            return Vector(name: try XCTUnwrap($0["name"]), family: try XCTUnwrap($0["family"]), expect: expect,
                          reader: $0["reader"] ?? expect, wire: try XCTUnwrap($0["wire"]))
        }
    }
}

private func vectorRoot(_ name: String) throws -> [String: Any] {
    let path = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("Protocol/node-sync-v1/fixtures/").appendingPathComponent(name)
    return try XCTUnwrap(try JSONSerialization.jsonObject(with: Data(contentsOf: path)) as? [String: Any])
}

private func base64URL(_ value: String) -> Data? {
    let padded = value.replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        + String(repeating: "=", count: (4 - value.count % 4) % 4)
    return Data(base64Encoded: padded)
}
