import Foundation
import PlainpostAccountProtocol
import PlainpostNodeTransport
import XCTest

final class NodeSyncPlatformCodecTests: XCTestCase {
    static func platformVectors() throws -> [[String: String]] {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        let data = try Data(contentsOf: root.appendingPathComponent("Protocol/node-sync-v1/fixtures/platform-v1.json"))
        let object = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        XCTAssertEqual(object["kind"] as? String, "node-sync-v1.platform-vectors")
        return try XCTUnwrap(object["vectors"] as? [[String: String]])
    }

    /// Strict decode then re-encode per fixture family. Plans 2 and 3 add families.
    static let codecs: [String: @Sendable (Data) throws -> Data] = [
        "capabilities": { try NodeSyncPlatformCodec.encodeCapabilities(try NodeSyncPlatformCodec.decodeCapabilities($0)) },
        "userRecordChangesRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeUserRecordChangesRequest(data)
            return try NodeSyncPlatformCodec.encodeUserRecordChangesRequest(since: value.since, limit: value.limit, scope: value.scope)
        },
        "userRecordChangesResult": { try NodeSyncPlatformCodec.encodeUserRecordChanges(try NodeSyncPlatformCodec.decodeUserRecordChanges($0)) },
        "userRecordPutRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeUserRecordPutRequest(data)
            return try NodeSyncPlatformCodec.encodeUserRecordPutRequest(operationID: value.operationID, payload: value.payload,
                                                                        expectedRevision: value.expectedRevision, scope: value.scope)
        },
        "userRecordDeleteRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeUserRecordDeleteRequest(data)
            return try NodeSyncPlatformCodec.encodeUserRecordDeleteRequest(operationID: value.operationID, expectedRevision: value.expectedRevision, scope: value.scope)
        },
        "userRecordResult": { try NodeSyncPlatformCodec.encodeUserRecordResult(try NodeSyncPlatformCodec.decodeUserRecordResult($0)) },
        "userRecordConflict": { try NodeSyncPlatformCodec.encodeUserRecordConflict(try NodeSyncPlatformCodec.decodeUserRecordConflict($0)) },
        "scheduledJobsReadRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeScheduledJobsReadRequest(data)
            return try NodeSyncPlatformCodec.encodeScheduledJobsReadRequest(jobKind: value.jobKind, logicalMailboxID: value.logicalMailboxID)
        },
        "scheduledJobsResult": { try NodeSyncPlatformCodec.encodeScheduledJobs(try NodeSyncPlatformCodec.decodeScheduledJobs($0)) },
        "bulkMailJobReadRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeBulkMailJobReadRequest(data)
            return try NodeSyncPlatformCodec.encodeBulkMailJobReadRequest(jobID: value.jobID, logicalMailboxID: value.logicalMailboxID)
        },
        "bulkMailJobResult": { try NodeSyncPlatformCodec.encodeBulkMailJob(try NodeSyncPlatformCodec.decodeBulkMailJob($0)) },
        "heldDraftReadRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeHeldDraftReadRequest(data)
            return try NodeSyncPlatformCodec.encodeHeldDraftReadRequest(draftID: value.draftID, logicalMailboxID: value.logicalMailboxID)
        },
        "heldDraft": { try NodeSyncPlatformCodec.encodeHeldDraftHead(try NodeSyncPlatformCodec.decodeHeldDraftHead($0)) },
        "heldDraftChunkRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeHeldDraftChunkRequest(data)
            return try NodeSyncPlatformCodec.encodeHeldDraftChunkRequest(draftID: value.draftID, logicalMailboxID: value.logicalMailboxID,
                                                                         revision: value.revision, offset: value.offset)
        },
        "heldDraftChunk": { data in
            let value = try NodeSyncPlatformCodec.decodeHeldDraftChunk(data)
            return try NodeSyncPlatformCodec.encodeHeldDraftChunk(offset: value.offset, chunk: value.chunk)
        },
        "draftUploadReadRequest": { data in
            let value = try NodeSyncPlatformCodec.decodeDraftUploadReadRequest(data)
            return try NodeSyncPlatformCodec.encodeDraftUploadReadRequest(digest: value.digest, totalBytes: value.totalBytes)
        },
        "draftUploadChunk": { data in
            let value = try NodeSyncPlatformCodec.decodeDraftUploadChunk(data)
            return try NodeSyncPlatformCodec.encodeDraftUploadChunk(digest: value.digest, totalBytes: value.totalBytes,
                                                                    offset: value.offset, chunk: value.chunk)
        },
        "draftUpload": { try NodeSyncPlatformCodec.encodeDraftUploadStatus(try NodeSyncPlatformCodec.decodeDraftUploadStatus($0)) },
        "mailUnreadCounts": { try NodeSyncPlatformCodec.encodeMailUnreadCounts(try NodeSyncPlatformCodec.decodeMailUnreadCounts($0)) },
        "searchSettings": { try NodeSyncPlatformCodec.encodeSearchSettings(try NodeSyncPlatformCodec.decodeSearchSettings($0)) },
        "searchSettingsUpdate": { try NodeSyncPlatformCodec.encodeSearchSettingsUpdate(try NodeSyncPlatformCodec.decodeSearchSettingsUpdate($0)) },
        "deviceActivity": { try NodeSyncPlatformCodec.encodeDeviceActivity(try NodeSyncPlatformCodec.decodeDeviceActivity($0)) },
    ]

    /// The families the app reads forward-compatibly, by their relaxed decoder.
    static let readers: [String: @Sendable (Data) throws -> Void] = [
        "capabilities": { _ = try NodeSyncPlatformCodec.decodeCapabilities($0) },
        "searchSettings": { _ = try NodeSyncPlatformCodec.decodeSearchSettings($0) },
        "deviceActivity": { _ = try NodeSyncPlatformCodec.decodeDeviceActivity($0) },
    ]

    func testPlatformVectorsMatchTheGoCodec() throws {
        for vector in try Self.platformVectors() {
            let family = try XCTUnwrap(vector["family"]), json = Data(try XCTUnwrap(vector["json"]).utf8)
            let codec = try XCTUnwrap(Self.codecs[family], "unknown family \(family)")
            // The app reads the capability list, the search settings and the device activity forward-compatibly:
            // a member a newer Node adds is set aside where the strict (Node) codec rejects it.
            if let reader = vector["reader"] {
                XCTAssertEqual(reader, "valid", family)
                let read = try XCTUnwrap(Self.readers[family], "only the capability list, the search settings and the device activity are read forward-compatibly")
                XCTAssertNoThrow(try read(json), String(decoding: json, as: UTF8.self))
                continue
            }
            switch vector["expect"] {
            case "valid": XCTAssertEqual(try codec(json), json, family)
            case "invalid": XCTAssertThrowsError(try codec(json), "\(family) accepted \(String(decoding: json, as: UTF8.self))")
            default: XCTFail("bad expect")
            }
        }
    }

    func testSearchSettingsVectorsMatchTheGoCodec() throws {
        let vectors = try Self.platformVectors()
        func vector(_ family: String, _ needle: String) throws -> Data {
            Data(try XCTUnwrap(vectors.first { $0["family"] == family && $0["expect"] == "valid" && $0["json"]!.contains(needle) }?["json"]).utf8)
        }
        let first = try XCTUnwrap(LogicalMailboxID(rawValue: Data(0..<32)))
        let second = try XCTUnwrap(LogicalMailboxID(rawValue: Data(repeating: 9, count: 32)))
        let settings = try vector("searchSettings", #""override":"on","rebuilding":true"#)
        let read = try NodeSyncPlatformCodec.decodeSearchSettings(settings)
        XCTAssertEqual(read, try NodeSyncSearchSettings(bodyIndex: false, accounts: [
            NodeSyncSearchAccountState(logicalMailboxID: first, override: .inherit, bodyIndex: false, rebuilding: false),
            NodeSyncSearchAccountState(logicalMailboxID: second, override: .on, bodyIndex: true, rebuilding: true),
        ]))
        XCTAssertEqual(try NodeSyncPlatformCodec.encodeSearchSettings(read), settings)
        let update = try NodeSyncSearchSettingsUpdate(bodyIndex: false, accounts: [NodeSyncSearchAccountOverride(logicalMailboxID: first, override: .on)])
        XCTAssertEqual(try NodeSyncPlatformCodec.encodeSearchSettingsUpdate(update), try vector("searchSettingsUpdate", #""override":"on""#))
        // An update names each mail account once, in ID byte order.
        XCTAssertThrowsError(try NodeSyncSearchSettingsUpdate(bodyIndex: true, accounts: [
            NodeSyncSearchAccountOverride(logicalMailboxID: second, override: .on), NodeSyncSearchAccountOverride(logicalMailboxID: first, override: .off),
        ]))
        XCTAssertThrowsError(try NodeSyncSearchSettingsUpdate(bodyIndex: true, accounts: [
            NodeSyncSearchAccountOverride(logicalMailboxID: first, override: .on), NodeSyncSearchAccountOverride(logicalMailboxID: first, override: .off),
        ]))
    }

    func testDeviceActivityVectorsReadAsDevicesAndDays() throws {
        let vectors = try Self.platformVectors()
        let two = try XCTUnwrap(vectors.first { $0["family"] == "deviceActivity" && $0["expect"] == "valid" && $0["json"]!.contains("2026-10-20") }?["json"])
        let read = try NodeSyncPlatformCodec.decodeDeviceActivity(Data(two.utf8))
        XCTAssertEqual(read.devices, [
            NodeSyncDeviceActivity.Device(deviceID: "11111111-1111-4111-8111-111111111111", lastSeenDay: "2026-10-20"),
            NodeSyncDeviceActivity.Device(deviceID: "33333333-3333-4333-8333-333333333333", lastSeenDay: "2026-11-12"),
        ])
        XCTAssertEqual(try NodeSyncPlatformCodec.encodeDeviceActivity(read), Data(two.utf8))
        // A newer Node's extra members are set aside; what this reader knows stays strict.
        let newer = try XCTUnwrap(vectors.first { $0["family"] == "deviceActivity" && $0["reader"] == "valid" }?["json"])
        XCTAssertEqual(try NodeSyncPlatformCodec.decodeDeviceActivity(Data(newer.utf8)).devices.map(\.lastSeenDay), ["2026-11-12"])
        XCTAssertThrowsError(try NodeSyncDeviceActivity(devices: [.init(deviceID: "33333333-3333-4333-8333-333333333333", lastSeenDay: "2026-11-12"),
                                                                  .init(deviceID: "11111111-1111-4111-8111-111111111111", lastSeenDay: "2026-11-12")]))
        XCTAssertEqual(NodeSyncCapabilities.deviceActivity, "device_activity.v1")
        XCTAssertEqual(NodeSyncPlatformCodec.deviceActivityPath, "/v1/devices/activity")
    }

    func testSearchSettingsCallsUseTheirRoutesAndBodies() async throws {
        let first = try XCTUnwrap(LogicalMailboxID(rawValue: Data(0..<32)))
        let answer = #"{"accounts":[{"bodyIndex":true,"logicalMailboxID":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8","override":"on","rebuilding":true}],"bodyIndex":false,"kind":"node-sync.search-settings.v1"}"#
        let sender = PlatformCapturingSender(responses: [Data(answer.utf8), Data(answer.utf8)])
        let client = NodeSyncClient(sender: sender)
        let read = try await client.searchSettings()
        XCTAssertEqual(read.accounts.map(\.override), [.on])
        let updated = try await client.updateSearchSettings(try NodeSyncSearchSettingsUpdate(bodyIndex: false, accounts: [NodeSyncSearchAccountOverride(logicalMailboxID: first, override: .on)]))
        XCTAssertEqual(updated, read)
        let requests = await sender.requests
        XCTAssertEqual(requests.map(\.method), ["GET", "PUT"])
        XCTAssertEqual(requests.map(\.path), ["/v1/search/settings", "/v1/search/settings"])
        XCTAssertEqual(requests[0].body, Data())
        XCTAssertEqual(String(decoding: requests[1].body, as: UTF8.self), #"{"accounts":[{"logicalMailboxID":"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8","override":"on"}],"bodyIndex":false,"kind":"node-sync.search-settings-update.v1"}"#)
        XCTAssertEqual(NodeSyncCapabilities.searchSettings, "search_settings.v1")
    }

    func testAppScheduledJobOperationRoundTripsAndRejectsMailWrites() throws {
        let logical = try NodeSyncCodec.decodeLogicalMailboxID("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
        let request = try NodeAppScheduledJobOperationRequest(idempotencyKey: "op-1", logicalMailboxID: logical, variant: .scheduleJob(jobID: "job-1", jobKind: "follow_up", dueAt: "2026-10-19T09:00:00Z", payload: Data(#"{"t":1}"#.utf8)))
        let decoded = try NodeSyncPlatformCodec.decodeAppScheduledJobOperation(try NodeSyncPlatformCodec.encodeAppScheduledJobOperation(request))
        XCTAssertEqual(decoded, request)
        XCTAssertThrowsError(try NodeAppScheduledJobOperationRequest(idempotencyKey: "op-2", logicalMailboxID: logical, variant: .archive(messageIDs: ["m"])))
    }

    func testDotOnlyJobIDsAreRefusedEverywhere() throws {
        let logical = try NodeSyncCodec.decodeLogicalMailboxID("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8")
        for jobID in [".", ".."] {
            XCTAssertThrowsError(try NodeSyncUnsignedOperation(
                accountID: "00000000-0000-4000-8000-000000000001", authorityEpoch: "1", clientID: "22222222-2222-4222-8222-222222222222",
                idempotencyKey: "k", issuedAt: "2026-10-19T09:00:00Z", logicalMailboxID: logical,
                nodeID: "33333333-3333-4333-8333-333333333333", operation: .cancelScheduledJob(jobID: jobID), trustEpoch: "1"), "signed a job ID of \(jobID)")
            let listing = #"{"jobs":[{"dueAt":"2026-10-19T09:00:00Z","jobID":"\#(jobID)","jobKind":"follow_up","payload":"e30","state":"done"}],"kind":"node-sync.scheduled-jobs-result.v1"}"#
            XCTAssertThrowsError(try NodeSyncPlatformCodec.decodeScheduledJobs(Data(listing.utf8)), "listed a job ID of \(jobID)")
        }
        XCTAssertNoThrow(try NodeSyncUnsignedOperation(
            accountID: "00000000-0000-4000-8000-000000000001", authorityEpoch: "1", clientID: "22222222-2222-4222-8222-222222222222",
            idempotencyKey: "k", issuedAt: "2026-10-19T09:00:00Z", logicalMailboxID: logical,
            nodeID: "33333333-3333-4333-8333-333333333333", operation: .cancelScheduledJob(jobID: "a.b"), trustEpoch: "1"))
    }

    /// A core bulk intent's job (#46) carries up to 163840 payload bytes, which a bulk_mail listing returns as they are.
    func testABulkMailListingReadsTheLargerBulkPayload() throws {
        let head = Data(#"{"action":"archive","message_ids":[""#.utf8), tail = Data(#""]}"#.utf8)
        let payload = head + Data(String(repeating: "x", count: 163_840 - head.count - tail.count).utf8) + tail
        XCTAssertNoThrow(try JSONSerialization.jsonObject(with: payload))
        XCTAssertEqual(payload.count, 163_840)
        let job = NodeSyncScheduledJob(jobID: "bk-1", jobKind: "bulk_mail", dueAt: "2026-10-19T09:00:00Z", payload: payload, state: "running",
                                       lateBySeconds: nil, lastError: nil)
        let listing = try NodeSyncPlatformCodec.encodeScheduledJobs([job])
        XCTAssertEqual(try NodeSyncPlatformCodec.decodeScheduledJobs(listing), [job])
    }

    func testABulkMailJobNamesEachMessageOnce() throws {
        let done = NodeSyncBulkMailJob.Message(messageID: "m1", outcome: .done)
        XCTAssertNoThrow(try NodeSyncBulkMailJob(jobID: "bk-1", state: .done, messages: [done, .init(messageID: "m2", outcome: .skipped)]))
        XCTAssertThrowsError(try NodeSyncBulkMailJob(jobID: "bk-1", state: .done, messages: [done, done]))
        XCTAssertThrowsError(try NodeSyncBulkMailJob(jobID: "..", state: .done, messages: []))
        XCTAssertThrowsError(try NodeSyncBulkMailJob(jobID: "bk-1", state: .running, messages: [.init(messageID: "", outcome: .queued)]))
        XCTAssertEqual(NodeSyncBulkMailJob.State.allCases.map(\.rawValue), ["scheduled", "running", "done", "failed", "cancelled"])
        XCTAssertEqual(NodeSyncBulkMailJob.Outcome.allCases.map(\.rawValue), ["queued", "done", "failed", "skipped"])
        XCTAssertEqual(NodeSyncPlatformCodec.bulkMailJobReadPath, "/v1/bulk-mail-jobs/read")
    }

    func testCapabilitiesRejectUnsortedLists() {
        XCTAssertThrowsError(try NodeSyncCapabilities(features: ["user_records.v1", "rules.v1"]))
        XCTAssertNoThrow(try NodeSyncCapabilities(features: []))
    }

    func testUserRecordGuardsRejectUnsafeValues() throws {
        XCTAssertFalse(NodeSyncPlatformCodec.validRecordIdentifier("."))
        XCTAssertFalse(NodeSyncPlatformCodec.validRecordIdentifier(".."))
        XCTAssertTrue(NodeSyncPlatformCodec.validRecordIdentifier("a.b"))
        XCTAssertThrowsError(try NodeSyncUserRecord(kind: "mail_rule.v1", recordID: "r", revision: UInt64(Int64.max) + 1, payload: Data("{}".utf8), deleted: false))
        XCTAssertNoThrow(try NodeSyncUserRecord(kind: "mail_rule.v1", recordID: "r", revision: UInt64(Int64.max), payload: Data("{}".utf8), deleted: false))
        let huge = #"{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"9223372036854775808"}"#
        XCTAssertThrowsError(try NodeSyncPlatformCodec.decodeUserRecordChanges(Data(huge.utf8)))
        let tooSmall = #"{"kind":"node-sync.user-record-put-request.v1","operationID":"op","payload":"YQ"}"#
        XCTAssertThrowsError(try NodeSyncPlatformCodec.decodeUserRecordPutRequest(Data(tooSmall.utf8)), "one byte is not a JSON object")
    }

    /// user_records_cas.v1's members: omitted when nil, so the defaults write today's bytes; a scope or an
    /// expected revision the schema doesn't allow is never written; a conflict names the stored record or none.
    func testUserRecordScopeExpectedRevisionAndConflict() throws {
        XCTAssertEqual(String(decoding: try NodeSyncPlatformCodec.encodeUserRecordPutRequest(operationID: "op-1", payload: Data("{}".utf8)), as: UTF8.self),
                       #"{"kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30"}"#)
        XCTAssertEqual(String(decoding: try NodeSyncPlatformCodec.encodeUserRecordPutRequest(operationID: "op-1", payload: Data("{}".utf8), expectedRevision: 7, scope: "tenant"), as: UTF8.self),
                       #"{"expectedRevision":"7","kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30","scope":"tenant"}"#)
        XCTAssertEqual(String(decoding: try NodeSyncPlatformCodec.encodeUserRecordDeleteRequest(operationID: "op-2", expectedRevision: 0), as: UTF8.self),
                       #"{"expectedRevision":"0","kind":"node-sync.user-record-delete-request.v1","operationID":"op-2"}"#)
        XCTAssertEqual(String(decoding: try NodeSyncPlatformCodec.encodeUserRecordChangesRequest(since: 0, limit: 5, scope: "tenant"), as: UTF8.self),
                       #"{"kind":"node-sync.user-record-changes-request.v1","limit":5,"scope":"tenant","since":"0"}"#)
        XCTAssertThrowsError(try NodeSyncPlatformCodec.encodeUserRecordPutRequest(operationID: "op-1", payload: Data("{}".utf8), scope: "team"))
        XCTAssertThrowsError(try NodeSyncPlatformCodec.encodeUserRecordDeleteRequest(operationID: "op-1", expectedRevision: UInt64(Int64.max) + 1))
        XCTAssertThrowsError(try NodeSyncPlatformCodec.encodeUserRecordChangesRequest(since: 0, limit: 5, scope: "team"))
        let stored = try NodeSyncUserRecord(kind: "template.v1", recordID: "t", revision: 8, payload: Data(#"{"v":2}"#.utf8), deleted: false)
        let conflict = try NodeSyncPlatformCodec.encodeUserRecordConflict(NodeSyncUserRecordConflict(current: stored))
        XCTAssertEqual(try NodeSyncPlatformCodec.decodeUserRecordConflict(conflict).current, stored)
        let none = try NodeSyncPlatformCodec.encodeUserRecordConflict(NodeSyncUserRecordConflict(current: nil))
        XCTAssertEqual(String(decoding: none, as: UTF8.self), #"{"kind":"node-sync.user-record-conflict.v1"}"#)
        XCTAssertNil(try NodeSyncPlatformCodec.decodeUserRecordConflict(none).current)
    }

    func testUserRecordCallsUseTheirRoutesAndBodies() async throws {
        let sender = CapturingNodeSender(responses: [
            Data(#"{"deleted":false,"kind":"node-sync.user-record-result.v1","recordID":"rule-1","recordKind":"mail_rule.v1","revision":"4"}"#.utf8),
            Data(#"{"kind":"node-sync.user-record-changes-result.v1","more":false,"records":[],"revision":"4"}"#.utf8),
        ])
        let client = NodeSyncClient(sender: sender)
        let put = try await client.putUserRecord(kind: "mail_rule.v1", recordID: "rule-1", operationID: "op-1", payload: Data("{}".utf8))
        XCTAssertEqual(put.revision, 4)
        let changes = try await client.userRecordChanges(since: 0)
        XCTAssertEqual(changes.revision, 4)
        let requests = await sender.requests
        XCTAssertEqual(requests.map(\.method), ["PUT", "POST"])
        XCTAssertEqual(requests.map(\.path), ["/v1/user-records/mail_rule.v1/rule-1", "/v1/user-records/changes"])
        XCTAssertEqual(String(decoding: requests[0].body, as: UTF8.self), #"{"kind":"node-sync.user-record-put-request.v1","operationID":"op-1","payload":"e30"}"#)
        await XCTAssertThrowsErrorAsync(try await client.putUserRecord(kind: "mail_rule.v1", recordID: "a/b", operationID: "op", payload: Data("{}".utf8)))
    }
}

private actor CapturingNodeSender: NodeSessionRequestSending {
    struct Request { let method: String; let path: String; let body: Data }
    private(set) var requests: [Request] = []
    private var responses: [Data]
    init(responses: [Data]) { self.responses = responses }
    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        requests.append(Request(method: method, path: path, body: body))
        return NodeHTTPResponse(statusCode: 200, url: URL(string: "https://node.example" + path)!, headers: [:], body: responses.removeFirst())
    }
}

private func XCTAssertThrowsErrorAsync(_ expression: @autoclosure () async throws -> some Any, file: StaticString = #filePath, line: UInt = #line) async {
    do { _ = try await expression(); XCTFail("did not throw", file: file, line: line) } catch {}
}

private actor PlatformCapturingSender: NodeSessionRequestSending {
    struct Request { let method: String; let path: String; let body: Data }
    private(set) var requests: [Request] = []
    private var responses: [Data]
    init(responses: [Data]) { self.responses = responses }
    func send(method: String, path: String, body: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        requests.append(Request(method: method, path: path, body: body))
        return NodeHTTPResponse(statusCode: 200, url: URL(string: "https://node.example" + path)!, headers: [:], body: responses.removeFirst())
    }
}
