import Foundation
import PlainpostNodeTransport
import PlainpostTestSupport
import XCTest

/// node-session-v1's clock-skew-v1 (ENG-4): how the device reads a refused signature against its clock. The Go
/// reader is core/nodeclient/session `TestVectorNodeSessionClockSkew`; `NodeSessionTransport` throws
/// `NodeSessionError.clockSkew` for `.clockSkew` (NodeSessionTransportTests).
final class NodeSessionClockSkewVectorTests: XCTestCase {
    private struct Input: Decodable {
        struct Answer: Decodable { let status: Int; let type: String?; let date: String? }
        let answer: Answer
        let deviceNow: String
    }

    private struct Expect: Decodable, Equatable { let disposition: String }

    func testClockSkewVectors() throws {
        let run = try ProtocolVectors.forEachCase(family: "node-session-v1", file: "clock-skew-v1.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let now = try XCTUnwrap(ISO8601DateFormatter().date(from: input.deviceNow), "deviceNow \(input.deviceNow)")
            // The middleware's fixed two-member document when the answer names its type; no body otherwise.
            let body = try input.answer.type.map { try JSONSerialization.data(withJSONObject: ["type": $0, "status": input.answer.status]) } ?? Data()
            let headers = input.answer.date.map { ["Date": $0] } ?? [:]
            let reading = NodeSessionClockReading.read(statusCode: input.answer.status, body: body, headers: headers, now: now)
            try vector.expectEqual(Expect(disposition: reading.rawValue), try vector.decodeExpect(Expect.self))
        }
        XCTAssertGreaterThan(run.ran, 0)
        XCTAssertEqual(run.skipped, 0, "no clock-skew-v1 case is pending on Swift")
    }

    func testHeaderNameIsCaseInsensitiveAndEveryHTTPDateFormReads() {
        let now = ISO8601DateFormatter().date(from: "2026-11-16T12:00:00Z")!
        for date in ["Mon, 16 Nov 2026 11:50:00 GMT", "Monday, 16-Nov-26 11:50:00 GMT", "Mon Nov 16 11:50:00 2026"] {
            XCTAssertEqual(NodeSessionClockReading.skew(headers: ["date": date], now: now), 600, date)
        }
        XCTAssertNil(NodeSessionClockReading.skew(headers: ["DATE": "Mon, 16 Nov 2026 11:57:00 GMT"], now: now))
    }
}
