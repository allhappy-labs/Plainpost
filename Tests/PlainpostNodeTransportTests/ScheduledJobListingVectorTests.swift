import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostNodeTransport

/// The app's reader of Protocol/scheduled-mail-v1/fixtures/listing-v1.json's "read" cases (#46): a scheduled-jobs
/// listing's bulk_mail summaries (payloadBytes, payloadDigest) and payloads through
/// `NodeSyncPlatformCodec.decodeScheduledJobs`. The Go twins are the core's `TestVectorScheduledJobListingRead`
/// (core/nodeclient/wire) and the Node's `TestVectorScheduledJobListing` (internal/node/clientapi), which also
/// answers the "list" cases.
final class ScheduledJobListingVectorTests: XCTestCase {
    private struct Input: Decodable {
        let op: String
        let json: String?
    }

    private struct Expect: Decodable {
        struct Job: Decodable {
            let jobID: String
            let payloadBytes: Int
            let payloadDigest: String?
        }
        let valid: Bool
        let jobs: [Job]?
    }

    func testVectorScheduledJobListingRead() throws {
        var read = 0
        let run = try ProtocolVectors.forEachCase(family: "scheduled-mail-v1", file: "listing-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            guard input.op == "read" else { return }
            read += 1
            let expect = try vector.decodeExpect(Expect.self)
            let jobs = try? NodeSyncPlatformCodec.decodeScheduledJobs(Data((input.json ?? "").utf8))
            try vector.expectEqual(jobs != nil, expect.valid, "valid")
            guard let jobs else { return }
            let want = expect.jobs ?? []
            try vector.expectEqual(jobs.map(\.jobID), want.map(\.jobID), "jobIDs")
            try vector.expectEqual(jobs.map(\.payloadBytes), want.map(\.payloadBytes), "payloadBytes")
            try vector.expectEqual(jobs.map { $0.payloadDigest.map(NodeSyncCodec.encodeBase64URLForPlatform) }, want.map(\.payloadDigest), "payloadDigest")
            // A job carries its payload or its summary's digest, never both.
            try vector.expectEqual(jobs.map { $0.payload == nil }, want.map { $0.payloadDigest != nil }, "payload listed")
            // What the app read it writes back unchanged.
            try vector.expectEqual(try NodeSyncPlatformCodec.encodeScheduledJobs(jobs), Data((input.json ?? "").utf8), "re-encoded")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 14, skipped: 0, pendingIDs: []))
        XCTAssertEqual(read, 10)
    }
}
