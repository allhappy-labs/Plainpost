import Foundation
import PlainpostCore
@testable import PlainpostDB
import PlainpostTestSupport
@testable import PlainpostUI
import XCTest

/// An account added before `account_mail_sources` existed has no source row. The device-wide runtime's scope
/// (`DeviceMailScope`) left it out, so opening one of its messages found no generation and the read failed. Once the
/// writer adopted its source, the scope serves it at generation 1 and an action pinned to that generation passes.
final class DeviceMailScopeImplicitSourceTests: XCTestCase {
    func testAnAccountWithoutASourceRowIsServedOnceItsDirectSourceIsAdopted() throws {
        let url = SQLiteTestFiles.databaseURL("device-scope-implicit-source")
        addTeardownBlock { FileManager.default.removeSQLiteDatabase(at: url) }
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        let setUp = account("set-up")
        try store.cacheAccountSetup(account: setUp, inbox: inbox(for: setUp), source: try AccountMailSource(
            accountID: setUp.id, kind: .direct, mode: nil, nodeID: nil,
            logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        let legacy = account("legacy")
        try store.cacheAccounts([legacy])

        XCTAssertEqual(DeviceMailScope.current(in: store).generations, [setUp.id: 1])
        XCTAssertThrowsError(try DeviceMailScope.requireCurrentOwner(legacy.id, expected: nil, in: store))

        try store.adoptImplicitDirectSources()

        let scope = DeviceMailScope.current(in: store)
        XCTAssertEqual(scope.generations, [setUp.id: 1, legacy.id: 1])
        XCTAssertEqual(scope.directSyncAccountIDs, [setUp.id, legacy.id])
        XCTAssertEqual(try DeviceMailScope.requireCurrentOwner(legacy.id, expected: 1, in: store), 1)
        XCTAssertEqual(try DeviceMailScope.requireCurrentDirectOwner(legacy.id, expected: 1, in: store), 1)
    }

    private func account(_ id: String) -> Account {
        Account(id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.com"),
                imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    }

    private func inbox(for account: Account) -> Mailbox {
        Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                name: "Inbox", path: "INBOX", specialUse: "\\Inbox")
    }
}
