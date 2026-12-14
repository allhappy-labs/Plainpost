#if DEBUG
import Foundation
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostDB
import PlainpostNodeTransport
import PlainpostProtocolTypes
import XCTest
@testable import PlainpostUI

/// The provider phase both apps build (P6-n2, decision 11): `CoreNodeSearchPhase` over a real writer core, its lane
/// routed to an in-process Node (`CoreNodeSearchFixture`). The phase's rules themselves (accounts, the stale-cursor
/// restart, owners, on-demand mirroring, `bodySearched`) are the core's, ported from `DeviceNodeProviderSearchTests`
/// to Go (`core/nodeclient/search`, P6-n); these check what the Swift side maps and that the whole route works.
@MainActor
final class CoreNodeSearchPhaseTests: XCTestCase {
    private var fixture: CoreNodeSearchFixture?

    override func tearDown() async throws {
        fixture?.close()
        let directory = fixture?.directory
        fixture = nil
        if let directory { CoreNodeSearchFixture.removeFiles(at: directory) }
    }

    private func makeFixture(_ script: [SearchFixtureNode.Answer] = [], hosted: Bool = true) async throws -> CoreNodeSearchFixture {
        let made = try await CoreNodeSearchFixture(node: SearchFixtureNode(script, hosted: hosted))
        fixture = made
        return made
    }

    func testTheProviderAccountsAreTheNodeAccountsInNodeModeAndNoneForAMailboxScope() async throws {
        let phase = try await makeFixture().phase()
        let all = await phase.providerAccounts(in: MailSearchSelectionScope())
        XCTAssertEqual(Set(all), [CoreNodeSearchFixture.nodeAccount.id, CoreNodeSearchFixture.secondAccount.id])
        let others = await phase.providerAccounts(in: MailSearchSelectionScope(accountIDs: [
            CoreNodeSearchFixture.directAccount.id, CoreNodeSearchFixture.fallbackAccount.id]))
        XCTAssertEqual(others, [])
        let mailboxes = await phase.providerAccounts(in: MailSearchSelectionScope(mailboxIDs: [MailboxID("mb-1")]))
        XCTAssertEqual(mailboxes, [], "the Node searches whole accounts")
    }

    /// The hits the device doesn't hold are mirrored, outside the window, and answered as its rows; a later page that
    /// finds them again reads the held copies without mirroring.
    func testAPageMirrorsItsMissingHitsAndMapsThePage() async throws {
        let fixture = try await makeFixture([
            .page(["n1", "n2"], next: "c1", bodySearched: true, owners: [CoreNodeSearchFixture.nodeLogical, CoreNodeSearchFixture.secondLogical]),
            .page(["n1"], next: "", bodySearched: true),
        ])
        let phase = fixture.phase()

        let first = try await phase.page(MailSearchRequest(query: "lighthouse", mode: .messages))

        let sent = await fixture.node.searchRequests()
        XCTAssertEqual(sent.map(\.query), ["lighthouse"])
        XCTAssertEqual(sent.map { Set($0.logicalMailboxIDs) }, [[CoreNodeSearchFixture.nodeLogical, CoreNodeSearchFixture.secondLogical]])
        let n1 = try XCTUnwrap(fixture.store.mirroredMessageID(forNodeMessageID: "n1", accountID: CoreNodeSearchFixture.nodeAccount.id))
        let n2 = try XCTUnwrap(fixture.store.mirroredMessageID(forNodeMessageID: "n2", accountID: CoreNodeSearchFixture.secondAccount.id))
        XCTAssertEqual(first.hits.map(\.messageIDForTest), [n1, n2], "page order, each in its own account")
        XCTAssertEqual(first.hits.map(\.accountIDForTest), [CoreNodeSearchFixture.nodeAccount.id, CoreNodeSearchFixture.secondAccount.id])
        guard case .message(let hit) = try XCTUnwrap(first.hits.first) else { return XCTFail("a message row") }
        XCTAssertEqual(hit.subject, "Lighthouse n1")
        // The core's merged cursor (#76) carries the Node's "c1"; the Node is asked with it below.
        XCTAssertNotNil(first.nextCursor)
        XCTAssertNotEqual(first.nextCursor, MailSearchCursor(rawValue: "c1"))
        XCTAssertEqual(first.indexRevision, "7")
        XCTAssertEqual(first.mode, .messages)
        XCTAssertEqual(first.parsedQuery, MailSearchParsedQuery(expression: .matchAll, tokens: [], canonicalQuery: "lighthouse"))
        XCTAssertEqual(first.bodySearch?.bodySearched, true)
        XCTAssertEqual(first.bodySearch?.startsChain, true)
        XCTAssertEqual(first.bodySearch?.atProvider, true)
        XCTAssertEqual(Set(first.bodySearch?.accountIDs ?? []), [CoreNodeSearchFixture.nodeAccount.id, CoreNodeSearchFixture.secondAccount.id])
        let mirroredAfterFirst = await fixture.node.mirroredBatches().flatMap { $0 }
        XCTAssertEqual(Set(mirroredAfterFirst), ["n1", "n2"])

        let second = try await phase.page(MailSearchRequest(query: "lighthouse", mode: .messages, cursor: first.nextCursor))
        XCTAssertEqual(second.hits.map(\.messageIDForTest), [n1])
        XCTAssertNil(second.nextCursor)
        XCTAssertEqual(second.bodySearch?.startsChain, false)
        let mirroredAfterSecond = await fixture.node.mirroredBatches().flatMap { $0 }
        XCTAssertEqual(mirroredAfterSecond.count, mirroredAfterFirst.count, "the held copy needs no mirror")
        let cursors = await fixture.node.searchRequests().map(\.after)
        XCTAssertEqual(cursors, ["", "c1"])
    }

    func testTheSameNodeMessageInTwoAccountsKeepsBothLocalCopies() async throws {
        let fixture = try await makeFixture([
            .page(["shared"], next: "", bodySearched: true, owners: [CoreNodeSearchFixture.nodeLogical]),
            .page(["shared"], next: "", bodySearched: true, owners: [CoreNodeSearchFixture.secondLogical]),
            .page(["shared", "shared"], next: "", bodySearched: true,
                  owners: [CoreNodeSearchFixture.nodeLogical, CoreNodeSearchFixture.secondLogical]),
        ])
        let phase = fixture.phase()
        let first = try await phase.page(MailSearchRequest(query: "lighthouse", mode: .messages))
        let second = try await phase.page(MailSearchRequest(query: "lighthouse", mode: .messages))
        let both = try await phase.page(MailSearchRequest(query: "lighthouse", mode: .messages))
        XCTAssertEqual(both.hits.map(\.accountIDForTest),
                       [CoreNodeSearchFixture.nodeAccount.id, CoreNodeSearchFixture.secondAccount.id])
        XCTAssertEqual(both.hits.map(\.messageIDForTest), (first.hits + second.hits).map(\.messageIDForTest))
        XCTAssertEqual(Set(both.hits.map(\.id)).count, 2)
    }

    /// A Node without `hosted.v1` searched its own index: the page doesn't say "at the provider".
    func testANodeWithoutHostedIsNotAtTheProvider() async throws {
        let page = try await makeFixture([.page([], next: "", bodySearched: true)], hosted: false).phase()
            .page(MailSearchRequest(query: "lighthouse"))
        XCTAssertEqual(page.bodySearch?.atProvider, false)
        XCTAssertEqual(page.bodySearch?.bodySearched, true)
    }

    func testAFailedNodePageIsALastPageThatSearchedNothing() async throws {
        let fixture = try await makeFixture([.page(["n1"], next: "c1", bodySearched: true), .problem(503, .unavailable)])
        let phase = fixture.phase()
        // A later page of the chain: the core's own cursor (a foreign one would start the chain again).
        let first = try await phase.page(MailSearchRequest(query: "lighthouse"))
        let page = try await phase.page(MailSearchRequest(query: "lighthouse", cursor: try XCTUnwrap(first.nextCursor)))
        XCTAssertTrue(page.hits.isEmpty)
        XCTAssertNil(page.nextCursor)
        XCTAssertEqual(page.bodySearch?.bodySearched, false)
        XCTAssertEqual(page.bodySearch?.startsChain, false)
    }

    /// No Node client to ask (the shell's page throws, a refusal): a last page over the phase's accounts, never a throw.
    func testAPageTheCoreCantBeAskedForIsALastPage() async throws {
        let fixture = try await makeFixture()
        for page: CoreNodeSearchPage in [
            { @Sendable _ in throw URLError(.cannotConnectToHost) },
            { @Sendable _ in CoreAPIV1.ResponseEnvelope(ok: false, error: .init(code: .invalidRequest, message: "refused")) },
        ] {
            let phase = CoreNodeSearchPhase(store: fixture.store, page: page)
            let answer = try await phase.page(MailSearchRequest(query: "lighthouse"))
            XCTAssertTrue(answer.hits.isEmpty)
            XCTAssertNil(answer.nextCursor)
            XCTAssertEqual(answer.bodySearch?.bodySearched, false)
            XCTAssertEqual(answer.bodySearch?.startsChain, true)
            XCTAssertEqual(Set(answer.bodySearch?.accountIDs ?? []), [CoreNodeSearchFixture.nodeAccount.id, CoreNodeSearchFixture.secondAccount.id])
        }
    }

    /// Cancelling the search cancels the core's page while the Node still holds it (`CancelSubmit`).
    func testCancellingThePageCancelsItInTheCore() async throws {
        let fixture = try await makeFixture([.hold])
        let phase = fixture.phase()
        let task = Task { try await phase.page(MailSearchRequest(query: "lighthouse")) }
        let asked = ContinuousClock.now + .seconds(30)
        while !(await fixture.node.isHolding()) {
            guard ContinuousClock.now < asked else {
                task.cancel()
                return XCTFail("the Node was never asked for the page")
            }
            try await Task.sleep(for: .milliseconds(5))
        }
        let started = ContinuousClock.now
        task.cancel()
        do {
            _ = try await task.value
            XCTFail("a cancelled page throws")
        } catch {
            XCTAssertTrue(error is CancellationError, "\(error)")
        }
        XCTAssertLessThan(ContinuousClock.now - started, .seconds(1))
        await fixture.node.release()
    }

    /// The view model's two phases on both apps' route: the device's index, then the Node's page through the core,
    /// whose hit the device never held shows, and the note says where bodies were searched.
    func testTheSearchShowsTheNodesHitAfterTheDevicesIndex() async throws {
        let fixture = try await makeFixture([.page(["gm2.lighthouse"], next: "", bodySearched: true)])
        let model = MailSearchViewModel(
            accounts: [CoreNodeSearchFixture.nodeAccount, CoreNodeSearchFixture.secondAccount].map {
                MailSearchAccount(id: $0.id, displayName: $0.displayName, email: $0.email.rawValue)
            },
            service: CoreMailSearchService(store: fixture.store), queryParser: CoreMailSearchService(store: fixture.store),
            providerPhase: fixture.phase(), providerName: { _ in "Gmail" }
        )
        model.query = "lighthouse"
        model.submit()
        let deadline = ContinuousClock.now + .seconds(20)
        while model.state != .results(hasMore: false), ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(20))
        }
        XCTAssertEqual(model.state, .results(hasMore: false))
        let mirrored = try XCTUnwrap(fixture.store.mirroredMessageID(forNodeMessageID: "gm2.lighthouse", accountID: CoreNodeSearchFixture.nodeAccount.id))
        let thread = try XCTUnwrap(fixture.store.messageSummary(id: mirrored)?.threadID)
        let hex = { (value: String) in value.utf8.map { String(format: "%02X", $0) }.joined() }
        XCTAssertEqual(model.rows.map(\.id), ["thread|\(hex(CoreNodeSearchFixture.nodeAccount.id.rawValue))|\(hex(thread.rawValue))"])
        XCTAssertEqual(model.bodySearchNote?.kind, .searched)
        XCTAssertEqual(model.bodySearchNote?.text, "Searched inside messages at Gmail")
    }
}

private extension MailSearchHit {
    var messageIDForTest: MessageID {
        switch self {
        case .message(let hit): hit.messageID
        case .conversation(let hit): hit.bestMatchingMessageID
        }
    }

    var accountIDForTest: AccountID {
        switch self {
        case .message(let hit): hit.accountID
        case .conversation(let hit): hit.accountID
        }
    }
}
#endif
