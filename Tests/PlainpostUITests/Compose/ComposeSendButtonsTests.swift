import PlainpostCore
@testable import PlainpostUI
import XCTest

/// Send and its variants wait for someone to send to: Send later and Remind me (the Mac footer,
/// the iPhone + menu) stay disabled until To, Cc or Bcc holds a valid address, as Send does.
@MainActor
final class ComposeSendButtonsTests: XCTestCase {
    private func newMessage() -> ComposerViewModel {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        composer.subject = "Plans"
        composer.bodyMarkdown = "See you Friday."
        return composer
    }

    func testEverySendVariantWaitsForARecipient() {
        let composer = newMessage()
        XCTAssertFalse(composer.hasValidRecipient)
        XCTAssertFalse(composer.enablesScheduleButtons)
        XCTAssertFalse(composer.canPerformSendAction)
    }

    func testOneValidRecipientInAnyFieldEnablesThem() {
        for field in [\ComposerViewModel.to, \.cc, \.bcc] {
            let composer = newMessage()
            composer[keyPath: field] = "Anna Li <anna@x.example>"
            XCTAssertTrue(composer.hasValidRecipient, "\(field)")
            XCTAssertTrue(composer.enablesScheduleButtons, "\(field)")
        }
    }

    func testTextThatIsNotAnAddressIsNoRecipient() {
        let composer = newMessage()
        composer.to = "anna"
        XCTAssertFalse(composer.hasValidRecipient)
        XCTAssertFalse(composer.enablesScheduleButtons)
        composer.to = "anna, ben@x.example"
        XCTAssertTrue(composer.enablesScheduleButtons, "someone can be scheduled for")
        XCTAssertFalse(composer.canPerformSendAction, "Send still waits for every address to be valid")
    }

    /// r2 review: Send is the accent only once it can act. The rule lives in the model, so the
    /// Mac capsule and the shared circle (iPhone, iPad, narrow Mac) agree: a valid recipient and
    /// something to send, text or an attachment on its own.
    func testSendLightsWithARecipientAndTextOrAnAttachment() {
        let composer = newMessage()
        composer.to = "Anna Li <anna@x.example>"
        XCTAssertTrue(composer.hasSendableContent)
        XCTAssertTrue(composer.canPerformSendAction)

        composer.bodyMarkdown = "  \n "
        XCTAssertFalse(composer.hasSendableContent, "white space isn't a message")
        XCTAssertFalse(composer.canPerformSendAction)

        composer.attachments = [DraftAttachment(id: "a1", filename: "plan.pdf", mimeType: "application/pdf", data: Data(count: 10))]
        XCTAssertTrue(composer.hasSendableContent, "an attachment on its own can be sent")
        XCTAssertTrue(composer.canPerformSendAction)
    }

    /// r3 review (every round since r0): Send is the filled accent capsule, 24 pt tall with 14 pt (r10)
    /// either side, its word 13 pt, the full accent fill with its white label. Since r8 the
    /// compose Send is always lit (`beginSend()`); the neutral grey look stays for Ask's circle.
    func testDisabledSendIsNeutralGreyAndEnabledSendIsTheFullAccent() {
        // The capsule is the kit's small primary (`.plainpost(.primary, size: .small, shape: .capsule)`).
        #if os(macOS)
        XCTAssertEqual(PlainpostButtonMetrics.height(.small), 24)
        #endif
        XCTAssertEqual(PlainpostButtonMetrics.horizontalPadding(.small, role: .primary), 14)
        let enabled = PrimaryActionLook.look(canAct: true)
        XCTAssertEqual(enabled, .enabled)
        XCTAssertEqual(enabled.fill, PlainpostTokens.Palette.accentFill)
        XCTAssertEqual(enabled.label, PlainpostTokens.Palette.onAccent)
        XCTAssertTrue(enabled.castsShadow)
        let disabled = PrimaryActionLook.look(canAct: false)
        XCTAssertEqual(disabled.fill, PlainpostTokens.Palette.disabledFill)
        XCTAssertEqual(disabled.label, PlainpostTokens.Palette.disabledLabel)
        XCTAssertFalse(disabled.castsShadow)
    }

    /// Send later and Remind me take a press whether or not there's a recipient (they read as
    /// enabled secondary actions); with no one to send to the press says so instead of opening.
    func testSchedulePressWithoutARecipientSaysSoAndOpensNothing() {
        let composer = newMessage()
        XCTAssertTrue(composer.takesSchedulePress)
        XCTAssertFalse(composer.beginScheduling())
        XCTAssertEqual(composer.displayStatusMessage, ComposerViewModel.scheduleNeedsRecipientNotice)
        composer.to = "Anna Li <anna@x.example>"
        XCTAssertNotEqual(composer.displayStatusMessage, ComposerViewModel.scheduleNeedsRecipientNotice,
                          "adding a recipient clears the notice")
        XCTAssertTrue(composer.beginScheduling())
    }

    /// Decided in r8 (all three r7 reviewers: a grey Send read weaker than Send later): Send is
    /// always the lit accent, and a press with nothing it can send sends nothing and says what's
    /// missing where the status shows. The notice follows the draft and goes once it can send.
    /// One rule for the Mac capsule and circle, the iPhone circle and ⌘↩.
    func testSendPressWithNothingToSendSaysWhatIsMissing() {
        let composer = ComposerViewModel.preview()
        composer.prepareNewMessage()
        XCTAssertNil(composer.sendNotice, "nothing is said before a press")
        XCTAssertFalse(composer.beginSend())
        XCTAssertEqual(composer.sendNotice, ComposerViewModel.scheduleNeedsRecipientNotice)
        XCTAssertEqual(composer.displayStatusMessage, "Add a recipient first.")

        composer.to = "anna, "
        composer.to = "Anna Li <anna@x.example>"
        XCTAssertEqual(composer.sendNotice, ComposerViewModel.sendNeedsSubjectNotice, "it moves to the next thing missing")
        composer.subject = "Plans"
        XCTAssertEqual(composer.sendNotice, ComposerViewModel.sendNeedsContentNotice)
        composer.bodyMarkdown = "See you Friday."
        XCTAssertNil(composer.sendNotice, "it goes once the message can be sent")

        composer.bodyMarkdown = ""
        XCTAssertNil(composer.sendNotice, "once gone it stays gone until Send is pressed again")
        composer.bodyMarkdown = "See you Friday."
        XCTAssertTrue(composer.beginSend())
        XCTAssertNil(composer.sendNotice)
    }

    func testSendPressWithAnAddressThatIsNotOneAsksToCheckIt() {
        let composer = newMessage()
        composer.to = "anna, ben@x.example"
        XCTAssertFalse(composer.beginSend())
        XCTAssertEqual(composer.sendNotice, ComposerViewModel.sendNeedsValidAddressesNotice)
    }

    func testSendLaterAndRemindMeFollowRecipientsNotSend() {
        let composer = newMessage()
        composer.bodyMarkdown = ""
        XCTAssertFalse(composer.enablesScheduleButtons, "no one to send to")

        composer.to = "Anna Li <anna@x.example>"
        XCTAssertFalse(composer.canPerformSendAction)
        XCTAssertTrue(composer.enablesScheduleButtons, "they open before there's text")
    }

    func testTheWindowTitleMirrorsTheSubject() {
        XCTAssertEqual(ComposeWindowTitle.text(subject: ""), "New Message")
        XCTAssertEqual(ComposeWindowTitle.text(subject: "   "), "New Message")
        XCTAssertEqual(ComposeWindowTitle.text(subject: " Q4 roadmap "), "Q4 roadmap")
    }
}
