import PlainpostAgent
import PlainpostCore
import XCTest
@testable import PlainpostUI

/// The account an Ask Mail turn's usage records are for.
@MainActor
final class MailAgentAccountScopeTests: XCTestCase {
    private func account(_ id: String) -> Account {
        Account(id: AccountID(id), displayName: id, email: EmailAddress("\(id)@example.com"), imapHost: "i", smtpHost: "s")
    }

    private func scope(_ ids: [String]) -> AgentScope { AgentScope(key: "k", title: "T", messageIDs: Set(ids)) }

    func testAScopeInsideOneAccountIsThatAccount() {
        let backend = FakeMailAgentBackend()
        backend.accountOfMessage = [MessageID("m1"): AccountID("a"), MessageID("m2"): AccountID("a")]

        XCTAssertEqual(MailAgentAccountScope.accountID(for: scope(["m1", "m2"]), backend: backend), AccountID("a"))
    }

    func testAScopeAcrossAccountsOrOfUnknownMessagesHasNoAccount() {
        let backend = FakeMailAgentBackend()
        backend.accountOfMessage = [MessageID("m1"): AccountID("a"), MessageID("m2"): AccountID("b"), MessageID("m3"): Optional<AccountID>.none]

        XCTAssertNil(MailAgentAccountScope.accountID(for: scope(["m1", "m2"]), backend: backend))
        XCTAssertNil(MailAgentAccountScope.accountID(for: scope(["m1", "m3"]), backend: backend))
    }

    func testAllMailIsTheOnlyAccountOrNone() {
        let backend = FakeMailAgentBackend()
        backend.accountList = [account("a")]
        XCTAssertEqual(MailAgentAccountScope.accountID(for: nil, backend: backend), AccountID("a"))
        XCTAssertEqual(MailAgentAccountScope.accountID(for: scope([]), backend: backend), AccountID("a"))

        backend.accountList = [account("a"), account("b")]
        XCTAssertNil(MailAgentAccountScope.accountID(for: nil, backend: backend))
    }
}
