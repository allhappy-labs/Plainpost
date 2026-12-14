import Foundation
import XCTest
import PlainpostAccountProtocol
import PlainpostCore
import PlainpostNodeTransport
@testable import PlainpostAccountRuntime

final class OptionalNodeAttachTests: XCTestCase {
    func testAdmissionRequiresTheExactAccountAndCatalog() throws {
        let fixture = try AttachFixture()
        let proposal = try fixture.proposal()
        XCTAssertEqual(proposal.accountID, fixture.account.id)
        XCTAssertEqual(proposal.kind, .nodeBacked)
        XCTAssertEqual(proposal.generation, 5)
        XCTAssertEqual(proposal.nodeID, fixture.nodeID.rawValue)
        XCTAssertEqual(proposal.providerIdentity, fixture.account.email.rawValue)

        func refuses(
            _ expected: NodeAttachAdmission.Refusal, _ attempt: @autoclosure () throws -> AccountMailSource,
            file: StaticString = #filePath, line: UInt = #line
        ) {
            XCTAssertThrowsError(try attempt(), file: file, line: line) { error in
                XCTAssertEqual(error as? NodeAttachAdmission.Refusal, expected, file: file, line: line)
            }
        }
        refuses(.sourceChanged, try fixture.proposal(expectedGeneration: 3))
        refuses(.sourceChanged, try fixture.proposal(account: fixture.otherAccount))
        refuses(.identityMismatch, try fixture.proposal(nodeAccount: fixture.nodeAccount(providerIdentity: "other@example.com")))
        refuses(.providerKind, try fixture.proposal(nodeAccount: fixture.nodeAccount(providerKind: "unknown")))
        refuses(.nodeAccountNotReady, try fixture.proposal(nodeAccount: fixture.nodeAccount(state: .degraded)))
        refuses(.nodeAccountNotReady, try fixture.proposal(nodeAccount: fixture.nodeAccount(state: .authenticationRequired)))
        refuses(.invalidMailboxes(.count), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [])))
        refuses(.invalidMailboxes(.owner), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            SyncNodeProviderMailbox(displayName: "Inbox", mailboxHandle: "inbox", role: "inbox", logicalMailboxID: fixture.otherMailboxID)
        ])))

        let inbox = fixture.inbox()
        refuses(.invalidMailboxes(.duplicateHandle), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [inbox, inbox])))
        refuses(.invalidMailboxes(.duplicateHandle), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            inbox, fixture.mailbox(handle: "inbox", role: "sent")
        ])))
        refuses(.invalidMailboxes(.handle), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            inbox, fixture.mailbox(handle: " ", role: "sent")
        ])))
        refuses(.invalidMailboxes(.handle), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            inbox, fixture.mailbox(handle: " sent ", role: "sent")
        ])))
        refuses(.invalidMailboxes(.duplicateRole), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            inbox, fixture.mailbox(handle: "sent-1", role: "sent"),
            fixture.mailbox(handle: "sent-2", role: "sent")
        ])))
        refuses(.invalidMailboxes(.role), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            inbox, fixture.mailbox(handle: "alien", role: "alien")
        ])))
        refuses(.invalidMailboxes(.inbox), try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            fixture.mailbox(handle: "sent", role: "sent")
        ])))
        // The account the Node actually serves for this report: every role it lists switches.
        XCTAssertNoThrow(try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            inbox, fixture.mailbox(handle: "Sent", role: "sent"), fixture.mailbox(handle: "Drafts", role: "drafts"),
            fixture.mailbox(handle: "Trash", role: "trash"), fixture.mailbox(handle: "Archive", role: "archive"),
            fixture.mailbox(handle: "Junk", role: "junk"),
        ])))
        XCTAssertNoThrow(try fixture.proposal(nodeAccount: fixture.nodeAccount(mailboxes: [
            inbox, fixture.mailbox(handle: "other-1", role: "other"),
            fixture.mailbox(handle: "other-2", role: "other")
        ])))
    }

    /// Each refusal has its own short code, with no address in it.
    func testRefusalCodesAreDistinctAndPlain() {
        let refusals: [NodeAttachAdmission.Refusal] = [
            .sourceChanged, .nodeAccountNotReady, .providerKind, .identityMismatch,
        ] + NodeAttachAdmission.MailboxProblem.allCases.map { .invalidMailboxes($0) }
        let codes = refusals.map(\.code)
        XCTAssertEqual(Set(codes).count, codes.count)
        XCTAssertEqual(NodeAttachAdmission.Refusal.identityMismatch.code, "identity_mismatch")
        XCTAssertEqual(NodeAttachAdmission.Refusal.invalidMailboxes(.duplicateRole).code, "invalid_mailboxes.duplicate_role")
        for code in codes {
            XCTAssertTrue(code.allSatisfy { $0.isLowercase || $0 == "_" || $0 == "." }, code)
        }
    }
}

private struct AttachFixture {
    let nodeID = try! AccountDeviceID("11111111-2222-4333-8444-555555555555")
    let mailboxID = LogicalMailboxID(rawValue: Data(repeating: 1, count: 32))!
    let otherMailboxID = LogicalMailboxID(rawValue: Data(repeating: 2, count: 32))!
    let account = Account(id: AccountID("provider-A"), displayName: "A", email: EmailAddress("a@example.com"), imapHost: "imap.example.com", smtpHost: "smtp.example.com")
    let otherAccount = Account(id: AccountID("provider-B"), displayName: "B", email: EmailAddress("b@example.com"), imapHost: "imap.example.com", smtpHost: "smtp.example.com")

    func mailbox(handle: String, role: String) -> SyncNodeProviderMailbox {
        SyncNodeProviderMailbox(displayName: role, mailboxHandle: handle, role: role, logicalMailboxID: mailboxID)
    }

    func inbox() -> SyncNodeProviderMailbox { mailbox(handle: "inbox", role: "inbox") }

    func nodeAccount(
        providerIdentity: String = "a@example.com", providerKind: String = "generic",
        state: NodeSyncMailAccountState = .ready, mailboxes: [SyncNodeProviderMailbox]? = nil
    ) -> NodeMailAccount {
        NodeMailAccount(
            logicalMailboxID: mailboxID, providerIdentity: providerIdentity, providerKind: providerKind,
            isPrimary: true, state: state,
            mailboxes: mailboxes ?? [inbox()]
        )
    }

    func proposal(account: Account? = nil, expectedGeneration: Int64 = 4, nodeAccount: NodeMailAccount? = nil) throws -> AccountMailSource {
        let source = try AccountMailSource(
            accountID: self.account.id, kind: .direct, mode: nil, nodeID: nil,
            logicalMailboxID: nil, providerIdentity: nil, generation: 4
        )
        return try NodeAttachAdmission.propose(
            account: account ?? self.account, source: source, expectedGeneration: expectedGeneration,
            nodeID: nodeID, nodeAccount: nodeAccount ?? self.nodeAccount()
        )
    }
}
