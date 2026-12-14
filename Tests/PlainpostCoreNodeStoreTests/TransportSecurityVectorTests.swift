import PlainpostProtocolTypes
import PlainpostTestSupport
import XCTest
@testable import PlainpostCore
@testable import PlainpostCoreNodeStore
@testable import PlainpostDB

/// The rule Swift still names a server's protection with (over `MailTransportSecurityPolicy` and
/// `ProviderSMTPSecurity`) against Protocol/autoconfig-v1/fixtures/transport-security.json: setup's inline IMAP check
/// (`CoreMailEngine.setupIMAPSecurity`; `VerifyIMAP` takes one) and the DEBUG seeding of a registry row
/// (`SQLiteMailStore.seedSMTPSecurity`). The Go twin, `TestVectorTransportSecurity` (`core/policy/transport`), is the
/// rule the core's registry uses for every account `AddAccount` and `UpdateAccount` write (CR-6).
final class TransportSecurityVectorTests: XCTestCase {
    private struct Input: Decodable {
        let transport: String
        let host: String
        let port: Int

        enum CodingKeys: String, CodingKey {
            case transport = "protocol"
            case host, port
        }
    }

    private struct Expect: Decodable {
        let security: String
        let normalizedHost: String
        let known: Bool
    }

    func testVectorTransportSecurity() throws {
        let run = try ProtocolVectors.forEachCase(family: "autoconfig-v1", file: "transport-security.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            switch input.transport {
            case "imap":
                try vector.expectEqual(
                    CoreMailEngine.setupIMAPSecurity(host: input.host, port: input.port).rawValue, expect.security, "imap security")
                try vector.expectEqual(true, expect.known, "imap known")
            case "smtp":
                try vector.expectEqual(
                    SQLiteMailStore.seedSMTPSecurity(host: input.host, port: input.port).rawValue, expect.security, "smtp security")
                try vector.expectEqual(
                    ProviderSMTPSecurity.forEndpoint(host: input.host, port: input.port) != nil, expect.known, "smtp known")
            default:
                XCTFail("\(vector.id): protocol \(input.transport)")
            }
            try vector.expectEqual(
                MailTransportSecurityPolicy.normalizedHost(input.host).lowercased(), expect.normalizedHost, "normalized host")
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 26, skipped: 0, pendingIDs: []))
    }
}
