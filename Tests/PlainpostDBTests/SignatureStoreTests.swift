import Foundation
import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB

/// Signatures and per-account defaults (v100), and their user records through the Sync Node.
final class SignatureStoreTests: XCTestCase {
    private let now = Date(timeIntervalSince1970: 1_800_000_000)
    private let signatureKind = MailSignatureRecordV1.kind
    private let defaultsKind = SignatureDefaultsRecordV1.kind

    private func signature(_ id: String, name: String = "Work", body: String = "Anna") throws -> MailSignature {
        try MailSignature.validated(id: id, name: name, bodyMarkdown: body, updatedAt: now)
    }

    func testV100SaveListDelete() throws {
        let store = try makeStore()
        XCTAssertEqual(try store.mailSignatures(), [])
        try store.saveMailSignature(try signature("sig_b", name: "Work"))
        try store.saveMailSignature(try signature("sig_a", name: "Home"))
        try store.saveMailSignature(try signature("sig_c", name: "Work"))
        XCTAssertEqual(try store.mailSignatures().map(\.id), ["sig_a", "sig_b", "sig_c"], "by name, then id")
        try store.saveMailSignature(try signature("sig_a", name: "Zed", body: "New"))
        XCTAssertEqual(try store.mailSignatures().map(\.id), ["sig_b", "sig_c", "sig_a"])
        XCTAssertEqual(try store.mailSignatures().last?.bodyMarkdown, "New")
        try store.deleteMailSignature(id: "sig_b", now: now)
        XCTAssertEqual(try store.mailSignatures().map(\.id), ["sig_c", "sig_a"])
    }

    func testDeleteClearsDefaultsNamingIt() throws {
        let store = try makeStore()
        try store.saveMailSignature(try signature("sig_a"))
        try store.saveMailSignature(try signature("sig_b"))
        try store.setSignatureDefaults(accountAddress: "One@x.com", newMail: "sig_a", reply: "sig_b", now: now)
        try store.setSignatureDefaults(accountAddress: "two@x.com", newMail: "sig_b", reply: "sig_b", now: now)
        try acknowledgeEverything(store)

        let later = now.addingTimeInterval(60)
        try store.deleteMailSignature(id: "sig_a", now: later)

        let one = try XCTUnwrap(try store.signatureDefaults(accountAddress: "one@x.com"))
        XCTAssertNil(one.newMailSignatureID)
        XCTAssertEqual(one.replySignatureID, "sig_b")
        XCTAssertEqual(one.updatedAt, later)
        XCTAssertEqual(try store.signatureDefaults(accountAddress: "TWO@x.com")?.newMailSignatureID, "sig_b")
        XCTAssertEqual(try store.userRecordPendingChanges(kind: defaultsKind).map(\.recordID), [one.recordID], "only the one it changed")
        let pending = try XCTUnwrap(try store.userRecordPendingChanges(kind: signatureKind).first)
        XCTAssertEqual(pending.recordID, "sig_a")
        XCTAssertNil(pending.payload, "a tombstone")
    }

    func testEveryWriteQueuesOneChange() throws {
        let store = try makeStore()
        try store.saveMailSignature(try signature("sig_a"))
        try store.saveMailSignature(try signature("sig_a", body: "Edited"))
        let pending = try store.userRecordPendingChanges(kind: signatureKind)
        XCTAssertEqual(pending.map(\.recordID), ["sig_a"], "one waiting change, the newest")
        XCTAssertEqual(try pending.first?.payload.map(MailSignatureRecordV1.decode)?.bodyMarkdown, "Edited")

        try store.setSignatureDefaults(accountAddress: "Anna@x.com", newMail: "sig_a", reply: nil, now: now)
        try store.setSignatureDefaults(accountAddress: "anna@x.com", newMail: nil, reply: nil, now: now)
        let defaults = try store.userRecordPendingChanges(kind: defaultsKind)
        XCTAssertEqual(defaults.map(\.recordID), [SignatureDefaults(accountAddress: "anna@x.com", newMailSignatureID: nil, replySignatureID: nil, updatedAt: now).recordID])
        XCTAssertNil(try defaults.first?.payload.map(SignatureDefaultsRecordV1.decode)?.newMailSignatureID)
        XCTAssertEqual(try store.signatureDefaults().count, 1, "one row per address, any case")
    }

    func testRemoteWinsUnlessLocalPending() throws {
        let store = try makeStore()
        let theirs = try signature("sig_a", name: "Theirs")
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: signatureKind, [remote(theirs, revision: 1)]))
        XCTAssertEqual(try store.mailSignatures(), [theirs])
        XCTAssertEqual(try store.userRecordPendingChanges(kind: signatureKind), [], "a pull is never pushed back")
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: signatureKind, [remote(theirs, revision: 1)]))

        try store.saveMailSignature(try signature("sig_a", name: "Mine"))
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: signatureKind, [remote(theirs, revision: 2)]))
        XCTAssertEqual(try store.mailSignatures().first?.name, "Mine")
        try acknowledgeEverything(store)
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: signatureKind, [remote(theirs, revision: 3)]))
        XCTAssertEqual(try store.mailSignatures().first?.name, "Theirs")

        // An unknown signature is stored as named; the composer reads it as None.
        let defaults = SignatureDefaults(accountAddress: "a@x.com", newMailSignatureID: "sig_unknown", replySignatureID: nil, updatedAt: now)
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: defaultsKind, [
            UserRecordRemote(recordID: defaults.recordID, revision: 1, payload: try SignatureDefaultsRecordV1.encode(defaults), deleted: false),
        ]))
        XCTAssertEqual(try store.signatureDefaults(accountAddress: "a@x.com"), defaults)
        XCTAssertEqual(try store.userRecordPendingChanges(kind: defaultsKind), [])

        // A record whose ID doesn't match, or that can't be read, changes nothing.
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: signatureKind, [
            UserRecordRemote(recordID: "sig_other", revision: 4, payload: try MailSignatureRecordV1.encode(theirs), deleted: false),
            UserRecordRemote(recordID: "sig_a", revision: 5, payload: Data("{}".utf8), deleted: false),
        ]))
        XCTAssertEqual(try store.mailSignatures(), [theirs])
        XCTAssertFalse(try store.applyRemoteUserRecords(kind: defaultsKind, [
            UserRecordRemote(recordID: "a_wrong", revision: 2, payload: try SignatureDefaultsRecordV1.encode(defaults), deleted: false),
        ]))
    }

    func testTombstoneDeletesSignature() throws {
        let store = try makeStore()
        try store.saveMailSignature(try signature("sig_a"))
        try store.setSignatureDefaults(accountAddress: "a@x.com", newMail: "sig_a", reply: nil, now: now)
        let recordID = try XCTUnwrap(try store.signatureDefaults(accountAddress: "a@x.com")).recordID
        try acknowledgeEverything(store)

        XCTAssertTrue(try store.applyRemoteUserRecords(kind: signatureKind, [
            UserRecordRemote(recordID: "sig_a", revision: 1, payload: nil, deleted: true),
        ]))
        XCTAssertEqual(try store.mailSignatures(), [])
        XCTAssertTrue(try store.applyRemoteUserRecords(kind: defaultsKind, [
            UserRecordRemote(recordID: recordID, revision: 1, payload: nil, deleted: true),
        ]))
        XCTAssertEqual(try store.signatureDefaults(), [])
    }

    func testInitialUploadSendsLocalRecordsTheNodeLacks() throws {
        let store = try makeStore()
        try store.saveMailSignature(try signature("sig_a"))
        try store.saveMailSignature(try signature("sig_known"))
        try store.setSignatureDefaults(accountAddress: "a@x.com", newMail: "sig_a", reply: nil, now: now)
        try acknowledgeEverything(store)
        try store.applyRemoteUserRecords(kind: signatureKind, [remote(try signature("sig_known"), revision: 1)])

        XCTAssertEqual(try store.prepareUserRecordInitialUpload(kind: signatureKind).map(\.recordID), ["sig_a"])
        let defaults = try store.prepareUserRecordInitialUpload(kind: defaultsKind)
        XCTAssertEqual(defaults.count, 1)
        XCTAssertEqual(try defaults.first?.payload.map(SignatureDefaultsRecordV1.decode)?.newMailSignatureID, "sig_a")
    }

    /// A removed account's address goes with it, here and in what waits for the Node. The Node
    /// keeps its copy, so the default comes back if the account is added again.
    func testDeletingAnAccountForgetsItsDefaultsAndPullsThemAgainWhenItReturns() throws {
        let store = try makeStore()
        let gone = Account(id: AccountID("acc_gone"), displayName: "Gone", email: EmailAddress("Me@Gone.example"), imapHost: "i", smtpHost: "s")
        let kept = Account(id: AccountID("acc_kept"), displayName: "Kept", email: EmailAddress("me@kept.example"), imapHost: "i", smtpHost: "s")
        try store.cacheAccounts([gone, kept])
        try store.saveMailSignature(try signature("sig_a"))
        try store.setSignatureDefaults(accountAddress: "me@gone.example", newMail: "sig_a", reply: nil, now: now)
        try store.setSignatureDefaults(accountAddress: "me@kept.example", newMail: "sig_a", reply: nil, now: now)
        let goneID = try XCTUnwrap(try store.signatureDefaults(accountAddress: "me@gone.example")).recordID
        let keptID = try XCTUnwrap(try store.signatureDefaults(accountAddress: "me@kept.example")).recordID
        try store.applyRemoteUserRecords(kind: defaultsKind, [
            UserRecordRemote(recordID: goneID, revision: 1, payload: nil, deleted: false),
        ])

        try store.deleteAccountData(accountID: gone.id)

        XCTAssertNil(try store.signatureDefaults(accountAddress: "me@gone.example"))
        XCTAssertNotNil(try store.signatureDefaults(accountAddress: "me@kept.example"))
        XCTAssertEqual(try store.userRecordPendingChanges(kind: defaultsKind).map(\.recordID), [keptID])
        XCTAssertEqual(try store.mailSignatures().map(\.id), ["sig_a"], "the library is everyone's")
        XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: defaultsKind), "nothing came back yet")

        try store.cacheAccounts([gone])
        XCTAssertTrue(try store.takeUserRecordRepullIfAccountAdded(kind: defaultsKind))
        XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: defaultsKind), "once")
    }

    func testDeletingAnAccountWithNoDefaultsAsksForNoRepull() throws {
        let store = try makeStore()
        let gone = Account(id: AccountID("acc_gone"), displayName: "Gone", email: EmailAddress("me@gone.example"), imapHost: "i", smtpHost: "s")
        let kept = Account(id: AccountID("acc_kept"), displayName: "Kept", email: EmailAddress("me@kept.example"), imapHost: "i", smtpHost: "s")
        try store.cacheAccounts([gone, kept])
        try store.deleteAccountData(accountID: gone.id)
        try store.cacheAccounts([gone])
        XCTAssertFalse(try store.takeUserRecordRepullIfAccountAdded(kind: defaultsKind))
    }

    private func acknowledgeEverything(_ store: SQLiteMailStore) throws {
        for kind in [signatureKind, defaultsKind] {
            try store.acknowledgeUserRecordChanges(kind: kind, operationIDs: try store.userRecordPendingChanges(kind: kind).map(\.operationID))
        }
    }

    private func remote(_ signature: MailSignature, revision: Int64) throws -> UserRecordRemote {
        UserRecordRemote(recordID: signature.id, revision: revision, payload: try MailSignatureRecordV1.encode(signature), deleted: false)
    }

    private func makeStore() throws -> SQLiteMailStore {
        let url = SQLiteTestFiles.databaseURL("signatures")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        return store
    }
}
