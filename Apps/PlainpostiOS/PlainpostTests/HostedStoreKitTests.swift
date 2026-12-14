import Foundation
@testable import PlainpostAccountRuntime
@testable import PlainpostUI
import StoreKit
import StoreKitTest
import XCTest

/// The wrapper against a local StoreKit configuration (`Plainpost.storekit`). This proves what
/// this code asks of StoreKit. It can't prove anything of the App Store: these transactions are
/// signed by Xcode's local certificate, so Central's production verifier refuses them, no
/// notification is sent, and products, prices and the 30-day offer here are only what the file
/// says until App Store Connect exists (`billing.md`, the live check).
@MainActor
final class HostedStoreKitTests: XCTestCase {
    private var session: SKTestSession!
    private let store = PlainpostSyncStoreKit()

    override func setUp() async throws {
        session = try SKTestSession(configurationFileNamed: "Plainpost")
        session.disableDialogs = true
        // storekitd keeps a session's settings per app, not per session: Ask to Buy left on by
        // `testAskToBuyIsPending` would make every later purchase pending.
        session.askToBuyEnabled = false
        session.clearTransactions()
        // Apps review I6: no products is a failure, never a skip. A configuration StoreKit can't
        // load is exactly what this class is here to catch. On the simulator that needs the host
        // app's get-task-allow (`PlainpostSimulator.entitlements`): without it storekitd says the
        // app "is not installed for development", the session logs SKInternalErrorDomain Code=3 on
        // saving its configuration, and it knows no products.
        let known = try await Product.products(for: ["com.marynavdovenko.Plainpost.sync.monthly", "com.marynavdovenko.Plainpost.sync.yearly"])
        guard known.count == 2 else { throw NoProducts(loaded: known.count) }
        // The app's own view of StoreKit catches up with the session a moment later. Until the
        // clear reaches it, the last test's purchase leaks into this one (its trial eligibility).
        guard await eventually({ await Self.count(Transaction.all) == 0 }) else { throw NotCleared() }
    }

    private struct NotCleared: Error, CustomStringConvertible {
        var description: String { "Transaction.all still had the last test's transactions 5 s after clearTransactions()" }
    }

    /// StoreKit tells the app about a change the session made a moment later (about 0.5 s seen on
    /// iOS 26.5): wait for it, up to 5 s.
    private func eventually(_ condition: () async -> Bool) async -> Bool {
        for _ in 0 ..< 50 {
            if await condition() { return true }
            try? await Task.sleep(nanoseconds: 100_000_000)
        }
        return await condition()
    }

    private static func count(_ transactions: Transaction.Transactions) async -> Int {
        var count = 0
        for await _ in transactions { count += 1 }
        return count
    }

    /// Thrown from setUp, so each test fails rather than skips.
    private struct NoProducts: Error, CustomStringConvertible {
        let loaded: Int
        var description: String { "StoreKit's test session loaded \(loaded) of 2 products from Plainpost.storekit" }
    }

    private func payload(_ jws: String) throws -> [String: Any] {
        let parts = jws.split(separator: ".")
        XCTAssertEqual(parts.count, 3)
        var text = String(parts[1]).replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
        text += String(repeating: "=", count: (4 - text.count % 4) % 4)
        return try XCTUnwrap(JSONSerialization.jsonObject(with: try XCTUnwrap(Data(base64Encoded: text))) as? [String: Any])
    }

    func testOffersComeFromStoreKitWithTheirTrial() async throws {
        let offers = try await store.offers(products: ["hosted_monthly", "hosted_yearly"])
        XCTAssertEqual(offers.map(\.product), ["hosted_monthly", "hosted_yearly"])
        XCTAssertEqual(offers.map(\.period), ["month", "year"])
        XCTAssertEqual(offers.map(\.freeTrialDays), [30, 30])
        XCTAssertTrue(offers[0].displayPrice.contains("3.99"), offers[0].displayPrice)
    }

    func testPurchaseCarriesTheAccountToken() async throws {
        let token = UUID()
        let result = try await store.purchase(product: "hosted_monthly", accountToken: token)
        guard case .purchased(let receipt) = result else { return XCTFail("\(result)") }
        let fields = try payload(receipt.signedTransaction)
        XCTAssertEqual((fields["appAccountToken"] as? String)?.lowercased(), token.uuidString.lowercased())
        XCTAssertEqual(fields["productId"] as? String, "com.marynavdovenko.Plainpost.sync.monthly")
        await store.finish(receipt)
    }

    func testAnUnfinishedTransactionComesBackUntilFinished() async throws {
        let result = try await store.purchase(product: "hosted_monthly", accountToken: UUID())
        guard case .purchased(let receipt) = result else { return XCTFail("\(result)") }
        // By id, as the purchaser posts and finishes them: StoreKit signs a transaction afresh each
        // time it hands one out, so its JWS from `unfinished()` isn't the one `purchase` returned.
        let comesBack = await eventually { await self.store.unfinished().map(\.id).contains(receipt.id) }
        XCTAssertTrue(comesBack, "the purchase is unfinished until it's finished")
        await store.finish(receipt)
        let goes = await eventually { await !self.store.unfinished().map(\.id).contains(receipt.id) }
        XCTAssertTrue(goes, "finished, it doesn't come back")
        let entitled = await store.currentEntitlements()
        XCTAssertEqual(entitled.map(\.id), [receipt.id], "a restore posts it again")
    }

    func testAskToBuyIsPending() async throws {
        session.askToBuyEnabled = true
        let result = try await store.purchase(product: "hosted_monthly", accountToken: UUID())
        XCTAssertEqual(result, .pending)
    }

    /// Apps review I1: someone who has had the trial in this group isn't offered it again, and the
    /// paywall says the price alone.
    func testAnIneligibleAppleIDIsOfferedNoTrial() async throws {
        let result = try await store.purchase(product: "hosted_monthly", accountToken: UUID())
        guard case .purchased(let receipt) = result else { return XCTFail("\(result)") }
        await store.finish(receipt)
        try session.expireSubscription(productIdentifier: "com.marynavdovenko.Plainpost.sync.monthly")
        let offers = try await store.offers(products: ["hosted_monthly", "hosted_yearly"])
        XCTAssertEqual(offers.map(\.freeTrialDays), [nil, nil], "the trial is the group's, once")
    }

    func testTheAddOnIsNotOnSale() async throws {
        let offers = try await store.offers(products: ["push_monthly"])
        XCTAssertEqual(offers, [])
    }
}
