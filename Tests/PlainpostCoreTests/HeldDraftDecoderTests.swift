import XCTest
@testable import PlainpostCore

final class HeldDraftDecoderTests: XCTestCase {
    private let account = AccountID("acc_node")
    private let sendAt = Date(timeIntervalSince1970: 1_792_400_000)

    private func written(markdown: String = "**Hi** Ada", attachments: [DraftAttachment] = []) -> Draft {
        Draft(
            id: DraftID("drf_a"), accountID: account, from: EmailAddress("Me <me@x.test>"),
            to: [EmailAddress("Ada Lovelace <ada@x.test>")], cc: [EmailAddress("grace@x.test")], bcc: [EmailAddress("hidden@x.test")],
            subject: "Plans ☕", bodyPlain: MarkdownEmailRenderer.plainText(from: markdown), bodyMarkdown: markdown,
            createdBy: "local-user", aiGenerated: false, sourceThreadID: nil,
            inReplyTo: "<parent@x.test>", references: ["<root@x.test>", "<parent@x.test>"], attachments: attachments
        )
    }

    /// What the Node holds after save_draft: the stable-date rendering, byte for byte, and
    /// the Markdown source the save carried (none when an older app saved it).
    private func held(_ draft: Draft, revision: String = "6", olderApp: Bool = false) throws -> NodeHeldDraft {
        let rendered = try DraftRenderer(dateHeader: DraftRenderer.stableSaveDateHeader).render(draft)
        return NodeHeldDraft(draftID: draft.id, revision: revision, rfc5322: Data("\(rendered.headers)\r\n\r\n\(rendered.body)".utf8),
                             bcc: draft.bcc.map(\.rawValue), bodyMarkdown: olderApp ? nil : draft.bodyMarkdown)
    }

    func testAnotherDevicesDraftComesBackWithEveryFieldAndItsAttachments() throws {
        let pdf = DraftAttachment(id: "att-1", filename: "plan.pdf", mimeType: "application/pdf", data: Data(repeating: 7, count: 2_048))
        let original = written(attachments: [pdf])
        let decoded = try HeldDraftDecoder.draft(try held(original), accountID: account, createdBy: "local-user", localCopy: nil, scheduledSendAt: sendAt)
        XCTAssertEqual(decoded.id, original.id)
        XCTAssertEqual(decoded.to.map(\.rawValue), ["ada@x.test"], "Recipients are bare; the name is kept beside it")
        XCTAssertEqual(decoded.displayRecipients(decoded.to), ["Ada Lovelace <ada@x.test>"])
        XCTAssertEqual(decoded.cc.map(\.rawValue), ["grace@x.test"])
        XCTAssertEqual(decoded.bcc.map(\.rawValue), ["hidden@x.test"], "Bcc is envelope-only; the read returns it separately")
        XCTAssertEqual(decoded.subject, "Plans ☕")
        XCTAssertEqual(decoded.inReplyTo, "<parent@x.test>")
        XCTAssertEqual(decoded.references, ["<root@x.test>", "<parent@x.test>"])
        XCTAssertEqual(decoded.attachments.map(\.filename), ["plan.pdf"])
        XCTAssertEqual(decoded.attachments.first?.mimeType, "application/pdf")
        XCTAssertEqual(decoded.attachments.first?.data, pdf.data)
        XCTAssertTrue(decoded.bodyPlain.contains("Hi Ada"), decoded.bodyPlain)
        XCTAssertEqual(decoded.bodyMarkdown, "**Hi** Ada", "the formatting comes back from the Node's Markdown source")
        XCTAssertEqual(decoded.scheduledSendAt, sendAt)
    }

    func testADraftAnOlderAppSavedFallsBackToItsText() throws {
        let original = written()
        let decoded = try HeldDraftDecoder.draft(try held(original, olderApp: true), accountID: account, createdBy: "local-user", localCopy: nil, scheduledSendAt: sendAt)
        XCTAssertTrue(decoded.bodyMarkdown?.contains("Hi Ada") == true, decoded.bodyMarkdown ?? "nil")
        XCTAssertFalse(decoded.bodyMarkdown?.contains("**") == true, "with no source, only the words come back")
    }

    func testTheWritingDevicesOwnCopyKeepsItsMarkdown() throws {
        let original = written()
        let decoded = try HeldDraftDecoder.draft(try held(original), accountID: account, createdBy: "local-user", localCopy: original, scheduledSendAt: sendAt)
        XCTAssertEqual(decoded.bodyMarkdown, "**Hi** Ada")
        XCTAssertEqual(decoded.scheduledSendAt, sendAt)
    }

    func testAStaleLocalCopyLosesToTheNodesNewerContent() throws {
        let stale = written(markdown: "Old text")
        let newer = written(markdown: "New text from the iPad")
        let decoded = try HeldDraftDecoder.draft(try held(newer, revision: "8"), accountID: account, createdBy: "local-user", localCopy: stale, scheduledSendAt: sendAt)
        XCTAssertTrue(decoded.bodyPlain.contains("New text from the iPad"), decoded.bodyPlain)
        XCTAssertEqual(decoded.bodyMarkdown, "New text from the iPad")
    }

    func testBytesThatArentADraftAreRefused() {
        let garbage = NodeHeldDraft(draftID: DraftID("drf_a"), revision: "1", rfc5322: Data("not mail".utf8), bcc: [])
        XCTAssertThrowsError(try HeldDraftDecoder.draft(garbage, accountID: account, createdBy: "local-user", localCopy: nil, scheduledSendAt: nil))
    }

    func testAnotherDraftsLocalCopyLendsNothing() throws {
        var other = written()
        other = Draft(
            id: DraftID("drf_other"), accountID: account, from: other.from, to: other.to, cc: other.cc, bcc: other.bcc,
            subject: other.subject, bodyPlain: other.bodyPlain, bodyMarkdown: other.bodyMarkdown, createdBy: "local-user",
            aiGenerated: false, sourceThreadID: ThreadID("thr_other"), followUpAt: sendAt, followUpAlerts: true
        )
        let decoded = try HeldDraftDecoder.draft(try held(written()), accountID: account, createdBy: "local-user", localCopy: other, scheduledSendAt: sendAt)
        XCTAssertEqual(decoded.id, DraftID("drf_a"))
        XCTAssertNil(decoded.sourceThreadID)
        XCTAssertNil(decoded.followUpAt)
        XCTAssertNil(decoded.followUpAlerts)
    }

    func testBytesCarryingAnotherMessageIDAreRefused() throws {
        let rendered = try held(written())
        let foreign = NodeHeldDraft(draftID: DraftID("drf_b"), revision: "6", rfc5322: rendered.rfc5322, bcc: [])
        XCTAssertThrowsError(try HeldDraftDecoder.draft(foreign, accountID: account, createdBy: "local-user", localCopy: nil, scheduledSendAt: nil))
    }

    func testALocalCopyWithAnotherBccLosesToTheNodesBcc() throws {
        let local = written()
        let nodeSide = Draft(
            id: local.id, accountID: account, from: local.from, to: local.to, cc: local.cc, bcc: [EmailAddress("boss@x.test")],
            subject: local.subject, bodyPlain: local.bodyPlain, bodyMarkdown: local.bodyMarkdown, createdBy: "local-user",
            aiGenerated: false, sourceThreadID: nil, inReplyTo: local.inReplyTo, references: local.references
        )
        let heldDraft = try held(nodeSide, revision: "9")
        XCTAssertEqual(heldDraft.rfc5322, try held(local).rfc5322, "Bcc is not in the bytes, so the shortcut alone would keep the stale copy")
        let decoded = try HeldDraftDecoder.draft(heldDraft, accountID: account, createdBy: "local-user", localCopy: local, scheduledSendAt: sendAt)
        XCTAssertEqual(decoded.bcc.map(\.rawValue), ["boss@x.test"])
        XCTAssertEqual(decoded.followUpAt, local.followUpAt)
    }

    func testALocalCopyWithTheSameBccKeepsIt() throws {
        let local = written()
        let decoded = try HeldDraftDecoder.draft(try held(local), accountID: account, createdBy: "local-user", localCopy: local, scheduledSendAt: sendAt)
        XCTAssertEqual(decoded.bcc, local.bcc)
    }

    func testALocalCopyWithOtherMarkdownLosesToTheNodesMarkdown() throws {
        let local = written()
        let nodeSide = Draft(
            id: local.id, accountID: account, from: local.from, to: local.to, cc: local.cc, bcc: local.bcc,
            subject: local.subject, bodyPlain: local.bodyPlain, bodyMarkdown: "_Hi_ Ada", createdBy: "local-user",
            aiGenerated: false, sourceThreadID: nil, inReplyTo: local.inReplyTo, references: local.references
        )
        let heldDraft = NodeHeldDraft(draftID: local.id, revision: "9", rfc5322: try held(local).rfc5322, bcc: local.bcc.map(\.rawValue), bodyMarkdown: nodeSide.bodyMarkdown)
        let decoded = try HeldDraftDecoder.draft(heldDraft, accountID: account, createdBy: "local-user", localCopy: local, scheduledSendAt: sendAt)
        XCTAssertEqual(decoded.bodyMarkdown, "_Hi_ Ada")
    }

    func testADisplayNameWithACommaSurvivesTheRoundTrip() throws {
        let original = Draft(
            id: DraftID("drf_a"), accountID: account, from: EmailAddress("Me <me@x.test>"),
            to: [EmailAddress("\"Doe, Jane\" <j@x.test>"), EmailAddress("Ada Lovelace <ada@x.test>")], cc: [], bcc: [],
            subject: "Hi", bodyPlain: "Hi", bodyMarkdown: "Hi", createdBy: "local-user", aiGenerated: false, sourceThreadID: nil
        )
        let decoded = try HeldDraftDecoder.draft(try held(original), accountID: account, createdBy: "local-user", localCopy: nil, scheduledSendAt: nil)
        XCTAssertEqual(decoded.to.map(\.rawValue), ["j@x.test", "ada@x.test"])
        XCTAssertEqual(decoded.displayRecipients(decoded.to), ["\"Doe, Jane\" <j@x.test>", "Ada Lovelace <ada@x.test>"])
        XCTAssertEqual(try held(decoded).rfc5322, try held(original).rfc5322, "saving the reopened draft signs the same bytes")
    }
}
