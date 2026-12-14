import Foundation
import XCTest
@testable import PlainpostNodeTransport

/// The trust signals of a Node that orders its account's trust (design §4.3,
/// Protocol/node-sync-v1/mail-mode.md): optional members an older Node never
/// sends, so the live setup reads exactly as before.
final class NodeAccountTrustSignalTests: XCTestCase {
    private let page = #"{"changes":[],"kind":"node-sync.mail-delta-page.v1","nextCursor":"tail","revision":"5","waitingAccounts":[]}"#

    func testDeltaPageReadsTrustHeadChangedOnlyAsTrue() throws {
        let plain = try NodeSyncMailModeCodec.decodeMailDeltaPage(Data(page.utf8))
        XCTAssertFalse(plain.trustHeadChanged)
        XCTAssertEqual(String(decoding: try NodeSyncMailModeCodec.encodeMailDeltaPage(plain), as: UTF8.self), page)

        let signalled = #"{"changes":[],"kind":"node-sync.mail-delta-page.v1","nextCursor":"tail","revision":"5","trustHeadChanged":true,"waitingAccounts":[]}"#
        let decoded = try NodeSyncMailModeCodec.decodeMailDeltaPage(Data(signalled.utf8))
        XCTAssertTrue(decoded.trustHeadChanged)
        XCTAssertEqual(String(decoding: try NodeSyncMailModeCodec.encodeMailDeltaPage(decoded), as: UTF8.self), signalled)

        let falseValue = signalled.replacingOccurrences(of: #""trustHeadChanged":true"#, with: #""trustHeadChanged":false"#)
        XCTAssertThrowsError(try NodeSyncMailModeCodec.decodeMailDeltaPage(Data(falseValue.utf8)))
    }

    func testStatusReadsTheTrustHead() throws {
        let legacy = try NodeSyncCodec.decodeStatusResult(Data(#"{"kind":"node-sync.status-result.v1","revision":"2","state":"ready"}"#.utf8))
        XCTAssertNil(legacy.trustHead)
        let digest = String(repeating: "A", count: 43)
        let wire = #"{"kind":"node-sync.status-result.v1","revision":"2","state":"ready","trustHead":{"commitDigest":"\#(digest)","epoch":"1","revision":"7"}}"#
        let status = try NodeSyncCodec.decodeStatusResult(Data(wire.utf8))
        XCTAssertEqual(status.trustHead, try NodeSyncTrustHead(commitDigest: digest, epoch: "1", revision: "7"))
        let bad = wire.replacingOccurrences(of: #""epoch":"1""#, with: #""epoch":"0""#)
        XCTAssertThrowsError(try NodeSyncCodec.decodeStatusResult(Data(bad.utf8)))
    }
}
