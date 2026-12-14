import SwiftUI
import XCTest
@testable import PlainpostCore
import PlainpostDB
@testable import PlainpostUI
import PlainpostCoreTestSupport

@MainActor
final class BlockSenderSheetTests: XCTestCase {
    private func makeOperations(rules: Box<[MailRule]>) -> BlockRuleOperations {
        BlockRuleOperations(
            rules: { rules.value },
            save: { rules.value.append($0) },
            delete: { id in rules.value.removeAll { $0.id == id } },
            previewExisting: { rule in MailRuleExistingPreview(ruleID: rule.id, matches: [], countsByAccount: [:]) },
            applyExisting: { rule, _ in
                MailRuleRun(id: "r", ruleID: rule.id, messageIDs: [], totalItemCount: 0, enqueuedItemCount: 0,
                            completedItemCount: 0, failedItemCount: 0)
            },
            cancelExisting: { _ in MailRuleRunCancellation(restored: 0, alreadyMoved: 0) },
                policy: TestCoreGrammar.mailRules
        )
    }

    func testTheSessionWiresBlockAndUnblockIntoTheMessageMenu() {
        let rules = Box<[MailRule]>([])
        let session = MailSession.make(blockRuleOperations: makeOperations(rules: rules))
        let extensions = session.messageMenuExtensions

        XCTAssertNotNil(extensions.block)
        XCTAssertNotNil(extensions.unblock)
        extensions.block?(.sender("bob@x.com"), "m1")
        XCTAssertEqual(session.blockSender.sheet?.title, "Block bob@x.com?")
        session.blockSender.confirm()
        let ruleID = extensions.blockRuleID("bob@x.com", AccountID("acc_a"))
        XCTAssertNotNil(ruleID)
        extensions.unblock?(ruleID!)
        XCTAssertNil(extensions.blockRuleID("bob@x.com", AccountID("acc_a")))
    }

    func testTheSessionRefusesBlockingTheUsersOwnAddressOrDomain() {
        let rules = Box<[MailRule]>([])
        let accountSetup = AccountSetupViewModel.connectedPreview()
        let session = MailSession.make(accountSetup: accountSetup, blockRuleOperations: makeOperations(rules: rules))
        guard let own = accountSetup.accounts.first?.email.rawValue.lowercased(), let at = own.lastIndex(of: "@") else {
            return XCTFail("the preview setup has an account")
        }
        let domain = String(own[own.index(after: at)...])
        XCTAssertTrue(session.blockSender.ownAddresses().contains(own))

        session.messageMenuExtensions.block?(.sender(own.uppercased()), "m1")
        XCTAssertNil(session.blockSender.sheet, "blocking your own address is refused")
        XCTAssertNotNil(session.blockSender.failure)
        session.blockSender.failure = nil

        session.messageMenuExtensions.block?(.domain(domain), "m1")
        XCTAssertNil(session.blockSender.sheet, "blocking your own domain is refused")
        XCTAssertNotNil(session.blockSender.failure)
        XCTAssertTrue(rules.value.isEmpty)
    }

    #if os(macOS)
    func testTheSheetRendersOnTheMac() {
        let controller = BlockSenderController(operations: makeOperations(rules: Box([])))
        controller.begin(target: .domain("x.com"), messageID: "m1")
        let host = NSHostingView(rootView: BlockSenderSheet(controller: controller, model: controller.sheet!))
        host.frame = NSRect(x: 0, y: 0, width: 460, height: 240)
        host.layoutSubtreeIfNeeded()
        XCTAssertGreaterThan(host.fittingSize.height, 80)
    }
    #endif
}

private final class Box<T> {
    var value: T
    init(_ value: T) { self.value = value }
}
