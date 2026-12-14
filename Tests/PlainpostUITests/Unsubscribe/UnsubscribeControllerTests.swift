import Combine
import Foundation
import PlainpostCoreBridge
import XCTest
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI

@MainActor
final class UnsubscribeControllerTests: XCTestCase {
    /// Rules evaluate in the Go core, as in the apps. Without it they degrade to "no rule matched",
    /// and a test that a rule doesn't match (or doesn't silence) would pass without evaluating.
    override func setUp() async throws {
        try await super.setUp()
        PlainpostCoreRuntime.startForTesting()
    }

    private final class FakeHTTP: UnsubscribeHTTPClient, @unchecked Sendable {
        private let lock = NSLock()
        private var _posted: [URL] = []
        private var held: CheckedContinuation<Void, Never>?
        private var released = false
        let outcome: UnsubscribeOutcome
        /// The POST waits for `release()`, as a slow server does.
        let suspends: Bool

        init(outcome: UnsubscribeOutcome, suspends: Bool = false) {
            self.outcome = outcome
            self.suspends = suspends
        }

        var posted: [URL] { lock.withLock { _posted } }

        func release() {
            let continuation = lock.withLock { () -> CheckedContinuation<Void, Never>? in
                released = true
                defer { held = nil }
                return held
            }
            continuation?.resume()
        }

        func postOneClick(_ url: URL) async -> UnsubscribeOutcome {
            lock.withLock { _posted.append(url) }
            if suspends {
                await withCheckedContinuation { continuation in
                    let resumeNow = lock.withLock { () -> Bool in
                        if released { return true }
                        held = continuation
                        return false
                    }
                    if resumeNow { continuation.resume() }
                }
            }
            return outcome
        }
    }

    @MainActor
    private final class Fake {
        var listUnsubscribe: ListUnsubscribe?
        var unsubscribed: [String: String] = [:]
        var markError: Error?
        var sent: [(email: UnsubscribeEmail, accountID: AccountID)] = []
        var sendOutcome: UnsubscribeEmailOutcome = .sent
        var opened: [URL] = []
        /// The sender's Inbox mail, as the runtime finds it: a Direct and a Sync Node account's.
        var inbox: [String: [String]] = ["news@shop.com": ["msg_direct_1", "msg_node_1"]]
        var inboxReads: [String] = []
        var doneBatches: [[String]] = []

        func connect(_ controller: UnsubscribeController) {
            controller.listUnsubscribe = { _ in self.listUnsubscribe }
            controller.accountID = { _ in AccountID("acc_a") }
            controller.isUnsubscribed = { self.unsubscribed[$0.lowercased()] != nil }
            controller.markUnsubscribed = { address, method, _ in
                if let error = self.markError { throw error }
                self.unsubscribed[address] = method
            }
            controller.sendEmail = { email, accountID in
                self.sent.append((email, accountID))
                return self.sendOutcome
            }
            controller.existingInboxMessageIDs = { address in
                self.inboxReads.append(address)
                return self.inbox[address] ?? []
            }
            controller.markDone = { self.doneBatches.append($0) }
            controller.openURL = { self.opened.append($0) }
        }
    }

    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let https = URL(string: "https://shop.com/unsub?u=1")!
    private let mailto = URL(string: "mailto:unsub@list.shop.com?subject=Remove%20me&body=Please%20remove%20me")!
    private let storeChanges = PassthroughSubject<MailStoreChangeScope, Never>()

    private func controller(_ fake: Fake, http: FakeHTTP = FakeHTTP(outcome: .unsubscribed)) -> UnsubscribeController {
        let controller = UnsubscribeController(
            http: http, now: { self.now },
            storeChanges: storeChanges.eraseToAnyPublisher()
        )
        fake.connect(controller)
        return controller
    }

    func testPlanOrder() {
        XCTAssertEqual(
            UnsubscribePlan.method(for: ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: true)),
            .oneClick(https)
        )
        XCTAssertEqual(
            UnsubscribePlan.method(for: ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: false)),
            .mailto(mailto)
        )
        XCTAssertEqual(
            UnsubscribePlan.method(for: ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: false)),
            .browser(https)
        )
        XCTAssertEqual(
            UnsubscribePlan.method(for: ListUnsubscribe(httpsURL: nil, mailto: mailto, oneClick: false)),
            .mailto(mailto)
        )
        XCTAssertNil(UnsubscribePlan.method(for: ListUnsubscribe(httpsURL: nil, mailto: nil, oneClick: true)))
        // A mailto without one usable address falls through to the browser.
        let hostile = URL(string: "mailto:%22Ann%22%20%3Cann@x.com%3E")!
        XCTAssertEqual(
            UnsubscribePlan.method(for: ListUnsubscribe(httpsURL: https, mailto: hostile, oneClick: false)),
            .browser(https)
        )
    }

    func testSheetCopyNamesTheSenderAndTheMethod() {
        let fake = Fake()
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        XCTAssertEqual(controller.sheet?.title, "Unsubscribe from news@shop.com?")
        XCTAssertEqual(controller.sheet?.methodLine, "Plainpost will ask shop.com to stop sending you mail.")
        XCTAssertEqual(controller.sheet?.markExistingDone, true, "the checkbox is ticked by default")

        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: false)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        XCTAssertEqual(controller.sheet?.methodLine, "Plainpost will send an unsubscribe email to unsub@list.shop.com.")

        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: false)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        XCTAssertEqual(controller.sheet?.methodLine, "Plainpost will open the unsubscribe page in your browser.")
    }

    func testOneClickSuccessRemembersAndMarksExistingDone() async {
        let fake = Fake()
        let http = FakeHTTP(outcome: .unsubscribed)
        let controller = controller(fake, http: http)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "News@Shop.com")
        XCTAssertTrue(http.posted.isEmpty, "nothing is posted before the confirmation")

        await controller.confirm(markExistingDone: true)

        XCTAssertNil(controller.sheet)
        XCTAssertEqual(http.posted, [https])
        XCTAssertEqual(fake.unsubscribed, ["news@shop.com": "oneClick"])
        XCTAssertEqual(fake.inboxReads, ["news@shop.com"])
        XCTAssertEqual(fake.doneBatches, [["msg_direct_1", "msg_node_1"]], "one Done batch, with its own toast and Undo")
        XCTAssertEqual(controller.toast?.title, "Unsubscribed from news@shop.com")
        XCTAssertNil(controller.toast?.openURL)
        XCTAssertTrue(fake.opened.isEmpty)
        XCTAssertTrue(fake.sent.isEmpty)
    }

    /// A Sync Node account's Inbox mail is marked Done like a Direct account's: both go in the
    /// one Done batch, which sends the Node account's Done to its Node.
    func testExistingMailOnASyncNodeAccountIsMarkedDoneToo() async {
        let fake = Fake()
        fake.inbox = ["news@shop.com": ["msg_node_1", "msg_node_2"]]
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: true)
        controller.begin(messageID: "msg_node_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: true)
        XCTAssertEqual(fake.doneBatches, [["msg_node_1", "msg_node_2"]])
    }

    func testUncheckedLeavesExistingMail() async {
        let fake = Fake()
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: false)
        XCTAssertEqual(fake.unsubscribed, ["news@shop.com": "oneClick"])
        XCTAssertTrue(fake.inboxReads.isEmpty)
        XCTAssertTrue(fake.doneBatches.isEmpty)
        XCTAssertEqual(controller.toast?.title, "Unsubscribed from news@shop.com")
    }

    func testNoInboxMailMeansNoDone() async {
        let fake = Fake()
        fake.inbox = [:]
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: true)
        XCTAssertTrue(fake.doneBatches.isEmpty)
    }

    /// The sheet stays up, working, while the POST runs; it goes once the outcome is known.
    func testSheetShowsProgressUntilTheOneClickAnswers() async throws {
        let fake = Fake()
        let http = FakeHTTP(outcome: .unsubscribed, suspends: true)
        let controller = controller(fake, http: http)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        let sheetID = controller.sheet?.id
        let confirming = Task { await controller.confirm(markExistingDone: true) }
        for _ in 0..<500 where http.posted.isEmpty { try await Task.sleep(for: .milliseconds(2)) }
        XCTAssertEqual(http.posted, [https])
        XCTAssertEqual(controller.sheet?.id, sheetID, "the sheet stays up")
        XCTAssertEqual(controller.sheet?.isWorking, true)
        XCTAssertNil(controller.toast)
        controller.cancel()
        XCTAssertNotNil(controller.sheet, "Cancel does nothing while it works")
        await controller.confirm(markExistingDone: true)
        XCTAssertEqual(http.posted.count, 1, "a second confirm doesn't post again")

        http.release()
        await confirming.value
        XCTAssertNil(controller.sheet)
        XCTAssertEqual(controller.toast?.title, "Unsubscribed from news@shop.com")
    }

    func testMailtoSendsHeadlessAfterConfirm() async {
        let fake = Fake()
        let http = FakeHTTP(outcome: .unsubscribed)
        let controller = controller(fake, http: http)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: false)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        XCTAssertTrue(fake.sent.isEmpty, "nothing is sent without the confirmation")

        await controller.confirm(markExistingDone: false)

        XCTAssertEqual(fake.sent.map(\.email), [
            UnsubscribeEmail(to: "unsub@list.shop.com", subject: "Remove me", body: "Please remove me"),
        ])
        XCTAssertEqual(fake.sent.map(\.accountID), [AccountID("acc_a")])
        XCTAssertTrue(http.posted.isEmpty)
        XCTAssertEqual(fake.unsubscribed, ["news@shop.com": "mailto"])
        XCTAssertEqual(controller.toast?.title, "Unsubscribed from news@shop.com")

        // Several addresses in the link: only the first is written to. No subject: "Unsubscribe".
        fake.unsubscribed = [:]
        fake.listUnsubscribe = ListUnsubscribe(
            httpsURL: nil, mailto: URL(string: "mailto:a@list.com,b@list.com")!, oneClick: false
        )
        controller.begin(messageID: "msg_2", sender: "other@shop.com")
        await controller.confirm(markExistingDone: false)
        XCTAssertEqual(fake.sent.last?.email, UnsubscribeEmail(to: "a@list.com", subject: "Unsubscribe", body: ""))
    }

    func testMailtoParsing() {
        XCTAssertEqual(
            UnsubscribeEmail(mailto: URL(string: "mailto:x%40list.com?to=y@list.com&SUBJECT=unsubscribe%20me&body=a%0Ab")!),
            UnsubscribeEmail(to: "x@list.com", subject: "unsubscribe me", body: "a b")
        )
        XCTAssertNil(UnsubscribeEmail(mailto: URL(string: "mailto:?subject=hi&to=y@list.com")!), "no address of its own")
        XCTAssertNil(UnsubscribeEmail(mailto: URL(string: "https://shop.com")!))
    }

    /// A list can't use the mailto link to write to anyone else, or to add header lines.
    func testHostileMailtoReachesOneAddressOrNone() {
        let cases: [(String, UnsubscribeEmail?)] = [
            ("mailto:unsub@list.com?to=victim@x.com&cc=c@x.com&bcc=b@x.com",
             UnsubscribeEmail(to: "unsub@list.com", subject: "Unsubscribe", body: "")),
            ("mailto:unsub@list.com%0D%0ABcc:%20victim@x.com", nil),
            ("mailto:unsub@list.com%0ABcc:victim@x.com", nil),
            ("mailto:%22Unsub%22%20%3Cunsub@list.com%3E", nil),
            ("mailto:unsub@list.com%3Bvictim@x.com", nil),
            ("mailto:unsub", nil),
            ("mailto:a@b@c.com", nil),
            ("mailto:unsub@list.com?subject=Hi%0D%0ABcc:%20victim@x.com&body=one%0D%0Atwo",
             UnsubscribeEmail(to: "unsub@list.com", subject: "Hi Bcc: victim@x.com", body: "one two")),
        ]
        for (link, expected) in cases {
            let email = UnsubscribeEmail(mailto: URL(string: link)!)
            XCTAssertEqual(email, expected, link)
            if let email {
                XCTAssertFalse(email.subject.contains("\r") || email.subject.contains("\n"), link)
                XCTAssertFalse(email.body.contains("\r") || email.body.contains("\n"), link)
            }
        }
    }

    func testMailtoSendFailureSaysSoAndForgetsNothing() async {
        let fake = Fake()
        let controller = controller(fake)
        controller.sendEmail = { _, _ in throw PlainpostError.validationFailed("SMTP down") }
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: false)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: true)
        XCTAssertNil(controller.sheet)
        XCTAssertEqual(controller.toast?.title, "Couldn't unsubscribe automatically")
        XCTAssertEqual(controller.toast?.openURL, https)
        XCTAssertTrue(fake.unsubscribed.isEmpty)
        XCTAssertTrue(fake.doneBatches.isEmpty)
    }

    /// A send whose delivery is uncertain may well have gone: it counts as sent.
    func testUncertainSendCountsAsSent() async {
        let fake = Fake()
        fake.sendOutcome = .uncertain
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: false)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: true)
        XCTAssertEqual(fake.unsubscribed, ["news@shop.com": "mailto"])
        XCTAssertEqual(fake.doneBatches.count, 1)
        XCTAssertEqual(controller.toast?.title, "Unsubscribe email sent")
    }

    func testBrowserOpensURL() async {
        let fake = Fake()
        let http = FakeHTTP(outcome: .unsubscribed)
        let controller = controller(fake, http: http)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: false)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        XCTAssertTrue(fake.opened.isEmpty)
        await controller.confirm(markExistingDone: true)
        XCTAssertEqual(fake.opened, [https])
        XCTAssertTrue(http.posted.isEmpty, "a link without List-Unsubscribe-Post is never posted to")
        XCTAssertEqual(fake.unsubscribed, ["news@shop.com": "browser"])
        XCTAssertEqual(fake.doneBatches, [["msg_direct_1", "msg_node_1"]])
    }

    func testFailureOffersOpenLink() async {
        let fake = Fake()
        let controller = controller(fake, http: FakeHTTP(outcome: .failed))
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: true)

        XCTAssertNil(controller.sheet)
        XCTAssertEqual(controller.toast?.title, "Couldn't unsubscribe automatically")
        XCTAssertEqual(controller.toast?.openURL, https)
        XCTAssertTrue(fake.unsubscribed.isEmpty, "a failed unsubscribe isn't remembered")
        XCTAssertTrue(fake.doneBatches.isEmpty, "existing mail stays when the unsubscribe failed")

        controller.openFailedLink()
        XCTAssertEqual(fake.opened, [https])
        XCTAssertNil(controller.toast)
    }

    /// Unsubscribing makes no rule: the controller has no way to save one, and existing mail
    /// goes through Done, not a rule run.
    func testNeverMutes() async {
        let fake = Fake()
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: true)
        XCTAssertEqual(fake.doneBatches.count, 1)
        XCTAssertFalse(Mirror(reflecting: controller).children.contains { $0.value is BlockRuleOperations },
                       "Unsubscribe holds no rule store")
    }

    func testNotOfferedOnceUnsubscribed() async {
        let fake = Fake()
        let controller = controller(fake)
        XCTAssertFalse(controller.offers(messageID: "msg_1", sender: "news@shop.com"), "no List-Unsubscribe")
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        XCTAssertNil(controller.sheet)

        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: true)
        XCTAssertTrue(controller.offers(messageID: "msg_1", sender: "news@shop.com"))
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: false)

        XCTAssertFalse(controller.offers(messageID: "msg_1", sender: "NEWS@shop.com"))
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        XCTAssertNil(controller.sheet)
    }

    /// Another window's unsubscribe (a store change signal) takes this window's offer away.
    func testAnotherWindowsUnsubscribeTakesTheOfferAway() {
        let fake = Fake()
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: true)
        XCTAssertTrue(controller.offers(messageID: "msg_1", sender: "news@shop.com"))
        fake.unsubscribed["news@shop.com"] = "oneClick"
        XCTAssertTrue(controller.offers(messageID: "msg_1", sender: "news@shop.com"), "the answer is cached")
        storeChanges.send(.all)
        XCTAssertFalse(controller.offers(messageID: "msg_1", sender: "news@shop.com"))
    }

    /// The unsubscribe happened even if remembering it failed: the toast still says so.
    func testAFailureToRememberStillReportsTheUnsubscribe() async {
        let fake = Fake()
        fake.markError = PlainpostError.validationFailed("disk full")
        let controller = controller(fake)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: nil, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        await controller.confirm(markExistingDone: false)
        XCTAssertEqual(controller.toast?.title, "Unsubscribed from news@shop.com")
        XCTAssertTrue(controller.offers(messageID: "msg_1", sender: "news@shop.com"), "not remembered, so still offered")
    }

    func testCancelSendsNothing() {
        let fake = Fake()
        let http = FakeHTTP(outcome: .unsubscribed)
        let controller = controller(fake, http: http)
        fake.listUnsubscribe = ListUnsubscribe(httpsURL: https, mailto: mailto, oneClick: true)
        controller.begin(messageID: "msg_1", sender: "news@shop.com")
        controller.cancel()
        XCTAssertNil(controller.sheet)
        XCTAssertTrue(http.posted.isEmpty)
        XCTAssertTrue(fake.unsubscribed.isEmpty)
    }
}
