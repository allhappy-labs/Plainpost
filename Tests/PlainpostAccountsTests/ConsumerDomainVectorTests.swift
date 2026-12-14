import PlainpostTestSupport
import XCTest
@testable import PlainpostAccounts

/// The provider picker's Google and Microsoft consumer domains
/// (`MailProviderCatalog.consumerRoute`, the no-lookup consumer-or-business choice) against
/// Protocol/autoconfig-v1/fixtures/consumer-domains.json. The Go twin,
/// `TestVectorAutoconfigConsumerDomains`, pins the core's detection catalog to the same file, so
/// the picker and detection can't disagree on which addresses are consumer accounts.
final class ConsumerDomainVectorTests: XCTestCase {
    private struct Input: Decodable {
        let provider: String
    }

    private struct Expect: Decodable {
        let domains: [String]
    }

    func testVectorConsumerDomains() throws {
        let run = try ProtocolVectors.forEachCase(family: "autoconfig-v1", file: "consumer-domains.json") { vector in
            let input = try vector.decodeInput(Input.self)
            let expect = try vector.decodeExpect(Expect.self)
            switch input.provider {
            case "google":
                try vector.expectEqual(MailProviderCatalog.googleDomains, Set(expect.domains), "google domains")
                for domain in expect.domains {
                    try vector.expectEqual(
                        MailProviderCatalog.consumerRoute(forDomain: domain), .google(workspace: false), domain)
                }
            case "microsoft":
                try vector.expectEqual(MailProviderCatalog.microsoftDomains, Set(expect.domains), "microsoft domains")
                for domain in expect.domains {
                    try vector.expectEqual(
                        MailProviderCatalog.consumerRoute(forDomain: domain), .microsoft(business: false), domain)
                }
            default:
                for domain in expect.domains {
                    try vector.expectEqual(MailProviderCatalog.consumerRoute(forDomain: domain), nil, domain)
                }
            }
        }
        XCTAssertEqual(run, ProtocolVectorRun(ran: 3, skipped: 0, pendingIDs: []))
    }
}
