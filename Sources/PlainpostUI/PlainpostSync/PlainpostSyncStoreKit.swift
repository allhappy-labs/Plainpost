#if os(iOS)
import Foundation
import os
import PlainpostAccountRuntime
import StoreKit

private let storeKitLogger = Logger(subsystem: "com.marynavdovenko.Plainpost", category: "hosted-sync")

/// `HostedPurchasing` over StoreKit 2. Only an App-Store-verified transaction is passed on, and
/// Central checks its signature again itself.
public struct PlainpostSyncStoreKit: HostedPurchasing {
    public init() {}

    /// A trial shows only to an Apple ID the App Store would give it to: one per subscription
    /// group, so anyone who had it, or subscribed before, reads the price alone (apps review I1).
    public func offers(products: [String]) async throws -> [HostedOffer] {
        let ids = products.compactMap(HostedAppleProducts.id(for:))
        let found = try await Product.products(for: ids)
        var eligible: [String: Bool] = [:]
        for group in Set(found.compactMap { $0.subscription?.subscriptionGroupID }) {
            eligible[group] = await Product.SubscriptionInfo.isEligibleForIntroOffer(for: group)
        }
        return products.compactMap { product in
            guard let id = HostedAppleProducts.id(for: product), let item = found.first(where: { $0.id == id }) else { return nil }
            let trial = item.subscription.flatMap { eligible[$0.subscriptionGroupID] == true ? Self.freeTrialDays($0.introductoryOffer) : nil }
            return HostedOffer(product: product, displayPrice: item.displayPrice, period: Self.period(item.subscription?.subscriptionPeriod), freeTrialDays: trial)
        }
    }

    public func purchase(product: String, accountToken: UUID) async throws -> HostedPurchaseResult {
        guard let id = HostedAppleProducts.id(for: product), let item = try await Product.products(for: [id]).first else { throw HostedCentralError.untrusted }
        switch try await item.purchase(options: [.appAccountToken(accountToken)]) {
        case .success(let result):
            guard let receipt = Self.receipt(result) else { throw HostedCentralError.untrusted }
            return .purchased(receipt)
        case .pending:
            return .pending
        case .userCancelled:
            return .cancelled
        @unknown default:
            return .cancelled
        }
    }

    public func finish(_ receipt: HostedPurchaseReceipt) async {
        for await result in Transaction.unfinished {
            if case .verified(let transaction) = result, String(transaction.id) == receipt.id {
                await transaction.finish()
                return
            }
        }
    }

    public func unfinished() async -> [HostedPurchaseReceipt] {
        var receipts: [HostedPurchaseReceipt] = []
        for await result in Transaction.unfinished {
            if let receipt = Self.receipt(result) {
                receipts.append(receipt)
            } else {
                await Self.finishUnverified(result)
            }
        }
        return receipts
    }

    public func currentEntitlements() async -> [HostedPurchaseReceipt] {
        var receipts: [HostedPurchaseReceipt] = []
        for await result in Transaction.currentEntitlements {
            if let receipt = Self.receipt(result) { receipts.append(receipt) }
        }
        return receipts
    }

    public func sync() async throws {
        try await AppStore.sync()
    }

    public func updates() -> AsyncStream<HostedPurchaseReceipt> {
        AsyncStream { continuation in
            let task = Task {
                for await result in Transaction.updates {
                    if let receipt = Self.receipt(result) {
                        continuation.yield(receipt)
                    } else {
                        await Self.finishUnverified(result)
                    }
                }
                continuation.finish()
            }
            continuation.onTermination = { _ in task.cancel() }
        }
    }

    /// One the App Store's signature doesn't verify is never posted, and finished, so it doesn't come
    /// back at every launch and update (apps review M5). It names no transaction in the log.
    private static func finishUnverified(_ result: VerificationResult<Transaction>) async {
        guard case .unverified(let transaction, _) = result else { return }
        storeKitLogger.error("hosted_purchase_unverified")
        await transaction.finish()
    }

    private static func receipt(_ result: VerificationResult<Transaction>) -> HostedPurchaseReceipt? {
        guard case .verified(let transaction) = result else { return nil }
        return HostedPurchaseReceipt(id: String(transaction.id), signedTransaction: result.jwsRepresentation)
    }

    static func freeTrialDays(_ offer: Product.SubscriptionOffer?) -> Int? {
        guard let offer, offer.paymentMode == .freeTrial else { return nil }
        let period = offer.period
        switch period.unit {
        case .day: return period.value
        case .week: return period.value * 7
        case .month: return period.value * 30
        case .year: return period.value * 365
        @unknown default: return nil
        }
    }

    static func period(_ period: Product.SubscriptionPeriod?) -> String {
        guard let period else { return "" }
        switch period.unit {
        case .day: return "day"
        case .week: return "week"
        case .month: return "month"
        case .year: return "year"
        @unknown default: return ""
        }
    }
}
#endif
