import Foundation
import XCTest
import PlainpostAccountProtocol
@testable import PlainpostAccountRuntime
@testable import PlainpostCore
@testable import PlainpostNodeTransport

/// The Node's account catalog (`NodeMailAccountCatalog`), kept from the scoped Node authority's tests (the authority
/// was deleted in P6-n2).
final class NodeMailAccountCatalogTests: XCTestCase {
    func testOlderNodeYieldsSinglePrimaryAccountFromLegacyStatus() async throws {
        let server = LegacySingleAccountNodeSender(identity: "ada@example.test") // 404 for /v1/mail/accounts
        let catalog = try await NodeMailAccountCatalog.load(NodeSyncClient(sender: server))
        XCTAssertFalse(catalog.multiAccount)
        XCTAssertEqual(catalog.accounts.map(\.providerIdentity), ["ada@example.test"])
        XCTAssertEqual(catalog.accounts.map(\.isPrimary), [true])
    }

    func testCatalogListsEveryAccountWithItsMailboxesInNodeOrder() async throws {
        let catalog = try await NodeMailAccountCatalog.load(NodeSyncClient(sender: TwoAccountNodeSender()))
        XCTAssertEqual(catalog.accounts.map(\.providerIdentity), ["ada@example.test", "grace@example.test"])
        XCTAssertEqual(catalog.accounts.map(\.isPrimary), [true, false])
        XCTAssertEqual(catalog.accounts.map(\.providerKind), ["gmail", "gmail"])
        let grace = catalog.accounts[1]
        XCTAssertEqual(grace.id, TwoAccountNodeSender.graceLogicalMailboxID)
        XCTAssertEqual(grace.mailboxes.map(\.role), ["inbox", "drafts"])
        XCTAssertTrue(grace.mailboxes.allSatisfy { $0.logicalMailboxID == grace.logicalMailboxID })
    }
}
