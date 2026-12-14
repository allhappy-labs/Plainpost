import Foundation
import XCTest
@testable import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostNodeTransport

final class NodeAccountStorageTests: XCTestCase {
    func testV3ServerSetupFileIsANodeAccountProfile() throws {
        let document = #"{"capability":"\#(String(repeating: "A", count: 42))Q","capabilityID":"AQEBAQEBAQEBAQEBAQEBAQ","canonicalOrigin":"https://node.example.ts.net:8443","kind":"sync-node.bootstrap-profile.v3","nodeDeviceID":"0f0f0f0f-0000-4000-8000-00000000000a","purpose":"genesis","signingKeyDigest":"\#(String(repeating: "B", count: 42))A"}"# + "\n"
        let profile = try SyncNodeBootstrapProfile.decode(Data(document.utf8))
        XCTAssertEqual(profile.purpose, .genesis)
        XCTAssertEqual(try profile.encodedForStorage(), Data(document.utf8))
        // A v3 file has no Central audience, and v1 and v2 files are no longer read.
        XCTAssertThrowsError(try SyncNodeBootstrapProfile.decode(Data(document.replacingOccurrences(of: #""purpose":"genesis","#, with: #""purpose":"genesis","centralAudience":"plainpost","#).utf8)))
        XCTAssertThrowsError(try SyncNodeBootstrapProfile.decode(Data(document.replacingOccurrences(of: "genesis", with: "enroll").utf8)))
        let v2 = document.replacingOccurrences(of: "bootstrap-profile.v3", with: "bootstrap-profile.v2")
        XCTAssertThrowsError(try SyncNodeBootstrapProfile.decode(Data(v2.utf8)))
    }

    func testJoinedSessionHoldsNoCentralDocumentsAndAnActivatedRecordFailsClosed() throws {
        let joined = try SyncNodeStoredSession.joined()
        let encoder = JSONEncoder(); encoder.outputFormatting = [.sortedKeys]
        let wire = try encoder.encode(joined)
        XCTAssertEqual(String(decoding: wire, as: UTF8.self), #"{"admissionEvidenceWire":"","cleanupCapabilityWire":"","leaseWire":"","nextSequence":1,"origin":"joined","refreshWire":"","resultWire":"","trustCommitWire":""}"#)
        XCTAssertEqual(try JSONDecoder().decode(SyncNodeStoredSession.self, from: wire), joined)
        // A session a Central-enrolled Node activated (no origin) no longer reads.
        let activated = Data(#"{"admissionEvidenceWire":"BQ==","cleanupCapabilityWire":"Bg==","leaseWire":"Aw==","nextSequence":3,"refreshWire":"Ag==","resultWire":"AQ==","trustCommitWire":"BA=="}"#.utf8)
        XCTAssertThrowsError(try JSONDecoder().decode(SyncNodeStoredSession.self, from: activated))
        let joinedWithDocuments = Data(#"{"admissionEvidenceWire":"","cleanupCapabilityWire":"","leaseWire":"","nextSequence":1,"origin":"joined","refreshWire":"","resultWire":"AQ==","trustCommitWire":""}"#.utf8)
        XCTAssertThrowsError(try JSONDecoder().decode(SyncNodeStoredSession.self, from: joinedWithDocuments))
    }

    func testJoinCodeMatchesTheSetupToolsFormat() throws {
        let code = try NodeJoinCode(origin: NodeEndpointURL("https://node.example.ts.net:8443"), nodeID: AccountDeviceID("0f0f0f0f-0000-4000-8000-00000000000a"), nodeSigningKeyDigest: Data(repeating: 0xfb, count: 32), accountID: PlainpostAccountID("0e0e0e0e-0000-4000-8000-000000000001"), offerID: NodeJoinOfferID("0d0d0d0d-0000-4000-8000-000000000002"), secret: Data(repeating: 0xfe, count: 32), expiresAt: Date(timeIntervalSince1970: 1_900_000_000))
        XCTAssertEqual(code.url, "plainpost-join:v1?o=https%3A%2F%2Fnode.example.ts.net%3A8443&n=0f0f0f0f-0000-4000-8000-00000000000a&k=-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_s&a=0e0e0e0e-0000-4000-8000-000000000001&i=0d0d0d0d-0000-4000-8000-000000000002&s=_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v7-_v4&e=1900000000")
        XCTAssertEqual(try NodeJoinCode.parse("  " + code.url + "\n"), code)
        XCTAssertThrowsError(try NodeJoinCode.parse(code.url + "&x=1"))
        XCTAssertThrowsError(try NodeJoinCode.parse(code.url.replacingOccurrences(of: "e=1900000000", with: "e=01900000000")))
    }
}
