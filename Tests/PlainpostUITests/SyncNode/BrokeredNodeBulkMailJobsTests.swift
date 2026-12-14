import Foundation
@testable import PlainpostAccountProtocol
import PlainpostCore
@testable import PlainpostNodeTransport
@testable import PlainpostUI
import XCTest

/// The sweep's listing (`POST /v1/scheduled-jobs/read`) as the core's proxy answers it once the core names
/// `bulk_mail_listing_summary.v1` (#46): a bulk_mail job comes as its size and digest, and the coordinator still gets
/// every job's ID and state.
final class BrokeredNodeBulkMailJobsTests: XCTestCase {
    private let account = AccountID("node-account")
    private let logical = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"

    func testAListingOfSummariesAndPayloadsKeepsEveryJobsIDAndState() async throws {
        let listing = #"{"jobs":[{"dueAt":"2026-11-20T09:00:00Z","jobID":"bk-intent-1","jobKind":"bulk_mail","payloadBytes":163840,"payloadDigest":"7OMy1ai9W7v7skOX1I0_8k8cW7bpqr7R-SDJN2MANFA","state":"done"},{"dueAt":"2026-11-21T09:00:00Z","jobID":"bk-sweep-1","jobKind":"bulk_mail","payload":"e30","state":"scheduled"}],"kind":"node-sync.scheduled-jobs-result.v1"}"#
        let sender = ListingSender(body: Data(listing.utf8))
        let node = AccountMailSource.direct(account).nodeBacked(nodeID: "30000000-0000-4000-8000-000000000003", logicalMailboxID: logical, providerIdentity: "ada@example.com")
        let jobs = try await BrokeredNodeBulkMailJobs(sources: { [node] }, sender: sender).bulkMailJobs(accountID: account)

        XCTAssertEqual(jobs.map(\.jobID), ["bk-intent-1", "bk-sweep-1"])
        XCTAssertEqual(jobs.map(\.state), ["done", "scheduled"])
        XCTAssertEqual(jobs.map(\.payload), [Data(), Data("{}".utf8)])
        let paths = await sender.paths
        XCTAssertEqual(paths, ["/v1/scheduled-jobs/read"])
    }

    func testASummaryOfAnotherKindMakesTheListingUnreadable() async throws {
        let listing = #"{"jobs":[{"dueAt":"2026-11-20T09:00:00Z","jobID":"bk-1","jobKind":"scheduled_send","payloadBytes":2,"payloadDigest":"LXEWQrcmsEQBYnyp-6wy9chTD7GQPMTbAiWHF5IaSIE","state":"done"}],"kind":"node-sync.scheduled-jobs-result.v1"}"#
        let node = AccountMailSource.direct(account).nodeBacked(nodeID: "30000000-0000-4000-8000-000000000003", logicalMailboxID: logical, providerIdentity: "ada@example.com")
        let reader = BrokeredNodeBulkMailJobs(sources: { [node] }, sender: ListingSender(body: Data(listing.utf8)))
        do { _ = try await reader.bulkMailJobs(accountID: account); XCTFail("an invalid listing was read") } catch let error as NodeSchedulingError {
            XCTAssertEqual(error, .nodeUnreachable)
        }
    }
}

private actor ListingSender: NodeSessionRequestSending {
    private(set) var paths: [String] = []
    let body: Data
    init(body: Data) { self.body = body }

    func send(method: String, path: String, body requestBody: Data, maximumResponseBytes: Int) async throws -> NodeHTTPResponse {
        paths.append(path)
        return NodeHTTPResponse(statusCode: 200, url: URL(string: "plainpost-service-broker:/")!, headers: [:], body: body)
    }
}
