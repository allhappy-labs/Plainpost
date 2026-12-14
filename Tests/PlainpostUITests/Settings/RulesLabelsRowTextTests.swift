import XCTest
@testable import PlainpostCore
@testable import PlainpostUI

/// Rules & Labels' rows and editors, both apps: the words their kit rows show.
final class RulesLabelsRowTextTests: XCTestCase {
    func testARuleRowShowsOffOnlyWhileItIsOff() {
        XCTAssertNil(MailRuleRowText.value(isEnabled: true))
        XCTAssertEqual(MailRuleRowText.value(isEnabled: false), "Off")
        XCTAssertEqual(
            MailRuleRowText.accessibilityLabel("Newsletters", scope: "All Accounts", isEnabled: false, notes: ["Runs on your Mac"]),
            "Newsletters, All Accounts, Off, Runs on your Mac"
        )
    }

    func testARuleRowListsItsNotesUnderItsScope() {
        XCTAssertEqual(MailRuleRowText.subtitle(scope: "Work", notes: []), "Work")
        XCTAssertEqual(MailRuleRowText.subtitle(scope: "Work", notes: ["A", "B"]), "Work\nA\nB")
    }

    func testALabelRowShowsSmartInboxAndAutoDone() throws {
        var label = try MailLabelDefinition.validated(title: "News", description: "d", isSmartInboxEnabled: true, scope: .allAccounts)
        label.autoDone = true
        XCTAssertEqual(MailLabelEditorText.rowValue(label), "Smart Inbox")
        XCTAssertEqual(MailLabelEditorText.rowSubtitle(label, scope: "All Accounts"), "All Accounts · Auto Done")
        label = try MailLabelDefinition.validated(title: "News", description: "", isSmartInboxEnabled: false, scope: .allAccounts)
        XCTAssertNil(MailLabelEditorText.rowValue(label))
        XCTAssertEqual(MailLabelEditorText.rowSubtitle(label, scope: "All Accounts"), "All Accounts")
    }

    /// Auto Done runs in the core on every device: both apps offer the switch with the same words, and a read-only
    /// store hides it.
    func testAutoDoneIsOfferedAlikeOrNowhere() {
        XCTAssertEqual(MailLabelEditorText.autoDoneNote(offersAutoDone: true), "New mail with this label skips the Inbox and is marked Done.")
        XCTAssertNil(MailLabelEditorText.autoDoneNote(offersAutoDone: false), "a read-only store hides it")
    }

    func testTheDescriptionCountsAgainstItsLimit() {
        XCTAssertEqual(MailLabelEditorText.descriptionCount("Receipts"), "8 / 280")
    }

    func testTheMailGroupHasOneOrderOnBothApps() {
        XCTAssertEqual(
            PlainpostSettingsGroup.mailSections(isPhone: true),
            [.general, .inbox, .ai, .signatures, .snippets, .rulesLabels, .privacy]
        )
        XCTAssertFalse(PlainpostSettingsGroup.mailSections(isPhone: false).contains(.signatures), "the iPad has no Signatures")
    }
}
