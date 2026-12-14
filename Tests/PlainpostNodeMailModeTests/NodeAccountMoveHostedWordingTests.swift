import Foundation
import XCTest
import PlainpostCore
import PlainpostNodeTransport
@testable import PlainpostNodeMailMode

/// P1-6 Task 11c: a failed move or switch says "Plainpost Sync" to hosted users, never "Sync
/// Node", "Node" or a server instruction; your own server's words are unchanged.
final class NodeAccountMoveHostedWordingTests: XCTestCase {
    private static let errors: [Error] = [
        NodeAccountMove.Failure.passwordMissing, NodeAccountMove.Failure.separateSMTPPassword,
        NodeAccountMove.Failure.unsupportedPort("IMAP"), NodeAccountMove.Failure.mailboxRoleMissing("Drafts"),
        NodeAccountMove.Failure.invalidAccount, NodeAccountMove.Failure.googleSignInRequired,
        NodeAccountMove.Failure.microsoftSignInRequired, NodeAccountMove.Failure.microsoftSignInRefused, NodeAccountMove.Failure.microsoftSignInCancelled,
        NodeAccountMove.Failure.microsoftSignInMismatch, NodeAccountMove.Failure.adminConsentRequired(tenant: "contoso.example", clientID: "c"),
        NodeAccountMove.Failure.googleSignInRefused, NodeAccountMove.Failure.signInAgainNeedsGmail,
        NodeAccountMove.Failure.nodeStillSyncing, NodeAccountMove.Failure.nodeNeedsSignIn,
        NodeAccountMove.Failure.providerUnreachable, NodeAccountMove.Failure.unsupportedProvider,
        NodeAccountMove.Failure.nodeCannotImport, NodeAccountMove.Failure.identityMismatch(nodeIdentity: "other@example.test"),
        NodeAccountMove.Failure.nodeAccountProblem, NodeAccountMove.Failure.providerSignInRefused,
        NodeAccountMove.Failure.nodeRefusedAccount, NodeAccountMove.Failure.providerProblem(.unknown),
        NodeAccountMove.Failure.nodeBusyWithAccount,
        NodeSyncClientError.problem(.unavailable), NodeSyncClientError.problem(.unauthorized),
        NodeSyncClientError.problem(.invalidRequest), NodeSyncClientError.problem(.unknown),
        NodeSyncClientError.invalidResponse, NodeSyncClientError.transport,
        NodeAccountSwitch.Failure.accountNotOnNode(email: "pat@example.test"),
        NodeAccountSwitch.Failure.ambiguousAccount(email: "pat@example.test"),
        NodeSessionBrokerError.noEnrolledNode, NodeSessionBrokerError.notAdmitted,
    ]

    func testHostedMoveMessagesNeverNameASyncNode() {
        for error in Self.errors {
            let message = NodeAccountMoveMessages.message(for: error, email: "pat@example.test", wording: .hosted)
            for term in ["Sync Node", "Node", "Tailscale", "update your"] where message.localizedCaseInsensitiveContains(term) {
                XCTFail("hosted text for \(error) says \"\(term)\": \(message)")
            }
        }
        XCTAssertEqual(NodeAccountMoveMessages.message(for: NodeAccountMove.Failure.nodeCannotImport, wording: .hosted),
                       "Plainpost Sync can’t take this account yet.")
    }

    /// Your own server's words, byte for byte; the default is this process's wording, which only
    /// the app moves (`.selfHost` here).
    func testSelfHostMoveMessagesAreUnchanged() {
        let email = "pat@example.test"
        let expected: [(Error, String)] = [
            (NodeAccountMove.Failure.separateSMTPPassword, "\(email) uses a different password for sending than for receiving. Your own server needs one password for both."),
            (NodeAccountMove.Failure.providerUnreachable, "Your server couldn’t reach the mail server for \(email). Check that your server can reach the internet, then try again."),
            (NodeAccountMove.Failure.unsupportedProvider, "Your server hasn’t set up Outlook accounts yet, so \(email) stays on this \(ThisDevice.name)."),
            (NodeAccountMove.Failure.nodeCannotImport, "Your server needs an update before it can take this account."),
            (NodeAccountMove.Failure.nodeRefusedAccount, "Your server couldn’t take \(email): its mail server answered in a way your server can’t use, or hit a limit. Try again later; if it keeps happening, update your server."),
            (NodeSyncClientError.problem(.unauthorized), "Your server didn’t accept this \(ThisDevice.name)’s request. In Settings ▸ Plainpost Sync, check that this device still uses your server, then try again."),
            (NodeSyncClientError.invalidResponse, "Your server answered in a way this version of Plainpost can’t read. Update Plainpost and your server, then try again."),
            (NodeSyncClientError.transport, "The connection to your own server dropped. Try again; nothing is moved twice."),
            (NodeAccountSwitch.Failure.accountNotOnNode(email: email), "Your own server doesn’t have \(email) yet. Add the account to your own server first, then try again."),
            (NodeSessionBrokerError.noEnrolledNode, "This device isn’t connected to your own server."),
        ]
        XCTAssertEqual(PlainpostNodeWording.process, .selfHost)
        for (error, message) in expected {
            XCTAssertEqual(NodeAccountMoveMessages.message(for: error, email: email), message, "\(error)")
            XCTAssertEqual(NodeAccountMoveMessages.message(for: error, email: email, wording: .selfHost), message, "\(error)")
        }
    }
}
