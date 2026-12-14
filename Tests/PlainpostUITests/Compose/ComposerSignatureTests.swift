import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// The signature is composer state, written into the body only by `makeInput`: once, between
/// what the person wrote and the quote.
@MainActor
final class ComposerSignatureTests: XCTestCase {
    private let home = Account(id: AccountID("home"), displayName: "Home", email: EmailAddress("me@home.example"), imapHost: "i", smtpHost: "s")
    private let work = Account(id: AccountID("work"), displayName: "Work", email: EmailAddress("me@work.example"), imapHost: "i", smtpHost: "s")

    private var homeNew = "", homeReply = "", workNew = "", workReply = ""

    private func make() throws -> (ComposerViewModel, SignaturesViewModel) {
        let url = SQLiteTestFiles.databaseURL("composer-signature")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let library = SignaturesViewModel(store: store, accounts: { [] }, hasNodeAccount: { false })
        for (name, body) in [("Home new", "Home New Sig"), ("Home reply", "Home Reply Sig"), ("Work new", "Work New Sig"), ("Work reply", "Work Reply Sig")] {
            try library.save(SignatureDraft(name: name, bodyMarkdown: body))
        }
        let id: (String) -> String = { name in library.signatures.first { $0.name == name }!.id }
        homeNew = id("Home new"); homeReply = id("Home reply"); workNew = id("Work new"); workReply = id("Work reply")
        try library.setDefault(homeNew, mode: .newMail, accountAddress: home.email.rawValue)
        try library.setDefault(homeReply, mode: .replyOrForward, accountAddress: home.email.rawValue)
        try library.setDefault(workNew, mode: .newMail, accountAddress: work.email.rawValue)
        try library.setDefault(workReply, mode: .replyOrForward, accountAddress: work.email.rawValue)

        let accounts = [home, work]
        let composer = ComposerViewModel(
            composer: UnavailableComposerDraftHandler(),
            fromAccounts: ComposerFromAccounts(
                accounts: { accounts }, defaultAccountID: { accounts.first?.id },
                owner: { _ in accounts.first?.id }, makeComposer: { _ in UnavailableComposerDraftHandler() }
            )
        )
        composer.signatures = library
        return (composer, library)
    }

    private func replyContext() -> ComposerReplyContext {
        ComposerReplyContext(
            sourceThreadID: ThreadID("t1"), sourceMessageID: MessageID("m1"), rfcMessageID: "<m1@x>",
            references: [], recipient: "ann@x.example", subject: "Plans", senderName: "Ann",
            dateLabel: "Oct 1", quotedBody: "The original text"
        )
    }

    private func forwardContext() -> ComposerForwardContext {
        ComposerForwardContext(
            sourceMessageID: MessageID("m1"), subject: "Plans", senderName: "Ann", senderAddress: "ann@x.example",
            dateLabel: "Oct 1", quotedBody: "The original text"
        )
    }

    private func count(_ needle: String, in text: String) -> Int {
        text.components(separatedBy: needle).count - 1
    }

    func testNewMessageGetsNewMailDefault() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        XCTAssertEqual(composer.signatureID, homeNew)
        XCTAssertFalse(composer.hasUnsavedChanges, "a default is not an edit")
    }

    func testReplyGetsReplyDefault() throws {
        let (composer, _) = try make()
        composer.prepareReply(context: replyContext())
        XCTAssertEqual(composer.signatureID, homeReply)
        composer.prepareForward(context: forwardContext(), attachments: [], unavailable: [])
        XCTAssertEqual(composer.signatureID, homeReply, "a forward uses the reply default")
        composer.prepareNewMessage()
        XCTAssertEqual(composer.signatureID, homeNew, "a new draft starts over")
    }

    func testChangingFromSwapsDefaultOnce() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        composer.selectFromAccount(work.id)
        XCTAssertEqual(composer.signatureID, workNew)
        XCTAssertEqual(composer.bodyMarkdown, "Hello", "the body never holds the signature")
        let body = composer.input.bodyMarkdown ?? ""
        XCTAssertEqual(count("Work New Sig", in: body), 1)
        XCTAssertEqual(count("Home New Sig", in: body), 0)
        composer.selectFromAccount(home.id)
        XCTAssertEqual(composer.signatureID, homeNew)
        XCTAssertEqual(count("Home New Sig", in: composer.input.bodyMarkdown ?? ""), 1)
        XCTAssertEqual(count("Work New Sig", in: composer.input.bodyMarkdown ?? ""), 0)
    }

    func testUserChoiceSurvivesFromChange() throws {
        let (composer, library) = try make()
        composer.prepareNewMessage()
        composer.chooseSignature(workReply)
        composer.selectFromAccount(work.id)
        XCTAssertEqual(composer.signatureID, workReply)
        composer.chooseSignature(nil)
        composer.selectFromAccount(home.id)
        XCTAssertNil(composer.signatureID, "None is a choice too")
        XCTAssertEqual(library.signatures.count, 4)
    }

    func testCyclingGoesThroughNoneAndEverySignature() throws {
        let (composer, library) = try make()
        composer.prepareNewMessage()
        composer.chooseSignature(nil)
        let order = library.signatures.map(\.id)
        composer.cycleSignature(by: 1)
        XCTAssertEqual(composer.signatureID, order[0])
        composer.cycleSignature(by: -1)
        XCTAssertNil(composer.signatureID)
        composer.cycleSignature(by: -1)
        XCTAssertEqual(composer.signatureID, order.last, "wraps")
        composer.cycleSignature(by: 1)
        XCTAssertNil(composer.signatureID)
    }

    func testSentBodyHasSignatureBeforeQuoteOnce() throws {
        let (composer, _) = try make()

        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello there"
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello there\n\nHome New Sig")
        XCTAssertEqual(composer.input.bodyPlain, "Hello there\n\nHome New Sig")

        composer.prepareReply(context: replyContext())
        composer.bodyMarkdown = "Hello there"
        for body in [composer.input.bodyMarkdown ?? "", composer.input.bodyPlain] {
            XCTAssertEqual(count("Home Reply Sig", in: body), 1, body)
            let authored = try XCTUnwrap(body.range(of: "Hello there")).lowerBound
            let signature = try XCTUnwrap(body.range(of: "Home Reply Sig")).lowerBound
            let quote = try XCTUnwrap(body.range(of: "The original text")).lowerBound
            XCTAssertTrue(authored < signature && signature < quote, body)
            XCTAssertTrue(body.hasPrefix("Hello there\n\nHome Reply Sig\n\n"), body)
        }

        composer.prepareForward(context: forwardContext(), attachments: [], unavailable: [])
        composer.bodyMarkdown = "FYI\n\n" + composer.bodyMarkdown.trimmingCharacters(in: .whitespacesAndNewlines)
        for body in [composer.input.bodyMarkdown ?? "", composer.input.bodyPlain] {
            XCTAssertEqual(count("Home Reply Sig", in: body), 1, body)
            let signature = try XCTUnwrap(body.range(of: "Home Reply Sig")).lowerBound
            let header = try XCTUnwrap(body.range(of: TemplateResolver.forwardedMessageHeader)).lowerBound
            XCTAssertTrue(signature < header, body)
            XCTAssertTrue(body.hasPrefix("FYI\n\nHome Reply Sig\n\n"), body)
        }
    }

    func testAForwardWithNothingWrittenStillPutsTheSignatureFirst() throws {
        let (composer, _) = try make()
        composer.prepareForward(context: forwardContext(), attachments: [], unavailable: [])
        let body = composer.input.bodyMarkdown ?? ""
        XCTAssertTrue(body.hasPrefix("Home Reply Sig\n\n" + TemplateResolver.forwardedMessageHeader), body)
    }

    func testMultiLineSignatureKeepsItsLinesInTheSentMail() throws {
        let (composer, library) = try make()
        try library.save(SignatureDraft(name: "Lines", bodyMarkdown: "Anna Li\nAcme"))
        composer.prepareNewMessage()
        composer.chooseSignature(try XCTUnwrap(library.signatures.first { $0.name == "Lines" }).id)
        composer.bodyMarkdown = "Hello"
        let input = composer.input
        XCTAssertTrue(input.bodyPlain.hasSuffix("Anna Li\nAcme"), input.bodyPlain)
        let html = MarkdownEmailRenderer.html(from: input.bodyMarkdown ?? "")
        XCTAssertTrue(html.contains("<p>Anna Li<br>\nAcme</p>"), html)
    }

    func testRestoreKeepsChosenSignature() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        composer.chooseSignature(workReply)
        let snapshot = composer.restorationSnapshot
        XCTAssertEqual(snapshot.bodyMarkdown, "Hello", "the snapshot holds what was written")

        // Through JSON, as a parked draft travels.
        let decoded = try JSONDecoder().decode(ComposerRestoreSnapshot.self, from: try JSONEncoder().encode(snapshot))
        composer.prepareNewMessage()
        composer.restore(from: decoded)
        XCTAssertEqual(composer.signatureID, workReply)
        XCTAssertEqual(count("Work Reply Sig", in: composer.input.bodyMarkdown ?? ""), 1)
        composer.selectFromAccount(work.id)
        XCTAssertEqual(composer.signatureID, workReply, "still the person's choice")
    }

    func testRestoringAnUntouchedDefaultStillFollowsFrom() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        let snapshot = composer.restorationSnapshot
        composer.prepareNewMessage()
        composer.restore(from: snapshot)
        XCTAssertEqual(composer.signatureID, homeNew)
        composer.selectFromAccount(work.id)
        XCTAssertEqual(composer.signatureID, workNew)
    }

    func testUndoOfSendSeparatelyKeepsTheSignature() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        composer.chooseSignature(workReply)
        let chosen = composer.restorationSnapshot.withFanOut(["d2"])
        composer.prepareNewMessage()
        composer.restore(from: chosen)
        XCTAssertEqual(composer.signatureID, workReply)
        XCTAssertFalse(composer.signatureIsInMessage)
        XCTAssertEqual(count("Work Reply Sig", in: composer.input.bodyMarkdown ?? ""), 1)

        composer.prepareNewMessage()
        let byDefault = composer.restorationSnapshot.withFanOut(["d2"])
        composer.restore(from: byDefault)
        composer.selectFromAccount(work.id)
        XCTAssertEqual(composer.signatureID, workNew, "an untouched default still follows From")
    }

    /// A restored snapshot that hasn't picked (mailto on the Mac) gets the account's default.
    func testRestoringAnUnpickedSnapshotAppliesTheDefault() throws {
        let (composer, _) = try make()
        composer.restore(from: ComposerRestoreSnapshot(
            to: "ann@x.example", cc: "", bcc: "", subject: "Hi", bodyMarkdown: "Hello", presentationMode: .newMessage,
            replyContext: nil, includesQuotedHistory: false, fromAccountID: work.id, signatureWasChosen: false
        ))
        XCTAssertEqual(composer.signatureID, workNew)
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello\n\nWork New Sig")
    }

    func testAQuoteTheAuthorWroteInlineStaysAboveTheSignature() throws {
        let (composer, _) = try make()
        let written = "Hello\n\nOn Oct 1, Ann wrote:\n> their line\n\nMy answer"

        composer.prepareNewMessage()
        composer.bodyMarkdown = written
        XCTAssertEqual(composer.input.bodyMarkdown, written + "\n\nHome New Sig")

        composer.prepareReply(context: replyContext())
        composer.bodyMarkdown = written
        XCTAssertTrue((composer.input.bodyMarkdown ?? "").hasPrefix(written + "\n\nHome Reply Sig\n\n"), composer.input.bodyMarkdown ?? "")
    }

    func testAnUnclosedFenceInTheSignatureStaysInTheSignature() throws {
        let (composer, library) = try make()
        try library.save(SignatureDraft(name: "Code", bodyMarkdown: "```\nlet x = 1"))
        composer.prepareReply(context: replyContext())
        composer.chooseSignature(try XCTUnwrap(library.signatures.first { $0.name == "Code" }).id)
        composer.bodyMarkdown = "Hello"
        let html = MarkdownEmailRenderer.html(from: composer.input.bodyMarkdown ?? "")
        let closed = try XCTUnwrap(html.range(of: "</code></pre>"), html)
        let quote = try XCTUnwrap(html.range(of: "The original text"), html)
        XCTAssertTrue(closed.lowerBound < quote.lowerBound, html)
    }

    func testAnUnclosedFenceInTheTextDoesNotSwallowTheSignature() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "```\nlet x = 1"
        let html = MarkdownEmailRenderer.html(from: composer.input.bodyMarkdown ?? "")
        let closed = try XCTUnwrap(html.range(of: "</code></pre>"), html)
        let signature = try XCTUnwrap(html.range(of: "Home New Sig"), html)
        XCTAssertTrue(closed.lowerBound < signature.lowerBound, html)
    }

    /// A saved draft's body already holds whatever signature it has: reopened, the picker is off,
    /// and stays off through a park or a pop-out, so nothing can add a second copy.
    func testReopenedDraftLocksThePicker() throws {
        let (composer, _) = try make()
        composer.restore(from: ComposerRestoreSnapshot(
            to: "", cc: "", bcc: "", subject: "", bodyMarkdown: "Hello\n\nHome New Sig", presentationMode: .newMessage,
            replyContext: nil, includesQuotedHistory: false, draftID: "d1", fromAccountID: home.id
        ))
        XCTAssertTrue(composer.signatureIsInMessage)
        composer.chooseSignature(workNew)
        composer.cycleSignature(by: 1)
        XCTAssertNil(composer.signatureID)
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello\n\nHome New Sig")

        let parked = composer.restorationSnapshot
        composer.prepareNewMessage()
        XCTAssertFalse(composer.signatureIsInMessage, "a new draft has its picker back")
        composer.restore(from: parked)
        XCTAssertTrue(composer.signatureIsInMessage, "parked and back")
    }

    /// A saved draft's body already holds its signature: reopened it shows None and From changes
    /// add nothing.
    func testReopenedSavedDraftShowsNoneAndNeverAddsASecond() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.restore(from: ComposerRestoreSnapshot(
            to: "", cc: "", bcc: "", subject: "", bodyMarkdown: "Hello\n\nHome New Sig", presentationMode: .newMessage,
            replyContext: nil, includesQuotedHistory: false, draftID: "d1", fromAccountID: home.id
        ))
        XCTAssertNil(composer.signatureID)
        composer.selectFromAccount(work.id)
        XCTAssertNil(composer.signatureID)
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello\n\nHome New Sig")
    }

    /// Send Again copies a sent body, which already holds the signature that went out.
    func testSendAgainAddsNoSecondSignature() throws {
        let (composer, _) = try make()
        composer.prepareSendAgain(
            context: ComposerSendAgainContext(
                sourceMessageID: MessageID("m1"), to: ["ann@x.example"], cc: [], bcc: [], subject: "Plans",
                body: "Hello\n\nHome New Sig"
            ),
            attachments: [], unavailable: []
        )
        XCTAssertNil(composer.signatureID)
        XCTAssertTrue(composer.signatureIsInMessage)
        composer.selectFromAccount(work.id)
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello\n\nHome New Sig")
    }

    func testNoneAddsNothing() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        composer.chooseSignature(nil)
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello")
        XCTAssertEqual(composer.input.bodyPlain, "Hello")
    }

    func testASignatureDeletedMeanwhileAddsNothing() throws {
        let (composer, library) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        try library.delete(id: homeNew)
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello")
    }

    func testPickingASignatureIsAnEdit() throws {
        let (composer, _) = try make()
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        composer.settleUnsavedChanges(composer.editRevision)
        XCTAssertFalse(composer.hasUnsavedChanges)
        composer.chooseSignature(workNew)
        XCTAssertTrue(composer.hasUnsavedChanges)
    }

    func testNoLibraryChangesNothing() {
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.prepareNewMessage()
        composer.bodyMarkdown = "Hello"
        XCTAssertEqual(composer.input.bodyMarkdown, "Hello")
    }

    func testFixedSenderAddressNamesTheDefaultWhenThereIsNoFromChoice() throws {
        let (_, library) = try make()
        let composer = ComposerViewModel(composer: UnavailableComposerDraftHandler())
        composer.signatures = library
        composer.fixedSenderAddress = { [home] in home.email.rawValue }
        composer.prepareNewMessage()
        XCTAssertEqual(composer.signatureID, homeNew)
    }
}
