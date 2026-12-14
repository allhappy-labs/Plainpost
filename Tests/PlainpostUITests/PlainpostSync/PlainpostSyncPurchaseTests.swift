import Foundation
import XCTest
@testable import PlainpostAccountRuntime
@testable import PlainpostUI

/// The purchase flow with StoreKit and Central faked. What StoreKit itself does is in the iOS
/// host's `HostedStoreKitTests`, against a local configuration file.
final class PlainpostSyncPurchaseTests: XCTestCase {
    private final class Store: HostedPurchasing, @unchecked Sendable {
        var offerCalls = 0
        var tokens: [UUID] = []
        var result: HostedPurchaseResult = .purchased(HostedPurchaseReceipt(id: "1", signedTransaction: "signed-1"))
        var finished: [String] = []
        var pendingOnes: [HostedPurchaseReceipt] = []
        var entitled: [HostedPurchaseReceipt] = []
        var synced = 0

        func offers(products: [String]) async throws -> [HostedOffer] {
            offerCalls += 1
            return products.map { HostedOffer(product: $0, displayPrice: "$3.99", period: "month", freeTrialDays: 30) }
        }
        func purchase(product: String, accountToken: UUID) async throws -> HostedPurchaseResult {
            tokens.append(accountToken)
            return result
        }
        func finish(_ receipt: HostedPurchaseReceipt) async { finished.append(receipt.id) }
        func unfinished() async -> [HostedPurchaseReceipt] { pendingOnes }
        func currentEntitlements() async -> [HostedPurchaseReceipt] { entitled }
        func sync() async throws { synced += 1 }
        func updates() -> AsyncStream<HostedPurchaseReceipt> { AsyncStream { $0.finish() } }
    }

    private final class Central: HostedPurchaseCentral, @unchecked Sendable {
        var posted: [String] = []
        var error: Error?
        func registerApple(signedTransaction: String) async throws -> HostedStatus {
            posted.append(signedTransaction)
            if let error { throw error }
            return HostedStatus(account: .trial, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil)
        }
    }

    private final class SequencedCentral: HostedPurchaseCentral, @unchecked Sendable {
        var answers: [Error?]
        init(answers: [Error?]) { self.answers = answers }
        func registerApple(signedTransaction: String) async throws -> HostedStatus {
            if let error = answers.removeFirst() { throw error }
            return HostedStatus(account: .active, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil)
        }
    }

    /// A Central whose answers wait until the test opens it.
    private final class GatedCentral: HostedPurchaseCentral, @unchecked Sendable {
        private let lock = NSLock()
        private var waiting: [CheckedContinuation<Void, Never>] = []
        private var opened = false
        private var postedValue: [String] = []
        var posted: [String] { lock.withLock { postedValue } }
        func open() {
            let all = lock.withLock { () -> [CheckedContinuation<Void, Never>] in
                opened = true
                defer { waiting = [] }
                return waiting
            }
            all.forEach { $0.resume() }
        }
        func registerApple(signedTransaction: String) async throws -> HostedStatus {
            lock.withLock { postedValue.append(signedTransaction) }
            await withCheckedContinuation { continuation in
                let now = lock.withLock { () -> Bool in
                    if opened { return true }
                    waiting.append(continuation)
                    return false
                }
                if now { continuation.resume() }
            }
            return HostedStatus(account: .active, entitlements: [], tenant: nil, trialEndsAt: nil, renewsAt: nil)
        }
    }

    private let account = UUID()
    private func billing(offered: Bool = true) -> HostedBilling {
        HostedBilling(accountID: account.uuidString.lowercased(), offered: offered, products: offered ? ["hosted_monthly", "hosted_yearly"] : [], sources: [], payingTwice: false, manage: nil)
    }

    func testNoStoreKitCallWithoutOffer() async throws {
        let store = Store()
        let coordinator = HostedPurchaseCoordinator(store: store, central: Central())
        let offers = try await coordinator.offers(billing: billing(offered: false))
        XCTAssertEqual(offers, [])
        let noBilling = try await coordinator.offers(billing: nil)
        XCTAssertEqual(noBilling, [])
        XCTAssertEqual(store.offerCalls, 0)
        let offered = try await coordinator.offers(billing: billing())
        XCTAssertEqual(offered.map(\.product), ["hosted_monthly", "hosted_yearly"])
    }

    func testPurchaseSetsTheAccountToken() async {
        let store = Store()
        let outcome = await HostedPurchaseCoordinator(store: store, central: Central()).buy(product: "hosted_monthly", billing: billing())
        XCTAssertEqual(store.tokens, [account])
        guard case .done = outcome else { return XCTFail("\(outcome)") }
    }

    /// Production refuses a first registering with no token, so with none there is no purchase.
    func testNoAccountIDMeansNoPurchase() async {
        let store = Store()
        var billing = billing()
        billing.accountID = nil
        let outcome = await HostedPurchaseCoordinator(store: store, central: Central()).buy(product: "hosted_monthly", billing: billing)
        XCTAssertEqual(store.tokens, [])
        XCTAssertEqual(outcome, .failed)
    }

    func testTransactionFinishesOnlyAfterCentralAnswers() async {
        let store = Store()
        let central = Central()
        central.error = HostedCentralError.unreachable(retryAfter: nil)
        let coordinator = HostedPurchaseCoordinator(store: store, central: central)
        let failed = await coordinator.buy(product: "hosted_monthly", billing: billing())
        XCTAssertEqual(failed, .notRecorded, "paid, and kept for the next launch")
        XCTAssertEqual(central.posted, ["signed-1"])
        XCTAssertEqual(store.finished, [])
        central.error = nil
        _ = await coordinator.buy(product: "hosted_monthly", billing: billing())
        XCTAssertEqual(store.finished, ["1"])
    }

    func testCentralDownRetriesOnNextLaunch() async {
        let store = Store()
        store.pendingOnes = [HostedPurchaseReceipt(id: "9", signedTransaction: "signed-9")]
        let central = Central()
        central.error = HostedCentralError.unreachable(retryAfter: nil)
        let down = HostedPurchaseCoordinator(store: store, central: central)
        await down.resumeUnfinished()
        XCTAssertEqual(store.finished, [])
        central.error = nil
        await HostedPurchaseCoordinator(store: store, central: central).resumeUnfinished()
        XCTAssertEqual(central.posted, ["signed-9", "signed-9"])
        XCTAssertEqual(store.finished, ["9"])
    }

    func testPurchaseElsewhereExplains() async {
        let store = Store()
        let central = Central()
        central.error = HostedCentralError.refused(.purchaseElsewhere)
        let outcome = await HostedPurchaseCoordinator(store: store, central: central).buy(product: "hosted_monthly", billing: billing())
        XCTAssertEqual(outcome, .elsewhere)
        XCTAssertEqual(store.finished, ["1"], "Central answered, and StoreKit would offer it for ever")
        XCTAssertEqual(PlainpostSyncCopy.purchaseElsewhere, "This purchase belongs to another Plainpost Sync account.")
    }

    /// Apps review M1: a refusal other than "elsewhere" leaves an App Store charge Central didn't
    /// take, so it stays unfinished for the next launch, and the words don't say nothing was paid.
    func testARefusalKeepsTheTransactionForARetry() async {
        for refusal in [HostedProblemCode.billingNotOffered, .invalidRequest, .accountSuspended] {
            let store = Store()
            let central = Central()
            central.error = HostedCentralError.refused(refusal)
            let outcome = await HostedPurchaseCoordinator(store: store, central: central).buy(product: "hosted_monthly", billing: billing())
            XCTAssertEqual(store.finished, [], "\(refusal)")
            XCTAssertEqual(outcome, .notRecorded, "\(refusal)")
        }
        XCTAssertEqual(PlainpostSyncCopy.paymentNotRecorded, "Your payment went through. Plainpost Sync finishes setting it up by itself the next time you open Plainpost, so don’t buy it again.")
        XCTAssertFalse(PlainpostSyncCopy.purchaseFailed.contains("charged"))
    }

    /// Apps review M4: one bound purchase among others restores, whatever comes after it.
    func testRestorePrefersAnyThatWasTaken() async {
        let store = Store()
        store.entitled = [HostedPurchaseReceipt(id: "5", signedTransaction: "signed-5"), HostedPurchaseReceipt(id: "6", signedTransaction: "signed-6")]
        let central = SequencedCentral(answers: [nil, HostedCentralError.refused(.purchaseElsewhere)])
        let outcome = await HostedPurchaseCoordinator(store: store, central: central).restore()
        guard case .done = outcome else { return XCTFail("\(outcome)") }
    }

    /// Apps review M6: the same transaction from the launch's resume and the store's updates is
    /// posted once at a time.
    func testOneTransactionIsPostedOnceAtATime() async throws {
        let store = Store()
        store.pendingOnes = [HostedPurchaseReceipt(id: "9", signedTransaction: "signed-9")]
        let central = GatedCentral()
        let coordinator = HostedPurchaseCoordinator(store: store, central: central)
        let first = Task { await coordinator.resumeUnfinished() }
        for _ in 0 ..< 200 where central.posted.isEmpty { try await Task.sleep(for: .milliseconds(5)) }
        let second = Task { await coordinator.resumeUnfinished() }
        try await Task.sleep(for: .milliseconds(50))
        central.open()
        _ = await first.value
        _ = await second.value
        XCTAssertEqual(central.posted, ["signed-9"])
        XCTAssertEqual(store.finished, ["9"])
    }

    func testPendingShowsWaiting() async {
        let store = Store()
        store.result = .pending
        let outcome = await HostedPurchaseCoordinator(store: store, central: Central()).buy(product: "hosted_monthly", billing: billing())
        XCTAssertEqual(outcome, .waitingForApproval)
        XCTAssertEqual(PlainpostSyncCopy.purchaseWaiting, "Waiting for approval")
    }

    func testCancelledSaysNothing() async {
        let store = Store()
        store.result = .cancelled
        let outcome = await HostedPurchaseCoordinator(store: store, central: Central()).buy(product: "hosted_monthly", billing: billing())
        XCTAssertEqual(outcome, .cancelled)
    }

    func testRestoreRepostsEntitlements() async {
        let store = Store()
        store.entitled = [HostedPurchaseReceipt(id: "5", signedTransaction: "signed-5")]
        let central = Central()
        let outcome = await HostedPurchaseCoordinator(store: store, central: central).restore()
        XCTAssertEqual(store.synced, 1)
        XCTAssertEqual(central.posted, ["signed-5"])
        guard case .done = outcome else { return XCTFail("\(outcome)") }
    }

    func testRestoreWithNothingSaysSo() async {
        let outcome = await HostedPurchaseCoordinator(store: Store(), central: Central()).restore()
        XCTAssertEqual(outcome, .nothingToRestore)
    }

    func testStatusDecodesBilling() throws {
        let document = #"{"account":"trial","betaEndsAt":"2027-01-01T00:00:00Z","billing":{"accountID":"11111111-1111-4111-8111-111111111111","manage":"web","offered":true,"payingTwice":true,"products":["hosted_monthly","future_thing"],"sources":[{"autoRenew":true,"kind":"web","product":"hosted_yearly","renewsAt":"2027-02-01T00:00:00Z","state":"trial"}]},"entitlements":[],"kind":"hosted.status.v1"}"#
        let status = try HostedSyncWire.decodeStatus(Data(document.utf8))
        let billing = try XCTUnwrap(status.billing)
        XCTAssertTrue(billing.offered)
        XCTAssertEqual(billing.products, ["hosted_monthly"], "an unknown product is left out")
        XCTAssertEqual(billing.accountID, "11111111-1111-4111-8111-111111111111")
        XCTAssertEqual(billing.manage, "web")
        XCTAssertTrue(billing.payingTwice)
        XCTAssertEqual(billing.sources.first?.state, .trial)
        XCTAssertEqual(status.betaEndsAt, ISO8601DateFormatter().date(from: "2027-01-01T00:00:00Z"))
        XCTAssertNil(billing.trialDays)
        XCTAssertFalse(billing.lapseErased)
    }

    /// Apps review I1 and I4: the Mac's trial and a lapse's erase, from Central.
    func testStatusDecodesTheTrialAndALapsesErase() throws {
        let document = #"{"account":"active","billing":{"lapseErased":true,"offered":true,"payingTwice":false,"products":["hosted_monthly"],"sources":[],"trialDays":30},"entitlements":[],"kind":"hosted.status.v1"}"#
        let billing = try XCTUnwrap(try HostedSyncWire.decodeStatus(Data(document.utf8)).billing)
        XCTAssertEqual(billing.trialDays, 30)
        XCTAssertTrue(billing.lapseErased)
        let silly = #"{"account":"active","billing":{"offered":true,"payingTwice":false,"products":[],"sources":[],"trialDays":-3},"entitlements":[],"kind":"hosted.status.v1"}"#
        XCTAssertNil(try HostedSyncWire.decodeStatus(Data(silly.utf8)).billing?.trialDays)
    }

    /// Apps review I6: the one local configuration is a StoreKit file for exactly the products the
    /// code sells, in one group, with the 30-day free offer. The iOS host's run reads it for real.
    func testTheStoreKitConfigurationSellsWhatTheCodeNames() throws {
        let file = URL(fileURLWithPath: #filePath).deletingLastPathComponent().appendingPathComponent("../../../Apps/PlainpostiOS/Plainpost.storekit").standardizedFileURL
        let root = try XCTUnwrap(JSONSerialization.jsonObject(with: Data(contentsOf: file)) as? [String: Any])
        let version = try XCTUnwrap(root["version"] as? [String: Any])
        XCTAssertEqual(version["major"] as? Int, 3)
        XCTAssertEqual((root["products"] as? [Any])?.count, 0, "no consumables, only the group")
        let groups = try XCTUnwrap(root["subscriptionGroups"] as? [[String: Any]])
        XCTAssertEqual(groups.count, 1)
        let subscriptions = try XCTUnwrap(groups[0]["subscriptions"] as? [[String: Any]])
        let ids = Set(subscriptions.compactMap { $0["productID"] as? String })
        XCTAssertEqual(ids, Set(["hosted_monthly", "hosted_yearly"].compactMap(HostedAppleProducts.id(for:))))
        for subscription in subscriptions {
            XCTAssertEqual(subscription["subscriptionGroupID"] as? String, groups[0]["id"] as? String)
            XCTAssertEqual(subscription["type"] as? String, "RecurringSubscription")
            XCTAssertEqual(subscription["familyShareable"] as? Bool, false, "R8: Family Sharing off")
            let offer = try XCTUnwrap(subscription["introductoryOffer"] as? [String: Any])
            XCTAssertEqual(offer["paymentMode"] as? String, "free")
            XCTAssertEqual(offer["subscriptionPeriod"] as? String, "P1M")
            XCTAssertEqual(offer["numberOfPeriods"] as? Int, 1)
            let period = subscription["recurringSubscriptionPeriod"] as? String
            XCTAssertEqual(period, subscription["productID"] as? String == HostedAppleProducts.id(for: "hosted_monthly") ? "P1M" : "P1Y")
        }
    }

    func testStatusWithBillingOffHasNone() throws {
        let document = #"{"account":"active","entitlements":[],"kind":"hosted.status.v1"}"#
        let status = try HostedSyncWire.decodeStatus(Data(document.utf8))
        XCTAssertNil(status.billing)
        XCTAssertNil(status.betaEndsAt)
    }

    func testRegisterAppleBody() throws {
        let body = HostedSyncWire.appleTransaction(signedTransaction: "a.b.c")
        XCTAssertEqual(String(decoding: body, as: UTF8.self), #"{"kind":"billing.apple-transaction.v1","signedTransaction":"a.b.c"}"#)
    }

    /// The one local configuration matches what Central's products and the code name.
    func testStoreKitFileNamesTheProducts() throws {
        XCTAssertEqual(HostedAppleProducts.id(for: "hosted_monthly"), "com.marynavdovenko.Plainpost.sync.monthly")
        XCTAssertEqual(HostedAppleProducts.id(for: "hosted_yearly"), "com.marynavdovenko.Plainpost.sync.yearly")
        XCTAssertNil(HostedAppleProducts.id(for: "push_monthly"), "iPhone never sells the add-on")
    }
}
