import PlainpostCore
import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

@MainActor
final class SignaturesViewModelTests: XCTestCase {
    private func makeModel(hasNodeAccount: Bool = false) throws -> (SignaturesViewModel, SQLiteMailStore) {
        let url = SQLiteTestFiles.databaseURL("signatures-vm")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let model = SignaturesViewModel(
            store: store,
            accounts: { [(AccountID("home"), "me@home.example", "Home")] },
            hasNodeAccount: { hasNodeAccount }
        )
        return (model, store)
    }

    func testSaveValidatesAndLists() throws {
        let (model, _) = try makeModel()
        XCTAssertThrowsError(try model.save(SignatureDraft(name: " ", bodyMarkdown: "x")))
        try model.save(SignatureDraft(name: "Work", bodyMarkdown: "Sam"))
        let saved = try XCTUnwrap(model.signatures.first)
        XCTAssertTrue(saved.id.hasPrefix("sig_"))
        try model.save(SignatureDraft(id: saved.id, name: "Work 2", bodyMarkdown: "Sam"))
        XCTAssertEqual(model.signatures.map(\.name), ["Work 2"])
    }

    func testDefaultsPerAccountAndMode() throws {
        let (model, _) = try makeModel()
        try model.save(SignatureDraft(name: "A", bodyMarkdown: "a"))
        try model.save(SignatureDraft(name: "B", bodyMarkdown: "b"))
        let a = model.signatures[0], b = model.signatures[1]

        try model.setDefault(a.id, mode: .newMail, accountAddress: "Me@Home.example")
        try model.setDefault(b.id, mode: .replyOrForward, accountAddress: "me@home.example")
        XCTAssertEqual(model.defaultSignature(accountAddress: "me@home.example", mode: .newMail), a)
        XCTAssertEqual(model.defaultSignature(accountAddress: "ME@HOME.EXAMPLE", mode: .replyOrForward), b)
        XCTAssertNil(model.defaultSignature(accountAddress: "other@home.example", mode: .newMail))

        try model.setDefault(nil, mode: .newMail, accountAddress: "me@home.example")
        XCTAssertNil(model.defaultSignature(accountAddress: "me@home.example", mode: .newMail))
        XCTAssertEqual(model.defaultSignature(accountAddress: "me@home.example", mode: .replyOrForward), b, "the other mode stays")
    }

    func testDeleteClearsPickers() throws {
        let (model, _) = try makeModel()
        try model.save(SignatureDraft(name: "A", bodyMarkdown: "a"))
        let a = try XCTUnwrap(model.signatures.first)
        try model.setDefault(a.id, mode: .newMail, accountAddress: "me@home.example")
        try model.delete(id: a.id)
        XCTAssertEqual(model.signatures, [])
        XCTAssertNil(model.defaults["me@home.example"]?.newMailSignatureID)
    }

    func testUnknownDefaultReadsAsNone() throws {
        let (model, store) = try makeModel()
        try store.setSignatureDefaults(accountAddress: "me@home.example", newMail: "sig_not_here", reply: nil, now: Date())
        model.reload()
        XCTAssertEqual(model.defaults["me@home.example"]?.newMailSignatureID, "sig_not_here", "kept as named")
        XCTAssertNil(model.defaultSignature(accountAddress: "me@home.example", mode: .newMail))
        XCTAssertNil(model.signature(id: "sig_not_here"))
        XCTAssertNil(model.signature(id: nil))
    }

    func testSyncLineFollowsTheNode() throws {
        XCTAssertEqual(try makeModel(hasNodeAccount: true).0.syncFooter, "Your signatures are on every device with Plainpost Sync.")
        #if os(macOS)
        XCTAssertEqual(try makeModel(hasNodeAccount: false).0.syncFooter, "Stored on this Mac.")
        #else
        XCTAssertEqual(try makeModel(hasNodeAccount: false).0.syncFooter, "Stored on this iPhone.")
        #endif
    }
}
