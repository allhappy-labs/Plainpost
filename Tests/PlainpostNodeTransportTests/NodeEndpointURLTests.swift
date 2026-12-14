import Foundation
@testable import PlainpostNodeTransport
import XCTest

final class NodeEndpointURLTests: XCTestCase {
    private struct OriginVectors: Decodable {
        struct Accepted: Decodable {
            let input: String
            let canonical: String
        }

        let accept: [Accepted]
        let reject: [String]
    }

    /// The vector file Go, Swift and the provisioning script share.
    private static let vectorURL = URL(fileURLWithPath: #filePath)
        .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
        .appendingPathComponent("Protocol/node-sync-v1/fixtures/origin-v1.json")

    func testOriginVectors() throws {
        XCTAssertTrue(FileManager.default.fileExists(atPath: Self.vectorURL.path), Self.vectorURL.path)
        let vectors = try JSONDecoder().decode(OriginVectors.self, from: Data(contentsOf: Self.vectorURL))
        XCTAssertFalse(vectors.accept.isEmpty)
        XCTAssertFalse(vectors.reject.isEmpty)
        for vector in vectors.accept {
            XCTAssertEqual(try NodeEndpointURL(vector.input).url.absoluteString, vector.canonical, vector.input)
        }
        for input in vectors.reject {
            XCTAssertThrowsError(try NodeEndpointURL(input), input)
        }
    }
}
