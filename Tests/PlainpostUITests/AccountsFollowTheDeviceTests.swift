import XCTest
import PlainpostTestSupport
@testable import PlainpostCore
@testable import PlainpostDB
import PlainpostOperationRuntime
@testable import PlainpostUI

/// #103 and #104: an account removed (or added) in the session leaves the selection and the Rules & Labels choices
/// at once, on both apps, and two accounts with the same name are told apart.
@MainActor
final class AccountsFollowTheDeviceTests: XCTestCase {
    private let readerA = Account(id: AccountID("reader-a"), displayName: "Reader", email: EmailAddress("reader@example.test"),
                                  imapHost: "imap.example.test", smtpHost: "smtp.example.test")
    private let readerB = Account(id: AccountID("reader-b"), displayName: "Reader", email: EmailAddress("reader.fixture@gmail.com"),
                                  imapHost: "imap.gmail.com", smtpHost: "smtp.gmail.com")
    private let work = Account(id: AccountID("work"), displayName: "Work", email: EmailAddress("work@example.test"),
                               imapHost: "imap.example.test", smtpHost: "smtp.example.test")

    // MARK: - #103: the selected account

    func testARemovedSelectionFallsToTheRemainingAccountsThenToNone() {
        let direct: (AccountID) -> Bool = { $0 != self.work.id }
        // The account added this session stays selected while it is there.
        XCTAssertEqual(MailAccountSelection.resolve(
            held: work.id, saved: readerA.id, accounts: [readerA.id, work.id], isDirect: direct), work.id)
        // Removed: the saved choice, while it's there.
        XCTAssertEqual(MailAccountSelection.resolve(
            held: work.id, saved: readerB.id, accounts: [readerA.id, readerB.id], isDirect: direct), readerB.id)
        // Neither left: the first Direct account by ID, before a Sync Node one.
        XCTAssertEqual(MailAccountSelection.resolve(
            held: readerB.id, saved: readerB.id, accounts: [work.id, readerA.id], isDirect: direct), readerA.id)
        XCTAssertEqual(MailAccountSelection.resolve(
            held: readerB.id, saved: nil, accounts: [work.id], isDirect: direct), work.id)
        // None left: the empty state (setup), never an account that is gone.
        XCTAssertNil(MailAccountSelection.resolve(held: work.id, saved: work.id, accounts: [], isDirect: direct))

        XCTAssertEqual(MailAccountSelection.keeping(work.id, in: [readerA.id, work.id]), work.id)
        XCTAssertNil(MailAccountSelection.keeping(work.id, in: [readerA.id]))
        XCTAssertEqual(MailAccountSelection.keeping(.account(work.id), in: [readerA]), .allAccounts)
        XCTAssertEqual(MailAccountSelection.keeping(.account(readerA.id), in: [readerA]), .account(readerA.id))
    }

    /// The failure screen reads the error's message, not "PlainpostCore.PlainpostError error 0".
    func testAPlainpostErrorReadsAsItsMessage() {
        let error: Error = PlainpostError.permissionDenied("Selected mail account is unavailable.")
        XCTAssertEqual(error.localizedDescription, "Selected mail account is unavailable.")
        XCTAssertEqual((PlainpostError.notFound("Account not found.") as Error).localizedDescription, "Account not found.")
        XCTAssertEqual((PlainpostError.validationFailed("Bad input.") as Error).localizedDescription, "Bad input.")
    }

    // MARK: - #104: names

    func testAccountsThatShareANameShowTheirAddresses() {
        let names = AccountListNames.names([readerA, readerB, work])
        XCTAssertEqual(names[readerA.id], "Reader (reader@example.test)")
        XCTAssertEqual(names[readerB.id], "Reader (reader.fixture@gmail.com)")
        XCTAssertEqual(names[work.id], "Work")
        // One "Reader" left: its name alone.
        XCTAssertEqual(AccountListNames.name(for: readerA.id, in: [readerA, work]), "Reader")
        let unnamed = Account(id: AccountID("unnamed"), displayName: "  ", email: EmailAddress("x@example.test"),
                              imapHost: "imap.example.test", smtpHost: "smtp.example.test")
        XCTAssertEqual(AccountListNames.name(for: unnamed.id, in: [unnamed]), "x@example.test")
    }

    // MARK: - #104: Rules & Labels follow the device's accounts

    func testRulesFollowARemovedAccountInThePickerAndTheNotes() throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let device = AccountsBox([readerA, readerB, work])
        let model = MailRulesViewModel(
            store: store, processor: MailRuleProcessor(store: store),
            accounts: device.accounts, accountsSource: { device.accounts })
        model.selectAccount(.account(work.id))
        XCTAssertEqual(model.selection, .account(work.id))
        let junk: Set<MailRuleAction> = [.moveToJunk]
        XCTAssertEqual(model.junkWarning(scope: .allAccounts, actions: junk),
                       "Reader (reader@example.test), Reader (reader.fixture@gmail.com), Work has no Junk folder")

        // Work is removed in the session (the store posts `.accounts`; Settings reloads the model).
        device.accounts = [readerA, readerB]
        model.reload()

        XCTAssertEqual(model.accounts.map(\.id), [readerA.id, readerB.id])
        XCTAssertEqual(model.selection, .allAccounts, "the picker can't stay on a removed account")
        XCTAssertEqual(model.junkWarning(scope: .allAccounts, actions: junk),
                       "Reader (reader@example.test), Reader (reader.fixture@gmail.com) has no Junk folder")

        // An account added in the session shows too.
        device.accounts = [readerA, readerB, work]
        model.reloadKeepingUnsavedEdits()
        XCTAssertEqual(model.accounts.map(\.id), [readerA.id, readerB.id, work.id])
    }

    func testLabelsFollowARemovedAccountInThePicker() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let device = AccountsBox([readerA, work])
        let model = MailLabelsViewModel(
            definitions: store, accounts: device.accounts, accountsSource: { device.accounts },
            runReclassification: { _ in MailLabelRunProgress(updated: 0, unchanged: 0, failed: 0) })
        await model.load()
        model.selectAccount(.account(work.id))

        device.accounts = [readerA]
        model.accountsDidChange()

        XCTAssertEqual(model.accounts.map(\.id), [readerA.id])
        XCTAssertEqual(model.selection, .allAccounts)
        XCTAssertEqual(model.scopeDisplayName(.account(readerA.id)), "Reader — reader@example.test")

        // An open label's edits stay when only the list grows.
        model.addLabel()
        model.draft?.title = "Unsaved"
        device.accounts = [readerA, work]
        model.accountsDidChange()
        XCTAssertEqual(model.accounts.map(\.id), [readerA.id, work.id])
        XCTAssertEqual(model.draft?.title, "Unsaved")
    }

    /// Without a source (previews, older callers) the list stays what it was given.
    func testWithoutASourceTheAccountsStay() async throws {
        let (store, url) = try makeStore()
        defer { FileManager.default.removeSQLiteDatabase(at: url) }
        let model = MailRulesViewModel(
            store: store, processor: MailRuleProcessor(store: store), accounts: [readerA, work])
        model.reload()
        XCTAssertEqual(model.accounts.map(\.id), [readerA.id, work.id])
    }

    private func makeStore() throws -> (SQLiteMailStore, URL) {
        let url = SQLiteTestFiles.databaseURL("plainpost-accounts-follow")
        let store = try SQLiteMailStore(path: url.path)
        try store.migrate()
        for account in [readerA, readerB, work] {
            try store.cacheAccountSetup(
                account: account,
                inbox: Mailbox(id: MailboxID("\(account.id.rawValue)-inbox"), accountID: account.id,
                               name: "Inbox", path: "INBOX", specialUse: "\\Inbox"),
                source: try AccountMailSource(accountID: account.id, kind: .direct, mode: nil, nodeID: nil,
                                              logicalMailboxID: nil, providerIdentity: nil, generation: 1))
        }
        return (store, url)
    }
}

@MainActor
private final class AccountsBox {
    var accounts: [Account]
    init(_ accounts: [Account]) { self.accounts = accounts }
}
