import Foundation
import XCTest
@testable import PlainpostAccountRuntime
import PlainpostAccountProtocol
@testable import PlainpostUI
import PlainpostCore

final class PlainpostSyncPausedTests: XCTestCase {
    private let date = Date(timeIntervalSince1970: 1_900_000_000)

    func testBannerShowsWhenHostedStateIsPaused() throws {
        let content = try XCTUnwrap(PlainpostSyncPausedBannerContent(notice: .paused(erasesAt: nil)))
        XCTAssertEqual(content.title, "Plainpost Sync is paused.")
        XCTAssertEqual(content.detail, "Your mail stays in your email account.")
    }

    func testBannerShowsTheEraseDate() throws {
        let content = try XCTUnwrap(PlainpostSyncPausedBannerContent(notice: .paused(erasesAt: date)))
        XCTAssertEqual(content.detail, "Your mail stays in your email account. Your Plainpost Sync data is erased on \(date.formatted(date: .long, time: .omitted)) unless you renew.")
    }

    func testBannerHiddenOnYourOwnServer() {
        // A Node that isn't hosted has no `hosted` member, so there is no notice.
        XCTAssertNil(PlainpostSyncPausedBannerContent(notice: nil))
    }

    func testBannerHiddenDuringGrace() {
        XCTAssertNil(PlainpostSyncPausedBannerContent(notice: .grace(pausesAt: date), renew: .purchase))
    }

    func testRenewHiddenWithoutBilling() {
        XCTAssertEqual(PlainpostSyncPausedBannerContent(notice: .paused(erasesAt: date))?.renew, PlainpostSyncBillingAction.none)
        XCTAssertEqual(PlainpostSyncPausedBannerContent(notice: .paused(erasesAt: date), renew: .purchase)?.renew, .purchase)
    }

    // MARK: Renew and Update payment, by platform and source (P3-6 Task 3)

    private func billing(_ kind: HostedBilling.Source.Kind? = nil, state: HostedBilling.Source.State = .active, offered: Bool = true) -> HostedBilling {
        HostedBilling(accountID: nil, offered: offered, products: offered ? ["hosted_monthly"] : [], sources: kind.map { [HostedBilling.Source(kind: $0, product: "hosted_monthly", state: state, renewsAt: nil, autoRenew: true)] } ?? [], payingTwice: false, manage: nil)
    }

    private func action(_ platform: AccountPlatform, _ billing: HostedBilling?, pausesAt: Date? = nil) -> PlainpostSyncBillingAction {
        PlainpostSyncBillingAction.action(platform: platform, billing: billing, pausesAt: pausesAt)
    }

    func testIPhoneAppleSourceManagesAndAnEndedOneBuys() {
        XCTAssertEqual(action(.ios, billing(.apple)), .manageSubscriptions)
        XCTAssertEqual(action(.ios, billing(.apple, state: .grace)), .manageSubscriptions)
        XCTAssertEqual(action(.ios, billing(.apple, state: .ended)), .purchase)
    }

    /// Text only, with no button or link: a purchase route on iPhone breaks 3.1.1 and 3.1.3.
    func testIPhoneWebSourceIsTextOnly() {
        let text = PlainpostSyncCopy.webRenewalOnIPhone(until: date)
        XCTAssertEqual(action(.ios, billing(.web, state: .grace), pausesAt: date), .text(text))
        XCTAssertEqual(text, "We couldn’t renew Plainpost Sync. It keeps working until \(date.formatted(date: .long, time: .omitted)).")
        for word in ["http", "$", "price", "plainpost.dev", "web", "buy"] {
            XCTAssertFalse(text.lowercased().contains(word), word)
        }
    }

    /// Apps review I2: a web plan renewing as it should says nothing of renewing on iPhone. Only a
    /// renewal that failed, which Central says per plan, is "couldn't renew".
    func testIPhoneHealthyWebSourceSaysNothingOfRenewing() {
        XCTAssertEqual(action(.ios, billing(.web, state: .active)), PlainpostSyncBillingAction.none)
        XCTAssertEqual(action(.ios, billing(.web, state: .trial)), PlainpostSyncBillingAction.none)
        XCTAssertEqual(action(.ios, billing(.web, state: .grace), pausesAt: date), .text(PlainpostSyncCopy.webRenewalOnIPhone(until: date)))
    }

    func testIPhoneWithNoSourceBuysInTheApp() {
        XCTAssertEqual(action(.ios, billing()), .purchase)
    }

    func testMacAppleSourceSaysWhereToManageIt() {
        XCTAssertEqual(action(.macos, billing(.apple)), .text("Manage it in the App Store on your iPhone."))
    }

    func testMacWebSourceOpensThePortalAndNoSourceTheCheckout() {
        XCTAssertEqual(action(.macos, billing(.web)), .portal)
        XCTAssertEqual(action(.macos, billing()), .checkout)
        XCTAssertEqual(action(.macos, billing(.web, state: .ended)), .checkout)
    }

    func testUpdatePaymentHiddenWithoutBilling() {
        XCTAssertEqual(action(.ios, nil), PlainpostSyncBillingAction.none)
        XCTAssertEqual(action(.macos, nil), PlainpostSyncBillingAction.none)
        XCTAssertEqual(action(.ios, billing(offered: false)), PlainpostSyncBillingAction.none)
        XCTAssertEqual(action(.macos, billing(offered: false)), PlainpostSyncBillingAction.none)
    }

    func testPayingTwiceRowShowsManage() {
        XCTAssertEqual(PlainpostSyncCopy.payingTwice, "You’re paying twice")
        var both = billing(.web)
        both.payingTwice = true
        XCTAssertEqual(action(.macos, both), .portal)
    }

    /// Apps review I3: the add-on bought on the web beside a plan from the App Store. The Mac's
    /// Manage reaches the web one, and iPhone says where, with no link and no purchase route.
    func testPayingTwiceWithTheAddOnOnTheWebReachesIt() {
        let hosted = HostedBilling.Source(kind: .apple, product: "hosted_monthly", state: .active, renewsAt: date, autoRenew: true)
        let addOn = HostedBilling.Source(kind: .web, product: "push_monthly", state: .active, renewsAt: date, autoRenew: true)
        let both = HostedBilling(accountID: nil, offered: false, products: [], sources: [hosted, addOn], payingTwice: true, manage: "web")
        XCTAssertEqual(PlainpostSyncBillingAction.manageActions(platform: .macos, billing: both), [.portal])
        XCTAssertEqual(PlainpostSyncBillingAction.manageActions(platform: .ios, billing: both), [.manageSubscriptions, .text(PlainpostSyncCopy.payingTwiceOnIPhone)])
        XCTAssertEqual(PlainpostSyncCopy.payingTwiceOnIPhone, "Manage the other one on your Mac. Its receipt email says how too.")
        for word in ["http", "$", "price", "plainpost.dev", "web", "buy", "stripe"] {
            XCTAssertFalse(PlainpostSyncCopy.payingTwiceOnIPhone.lowercased().contains(word), word)
        }
        var once = both
        once.payingTwice = false
        XCTAssertEqual(PlainpostSyncBillingAction.manageActions(platform: .ios, billing: once), [.manageSubscriptions])
        XCTAssertEqual(PlainpostSyncBillingAction.manageActions(platform: .macos, billing: once), [.text(PlainpostSyncCopy.appleRenewalOnMac)])
    }

    // MARK: Trial words and the cancel rule (apps review I1, M8)

    /// The Mac shows a trial only when Central says its checkout gives one.
    func testTheMacSaysATrialOnlyWhenCentralDoes() {
        var offer = billing()
        XCTAssertNil(PlainpostSyncCopy.webTrialLine(offer))
        offer.trialDays = 30
        XCTAssertEqual(PlainpostSyncCopy.webTrialLine(offer), "Free for 30 days. You see the price before you pay.")
        XCTAssertNil(PlainpostSyncCopy.webTrialLine(nil))
    }

    /// An iPhone not eligible for the App Store's offer reads the price alone.
    func testAnIneligibleOfferReadsThePriceAlone() {
        XCTAssertEqual(PlainpostSyncCopy.offerLine(HostedOffer(product: "hosted_monthly", displayPrice: "$3.99", period: "month", freeTrialDays: nil)), "$3.99/month. Cancel anytime in Settings.")
    }

    /// The web merchant stops a renewal any time before it, not a day ahead as the App Store does.
    func testTheMacsCancelRuleIsTheWebs() {
        XCTAssertEqual(PlainpostSyncCopy.autoRenewStatement(platform: .ios), "Your subscription renews automatically until you cancel it, at least a day before the period ends.")
        XCTAssertEqual(PlainpostSyncCopy.autoRenewStatement(platform: .macos), "Your subscription renews automatically until you cancel it, any time before it renews.")
    }

    // MARK: Beta's end (P3-5 Task 4)

    func testBetaEndingBannerHasNoPrice() throws {
        let content = try XCTUnwrap(PlainpostSyncBetaBannerContent(endsAt: date, billing: billing()))
        XCTAssertEqual(content.detail, "Your free Plainpost Sync beta ends on \(date.formatted(date: .long, time: .omitted)). Choose a plan to keep using it. Your mail stays in your email account.")
        for word in ["$", "price", "http", "plainpost.dev"] {
            XCTAssertFalse(content.detail.lowercased().contains(word), word)
        }
        XCTAssertTrue(content.offersPlan)
    }

    func testBetaBannerHiddenWithBillingOffOrAPlan() {
        XCTAssertNil(PlainpostSyncBetaBannerContent(endsAt: date, billing: nil))
        XCTAssertNil(PlainpostSyncBetaBannerContent(endsAt: nil, billing: billing()))
        XCTAssertNil(PlainpostSyncBetaBannerContent(endsAt: date, billing: billing(.apple)))
    }

    // MARK: Plan row, add-on, erase and move words (P3-6 Tasks 4 and 5)

    func testPlanRowShowsTrialEnd() {
        let source = HostedBilling.Source(kind: .apple, product: "hosted_yearly", state: .trial, renewsAt: date, autoRenew: true)
        XCTAssertEqual(PlainpostSyncCopy.planRow(source), "Yearly. Free until \(date.formatted(date: .long, time: .omitted))")
        let paid = HostedBilling.Source(kind: .web, product: "hosted_monthly", state: .active, renewsAt: date, autoRenew: true)
        XCTAssertEqual(PlainpostSyncCopy.planRow(paid), "Monthly. Renews on \(date.formatted(date: .long, time: .omitted))")
    }

    func testMacOffersTheAddOnOnOwnServer() {
        let offered = HostedBilling(accountID: nil, offered: true, products: ["push_monthly", "push_yearly"], sources: [], payingTwice: false, manage: nil)
        XCTAssertEqual(PlainpostSyncBillingAction.addOnProduct(platform: .macos, billing: offered), "push_monthly")
    }

    func testIPhoneNeverOffersTheAddOn() {
        let offered = HostedBilling(accountID: nil, offered: true, products: ["push_monthly"], sources: [], payingTwice: false, manage: nil)
        XCTAssertNil(PlainpostSyncBillingAction.addOnProduct(platform: .ios, billing: offered))
    }

    func testAddOnNotOfferedWithBillingOff() {
        XCTAssertNil(PlainpostSyncBillingAction.addOnProduct(platform: .macos, billing: nil))
        XCTAssertNil(PlainpostSyncBillingAction.addOnProduct(platform: .macos, billing: billing()))
    }

    /// A link made before the add-on date keeps push for nothing: it reads On, and Turn On, the
    /// Mac's only way to the add-on's checkout, isn't there even while the add-on is on sale.
    func testGrandfatheredShowsOnWithNoOffer() {
        let offered = HostedBilling(accountID: nil, offered: true, products: ["push_monthly", "push_yearly"], sources: [], payingTwice: false, manage: nil)
        XCTAssertNotNil(PlainpostSyncBillingAction.addOnProduct(platform: .macos, billing: offered))
        let grandfathered = [CentralLinkCapability.push]
        XCTAssertEqual(NodeAccountCopy.notificationsOwnServerLine(features: grandfathered, wording: .selfHost), "Notifications for your own server are on")
        XCTAssertFalse(NodeAccountCopy.notificationsOffersTurnOn(features: grandfathered, wording: .selfHost))
    }

    /// Settings lists both plans and says so when the add-on runs beside a hosted plan.
    func testAddOnBesideHostedShowsPayingTwice() {
        let hosted = HostedBilling.Source(kind: .web, product: "hosted_monthly", state: .active, renewsAt: date, autoRenew: true)
        let addOn = HostedBilling.Source(kind: .web, product: "push_monthly", state: .active, renewsAt: date, autoRenew: true)
        let both = HostedBilling(accountID: nil, offered: true, products: [], sources: [hosted, addOn], payingTwice: true, manage: "web")
        XCTAssertEqual(PlainpostSyncCopy.planLines(both), [PlainpostSyncCopy.planRow(hosted), PlainpostSyncCopy.planRow(addOn), PlainpostSyncCopy.payingTwice])
        XCTAssertEqual(action(.macos, both), .portal, "Manage beside it")
        var once = both
        once.payingTwice = false
        XCTAssertEqual(PlainpostSyncCopy.planLines(once), [PlainpostSyncCopy.planRow(hosted), PlainpostSyncCopy.planRow(addOn)])
        let ended = HostedBilling.Source(kind: .apple, product: "hosted_yearly", state: .ended, renewsAt: nil, autoRenew: false)
        XCTAssertEqual(PlainpostSyncCopy.planLines(HostedBilling(accountID: nil, offered: true, products: [], sources: [ended], payingTwice: false, manage: nil)), [])
        XCTAssertEqual(PlainpostSyncCopy.planLines(nil), [], "nothing with billing off")
    }

    func testEraseWithAppleSourceOffersManage() {
        XCTAssertEqual(PlainpostSyncCopy.eraseSubscriptionLine(billing(.apple)), "Erasing doesn’t cancel your subscription. Manage it in the App Store.")
        XCTAssertTrue(PlainpostSyncCopy.eraseOffersManage(billing(.apple)))
        XCTAssertTrue(PlainpostSyncCopy.eraseConfirmation(billing: billing(.apple)).hasSuffix("Manage it in the App Store."))
    }

    func testEraseWithWebSourceSaysPeriodEnd() {
        XCTAssertEqual(PlainpostSyncCopy.eraseSubscriptionLine(billing(.web)), "Your subscription stops at the end of this period.")
        XCTAssertFalse(PlainpostSyncCopy.eraseOffersManage(billing(.web)))
    }

    func testEraseWithNoSourceSaysNothingExtra() {
        XCTAssertNil(PlainpostSyncCopy.eraseSubscriptionLine(billing()))
        XCTAssertNil(PlainpostSyncCopy.eraseSubscriptionLine(nil))
        XCTAssertNil(PlainpostSyncCopy.eraseSubscriptionLine(billing(.apple, state: .ended)))
        XCTAssertEqual(PlainpostSyncCopy.eraseConfirmation(billing: nil), PlainpostSyncCopy.eraseMessage)
    }

    func testMoveOutSaysTheSubscriptionKeepsRunning() {
        XCTAssertEqual(PlainpostSyncCopy.moveOutSubscriptionLine(billing(.web)), "Your Plainpost Sync subscription keeps running until you cancel it.")
        XCTAssertNil(PlainpostSyncCopy.moveOutSubscriptionLine(billing()))
    }

    /// Apps review I4: only a lapse's erase. The person's own erase, or a start over, leaves a live
    /// plan and an erased tenant too, and nothing renewed or paused then.
    func testRecoveredAfterEraseExplainsOnlyALapse() {
        let erased = HostedTenant(id: "t", state: .erased, step: nil, failure: nil, origin: nil, nodeID: nil, bootstrap: nil, erase: nil, eraseScheduledAt: nil, createdAt: date)
        let chosen = HostedStatus(account: .active, entitlements: [], tenant: erased, trialEndsAt: nil, renewsAt: nil, billing: billing(.apple))
        XCTAssertNil(PlainpostSyncCopy.recoveredAfterErase(chosen), "the person's own erase")
        var lapsed = billing(.apple)
        lapsed.lapseErased = true
        let status = HostedStatus(account: .active, entitlements: [], tenant: erased, trialEndsAt: nil, renewsAt: nil, billing: lapsed)
        XCTAssertEqual(PlainpostSyncCopy.recoveredAfterErase(status), "Your subscription renewed, but your Plainpost Sync data was erased after the pause. Turn on Plainpost Sync to start again.")
        let off = HostedStatus(account: .active, entitlements: [], tenant: erased, trialEndsAt: nil, renewsAt: nil)
        XCTAssertNil(PlainpostSyncCopy.recoveredAfterErase(off))
    }

    /// Words nobody should read: the copy rule, over all of it.
    func testBuyingWordsCarryNoJargon() {
        let words = [PlainpostSyncCopy.subscribeTitle, PlainpostSyncCopy.purchaseElsewhere, PlainpostSyncCopy.purchaseWaiting, PlainpostSyncCopy.purchaseFailed, PlainpostSyncCopy.autoRenewStatement, PlainpostSyncCopy.eraseWebSubscription, PlainpostSyncCopy.eraseAppleSubscription, PlainpostSyncCopy.moveOutSubscription, PlainpostSyncCopy.recoveredAfterEraseText, PlainpostSyncCopy.payingTwiceOnIPhone, PlainpostSyncCopy.paymentNotRecorded, PlainpostSyncCopy.pricesUnavailable, PlainpostSyncCopy.autoRenewStatement(platform: .macos)]
        for text in words {
            for jargon in ["tenant", "node", "central", "webhook", "stripe", "merchant", "source", "entitlement"] {
                XCTAssertFalse(text.lowercased().contains(jargon), "\(text) says \(jargon)")
            }
        }
    }

    @MainActor
    func testServiceNoticeOpensPlainpostSyncSettings() {
        let tapped = expectation(forNotification: PlainpostSyncServiceNoticeTap.notification, object: nil)
        XCTAssertTrue(PlainpostSyncServiceNoticeTap.handle(categoryIdentifier: "PLAINPOST_SERVICE"))
        wait(for: [tapped], timeout: 1)
        _ = PlainpostSyncServiceNoticeTap.consume()
        XCTAssertFalse(PlainpostSyncServiceNoticeTap.consume(), "taken once")
        for other in ["PLAINPOST_MAIL", "PLAINPOST_SNOOZE", ""] {
            XCTAssertFalse(PlainpostSyncServiceNoticeTap.handle(categoryIdentifier: other), other)
        }
        XCTAssertFalse(PlainpostSyncServiceNoticeTap.consume())
    }

    func testGraceSaysTheDate() {
        XCTAssertEqual(PlainpostSyncCopy.grace(pausesAt: date), "We couldn’t renew Plainpost Sync. It keeps working until \(date.formatted(date: .long, time: .omitted)).")
    }
}
