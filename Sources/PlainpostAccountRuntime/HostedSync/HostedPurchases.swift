import Foundation

/// `billing` in `hosted.status.v1`: what was bought and what is on offer. Nil with billing off, and
/// then nothing about buying shows anywhere.
public struct HostedBilling: Equatable, Sendable {
    public struct Source: Equatable, Sendable {
        public enum Kind: String, Sendable { case apple, web }
        public enum State: String, Sendable { case trial, active, grace, ended }
        public let kind: Kind
        public let product: String
        public let state: State
        public let renewsAt: Date?
        public let autoRenew: Bool

        public init(kind: Kind, product: String, state: State, renewsAt: Date?, autoRenew: Bool) {
            self.kind = kind
            self.product = product
            self.state = state
            self.renewsAt = renewsAt
            self.autoRenew = autoRenew
        }

        public var isLive: Bool { state != .ended }
        public var isHosted: Bool { product.hasPrefix("hosted_") }
    }

    /// What an in-app purchase sets as `appAccountToken`.
    public var accountID: String?
    public var offered: Bool
    public var products: [String]
    public var sources: [Source]
    public var payingTwice: Bool
    public var manage: String?
    /// The trial a web checkout gives now, for the Mac's words; nil is none. The App Store says
    /// its own on iPhone.
    public var trialDays: Int?
    /// The account's tenant was erased by a lapse, not by the person or a start over.
    public var lapseErased: Bool

    public init(accountID: String?, offered: Bool, products: [String], sources: [Source], payingTwice: Bool, manage: String?, trialDays: Int? = nil, lapseErased: Bool = false) {
        self.accountID = accountID
        self.offered = offered
        self.products = products
        self.sources = sources
        self.payingTwice = payingTwice
        self.manage = manage
        self.trialDays = trialDays
        self.lapseErased = lapseErased
    }
}

/// What this code sells through the App Store. iPhone never sells the add-on (§8.3). The names are
/// the owner's to create in App Store Connect (`billing.md`), and match `Plainpost.storekit`.
public enum HostedAppleProducts {
    public static func id(for product: String) -> String? {
        switch product {
        case "hosted_monthly": "com.marynavdovenko.Plainpost.sync.monthly"
        case "hosted_yearly": "com.marynavdovenko.Plainpost.sync.yearly"
        default: nil
        }
    }
}

/// One product as StoreKit prices it. Never typed by hand: it comes from Apple.
public struct HostedOffer: Equatable, Sendable {
    public let product: String
    public let displayPrice: String
    public let period: String
    public let freeTrialDays: Int?

    public init(product: String, displayPrice: String, period: String, freeTrialDays: Int?) {
        self.product = product
        self.displayPrice = displayPrice
        self.period = period
        self.freeTrialDays = freeTrialDays
    }
}

/// A verified App Store transaction: StoreKit's signed form, which Central checks for itself.
public struct HostedPurchaseReceipt: Equatable, Sendable {
    public let id: String
    public let signedTransaction: String

    public init(id: String, signedTransaction: String) {
        self.id = id
        self.signedTransaction = signedTransaction
    }
}

public enum HostedPurchaseResult: Equatable, Sendable {
    case purchased(HostedPurchaseReceipt)
    /// Ask to Buy, or anything else waiting on someone.
    case pending
    case cancelled
}

/// StoreKit, as this needs it. This file imports no StoreKit, so macOS and the tests build it.
public protocol HostedPurchasing: Sendable {
    func offers(products: [String]) async throws -> [HostedOffer]
    /// `accountToken` always goes on the purchase: production refuses a first registering with
    /// none (P3-2 As built).
    func purchase(product: String, accountToken: UUID) async throws -> HostedPurchaseResult
    func finish(_ receipt: HostedPurchaseReceipt) async
    func unfinished() async -> [HostedPurchaseReceipt]
    func currentEntitlements() async -> [HostedPurchaseReceipt]
    func sync() async throws
    func updates() -> AsyncStream<HostedPurchaseReceipt>
}

public protocol HostedPurchaseCentral: Sendable {
    func registerApple(signedTransaction: String) async throws -> HostedStatus
}

public enum HostedPurchaseOutcome: Equatable, Sendable {
    case done(HostedStatus)
    case waitingForApproval
    case cancelled
    case elsewhere
    case nothingToRestore
    /// Paid at the App Store, and not yet taken by Central: it stays unfinished, for the next launch.
    case notRecorded
    case failed
}

/// Buying through the App Store: a transaction finishes only once Central has answered, so one
/// paid while Central is down comes back at the next launch.
public final class HostedPurchaseCoordinator: Sendable {
    private let store: any HostedPurchasing
    private let central: any HostedPurchaseCentral
    private let inFlight = InFlight()

    /// The transactions being posted now. A launch's resume and the store's updates can hand over
    /// the same one: it goes once at a time (apps review M6).
    private actor InFlight {
        private var ids: Set<String> = []
        func begin(_ id: String) -> Bool { ids.insert(id).inserted }
        func end(_ id: String) { ids.remove(id) }
    }

    public init(store: any HostedPurchasing, central: any HostedPurchaseCentral) {
        self.store = store
        self.central = central
    }

    /// Asks Apple only when billing offers something, so a beta build asks nothing.
    public func offers(billing: HostedBilling?) async throws -> [HostedOffer] {
        guard let billing, billing.offered else { return [] }
        let sold = billing.products.filter { HostedAppleProducts.id(for: $0) != nil }
        guard !sold.isEmpty else { return [] }
        return try await store.offers(products: sold)
    }

    public func buy(product: String, billing: HostedBilling) async -> HostedPurchaseOutcome {
        guard billing.offered, billing.products.contains(product), let text = billing.accountID, let token = UUID(uuidString: text) else { return .failed }
        let result: HostedPurchaseResult
        do {
            result = try await store.purchase(product: product, accountToken: token)
        } catch {
            return .failed
        }
        switch result {
        case .pending: return .waitingForApproval
        case .cancelled: return .cancelled
        case .purchased(let receipt): return await post(receipt)
        }
    }

    /// Posts what was paid and never taken. A done one moves a waiting screen on.
    @discardableResult
    public func resumeUnfinished() async -> [HostedPurchaseOutcome] {
        var outcomes: [HostedPurchaseOutcome] = []
        for receipt in await store.unfinished() {
            outcomes.append(await post(receipt))
        }
        return outcomes
    }

    /// Posts what the store sends from launch on. It returns when the stream ends.
    public func listen(_ onStatus: @escaping @Sendable (HostedStatus) async -> Void) async {
        for await receipt in store.updates() {
            if case .done(let status) = await post(receipt) { await onStatus(status) }
        }
    }

    /// Asks Apple to bring back what this Apple ID bought, and posts it all. A source already
    /// bound to this account needs no token.
    public func restore() async -> HostedPurchaseOutcome {
        do {
            try await store.sync()
        } catch {
            return .failed
        }
        // Any that was taken restores, whatever comes after it (apps review M4).
        var done: HostedPurchaseOutcome?
        var other = HostedPurchaseOutcome.nothingToRestore
        for receipt in await store.currentEntitlements() {
            let outcome = await post(receipt)
            if case .done = outcome { done = outcome } else { other = outcome }
        }
        return done ?? other
    }

    /// Finishes only what Central took, or bound to another account for good. Any other refusal
    /// (billing not offered, a verifier's, a suspension) leaves a charge Central didn't take, so it
    /// stays unfinished and is posted again at the next launch (apps review M1).
    private func post(_ receipt: HostedPurchaseReceipt) async -> HostedPurchaseOutcome {
        guard await inFlight.begin(receipt.id) else { return .notRecorded }
        let outcome = await postOnce(receipt)
        await inFlight.end(receipt.id)
        return outcome
    }

    private func postOnce(_ receipt: HostedPurchaseReceipt) async -> HostedPurchaseOutcome {
        do {
            let status = try await central.registerApple(signedTransaction: receipt.signedTransaction)
            await store.finish(receipt)
            return .done(status)
        } catch HostedCentralError.refused(.purchaseElsewhere) {
            await store.finish(receipt)
            return .elsewhere
        } catch {
            return .notRecorded
        }
    }
}
