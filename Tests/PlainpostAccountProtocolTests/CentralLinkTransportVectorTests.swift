import Foundation
import PlainpostTestSupport
import XCTest
@testable import PlainpostAccountProtocol

/// Reads the push transport cases of `Protocol/account-v1/fixtures/central-link-v1.json`, written by Go
/// (`linkwire.TestCentralLinkVectors`): the transport names are Go's, and of the `pushToken` cases (the body the
/// apps write) Swift builds exactly the accepted ones and can't build a refused one. The `recipients` cases are the
/// Node's and Central's alone; Go reads them. Runs on macOS and iOS, unlike `CentralLinkVectorTests`.
final class CentralLinkTransportVectorTests: XCTestCase {
    private struct Case: Decodable {
        let id: String
        let doc: String
        let reader: String
        let wire: String
        let expect: String
    }

    private struct Vectors: Decodable {
        struct Transports: Decodable {
            let served: [String]
            let reserved: [String]
        }

        let transports: Transports
        let transportCases: [Case]
    }

    private func vectors() throws -> Vectors {
        try JSONDecoder().decode(Vectors.self, from: Data(contentsOf: ProtocolVectors.url(family: "account-v1", file: "central-link-v1.json")))
    }

    func testTheTransportNamesAreGos() throws {
        let transports = try vectors().transports
        XCTAssertEqual(CentralLinkTransport.allCases.filter(\.isServed).map(\.rawValue), transports.served)
        XCTAssertEqual(CentralLinkTransport.allCases.filter { !$0.isServed }.map(\.rawValue), transports.reserved)
    }

    func testSwiftWritesExactlyTheAcceptedPushTokens() throws {
        let cases = try vectors().transportCases.filter { $0.reader == "pushToken" }
        XCTAssertEqual(Set(cases.map(\.id)).isSuperset(of: ["push-token-transport-apns", "push-token-unknown-transport-refused", "push-token-reserved-transport-refused"]), true)
        for item in cases {
            let wire = Data(item.wire.utf8)
            let built = try? Self.rebuild(wire)
            switch item.expect {
            case "accepted":
                XCTAssertEqual(built, wire, item.id)
                XCTAssertEqual(try Self.route(wire).transport, .apns, item.id)
            case "refused":
                XCTAssertNotEqual(built, wire, "\(item.id): \(item.doc)")
            default:
                XCTFail("\(item.id): expect \(item.expect)")
            }
        }
    }

    func testARouteIsCheckedAsTheNodeChecksIt() throws {
        XCTAssertNoThrow(try CentralLinkPushRoute.apns(token: Data([1]), topic: "com.marynavdovenko.Plainpost", environment: "production"))
        XCTAssertThrowsError(try CentralLinkPushRoute.apns(token: Data(), topic: "t", environment: "sandbox"))
        XCTAssertThrowsError(try CentralLinkPushRoute.apns(token: Data(repeating: 1, count: 129), topic: "t", environment: "sandbox"))
        XCTAssertThrowsError(try CentralLinkPushRoute.apns(token: Data([1]), topic: "a/b", environment: "sandbox"))
        XCTAssertThrowsError(try CentralLinkPushRoute.apns(token: Data([1]), topic: "t", environment: "development"))
        for reserved in ["fcm", "wns", "webpush", ""] {
            XCTAssertThrowsError(try CentralLinkPushRoute(transport: reserved, token: Data([1]), topic: nil, environment: nil), reserved)
        }
    }

    /// The route a case's wire names, from its members as they are.
    private static func route(_ wire: Data) throws -> CentralLinkPushRoute {
        let members = try NodeAccountRawJSON.members(wire)
        func string(_ name: String) throws -> String? { try members[name].map(NodeAccountRawJSON.string) }
        guard let transport = try string("transport"), let token = try string("token") else { throw AccountProtocolError.malformedWire }
        return try CentralLinkPushRoute(transport: transport, token: AccountWireCodec.decodeBase64URL(token), topic: string("topic"), environment: string("environment"))
    }

    /// Swift's `node.push-token.v1` for the case's route, agreement key and head.
    private static func rebuild(_ wire: Data) throws -> Data {
        let members = try NodeAccountRawJSON.members(wire)
        guard let agreement = members["agreementPublicKey"], let head = members["trustHead"] else { throw AccountProtocolError.malformedWire }
        return CentralLinkWire.pushToken(
            agreementPublicKey: try AccountWireCodec.decodeBase64URL(NodeAccountRawJSON.string(agreement)),
            route: try route(wire),
            trustHead: try NodeTrustCheckpointV1.decode(head)
        )
    }
}
