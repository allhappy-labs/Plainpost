import Foundation
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
@testable import PlainpostUI

/// Named recipients from the composer: the chips' names reach the To and Cc headers, the
/// envelope stays bare, and a saved draft reopens with its name chips.
@MainActor
final class ComposerRecipientNameTests: XCTestCase {
    func testAChipPickedWithItsNameKeepsItInTheComposerText() {
        var model = RecipientTokenModel(text: "")
        model.commit("jane@y.test", name: "Doe, Jane")
        model.commit("ann@x.test", name: "Ann \"A\" Lee")
        model.commit("olena@x.test", name: "Олена")
        XCTAssertEqual(model.text, "\"Doe, Jane\" <jane@y.test>, \"Ann \\\"A\\\" Lee\" <ann@x.test>, Олена <olena@x.test>, ")
        let reread = RecipientTokenModel.prefilled(model.text)
        XCTAssertEqual(reread.tokens, model.tokens, "the text reads back as the same chips, names and all")
        XCTAssertEqual(RecipientTokenModel(text: model.text).tokens, model.tokens, "typing-time reading agrees")
        XCTAssertEqual(TemplateRecipientList.split(model.text).count, 3, "a quoted comma doesn't split an entry")
    }

    func testSendWritesTheNamesInTheHeadersAndSendsToBareAddresses() async throws {
        let scheduler = BatchRecordingScheduler()
        let composer = ComposerViewModel(
            composer: FanOutDraftSession(), sendScheduler: scheduler,
            to: "Bob Stone <bob@x.test>, \"Doe, Jane\" <jane@y.test>", cc: "Jürgen Müller <j@z.test>",
            subject: "Plans", bodyPlain: "Body")
        let sent = try await composer.send()
        XCTAssertTrue(sent)
        let draft = try XCTUnwrap(scheduler.drafts.first)
        XCTAssertEqual(draft.to.map(\.rawValue), ["bob@x.test", "jane@y.test"])
        XCTAssertEqual(draft.cc.map(\.rawValue), ["j@z.test"])
        let rendered = try DraftRenderer().render(draft)
        XCTAssertTrue(rendered.headers.contains("\r\nTo: Bob Stone <bob@x.test>, \"Doe, Jane\" <jane@y.test>\r\n"), rendered.headers)
        XCTAssertTrue(rendered.headers.contains(
            "\r\nCc: =?UTF-8?B?\(Data("Jürgen Müller".utf8).base64EncodedString())?= <j@z.test>\r\n"), rendered.headers)
        XCTAssertEqual(rendered.envelopeRecipients.map(\.rawValue), ["bob@x.test", "jane@y.test", "j@z.test"])
    }

    func testASavedDraftReopensWithItsNameChips() throws {
        let url = SQLiteTestFiles.databaseURL("names")
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let actor = Actor(id: "local-user", kind: .user, displayName: "Local User", permissions: .guiUser)
        let input = ComposerDraftInput(
            to: "\"Doe, Jane\" <jane@y.test>, bob@x.test", cc: "Олена <olena@x.test>", bcc: "Boss <boss@x.test>",
            subject: "Plans", bodyPlain: "Body")
        let built = try ComposerDraftBuilder.makeDraft(
            input: input, id: DraftID("drf_names"), accountID: AccountID("acc"), from: EmailAddress("me@x.test"), actor: actor)
        _ = try store.createDraft(built, actor: actor)

        let stored = try store.draft(id: built.id)
        XCTAssertEqual(stored.recipientNames, ["jane@y.test": "Doe, Jane", "olena@x.test": "Олена", "boss@x.test": "Boss"])
        XCTAssertEqual(stored.contentHash, built.contentHash)

        let snapshot = ComposerRestoreSnapshot(savedDraft: stored, sourceMessageID: nil)
        let composer = ComposerViewModel.preview()
        composer.restore(from: snapshot)
        XCTAssertEqual(RecipientTokenModel.prefilled(composer.to).tokens.map(\.name), ["Doe, Jane", nil])
        XCTAssertEqual(RecipientTokenModel.prefilled(composer.cc).tokens.map(\.name), ["Олена"])
        XCTAssertEqual(RecipientTokenModel.prefilled(composer.bcc).tokens.map(\.name), ["Boss"])
        // Saving the reopened draft again writes the same names.
        let again = try ComposerDraftBuilder.makeDraft(
            input: composer.input, id: built.id, accountID: built.accountID, from: built.from, actor: actor)
        XCTAssertEqual(again.recipientNames, stored.recipientNames)
    }
}
