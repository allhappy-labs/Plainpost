import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

final class ComposerDraftScheduleTests: XCTestCase {
    private let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)

    func testTheBuilderCopiesTheScheduleAndReminderOntoTheDraft() throws {
        let sendAt = Date(timeIntervalSince1970: 1_792_000_000)
        let input = ComposerDraftInput(
            to: "ada@example.com", cc: "", bcc: "", subject: "Plans", bodyPlain: "Hi",
            scheduledSendAt: sendAt, followUpAt: sendAt.addingTimeInterval(86_400), followUpAlerts: false
        )
        let draft = try ComposerDraftBuilder.makeDraft(
            input: input, id: DraftID("drf_a"), accountID: AccountID("acc_node"), from: EmailAddress("me@example.com"), actor: actor
        )
        XCTAssertEqual(draft.scheduledSendAt, sendAt)
        XCTAssertEqual(draft.followUpAt, sendAt.addingTimeInterval(86_400))
        XCTAssertEqual(draft.followUpAlerts, false)
    }

    func testAnOrdinaryInputCarriesNoSchedule() throws {
        let input = ComposerDraftInput(to: "ada@example.com", cc: "", bcc: "", subject: "Plans", bodyPlain: "Hi")
        let draft = try ComposerDraftBuilder.makeDraft(
            input: input, id: DraftID("drf_a"), accountID: AccountID("acc_node"), from: EmailAddress("me@example.com"), actor: actor
        )
        XCTAssertNil(draft.scheduledSendAt)
        XCTAssertNil(draft.followUpAt)
        XCTAssertNil(draft.followUpAlerts)
    }
}
